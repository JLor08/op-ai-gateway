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
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// Typed, path-free verification failures of VerifyInstalledBinary. Each
// carries a short failure class (ReasonClass) the runtime's local policy puts
// into its refusal message; neither the message nor the class holds a path.
var (
	// ErrInstalledFileMissing: a file the ledger lists for the package is gone.
	ErrInstalledFileMissing error = &verifyError{"an installed package file is missing", "file missing"}
	// ErrInstalledFileChanged: a listed file is not a regular file of the
	// recorded size and SHA-256 any more.
	ErrInstalledFileChanged error = &verifyError{"an installed package file changed", "file changed"}
	// ErrInstalledUnexpectedFile: the package tree holds an entry the record
	// does not list (an extra file, a symlink, a special file), or a directory
	// component down to the package is not a real directory.
	ErrInstalledUnexpectedFile error = &verifyError{"an installed package holds an unexpected file", "unexpected file"}
)

// verifyError is a verification failure: a fixed message and its class.
type verifyError struct{ msg, class string }

func (e *verifyError) Error() string { return e.msg }

// ReasonClass names the failure class ("file missing", "file changed",
// "unexpected file") for a path-free refusal message. The runtime reads it
// through an interface; it cannot import this package.
func (e *verifyError) ReasonClass() string { return e.class }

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

// cacheEntry keeps the FileInfo the hash was computed for, so a hit needs the
// same file (os.SameFile: inode, or volume + file index), not just a file with
// a matching size and mtime renamed over it, and on Linux and macOS the same
// change time (sameCachedFile).
type cacheEntry struct {
	fi  os.FileInfo
	sha string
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
	dormant    []Record // loaded committed records that failed validation: kept, never used
	dormantP   []Record // same, pending
	asideOnWr  bool     // an unreadable ledger file is moved aside before the first write
	index      map[string]lookupEntry
	cache      map[string]cacheEntry
	reconciled map[string]struct{}
	// deleting marks committed records a delete is removing: Lookup,
	// and so VerifyInstalledBinary and the local policy's Permit, treat a
	// marked record as not installed. In memory only; Remove clears it.
	deleting map[string]struct{}
	changed  chan struct{}
	subs     []chan struct{} // Subscribe's channels, signalled with changed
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
		logf = func(string, ...any) {
			// No logger configured: the ledger's messages are discarded.
		}
	}
	l := &Ledger{
		path: path, binDir: binariesDir, modDir: modelsDir,
		fold:       foldPaths,
		logf:       logf,
		hashFn:     hashOpenFile,
		index:      map[string]lookupEntry{},
		cache:      map[string]cacheEntry{},
		reconciled: map[string]struct{}{},
		deleting:   map[string]struct{}{},
		changed:    make(chan struct{}, 1),
	}
	removeStaleTemps(path)
	doc, ok := l.load()
	if ok {
		// Records that fail validation are kept dormant (neither used nor
		// listed) and written back unchanged: an operator who briefly
		// misconfigures an install dir must not lose the ledger.
		l.records, l.dormant = l.sanitize(doc.Records, "committed")
		l.pending, l.dormantP = l.sanitize(doc.Pending, "pending")
	}
	dirty, committed := false, false
	seed := map[string]cacheEntry{}
	if len(l.pending) > 0 {
		committed = l.reconcilePending(seed)
		dirty = true
	}
	sortRecords(l.records)
	l.rebuildLocked()
	l.warmCache(seed)
	if dirty {
		if err := l.persistLocked(); err != nil {
			l.logf("install ledger: could not persist the reconciled ledger: %v", err)
		}
	}
	if committed {
		l.notify()
	}
	return l
}

// reconcilePending settles every pending record at open: one that conflicts
// with a committed record stays dormant; one whose tree verifies is
// committed (its binary hashes go to seed); any other is dropped. It reports
// whether a record was committed.
func (l *Ledger) reconcilePending(seed map[string]cacheEntry) (committed bool) {
	pend := l.pending
	l.pending = nil
	for _, p := range pend {
		if l.conflicts(p, l.records) {
			l.dormantP = append(l.dormantP, p)
			continue
		}
		if l.verifyTree(p, seed) != nil {
			l.logf("install ledger: dropped a pending install that could not be verified (job %s)", p.JobID)
			continue
		}
		l.records = append(l.records, p)
		l.reconciled[p.JobID] = struct{}{}
		committed = true
		l.logf("install ledger: committed a verified install found pending (job %s)", p.JobID)
	}
	return committed
}

// warmCache adds the hashes the reconcile just computed (seed) to the cache,
// for the files the ledger lists.
func (l *Ledger) warmCache(seed map[string]cacheEntry) {
	for k, e := range seed {
		if _, listed := l.index[k]; listed || l.listsLocked(k) {
			l.cache[k] = e
		}
	}
}

// load reads and strictly parses the file. ok=false means "treat as empty".
func (l *Ledger) load() (ledgerDoc, bool) {
	raw, err := os.ReadFile(l.path)
	if errors.Is(err, fs.ErrNotExist) {
		return ledgerDoc{}, false
	}
	if err != nil {
		l.logf("install ledger unreadable; treating it as empty")
		l.asideOnWr = true
		return ledgerDoc{}, false
	}
	var doc ledgerDoc
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil || doc.Version != ledgerVersion || dec.More() {
		l.logf("install ledger corrupt; treating it as empty")
		l.moveAside()
		return ledgerDoc{}, false
	}
	return doc, true
}

// moveAside renames an unusable ledger file to a unique
// <path>.corrupt-<unixnano>-<random> name so the next write cannot destroy it
// (forensics; a transient failure's records). The name is reserved first
// (os.CreateTemp creates it exclusively), so an earlier aside is never
// replaced, however close together two of them happen.
func (l *Ledger) moveAside() {
	dir, base := filepath.Split(l.path)
	if dir == "" {
		dir = "."
	}
	slot, err := os.CreateTemp(dir, fmt.Sprintf("%s.corrupt-%d-*", base, time.Now().UnixNano()))
	if err != nil {
		l.logf("install ledger: the unusable file could not be moved aside")
		return
	}
	dst := slot.Name()
	_ = slot.Close()
	// The rename replaces only the empty placeholder this call just created.
	if err := os.Rename(l.path, dst); err != nil {
		_ = os.Remove(dst)
		l.logf("install ledger: the unusable file could not be moved aside")
	}
}

// removeStaleTemps deletes temp files a crashed write left beside the ledger:
// regular files whose name starts with ".<base>.tmp-" (writeLedgerAtomic's
// pattern). The directory is read and the names compared as plain prefixes,
// not as a glob: a ledger file name holding '[', '*' or '?' must neither miss
// its temps nor match anything else.
func removeStaleTemps(path string) {
	dir, base := filepath.Split(path)
	if dir == "" {
		dir = "."
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	prefix := "." + base + ".tmp-"
	for _, e := range entries {
		if e.Type().IsRegular() && strings.HasPrefix(e.Name(), prefix) {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// sanitize splits loaded records into usable ones and dormant ones (invalid
// or colliding). Dormant records are never indexed, listed or permitting.
func (l *Ledger) sanitize(in []Record, what string) (ok, dormant []Record) {
	for _, r := range in {
		if l.validate(r) != nil || l.conflicts(r, ok) {
			l.logf("install ledger: kept an unusable %s record dormant", what)
			dormant = append(dormant, r)
			continue
		}
		ok = append(ok, r)
	}
	return ok, dormant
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

// foldPaths: ledger paths compare ASCII-case-insensitively on Windows and
// macOS (case-insensitive by default), exactly elsewhere. The delete's in-use
// check compares with the same rule.
var foldPaths = runtime.GOOS == "windows" || runtime.GOOS == "darwin"

// key normalises a path for comparison.
func (l *Ledger) key(p string) string { return pathKey(p, l.fold) }

// pathKey cleans p and, when fold is set, folds ASCII letters only. Unicode
// folding (strings.ToLower maps U+0130 and the Kelvin sign onto ASCII) would
// let names the file system keeps distinct collide with a recorded path.
func pathKey(p string, fold bool) string {
	p = filepath.Clean(p)
	if fold {
		b := []byte(p)
		for i, c := range b {
			if c >= 'A' && c <= 'Z' {
				b[i] = c + ('a' - 'A')
			}
		}
		p = string(b)
	}
	return p
}

// canonicalAbs reports whether p is absolute and already clean: no "..",
// ".", doubled or trailing separators. A spec path that is only equal to a
// recorded path after cleaning could resolve elsewhere (link/..).
func canonicalAbs(p string) bool {
	return p != "" && filepath.IsAbs(p) && filepath.Clean(p) == p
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
	if r.JobID == "" || !canonicalAbs(r.Path) || len(r.Files) == 0 {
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
		if f.RelPath == "" || f.RelPath == "." || filepath.ToSlash(filepath.Clean(rel)) != f.RelPath || !filepath.IsLocal(rel) || f.Size < 0 || !validSHA(f.SHA256) {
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
	if l.asideOnWr {
		l.asideOnWr = false
		l.moveAside()
	}
	doc := ledgerDoc{
		Version: ledgerVersion,
		Records: append(append([]Record{}, l.records...), l.dormant...),
		Pending: append(append([]Record{}, l.pending...), l.dormantP...),
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return writeLedgerAtomic(l.path, data)
}

// mutate applies fn to copies of the state, persists, and only then makes the
// change visible: a failed write leaves the ledger as it was.
func (l *Ledger) mutate(jobID string, fn func(records, pending []Record) ([]Record, []Record, error)) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	oldR, oldP, oldD, oldDP := l.records, l.pending, l.dormant, l.dormantP
	nr, np, err := fn(append([]Record(nil), l.records...), append([]Record(nil), l.pending...))
	if err != nil {
		return err
	}
	sortRecords(nr)
	l.records, l.pending = nr, np
	// A new record for the job supersedes a dormant one of the same id.
	l.dormant, l.dormantP = without(l.dormant, jobID), without(l.dormantP, jobID)
	if err := l.persistLocked(); err != nil {
		l.records, l.pending, l.dormant, l.dormantP = oldR, oldP, oldD, oldDP
		return fmt.Errorf("install ledger could not be written: %w", err)
	}
	l.rebuildLocked()
	if !reflect.DeepEqual(oldR, nr) { // pending-only changes are not inventory changes
		l.notify()
	}
	return nil
}

// notify signals Changed and every subscriber (latest wins). Callers hold mu
// or are the constructor.
func (l *Ledger) notify() {
	for _, c := range append([]chan struct{}{l.changed}, l.subs...) {
		select {
		case c <- struct{}{}:
		default:
		}
	}
}

// Changed signals (latest wins, buffered 1) that the committed set changed,
// or that a deleting mark was set or cleared (what Lookup answers changed);
// Begin and Abort do not signal. It is one channel: with several consumers
// only one of them would wake, so each consumer takes its own Subscribe.
func (l *Ledger) Changed() <-chan struct{} { return l.changed }

// Subscribe returns a new channel signalled (latest wins, buffered 1)
// whenever the committed set or a deleting mark changes, exactly like
// Changed. Each consumer of
// the ledger's changes (the installed-package inventory, the binary
// inventory, the prewarm goroutine) takes its own, so none steals another's
// wake-up. A new subscription starts unsignalled: a consumer reads the
// current state once when it starts.
func (l *Ledger) Subscribe() <-chan struct{} {
	c := make(chan struct{}, 1)
	l.mu.Lock()
	l.subs = append(l.subs, c)
	l.mu.Unlock()
	return c
}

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
	return l.mutate(r.JobID, func(rs, ps []Record) ([]Record, []Record, error) {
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
	return l.mutate(r.JobID, func(rs, ps []Record) ([]Record, []Record, error) {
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
	return l.mutate(jobID, func(rs, ps []Record) ([]Record, []Record, error) {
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
	return l.mutate(jobID, func(rs, ps []Record) ([]Record, []Record, error) {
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
// committed it after verifying the tree. It is diagnostic: the installer
// reports such a job done through its committed record (Committed), which
// also covers an install whose done report was lost across a restart.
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
// an error. The job's deleting mark is cleared on every path (absent record,
// failed write, success), so a mark never outlives the call that consumes
// it; a failed write leaves the record as it was, findable again.
func (l *Ledger) Remove(jobID string) error {
	defer l.ClearDeleting(jobID)
	l.mu.Lock()
	has := false
	for _, r := range append(append(append(append([]Record(nil), l.records...), l.pending...), l.dormant...), l.dormantP...) {
		if r.JobID == jobID {
			has = true
		}
	}
	l.mu.Unlock()
	if !has {
		return nil
	}
	if err := l.mutate(jobID, func(rs, ps []Record) ([]Record, []Record, error) {
		return without(rs, jobID), without(ps, jobID), nil
	}); err != nil {
		return err
	}
	return nil
}

// MarkDeleting marks jobID's committed record as being deleted: until
// ClearDeleting or Remove, Lookup and VerifyInstalledBinary answer "not
// installed" for its files, so Permit refuses a start from the package and
// the binary inventory does not probe it. A delete sets it before it asks the
// runtime which binaries are in use: Permit and the exec of a start run in
// one turn of the runtime's event loop, and that query is answered on the
// same loop, so a start either ran before the answer (and is counted in use)
// or is refused. Setting a mark that was not set signals the subscribers
// (the binary inventory rescans and lists the package's binaries
// allowed:false while it is being deleted).
func (l *Ledger) MarkDeleting(jobID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, marked := l.deleting[jobID]; marked {
		return
	}
	l.deleting[jobID] = struct{}{}
	l.notify()
}

// ClearDeleting removes jobID's deleting mark (absent is not an error).
// Removing a mark that was set signals the subscribers, so after a refused
// delete (install.package_in_use, a removal or record failure) the binary
// inventory rescans at once and lists the package's binaries verified again
// instead of allowed:false until its next periodic scan.
func (l *Ledger) ClearDeleting(jobID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, marked := l.deleting[jobID]; !marked {
		return
	}
	delete(l.deleting, jobID)
	l.notify()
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

// ExecutablePaths lists the absolute path of every executable file of a
// committed binary record (the paths Lookup and VerifyInstalledBinary
// answer for), sorted. Pending and dormant records contribute nothing. The
// binary inventory lists these; listing says nothing about whether one may
// run, which VerifyInstalledBinary decides per path.
func (l *Ledger) ExecutablePaths() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, r := range l.records {
		if r.Kind != pkgfmt.KindBinary {
			continue
		}
		for _, f := range r.Files {
			if f.Executable {
				out = append(out, filepath.Join(r.Path, filepath.FromSlash(f.RelPath)))
			}
		}
	}
	sort.Strings(out)
	return out
}

// Lookup finds the committed record whose executable file lives at exactly
// binaryPath. The path must be absolute, already clean (a lexical alias such
// as link/../x is not the recorded path), strictly below the binaries dir,
// and equal to the recorded path (ASCII case-insensitive on Windows and macOS
// only). A record a delete has marked (MarkDeleting) is not found.
func (l *Ledger) Lookup(binaryPath string) (Record, RecordFile, bool) {
	if !canonicalAbs(binaryPath) || !pathStrictlyWithin(binaryPath, l.binDir, l.fold) {
		return Record{}, RecordFile{}, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.index[l.key(binaryPath)]
	if !ok {
		return Record{}, RecordFile{}, false
	}
	r := l.records[e.rec]
	if _, marked := l.deleting[r.JobID]; marked {
		return Record{}, RecordFile{}, false // being deleted: not installed
	}
	return cloneRecord(r), r.Files[e.file], true
}

// VerifyInstalledBinary reports whether path is an executable file of a
// committed package under the binaries dir (installed=false otherwise: a
// non-canonical path, a path outside the dir, an unlisted path, or a path that
// does not name the recorded file through the recorded directories). If it is,
// the package must be exactly what the record lists: the path is a regular
// file (no symlink) and the very file recorded (os.SameFile), every directory
// on the way to it is the very directory recorded (sameDirs), every directory
// down to the package is real, the tree holds no unlisted entry, and every
// listed file is a regular file of the recorded size and SHA-256. err is one
// of the typed Err values above.
//
// installed && err == nil therefore means: exec'ing path itself, verbatim,
// runs the recorded file from the recorded directory, so the binary and its
// package directory ($ORIGIN, the Windows application directory) are the
// verified package. It says nothing about what else the process may load:
// the spec's environment (LD_LIBRARY_PATH, LD_PRELOAD, DYLD_*) and its
// work_dir (on the Windows DLL search path) stay levers, exactly as for an
// allowlisted binary. A caller must exec exactly path, never a re-resolved
// form.
func (l *Ledger) VerifyInstalledBinary(path string) (installed bool, err error) {
	rec, f, ok := l.Lookup(path)
	if !ok {
		return false, nil
	}
	recorded := filepath.Join(rec.Path, filepath.FromSlash(f.RelPath))
	pfi, err := os.Lstat(path)
	if err != nil {
		return true, ErrInstalledFileMissing
	}
	if !pfi.Mode().IsRegular() {
		return true, ErrInstalledFileChanged
	}
	rfi, err := os.Lstat(recorded)
	if err != nil {
		return true, ErrInstalledFileMissing
	}
	if same, err := l.sameDirs(path, recorded); err != nil {
		return true, err
	} else if !same {
		return false, nil // directories that only fold onto the recorded ones
	}
	if !os.SameFile(pfi, rfi) {
		return false, nil // a different file under a name that only folds onto the record
	}
	if err := l.checkTree(rec); err != nil {
		return true, err
	}
	for _, f := range rec.Files {
		if err := l.checkFile(filepath.Join(rec.Path, filepath.FromSlash(f.RelPath)), f, true, nil); err != nil {
			return true, err
		}
	}
	return true, nil
}

// sameDirs reports whether every directory on the way from the binaries dir
// to path's parent is the very directory at the same depth of recorded
// (os.SameFile). Lookup matched the two paths ASCII-case-insensitively
// on Windows and macOS; on a case-sensitive volume (macOS case-sensitive
// APFS, a Windows directory with per-directory case sensitivity) a folded
// spelling can name a different directory holding a hardlink to the recorded
// binary, and the loader would then resolve package-relative libraries from
// that directory.
// The binaries dir itself is compared with os.Stat (it may be a symlink the
// operator configured), every component below it with os.Lstat (a real
// directory, never a link).
//
// A recorded component that is missing or not a real directory is the record's
// tree being damaged (installed, typed error); a caller-side component that
// is not the recorded directory is a different path (same=false).
func (l *Ledger) sameDirs(path, recorded string) (same bool, err error) {
	base := filepath.Clean(l.binDir)
	// Both paths are clean and fold onto each other below base, and ASCII
	// folding keeps byte lengths, so both split at the same offsets.
	if len(path) != len(recorded) || len(path) <= len(base) {
		return false, nil
	}
	pa, ra := path[:len(base)], recorded[:len(base)]
	pdi, perr := os.Stat(pa)
	rdi, rerr := os.Stat(ra)
	if rerr != nil {
		return false, ErrInstalledFileMissing
	}
	if !rdi.IsDir() {
		return false, ErrInstalledUnexpectedFile
	}
	if perr != nil || !os.SameFile(pdi, rdi) {
		return false, nil
	}
	sep := string(filepath.Separator)
	pparts := strings.Split(strings.TrimLeft(path[len(base):], sep), sep)
	rparts := strings.Split(strings.TrimLeft(recorded[len(base):], sep), sep)
	if len(pparts) != len(rparts) {
		return false, nil
	}
	return sameDirComponents(pa, ra, pparts, rparts)
}

// sameDirComponents walks the directory components below the binaries dir
// (pa, ra: its spelling in the caller's and the recorded path) pairwise --
// directories only; the caller compares the leaf -- with os.Lstat: a
// recorded component must be a real directory (else a typed error), and the
// caller's must be that very directory (else same=false).
func sameDirComponents(pa, ra string, pparts, rparts []string) (same bool, err error) {
	for i := 0; i < len(rparts)-1; i++ { // directories only; the caller compares the leaf
		pa, ra = filepath.Join(pa, pparts[i]), filepath.Join(ra, rparts[i])
		rdi, rerr := os.Lstat(ra)
		if errors.Is(rerr, fs.ErrNotExist) {
			return false, ErrInstalledFileMissing
		}
		if rerr != nil || !rdi.IsDir() { // Lstat: a symlinked component is not a directory
			return false, ErrInstalledUnexpectedFile
		}
		pdi, perr := os.Lstat(pa)
		if perr != nil || !pdi.IsDir() || !os.SameFile(pdi, rdi) {
			return false, nil
		}
	}
	return true, nil
}

// Prewarm hashes every committed BINARY file into the cache so a later Permit
// hits it. Model records are never hashed here: nothing consults them. Failures
// are ignored; verification reports them.
func (l *Ledger) Prewarm(ctx context.Context) {
	for _, rec := range l.Records() {
		if rec.Kind != pkgfmt.KindBinary {
			continue
		}
		for _, f := range rec.Files {
			if ctx.Err() != nil {
				return
			}
			_ = l.checkFile(filepath.Join(rec.Path, filepath.FromSlash(f.RelPath)), f, true, nil)
		}
	}
}

// verifyTree checks a record without the cache (reconcile): the tree shape,
// then every listed file. Binary files' observed hashes are added to seed.
func (l *Ledger) verifyTree(r Record, seed map[string]cacheEntry) error {
	if err := l.checkTree(r); err != nil {
		return err
	}
	var into map[string]cacheEntry
	if r.Kind == pkgfmt.KindBinary {
		into = seed
	}
	for _, f := range r.Files {
		if err := l.checkFile(filepath.Join(r.Path, filepath.FromSlash(f.RelPath)), f, false, into); err != nil {
			return err
		}
	}
	return nil
}

// checkTree enforces the package shape without following links: the install
// dir is a directory (followed), every directory below it down to the
// package is a real directory (not followed), and the package holds no file
// whose exact on-disk name the record does not list and no symlink or
// special file (real directories, including empty archive directories, are
// fine). A planted DLL or .so beside a verified binary would otherwise load
// first.
func (l *Ledger) checkTree(r Record) error {
	dir := l.binDir
	if r.Kind == pkgfmt.KindModel {
		dir = l.modDir
	}
	if !pathStrictlyWithin(r.Path, dir, l.fold) {
		return ErrInstalledUnexpectedFile
	}
	// ASCII folding keeps byte lengths, so the remainder is a plain slice.
	rel := strings.TrimLeft(r.Path[len(filepath.Clean(dir)):], string(filepath.Separator))
	cur := filepath.Clean(dir)
	// The configured dir itself is followed (os.Stat): like runtime_allowed_dirs
	// it is operator-trusted and may be a symlink. Only what lies below
	// it must be real directories.
	if fi, err := os.Stat(cur); err != nil || !fi.IsDir() {
		return ErrInstalledUnexpectedFile
	}
	if err := checkRealDirs(cur, rel); err != nil {
		return err
	}
	// The listing is matched byte-exactly against the names the walk reports:
	// those are the real on-disk names, and the record was written
	// from them. Folding here would let LIB.so stand in for a listed lib.so on
	// a case-sensitive volume (macOS case-sensitive APFS, a Windows directory
	// with per-directory case sensitivity), where they are two files and only
	// the listed spelling is hashed. ASCII folding stays for the caller's path
	// lookup only.
	files := map[string]struct{}{}
	for _, f := range r.Files {
		files[filepath.FromSlash(f.RelPath)] = struct{}{}
	}
	w := &listedTreeWalk{root: r.Path, prefix: r.Path + string(filepath.Separator), files: files}
	return filepath.WalkDir(r.Path, w.visit)
}

// checkRealDirs requires every component of rel below cur to be a real
// directory (os.Lstat: a symlinked component is not a directory).
func checkRealDirs(cur, rel string) error {
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if errors.Is(err, fs.ErrNotExist) {
			return ErrInstalledFileMissing
		}
		if err != nil || !fi.IsDir() { // Lstat: a symlinked component is not a directory
			return ErrInstalledUnexpectedFile
		}
	}
	return nil
}

// listedTreeWalk is checkTree's walk of a package: the package directory,
// its path prefix and the byte-exact listing of its files.
type listedTreeWalk struct {
	root   string
	prefix string
	files  map[string]struct{}
}

// visit is the filepath.WalkDirFunc of checkTree: the package directory must
// be a directory, every regular file below it must be listed, real
// directories are fine, and anything else (symlink, device, socket, ...) is
// unexpected.
func (w *listedTreeWalk) visit(p string, d fs.DirEntry, err error) error {
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ErrInstalledFileMissing
		}
		return ErrInstalledUnexpectedFile
	}
	if p == w.root {
		if !d.IsDir() {
			return ErrInstalledUnexpectedFile
		}
		return nil
	}
	rel, below := strings.CutPrefix(p, w.prefix)
	if !below {
		return ErrInstalledUnexpectedFile
	}
	switch {
	case d.IsDir():
		// A real directory (WalkDir reports a symlink as a link, not a
		// directory) carries no code, listed or not; any file in
		// it is checked against the listing like every other entry.
	case d.Type().IsRegular():
		if _, ok := w.files[rel]; !ok {
			return ErrInstalledUnexpectedFile
		}
	default: // symlink, device, socket, ...
		return ErrInstalledUnexpectedFile
	}
	return nil
}

// sameCachedFile reports whether the file now observed (fi) is, as far as
// the platform can tell, unchanged since its hash was cached (cached): the
// same file (os.SameFile), the same size and mtime, and on Linux and macOS
// the same inode change time. The change time is what makes a hit
// trustworthy against an in-place rewrite whose mtime was restored: userland
// can set the mtime, never the ctime. On Windows only size and mtime are
// compared (its ChangeTime is settable), so there the hash cache -- like the
// verification itself -- relies on the install dir being writable only by
// the agent's account and administrators.
func sameCachedFile(cached, fi os.FileInfo) bool {
	if !os.SameFile(cached, fi) || cached.Size() != fi.Size() || !cached.ModTime().Equal(fi.ModTime()) {
		return false
	}
	c1, ok1 := changeTime(cached)
	c2, ok2 := changeTime(fi)
	return ok1 == ok2 && c1 == c2
}

// checkFile verifies abs is a regular file (os.Lstat; symlinks are refused)
// of f's size and SHA-256. With useCache a hit (sameCachedFile: same file,
// size, mtime and, on Linux and macOS, change time) skips the hashing; a miss hashes and stores the result. A
// non-nil seed receives the observed hash instead (reconcile).
func (l *Ledger) checkFile(abs string, f RecordFile, useCache bool, seed map[string]cacheEntry) error {
	fi, err := os.Lstat(abs)
	if errors.Is(err, fs.ErrNotExist) {
		return ErrInstalledFileMissing
	}
	if err != nil || !fi.Mode().IsRegular() || fi.Size() != f.Size {
		return ErrInstalledFileChanged
	}
	k := l.key(abs)
	if useCache {
		if hit, verdict := l.cachedVerdict(k, fi, f.SHA256); hit {
			return verdict
		}
	}
	fh, err := os.Open(abs)
	if err != nil {
		return ErrInstalledFileChanged
	}
	defer fh.Close()
	sum, err := l.hashSameFile(fh, fi)
	if err != nil {
		return err
	}
	if seed != nil {
		seed[k] = cacheEntry{fi: fi, sha: sum}
	}
	if useCache {
		l.storeCached(k, fi, sum)
	}
	if sum != f.SHA256 {
		return ErrInstalledFileChanged
	}
	return nil
}

// cachedVerdict looks k up in the hash cache. On a hit for the file now
// observed (fi, see sameCachedFile) it returns the verdict against want: nil
// or ErrInstalledFileChanged.
func (l *Ledger) cachedVerdict(k string, fi os.FileInfo, want string) (hit bool, verdict error) {
	l.mu.Lock()
	c, ok := l.cache[k]
	l.mu.Unlock()
	if !ok || !sameCachedFile(c.fi, fi) {
		return false, nil
	}
	if c.sha == want {
		return true, nil
	}
	return true, ErrInstalledFileChanged
}

// hashSameFile hashes the opened file fh after confirming it is the file
// Lstat observed (fi); any failure is ErrInstalledFileChanged.
func (l *Ledger) hashSameFile(fh *os.File, fi os.FileInfo) (string, error) {
	if st, err := fh.Stat(); err != nil || !os.SameFile(fi, st) {
		return "", ErrInstalledFileChanged
	}
	sum, err := l.hashFn(fh)
	if err != nil {
		return "", ErrInstalledFileChanged
	}
	return sum, nil
}

// storeCached caches sum for k as observed in fi. Only files the ledger
// lists are cached (bounded to the ledger).
func (l *Ledger) storeCached(k string, fi os.FileInfo, sum string) {
	l.mu.Lock()
	if l.listsLocked(k) {
		l.cache[k] = cacheEntry{fi: fi, sha: sum}
	}
	l.mu.Unlock()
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
	// Make the rename itself durable: a lost rename after Begin would leave an
	// installed tree without its pending record. Windows cannot sync a
	// directory handle; elsewhere it is best effort.
	if runtime.GOOS != "windows" {
		if d, err := os.Open(dir); err == nil {
			_ = d.Sync()
			_ = d.Close()
		}
	}
	return nil
}
