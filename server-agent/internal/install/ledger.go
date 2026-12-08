// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"op-ai-server-agent/internal/pkgfmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// Typed, path-free verification failures of VerifyInstalledBinary.
var (
	// ErrInstalledFileMissing: a file the ledger lists for the package is gone.
	ErrInstalledFileMissing = errors.New("an installed package file is missing")
	// ErrInstalledFileChanged: a listed file is not a regular file of the
	// recorded size and SHA-256 any more.
	ErrInstalledFileChanged = errors.New("an installed package file changed")
)

// Typed ledger write failures (path-free).
var (
	// ErrLedgerRecordInvalid: the record is malformed or not below the
	// install directory of its kind.
	ErrLedgerRecordInvalid = errors.New("the install record is not valid for this agent")
	// ErrLedgerConflict: another job already holds the job id or the path.
	ErrLedgerConflict = errors.New("the install record conflicts with an existing one")
	// ErrLedgerNotPending: Commit/Abort for a job that has no pending record.
	ErrLedgerNotPending = errors.New("no pending install record for this job")
)

const (
	ledgerVersion = 1
	// ledgerFileMode: the file lists what runs on the host.
	ledgerFileMode = 0o600
)

// ledgerDoc is the persisted document. Pending records are installs that
// began (Begin) and have not been committed; they never permit anything.
type ledgerDoc struct {
	Version int      `json:"version"`
	Records []Record `json:"records"`
	Pending []Record `json:"pending"`
}

type lookupEntry struct {
	rec  int // index into records
	file int // index into records[rec].Files
}

type cacheEntry struct {
	size  int64
	mtime time.Time
	sha   string
}

// Ledger is the agent's record of every package installed through a verified
// copy job, kept in the agent's own state directory (never inside an install
// or storage directory, which Config.Validate enforces). It is the only thing
// that can make an installed binary eligible to run, so everything about it
// fails closed: an unreadable or corrupt file is an empty ledger (logged
// once, never repaired from the disk contents), a loaded record that does not
// pass the same checks Add applies is dropped, and a pending record permits
// nothing until it is committed.
//
// The lock is a leaf: nothing is called out while holding it except the
// ledger's own atomic file write. Hashing happens outside it.
type Ledger struct {
	path   string
	binDir string
	modDir string
	fold   bool // case-insensitive path compare (Windows, macOS)
	logf   func(string, ...any)
	hashFn func(*os.File) (string, error)

	mu         sync.Mutex
	records    []Record
	pending    []Record
	index      map[string]lookupEntry
	cache      map[string]cacheEntry
	reconciled map[string]struct{}
	changed    chan struct{}
}

// OpenLedger loads the ledger at path. Install paths are validated against
// binariesDir (kind binary) and modelsDir (kind model); an empty dir refuses
// that kind. A missing file is an empty ledger; an unreadable or corrupt one
// is also empty and logged once. Pending records are then reconciled: if the
// final path exists and every listed file is a regular file of the recorded
// size and SHA-256 the install is committed (the rename is atomic, so a
// verified tree at the recorded path is ours); otherwise the pending record
// is dropped and the disk is left untouched.
func OpenLedger(path, binariesDir, modelsDir string, logf func(string, ...any)) *Ledger {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	l := &Ledger{
		path: path, binDir: binariesDir, modDir: modelsDir,
		fold:       runtime.GOOS == "windows" || runtime.GOOS == "darwin",
		logf:       logf,
		hashFn:     hashOpenFile,
		index:      map[string]lookupEntry{},
		cache:      map[string]cacheEntry{},
		reconciled: map[string]struct{}{},
		changed:    make(chan struct{}, 1),
	}
	doc, ok := l.load()
	if ok {
		l.records = l.sanitize(doc.Records, "committed")
		l.pending = l.sanitize(doc.Pending, "pending")
	}
	dirty := ok && (len(l.records) != len(doc.Records) || len(l.pending) != len(doc.Pending))
	if len(l.pending) > 0 {
		pend := l.pending
		l.pending = nil
		for _, p := range pend {
			if l.conflicts(p, l.records) || l.verifyTree(p) != nil {
				l.logf("install ledger: dropped a pending install that could not be verified (job %s)", p.JobID)
				continue
			}
			l.records = append(l.records, p)
			l.reconciled[p.JobID] = struct{}{}
			l.logf("install ledger: committed a verified install found pending (job %s)", p.JobID)
		}
		dirty = true
	}
	sortRecords(l.records)
	l.rebuildLocked()
	if dirty {
		if err := l.persistLocked(); err != nil {
			l.logf("install ledger: could not persist the reconciled ledger: %v", err)
		}
		l.notify()
	}
	return l
}

// load reads and strictly parses the file. ok=false means "treat as empty".
func (l *Ledger) load() (ledgerDoc, bool) {
	raw, err := os.ReadFile(l.path)
	if errors.Is(err, fs.ErrNotExist) {
		return ledgerDoc{}, false
	}
	if err != nil {
		l.logf("install ledger unreadable; treating it as empty")
		return ledgerDoc{}, false
	}
	var doc ledgerDoc
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil || doc.Version != ledgerVersion || dec.More() {
		l.logf("install ledger corrupt; treating it as empty")
		return ledgerDoc{}, false
	}
	return doc, true
}

// sanitize drops loaded records that fail validation or collide.
func (l *Ledger) sanitize(in []Record, what string) []Record {
	var out []Record
	for _, r := range in {
		if l.validate(r) != nil || l.conflicts(r, out) {
			l.logf("install ledger: dropped an invalid %s record", what)
			continue
		}
		out = append(out, r)
	}
	return out
}

// conflicts reports whether r shares its job id or path with one of set.
func (l *Ledger) conflicts(r Record, set []Record) bool {
	for _, o := range set {
		if o.JobID == r.JobID || l.key(o.Path) == l.key(r.Path) {
			return true
		}
	}
	return false
}

// key normalises a path for comparison.
func (l *Ledger) key(p string) string { return pathKey(p, l.fold) }

// pathKey cleans p and folds case when fold is set.
func pathKey(p string, fold bool) string {
	p = filepath.Clean(p)
	if fold {
		p = strings.ToLower(p)
	}
	return p
}

// pathStrictlyWithin reports whether p lies strictly below dir.
func pathStrictlyWithin(p, dir string, fold bool) bool {
	if dir == "" {
		return false
	}
	np, nd := pathKey(p, fold), pathKey(dir, fold)
	if np == nd {
		return false
	}
	prefix := nd
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	return strings.HasPrefix(np, prefix)
}

func validSHA(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// validate checks a record against the install dir of its kind and the shape
// of its files. The error is deliberately path-free.
func (l *Ledger) validate(r Record) error {
	if r.JobID == "" || r.Path == "" || !filepath.IsAbs(r.Path) || len(r.Files) == 0 {
		return ErrLedgerRecordInvalid
	}
	var dir string
	switch r.Kind {
	case pkgfmt.KindBinary:
		dir = l.binDir
	case pkgfmt.KindModel:
		dir = l.modDir
	}
	if !pathStrictlyWithin(r.Path, dir, l.fold) {
		return ErrLedgerRecordInvalid
	}
	seen := map[string]struct{}{}
	for _, f := range r.Files {
		rel := filepath.FromSlash(f.RelPath)
		if f.RelPath == "" || !filepath.IsLocal(rel) || f.Size < 0 || !validSHA(f.SHA256) {
			return ErrLedgerRecordInvalid
		}
		k := pathKey(rel, l.fold)
		if _, dup := seen[k]; dup {
			return ErrLedgerRecordInvalid
		}
		seen[k] = struct{}{}
		if f.Executable && r.Kind != pkgfmt.KindBinary {
			return ErrLedgerRecordInvalid
		}
	}
	return nil
}

func cloneRecord(r Record) Record {
	r.Files = append([]RecordFile(nil), r.Files...)
	return r
}

func sortRecords(rs []Record) {
	sort.SliceStable(rs, func(i, j int) bool {
		if !rs[i].InstalledAt.Equal(rs[j].InstalledAt) {
			return rs[i].InstalledAt.Before(rs[j].InstalledAt)
		}
		return rs[i].JobID < rs[j].JobID
	})
}

// rebuildLocked recomputes the lookup index and prunes the hash cache to the
// committed files. Caller holds mu (or is the constructor).
func (l *Ledger) rebuildLocked() {
	l.index = make(map[string]lookupEntry)
	live := make(map[string]struct{})
	for i, r := range l.records {
		for k, f := range r.Files {
			abs := l.key(filepath.Join(r.Path, filepath.FromSlash(f.RelPath)))
			live[abs] = struct{}{}
			if f.Executable && r.Kind == pkgfmt.KindBinary {
				l.index[abs] = lookupEntry{rec: i, file: k}
			}
		}
	}
	for k := range l.cache {
		if _, ok := live[k]; !ok {
			delete(l.cache, k)
		}
	}
}

// persistLocked writes the current state atomically. Caller holds mu.
func (l *Ledger) persistLocked() error {
	doc := ledgerDoc{Version: ledgerVersion, Records: l.records, Pending: l.pending}
	if doc.Records == nil {
		doc.Records = []Record{}
	}
	if doc.Pending == nil {
		doc.Pending = []Record{}
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return writeLedgerAtomic(l.path, data)
}

// mutate applies fn to copies of the state, persists, and only then makes the
// change visible: a failed write leaves the ledger as it was.
func (l *Ledger) mutate(fn func(records, pending []Record) ([]Record, []Record, error)) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	oldR, oldP := l.records, l.pending
	nr, np, err := fn(append([]Record(nil), l.records...), append([]Record(nil), l.pending...))
	if err != nil {
		return err
	}
	sortRecords(nr)
	l.records, l.pending = nr, np
	if err := l.persistLocked(); err != nil {
		l.records, l.pending = oldR, oldP
		return fmt.Errorf("install ledger could not be written: %w", err)
	}
	l.rebuildLocked()
	l.notify()
	return nil
}

func (l *Ledger) notify() {
	select {
	case l.changed <- struct{}{}:
	default:
	}
}

// Changed signals (latest wins, buffered 1) that the committed set changed.
func (l *Ledger) Changed() <-chan struct{} { return l.changed }

func without(set []Record, jobID string) []Record {
	var out []Record
	for _, r := range set {
		if r.JobID != jobID {
			out = append(out, r)
		}
	}
	return out
}

// Add commits r in one step, persisted before it returns. A record whose
// Path is not below the install dir of its kind is refused. Adding a job id
// again replaces its earlier record; a different job at the same path is a
// conflict.
func (l *Ledger) Add(r Record) error {
	if err := l.validate(r); err != nil {
		return err
	}
	r = cloneRecord(r)
	return l.mutate(func(rs, ps []Record) ([]Record, []Record, error) {
		rs, ps = without(rs, r.JobID), without(ps, r.JobID)
		if l.conflicts(r, rs) || l.conflicts(r, ps) {
			return nil, nil, ErrLedgerConflict
		}
		return append(rs, r), ps, nil
	})
}

// Begin persists r as pending, before the installer renames the tree. A
// pending record permits nothing and is invisible to Records, Lookup and
// VerifyInstalledBinary; OpenLedger reconciles it after a crash.
func (l *Ledger) Begin(r Record) error {
	if err := l.validate(r); err != nil {
		return err
	}
	r = cloneRecord(r)
	return l.mutate(func(rs, ps []Record) ([]Record, []Record, error) {
		ps = without(ps, r.JobID)
		for _, o := range rs {
			if o.JobID == r.JobID || l.key(o.Path) == l.key(r.Path) {
				return nil, nil, ErrLedgerConflict
			}
		}
		if l.conflicts(r, ps) {
			return nil, nil, ErrLedgerConflict
		}
		return rs, append(ps, r), nil
	})
}

// Commit turns the job's pending record into a committed one.
func (l *Ledger) Commit(jobID string) error {
	return l.mutate(func(rs, ps []Record) ([]Record, []Record, error) {
		var found *Record
		for i := range ps {
			if ps[i].JobID == jobID {
				found = &ps[i]
			}
		}
		if found == nil {
			return nil, nil, ErrLedgerNotPending
		}
		r := *found
		ps = without(ps, jobID)
		if l.conflicts(r, rs) {
			return nil, nil, ErrLedgerConflict
		}
		return append(rs, r), ps, nil
	})
}

// Abort drops the job's pending record (a rolled-back install). Absent is
// not an error.
func (l *Ledger) Abort(jobID string) error {
	if !l.Pending(jobID) {
		return nil
	}
	return l.mutate(func(rs, ps []Record) ([]Record, []Record, error) {
		return rs, without(ps, jobID), nil
	})
}

// Pending reports whether jobID has a pending (uncommitted) record.
func (l *Ledger) Pending(jobID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, p := range l.pending {
		if p.JobID == jobID {
			return true
		}
	}
	return false
}

// ReconciledAtOpen reports whether OpenLedger found jobID pending and
// committed it after verifying the tree. The installer asks this at the
// first Apply so such a job reports done instead of install.target_exists.
func (l *Ledger) ReconciledAtOpen(jobID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, ok := l.reconciled[jobID]
	return ok
}

// Committed returns the committed record of jobID.
func (l *Ledger) Committed(jobID string) (Record, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, r := range l.records {
		if r.JobID == jobID {
			return cloneRecord(r), true
		}
	}
	return Record{}, false
}

// Remove drops the job's committed (and any pending) record. Absent is not
// an error.
func (l *Ledger) Remove(jobID string) error {
	l.mu.Lock()
	has := false
	for _, r := range append(append([]Record(nil), l.records...), l.pending...) {
		if r.JobID == jobID {
			has = true
		}
	}
	l.mu.Unlock()
	if !has {
		return nil
	}
	return l.mutate(func(rs, ps []Record) ([]Record, []Record, error) {
		return without(rs, jobID), without(ps, jobID), nil
	})
}

// Records returns a copy of the committed records sorted by InstalledAt.
func (l *Ledger) Records() []Record {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]Record, len(l.records))
	for i, r := range l.records {
		out[i] = cloneRecord(r)
	}
	return out
}

// Lookup finds the committed record whose executable file lives at exactly
// binaryPath (case-insensitive where the file system is).
func (l *Ledger) Lookup(binaryPath string) (Record, RecordFile, bool) {
	if binaryPath == "" || !filepath.IsAbs(binaryPath) {
		return Record{}, RecordFile{}, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.index[l.key(binaryPath)]
	if !ok {
		return Record{}, RecordFile{}, false
	}
	r := l.records[e.rec]
	return cloneRecord(r), r.Files[e.file], true
}

// VerifyInstalledBinary reports whether path is an executable file of a
// committed package under the binaries dir (installed=false otherwise). If it
// is, every file of the package must still be a regular file of the recorded
// size and SHA-256; err is ErrInstalledFileMissing or ErrInstalledFileChanged.
func (l *Ledger) VerifyInstalledBinary(path string) (installed bool, err error) {
	rec, _, ok := l.Lookup(path)
	if !ok || !pathStrictlyWithin(rec.Path, l.binDir, l.fold) {
		return false, nil
	}
	for _, f := range rec.Files {
		if err := l.checkFile(filepath.Join(rec.Path, filepath.FromSlash(f.RelPath)), f, true); err != nil {
			return true, err
		}
	}
	return true, nil
}

// Prewarm hashes every committed file into the cache so a later Permit hits
// it. Failures are ignored here; verification reports them.
func (l *Ledger) Prewarm(ctx context.Context) {
	for _, rec := range l.Records() {
		for _, f := range rec.Files {
			if ctx.Err() != nil {
				return
			}
			_ = l.checkFile(filepath.Join(rec.Path, filepath.FromSlash(f.RelPath)), f, true)
		}
	}
}

// verifyTree checks a record's directory and every listed file without the
// cache (reconcile).
func (l *Ledger) verifyTree(r Record) error {
	fi, err := os.Lstat(r.Path)
	if err != nil || !fi.IsDir() {
		return ErrInstalledFileMissing
	}
	for _, f := range r.Files {
		if err := l.checkFile(filepath.Join(r.Path, filepath.FromSlash(f.RelPath)), f, false); err != nil {
			return err
		}
	}
	return nil
}

// checkFile verifies abs is a regular file (os.Lstat; symlinks are refused)
// of f's size and SHA-256. With useCache a (path,size,mtime) hit skips the
// hashing; a miss hashes and stores the result.
func (l *Ledger) checkFile(abs string, f RecordFile, useCache bool) error {
	fi, err := os.Lstat(abs)
	if errors.Is(err, fs.ErrNotExist) {
		return ErrInstalledFileMissing
	}
	if err != nil || !fi.Mode().IsRegular() || fi.Size() != f.Size {
		return ErrInstalledFileChanged
	}
	k := l.key(abs)
	if useCache {
		l.mu.Lock()
		c, ok := l.cache[k]
		l.mu.Unlock()
		if ok && c.size == fi.Size() && c.mtime.Equal(fi.ModTime()) {
			if c.sha == f.SHA256 {
				return nil
			}
			return ErrInstalledFileChanged
		}
	}
	fh, err := os.Open(abs)
	if err != nil {
		return ErrInstalledFileChanged
	}
	defer fh.Close()
	if st, err := fh.Stat(); err != nil || !os.SameFile(fi, st) {
		return ErrInstalledFileChanged
	}
	sum, err := l.hashFn(fh)
	if err != nil {
		return ErrInstalledFileChanged
	}
	if useCache {
		l.mu.Lock()
		// Only files the ledger lists are cached (bounded to the ledger).
		if l.listsLocked(k) {
			l.cache[k] = cacheEntry{size: fi.Size(), mtime: fi.ModTime(), sha: sum}
		}
		l.mu.Unlock()
	}
	if sum != f.SHA256 {
		return ErrInstalledFileChanged
	}
	return nil
}

// listsLocked reports whether a committed record lists the normalised path.
func (l *Ledger) listsLocked(k string) bool {
	for _, r := range l.records {
		for _, f := range r.Files {
			if l.key(filepath.Join(r.Path, filepath.FromSlash(f.RelPath))) == k {
				return true
			}
		}
	}
	return false
}

func hashOpenFile(f *os.File) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// writeLedgerAtomic atomically (over)writes path: a dot-prefixed temp file
// created directly inside the target directory (same file system), 0600,
// synced, then renamed into place; a failure leaves the previous file as it
// was. It follows runtime.writeFileAtomic, which this package may not import.
func writeLedgerAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	fail := func(err error) error {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Chmod(tmpPath, ledgerFileMode); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}
