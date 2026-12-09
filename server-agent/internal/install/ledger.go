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
	"path"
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

// ErrVerificationCold is CheckInstalledBinaryWarm's answer when the stat-only
// check cannot decide: a file's hash is not cached for the file now on disk
// (a cold cache, or a file changed since it was hashed). It is not a failure
// and carries no class: the caller verifies off its event loop
// (VerifyInstalledBinary), which hashes, and asks again.
var ErrVerificationCold error = coldError{}

// ErrEntrypointChanged is CheckInstalledEntrypoint's answer when the entry
// point is not the file its last successful check saw (gone, or another
// identity, size, mtime or ctime). Like ErrVerificationCold it is not a
// failure: the caller verifies off its event loop and asks again.
var ErrEntrypointChanged error = coldError{changed: true}

type coldError struct{ changed bool }

func (e coldError) Error() string {
	if e.changed {
		return "install: installed entry point changed since it was verified"
	}
	return "install: installed binary needs verification"
}

// VerificationCold marks the error for the runtime's local policy, which
// reads it through an interface (it cannot import this package) and answers
// with its own runtime.ErrVerificationCold.
func (coldError) VerificationCold() bool { return true }

// EntrypointChanged tells ErrEntrypointChanged from ErrVerificationCold for
// the runtime (runtime.ErrEntrypointChanged).
func (e coldError) EntrypointChanged() bool { return e.changed }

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
	// ledgerVersionV1 is written while no record uses a field added in v2
	// (Target, Descriptor, Phase, SnapshotDigest), so an agent that predates
	// them keeps reading the ledger; ledgerVersionV2 otherwise. Both load.
	ledgerVersionV1 = 1
	ledgerVersionV2 = 2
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
	rec  int        // index into records
	file RecordFile // the indexed file (for a snapshot record, its snapshot entry)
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
// ledger's own atomic file write (and pruning the snapshot hash cache, whose
// own lock is a leaf). Hashing and snapshot file I/O happen outside it.
type Ledger struct {
	path     string
	binDir   string
	modDir   string
	wslRoots map[string]string // distro -> Linux root (LedgerDirs.WSLRoots)
	fold     bool              // case-insensitive path compare (Windows, macOS)
	logf     func(string, ...any)
	hashFn   func(*os.File) (string, error)
	snaps    snapshotStore
	// snapCache caches the file hashes of snapshot records' trees
	// (VerifySnapshot); rebuildLocked prunes it to the trees of committed
	// snapshot records.
	snapCache *hashCache

	mu         sync.Mutex
	records    []Record
	pending    []Record
	dormant    []Record // loaded committed records that failed validation: kept, never used
	dormantP   []Record // same, pending
	asideOnWr  bool     // an unreadable ledger file is moved aside before the first write
	index      map[string]lookupEntry
	cache      map[string]cacheEntry
	reconciled map[string]ReconcileOutcome
	// snapshots holds the snapshot of every live (committed or pending)
	// record with a SnapshotDigest. Entries are never mutated once stored.
	snapshots map[string][]SnapshotEntry
	// deleting marks committed records a delete is removing: Lookup, and so
	// VerifyInstalledBinary, CheckInstalledBinaryWarm and the local policy's
	// Permit, treat a marked record as not installed. In memory only; Remove clears it.
	deleting map[string]struct{}
	// verif holds the last verification result of each committed snapshot
	// record (Reverify, and a start's VerifyInstalledBinary); rebuildLocked
	// prunes it to the committed snapshot records. verifGen counts its
	// changes: a result that changes only the digest or the time is not
	// signalled (see storeVerification), so the inventory compares it.
	verif    map[string]PackageVerification
	verifGen uint64
	// fresh holds, per entry-point key, what the last successful off-loop
	// check of its package saw of the entry point (identity, size, mtime,
	// ctime) and when that check began (verifyInstalled, Reverify):
	// CheckInstalledEntrypoint answers the runtime's event loop from it
	// alone. A failed check of the package, a delete mark (MarkDeleting) and
	// the record leaving the index (rebuildLocked) drop it; freshGen counts
	// those drops per job, so a check that began before one never stores a
	// result after it (storeFresh). A job leaving the committed set counts as
	// a drop (freshJobs, the set at the last rebuild), and its count is kept,
	// so a Remove and a re-Add under the same job id cannot let an older
	// check store.
	fresh     map[string]freshResult
	freshGen  map[string]uint64
	freshJobs map[string]struct{}
	// wslIndex is the lookup index of the committed WSL binary records: the
	// declared entry points that may start (entrypointFilesLocked; a WSL
	// record without descriptor entry points has none), keyed
	// WSLEntrypointKey(distro, Linux path), compared exactly (Linux paths
	// do not fold). Their fresh results live in fresh under the same key.
	wslIndex map[string]lookupEntry
	// wslStats holds, per committed WSL record, the install helper's hash
	// cache as its last check returned it (StatKeys), handed back with the
	// next check; rebuildLocked prunes it to the committed WSL records.
	wslStats map[string][]StatKey
	// wslFailed holds, per committed WSL record whose last helper verdict
	// was a failure, when the check that answered it began; a verified check
	// that began later clears it (noteWSLVerdict). It outlives the fresh
	// result, so a stopped distro's entry point that failed is not listed
	// as allowed (WSLLastCheckFailed). Pruned with wslStats.
	wslFailed map[string]time.Time
	// wslCheck checks a WSL record's tree in its distro (the installer,
	// setWSLChecker); nil until one is attached.
	wslCheck wslChecker
	// snapPrep holds each committed snapshot's lookup map and sorted entry
	// order, built once per record (preparedSnapshotFor); pruned with
	// snapshots.
	snapPrep map[string]*preparedSnapshot
	changed  chan struct{}
	subs     []chan struct{} // Subscribe's channels, signalled with changed
}

// LedgerDirs are the install directories records are validated against.
type LedgerDirs struct {
	// Binaries and Models are the native install dirs of kind binary and
	// model; an empty dir refuses that kind.
	Binaries, Models string
	// WSLRoots maps a WSL distro to its Linux install root: a record with
	// Target "wsl:<distro>" must lie at <root>/binaries/<name>/<version> or
	// <root>/models/<category>/<name>. A distro without a root refuses
	// such records (they stay dormant).
	WSLRoots map[string]string
}

// ReconcileOutcome is what OpenLedger did with a pending record it found.
type ReconcileOutcome string

const (
	// ReconcileCommitted: the tree at the final path verified; the install
	// was committed.
	ReconcileCommitted ReconcileOutcome = "committed"
	// ReconcileDropped: the record was dropped; the disk was left untouched
	// (nothing at the final path, or a tree that did not verify).
	ReconcileDropped ReconcileOutcome = "dropped"
	// ReconcileInterrupted: a scripted install crashed while at its final
	// path (phase scripting). Its tree was removed (or, if that failed, the
	// record is kept pending so the next open retries) and the job is a
	// failure, never a retry.
	ReconcileInterrupted ReconcileOutcome = "interrupted"
)

// wslTargetPrefix starts a WSL record's Target ("wsl:<distro>").
const wslTargetPrefix = "wsl:"

// OpenLedger loads the ledger at path. Install paths are validated against
// dirs (LedgerDirs). A missing file is an empty ledger; an unreadable or
// corrupt one is also empty and logged once. A committed record with a
// SnapshotDigest whose snapshot file is missing, unparsable or does not match
// the digest is kept dormant (logged once). Native pending records are then
// reconciled:
//   - phase scripting: the install cannot be completed. The tree at the
//     recorded final path, if any, is removed (Unseal, then RemoveAll; a
//     symlink there is removed as a link, never followed) and the record
//     dropped (ReconcileInterrupted). This is the one case where reconcile
//     touches the disk;
//   - otherwise, as before: if the final path exists and every listed file is
//     a regular file of the recorded size and SHA-256 the install is
//     committed (the rename is atomic, so a verified tree at the recorded
//     path is ours); otherwise the pending record is dropped and the disk is
//     left untouched.
//
// WSL pending records are left as they are: settling them needs the distro.
func OpenLedger(path string, dirs LedgerDirs, logf func(string, ...any)) *Ledger {
	if logf == nil {
		logf = func(string, ...any) {
			// No logger configured: the ledger's messages are discarded.
		}
	}
	l := &Ledger{
		path: path, binDir: dirs.Binaries, modDir: dirs.Models,
		wslRoots:   validWSLRoots(dirs.WSLRoots, logf),
		fold:       foldPaths,
		logf:       logf,
		hashFn:     hashOpenFile,
		snaps:      newSnapshotStore(path),
		snapCache:  newHashCache(),
		index:      map[string]lookupEntry{},
		cache:      map[string]cacheEntry{},
		reconciled: map[string]ReconcileOutcome{},
		snapshots:  map[string][]SnapshotEntry{},
		deleting:   map[string]struct{}{},
		verif:      map[string]PackageVerification{},
		fresh:      map[string]freshResult{},
		freshGen:   map[string]uint64{},
		freshJobs:  map[string]struct{}{},
		wslIndex:   map[string]lookupEntry{},
		wslStats:   map[string][]StatKey{},
		wslFailed:  map[string]time.Time{},
		snapPrep:   map[string]*preparedSnapshot{},
		changed:    make(chan struct{}, 1),
	}
	removeStaleTemps(path)
	doc, ok := l.load()
	if ok {
		// Records that fail validation are kept dormant (neither used nor
		// listed) and written back unchanged: an operator who briefly
		// misconfigures an install dir must not lose the ledger.
		l.records, l.dormant = l.sanitize(doc.Records, false)
		l.pending, l.dormantP = l.sanitize(doc.Pending, true)
		l.loadSnapshots()
	}
	dirty, committed := false, false
	seed := map[string]cacheEntry{}
	if len(l.pending) > 0 {
		committed, dirty = l.reconcilePending(seed)
	}
	sortRecords(l.records)
	l.rebuildLocked()
	l.warmCache(seed)
	if dirty {
		if err := l.persistLocked(); err != nil {
			l.logf("install ledger: could not persist the reconciled ledger: %v", err)
		}
	}
	if ok {
		// Orphaned snapshot files are only identifiable against a ledger
		// that loaded: one moved aside as corrupt keeps its snapshots.
		l.snaps.cleanup(l.snapshotJobsLocked(), l.logf)
	}
	if committed {
		l.notify()
	}
	return l
}

// validWSLRoots keeps the roots that are clean absolute Linux paths below /
// for a non-empty distro name; the others are logged and ignored (their
// records stay dormant).
func validWSLRoots(in map[string]string, logf func(string, ...any)) map[string]string {
	out := make(map[string]string, len(in))
	for distro, root := range in {
		if distro == "" || !linuxCanonicalAbs(root) || root == "/" {
			logf("install ledger: ignored an unusable WSL install root")
			continue
		}
		out[distro] = root
	}
	return out
}

// loadSnapshots reads the snapshot file of every committed record with a
// SnapshotDigest. A record whose file is missing, unparsable or does not
// match its digest becomes dormant (it permits nothing and is listed
// nowhere), logged once. Pending records' snapshots are not loaded: a
// pending native snapshot record is a scripted install, which reconcile
// removes, and a WSL one waits for its distro.
func (l *Ledger) loadSnapshots() {
	var keep []Record
	for _, r := range l.records {
		if r.SnapshotDigest == "" {
			keep = append(keep, r)
			continue
		}
		entries, err := l.snaps.read(r.JobID, r.SnapshotDigest)
		if err != nil {
			l.logf("install ledger: kept a committed record dormant: its snapshot file is missing or does not match (job %s)", r.JobID)
			l.dormant = append(l.dormant, r)
			continue
		}
		l.snapshots[r.JobID] = entries
		delete(l.snapPrep, r.JobID)
		keep = append(keep, r)
	}
	l.records = keep
}

// reconcilePending settles every native pending record at open: one that
// conflicts with a committed record stays dormant; a scripting one has its
// tree removed (removeInterrupted); one whose tree verifies is committed (its
// binary hashes go to seed); any other is dropped. WSL pending records stay
// pending. It reports whether a record was committed and whether anything
// changed.
func (l *Ledger) reconcilePending(seed map[string]cacheEntry) (committed, changed bool) {
	pend := l.pending
	l.pending = nil
	for i, p := range pend {
		if p.Target != "" {
			l.pending = append(l.pending, p) // settled with the distro's helper, not here
			continue
		}
		changed = true
		if l.conflicts(p, l.records) {
			l.dormantP = append(l.dormantP, p)
			continue
		}
		if p.Phase == PhaseScripting {
			others := append(append(append([]Record(nil), l.records...), l.dormant...), l.dormantP...)
			others = append(append(others, pend[:i]...), pend[i+1:]...)
			outcome, keep := l.removeInterrupted(p, others)
			l.reconciled[p.JobID] = outcome
			if keep {
				l.pending = append(l.pending, p)
			}
			continue
		}
		if l.verifyTree(p, seed) != nil {
			l.reconciled[p.JobID] = ReconcileDropped
			l.logf("install ledger: dropped a pending install that could not be verified (job %s)", p.JobID)
			continue
		}
		l.records = append(l.records, p)
		l.reconciled[p.JobID] = ReconcileCommitted
		committed = true
		l.logf("install ledger: committed a verified install found pending (job %s)", p.JobID)
	}
	return committed, changed
}

// removeInterrupted removes the tree of a native pending scripting record p
// at its recorded final path. Before anything is touched it checks:
//   - the path still has the record shape validatePlace requires (canonical,
//     <binaries dir>/<name>/<version> or <models dir>/<category>/<name>);
//   - it neither equals nor nests with (as ancestor or descendant) the path
//     of any of others: every other committed, dormant or pending record;
//   - the install dir is available (a directory, followed: it may be a
//     mount not there yet) and every component from it down to the final
//     path's parent is a real directory (never a symlink).
//
// A failed check leaves the disk untouched and keeps the record pending
// (keep) so a later open retries, except a missing component below an
// existing install dir: then nothing can be at the final path and the
// record is dropped (ReconcileDropped), as when the final path itself is
// absent (the rename never happened). The removal itself is
// RemoveInterruptedPackage through an os.Root of the install dir (the WSL
// helper's remove mode "tree" runs the same function): a symlink (or any
// non-directory) at the final path is removed as such, never followed; a
// directory is unsealed and removed with everything below it. A removal
// that fails keeps the record pending.
func (l *Ledger) removeInterrupted(p Record, others []Record) (outcome ReconcileOutcome, keep bool) {
	if l.validatePlace(p) != nil || l.nestsWithAny(p, others) {
		l.logf("install ledger: an interrupted scripted install was not removed: its path is not one this agent computes, or it overlaps another record; kept pending (job %s)", p.JobID)
		return ReconcileInterrupted, true
	}
	dir := filepath.Clean(l.nativeDir(p.Kind))
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		l.logf("install ledger: an interrupted scripted install was not removed: its install dir is not available; kept pending (job %s)", p.JobID)
		return ReconcileInterrupted, true
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		l.logf("install ledger: an interrupted scripted install was not removed: its install dir is not available; kept pending (job %s)", p.JobID)
		return ReconcileInterrupted, true
	}
	defer func() { _ = root.Close() }()
	// validatePlace made p.Path <dir>/<two segments>; ASCII folding keeps
	// byte lengths, so the remainder is a plain slice.
	rel := filepath.ToSlash(strings.TrimLeft(p.Path[len(dir):], string(filepath.Separator)))
	found, err := RemoveInterruptedPackage(root, rel, func(format string, args ...any) {
		l.logf("install ledger: an interrupted scripted install (job %s): "+format, append([]any{p.JobID}, args...)...)
	})
	switch {
	case errors.Is(err, ErrInstalledUnexpectedFile):
		l.logf("install ledger: an interrupted scripted install was not removed: a directory on its path is not a real directory; kept pending (job %s)", p.JobID)
		return ReconcileInterrupted, true
	case err != nil:
		l.logf("install ledger: an interrupted scripted install could not be removed; kept pending (job %s): %v", p.JobID, err)
		return ReconcileInterrupted, true
	case !found:
		l.logf("install ledger: dropped a pending scripted install that never reached its final path (job %s)", p.JobID)
		return ReconcileDropped, false
	}
	l.logf("install ledger: removed the tree of an interrupted scripted install (job %s)", p.JobID)
	return ReconcileInterrupted, false
}

// nestsWithAny reports whether p's path equals, lies below or lies above the
// path of a native record of others (compared with the ledger's fold rule).
func (l *Ledger) nestsWithAny(p Record, others []Record) bool {
	for _, o := range others {
		if o.Target != "" {
			continue
		}
		if l.key(o.Path) == l.key(p.Path) || pathStrictlyWithin(o.Path, p.Path, l.fold) || pathStrictlyWithin(p.Path, o.Path, l.fold) {
			return true
		}
	}
	return false
}

// nativeDir is the native install dir of kind ("" for an unknown kind).
func (l *Ledger) nativeDir(kind string) string {
	switch kind {
	case pkgfmt.KindBinary:
		return l.binDir
	case pkgfmt.KindModel:
		return l.modDir
	}
	return ""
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
	if err := dec.Decode(&doc); err != nil || (doc.Version != ledgerVersionV1 && doc.Version != ledgerVersionV2) || dec.More() {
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
func (l *Ledger) sanitize(in []Record, pending bool) (ok, dormant []Record) {
	what := "committed"
	if pending {
		what = "pending"
	}
	for _, r := range in {
		if l.validate(r, pending) != nil || l.conflicts(r, ok) {
			l.logf("install ledger: kept an unusable %s record dormant", what)
			dormant = append(dormant, r)
			continue
		}
		ok = append(ok, r)
	}
	return ok, dormant
}

// conflicts reports whether r shares its job id or its target and path with
// one of set.
func (l *Ledger) conflicts(r Record, set []Record) bool {
	for _, o := range set {
		if o.JobID == r.JobID || l.placeKey(o) == l.placeKey(r) {
			return true
		}
	}
	return false
}

// placeKey identifies where a record is installed: its target and its path
// (natively normalised with key; a WSL path is a Linux path, compared
// exactly).
func (l *Ledger) placeKey(r Record) string {
	if r.Target == "" {
		return "\x00" + l.key(r.Path)
	}
	return r.Target + "\x00" + r.Path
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

// validate checks a record against the install dir of its target and kind,
// the shape of its files, and the v2 fields: a pending record's Phase is ""
// or PhaseScripting (a committed record has none), a scripting record carries
// a descriptor with an install script, and a SnapshotDigest is a SHA-256 on
// a record with a descriptor with entry points (pending: phase scripting
// only) whose job id can name a snapshot file. The error is deliberately
// path-free.
func (l *Ledger) validate(r Record, pending bool) error {
	if r.JobID == "" || len(r.Files) == 0 {
		return ErrLedgerRecordInvalid
	}
	if err := l.validatePlace(r); err != nil {
		return err
	}
	if err := validateV2Fields(r, pending); err != nil {
		return err
	}
	return l.validateFiles(r)
}

// validatePlace checks the record's path against its target: natively a
// canonical path at <binaries dir>/<name>/<version> or
// <models dir>/<category>/<name>; in WSL a clean absolute Linux path at
// <root>/binaries/<name>/<version> or <root>/models/<category>/<name> of the
// distro's configured root. That is the only shape the installer computes.
func (l *Ledger) validatePlace(r Record) error {
	if r.Target == "" {
		dir := l.nativeDir(r.Kind)
		if !canonicalAbs(r.Path) || !pathStrictlyWithin(r.Path, dir, l.fold) {
			return ErrLedgerRecordInvalid
		}
		// ASCII folding keeps byte lengths, so the remainder is a plain slice.
		rel := strings.TrimLeft(r.Path[len(filepath.Clean(dir)):], string(filepath.Separator))
		if !validInstallShape(r.Kind, strings.Split(rel, string(filepath.Separator))) {
			return ErrLedgerRecordInvalid
		}
		return nil
	}
	distro, ok := strings.CutPrefix(r.Target, wslTargetPrefix)
	root, configured := l.wslRoots[distro]
	if !ok || distro == "" || !configured || !linuxCanonicalAbs(r.Path) {
		return ErrLedgerRecordInvalid
	}
	var sub string
	switch r.Kind {
	case pkgfmt.KindBinary:
		sub = "binaries"
	case pkgfmt.KindModel:
		sub = "models"
	default:
		return ErrLedgerRecordInvalid
	}
	rest, ok := strings.CutPrefix(r.Path, path.Join(root, sub)+"/")
	if !ok || !validInstallShape(r.Kind, strings.Split(rest, "/")) {
		return ErrLedgerRecordInvalid
	}
	return nil
}

// validInstallShape reports whether segs (the path below the install dir of
// kind) is the shape the installer computes (finalPath): <name>/<version>
// for a binary, <category>/<name> for a model.
func validInstallShape(kind string, segs []string) bool {
	if len(segs) != 2 || !pkgfmt.ValidSegment(segs[1]) {
		return false
	}
	switch kind {
	case pkgfmt.KindBinary:
		return pkgfmt.ValidSegment(segs[0])
	case pkgfmt.KindModel:
		return pkgfmt.ValidCategory(segs[0])
	}
	return false
}

// linuxCanonicalAbs reports whether p is an absolute, already clean Linux
// path without a backslash or NUL.
func linuxCanonicalAbs(p string) bool {
	return p != "" && path.IsAbs(p) && path.Clean(p) == p && !strings.ContainsAny(p, "\\\x00")
}

// validateV2Fields checks Phase, Descriptor and SnapshotDigest (see validate).
func validateV2Fields(r Record, pending bool) error {
	switch r.Phase {
	case "":
	case PhaseScripting:
		if !pending || r.Descriptor == nil || r.Descriptor.InstallScript == "" {
			return ErrLedgerRecordInvalid
		}
	default:
		return ErrLedgerRecordInvalid
	}
	if r.Descriptor != nil {
		// The descriptor must pass the very checks it passed when it was
		// read from the archive.
		raw, err := json.Marshal(r.Descriptor)
		if err != nil {
			return ErrLedgerRecordInvalid
		}
		if _, err := pkgfmt.ParseDescriptor(raw); err != nil {
			return ErrLedgerRecordInvalid
		}
	}
	if r.SnapshotDigest != "" {
		if !pkgfmt.ValidSHA256(r.SnapshotDigest) || r.Descriptor == nil || len(r.Descriptor.Entrypoints) == 0 ||
			(pending && r.Phase != PhaseScripting) || !validSnapshotJobID(r.JobID) {
			return ErrLedgerRecordInvalid
		}
	}
	return nil
}

// validateFiles checks the shape of the record's files.
func (l *Ledger) validateFiles(r Record) error {
	if !validRecordFiles(r.Kind, r.Files, l.fold) {
		return ErrLedgerRecordInvalid
	}
	return nil
}

// validRecordFiles reports whether files are well-formed for a record of
// kind: each a clean, local, slash-separated path, no two the same (folded
// when fold), a non-negative size, a lowercase hex SHA-256, executable only
// for a binary.
func validRecordFiles(kind string, files []RecordFile, fold bool) bool {
	seen := map[string]struct{}{}
	for _, f := range files {
		rel := filepath.FromSlash(f.RelPath)
		if f.RelPath == "" || f.RelPath == "." || filepath.ToSlash(filepath.Clean(rel)) != f.RelPath || !filepath.IsLocal(rel) || f.Size < 0 || !pkgfmt.ValidSHA256(f.SHA256) {
			return false
		}
		k := pathKey(rel, fold)
		if _, dup := seen[k]; dup {
			return false
		}
		seen[k] = struct{}{}
		if f.Executable && kind != pkgfmt.KindBinary {
			return false
		}
	}
	return true
}

func cloneRecord(r Record) Record {
	r.Files = append([]RecordFile(nil), r.Files...)
	if r.Descriptor != nil {
		d := *r.Descriptor
		d.Entrypoints = append([]string(nil), d.Entrypoints...)
		r.Descriptor = &d
	}
	return r
}

// usesV2 reports whether r sets a field a v1 ledger does not know.
func usesV2(r Record) bool {
	return r.Target != "" || r.Descriptor != nil || r.Phase != "" || r.SnapshotDigest != ""
}

func sortRecords(rs []Record) {
	sort.SliceStable(rs, func(i, j int) bool {
		if !rs[i].InstalledAt.Equal(rs[j].InstalledAt) {
			return rs[i].InstalledAt.Before(rs[j].InstalledAt)
		}
		return rs[i].JobID < rs[j].JobID
	})
}

// rebuildLocked recomputes the lookup indexes (the entry points of native
// binary records, entrypointFiles, and the declared entry points of WSL
// binary records, indexWSLLocked), prunes the hash cache to the committed
// native files, the snapshots to the live records holding one, the
// snapshot hash cache to the trees of committed native snapshot records,
// the fresh results to the indexed entry points and the helper caches to
// the committed WSL records. Caller holds mu (or is the constructor).
func (l *Ledger) rebuildLocked() {
	l.index = make(map[string]lookupEntry)
	l.wslIndex = make(map[string]lookupEntry)
	live := make(map[string]struct{})
	var snapRoots []string
	for i, r := range l.records {
		if r.Target != "" {
			l.indexWSLLocked(i, r)
			continue // a WSL record's files are inside its distro: no native cache
		}
		for _, f := range r.Files {
			live[l.key(filepath.Join(r.Path, filepath.FromSlash(f.RelPath)))] = struct{}{}
		}
		if r.Kind != pkgfmt.KindBinary {
			continue // models never run
		}
		if r.SnapshotDigest != "" {
			snapRoots = append(snapRoots, r.Path+string(filepath.Separator))
		}
		for _, f := range l.entrypointFilesLocked(r) {
			l.index[l.key(filepath.Join(r.Path, filepath.FromSlash(f.RelPath)))] = lookupEntry{rec: i, file: f}
		}
	}
	for k := range l.cache {
		if _, ok := live[k]; !ok {
			delete(l.cache, k)
		}
	}
	keep := l.snapshotJobsLocked()
	for id := range l.snapshots {
		if _, ok := keep[id]; !ok {
			delete(l.snapshots, id)
		}
	}
	for id := range l.snapPrep {
		if _, ok := keep[id]; !ok {
			delete(l.snapPrep, id)
		}
	}
	committed := make(map[string]struct{}, len(l.records))
	for _, r := range l.records {
		committed[r.JobID] = struct{}{}
	}
	for k, fr := range l.fresh {
		if id, ok := l.indexedJobLocked(k); !ok || id != fr.jobID {
			delete(l.fresh, k)
		}
	}
	for id := range l.wslStats {
		if !l.committedWSLLocked(id) {
			delete(l.wslStats, id)
		}
	}
	for id := range l.wslFailed {
		if !l.committedWSLLocked(id) {
			delete(l.wslFailed, id)
		}
	}
	for id := range l.freshJobs {
		if _, ok := committed[id]; !ok {
			l.freshGen[id]++ // left the committed set: a drop
		}
	}
	l.freshJobs = committed
	for id, v := range l.verif {
		if !l.committedSnapshotLocked(id, v.recordDigest) {
			delete(l.verif, id)
		}
	}
	l.snapCache.retain(func(k string) bool {
		for _, root := range snapRoots {
			if strings.HasPrefix(k, root) {
				return true
			}
		}
		return false
	})
}

// snapshotJobsLocked returns the job ids of every record (committed,
// pending, dormant) that holds a SnapshotDigest: the snapshot files to keep.
// Caller holds mu (or is the constructor).
func (l *Ledger) snapshotJobsLocked() map[string]struct{} {
	out := map[string]struct{}{}
	for _, set := range [][]Record{l.records, l.pending, l.dormant, l.dormantP} {
		for _, r := range set {
			if r.SnapshotDigest != "" {
				out[r.JobID] = struct{}{}
			}
		}
	}
	return out
}

// entrypointFilesLocked returns the files of the native binary record r that
// may start (and that Lookup and VerifyInstalledBinary answer for):
//   - a snapshot record: each descriptor entry point that its snapshot holds
//     as a regular file with an execute bit;
//   - a record with a descriptor: each declared entry point that is an
//     executable file of the record (a descriptor that declares none
//     permits nothing, natively as in WSL: spec 5.5);
//   - a record without a descriptor: every executable file (the legacy
//     rule).
//
// Caller holds mu (or is the constructor).
func (l *Ledger) entrypointFilesLocked(r Record) []RecordFile {
	switch {
	case r.SnapshotDigest != "":
		return l.snapshotEntrypointFilesLocked(r)
	case r.Descriptor != nil:
		return declaredEntrypointFiles(r)
	default:
		return executableRecordFiles(r)
	}
}

// snapshotEntrypointFilesLocked is entrypointFilesLocked for a snapshot
// record: each descriptor entry point that its snapshot holds as a regular
// file with an execute bit. Caller holds mu (or is the constructor).
func (l *Ledger) snapshotEntrypointFilesLocked(r Record) []RecordFile {
	snap := l.snapshots[r.JobID]
	if r.Descriptor == nil || snap == nil {
		return nil
	}
	var out []RecordFile
	for _, ep := range r.Descriptor.Entrypoints {
		if f, ok := snapshotEntryPoint(snap, ep); ok {
			out = append(out, f)
		}
	}
	return out
}

// declaredEntrypointFiles is entrypointFilesLocked for a record with a
// descriptor: each declared entry point that is an executable file of r.
func declaredEntrypointFiles(r Record) []RecordFile {
	var out []RecordFile
	for _, ep := range r.Descriptor.Entrypoints {
		for _, f := range r.Files {
			if f.RelPath == ep && f.Executable {
				out = append(out, f)
			}
		}
	}
	return out
}

// executableRecordFiles is entrypointFilesLocked for a record without a
// descriptor: every executable file (the legacy rule).
func executableRecordFiles(r Record) []RecordFile {
	var out []RecordFile
	for _, f := range r.Files {
		if f.Executable {
			out = append(out, f)
		}
	}
	return out
}

// retain drops every cached hash whose path keep refuses.
func (c *hashCache) retain(keep func(string) bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.m {
		if !keep(k) {
			delete(c.m, k)
		}
	}
}

// persistLocked writes the current state atomically: version 1 while no
// record (dormant ones included) uses a v2 field, version 2 otherwise.
// Caller holds mu.
func (l *Ledger) persistLocked() error {
	if l.asideOnWr {
		l.asideOnWr = false
		l.moveAside()
	}
	doc := ledgerDoc{
		Version: ledgerVersionV1,
		Records: append(append([]Record{}, l.records...), l.dormant...),
		Pending: append(append([]Record{}, l.pending...), l.dormantP...),
	}
	for _, r := range append(append([]Record{}, doc.Records...), doc.Pending...) {
		if usesV2(r) {
			doc.Version = ledgerVersionV2
			break
		}
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return writeLedgerAtomic(l.path, data)
}

// mutate applies fn to copies of the state, persists, and only then makes the
// change visible: a failed write leaves the ledger as it was. The snapshot
// files of records the change dropped are then removed, outside the lock
// (best effort, logged).
func (l *Ledger) mutate(jobID string, fn func(records, pending []Record) ([]Record, []Record, error)) error {
	return l.mutateThen(jobID, fn, nil)
}

// mutateThen is mutate with onOK, run under the lock after a successful write
// and before the index is rebuilt (SetSnapshot stores the entries there).
func (l *Ledger) mutateThen(jobID string, fn func(records, pending []Record) ([]Record, []Record, error), onOK func()) error {
	dropped, err := l.mutateLocked(jobID, fn, onOK)
	for _, id := range dropped {
		if rerr := l.snaps.remove(id); rerr != nil {
			l.logf("install ledger: the snapshot file of a dropped record could not be removed (job %s): %v", id, rerr)
		}
	}
	return err
}

func (l *Ledger) mutateLocked(jobID string, fn func(records, pending []Record) ([]Record, []Record, error), onOK func()) (dropped []string, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	oldR, oldP, oldD, oldDP := l.records, l.pending, l.dormant, l.dormantP
	before := l.snapshotJobsLocked()
	nr, np, err := fn(append([]Record(nil), l.records...), append([]Record(nil), l.pending...))
	if err != nil {
		return nil, err
	}
	sortRecords(nr)
	l.records, l.pending = nr, np
	// A new record for the job supersedes a dormant one of the same id.
	l.dormant, l.dormantP = without(l.dormant, jobID), without(l.dormantP, jobID)
	if err := l.persistLocked(); err != nil {
		l.records, l.pending, l.dormant, l.dormantP = oldR, oldP, oldD, oldDP
		return nil, fmt.Errorf("install ledger could not be written: %w", err)
	}
	if onOK != nil {
		onOK()
	}
	l.rebuildLocked()
	after := l.snapshotJobsLocked()
	for id := range before {
		if _, ok := after[id]; !ok {
			dropped = append(dropped, id)
		}
	}
	if !reflect.DeepEqual(oldR, nr) { // pending-only changes are not inventory changes
		l.notify()
	}
	return dropped, nil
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
//
// Add takes plain records only: no Phase and no SnapshotDigest (a snapshot
// record is made by Begin, SetSnapshot and Commit).
func (l *Ledger) Add(r Record) error {
	if r.SnapshotDigest != "" {
		return ErrLedgerRecordInvalid
	}
	if err := l.validate(r, false); err != nil {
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
// VerifyInstalledBinary; OpenLedger reconciles it after a crash. A scripted
// install begins with Phase PhaseScripting; its SnapshotDigest is set later
// by SetSnapshot, never here.
func (l *Ledger) Begin(r Record) error {
	if r.SnapshotDigest != "" {
		return ErrLedgerRecordInvalid
	}
	if err := l.validate(r, true); err != nil {
		return err
	}
	r = cloneRecord(r)
	return l.mutate(r.JobID, func(rs, ps []Record) ([]Record, []Record, error) {
		ps = without(ps, r.JobID)
		if l.conflicts(r, rs) || l.conflicts(r, ps) {
			return nil, nil, ErrLedgerConflict
		}
		return rs, append(ps, r), nil
	})
}

// SetSnapshot records the snapshot of the job's pending record (a scripted
// install, after its tree was sealed): it writes the snapshot file beside the
// ledger (0600, atomic replace) outside the ledger lock, then sets the
// record's SnapshotDigest. Only a pending record takes a snapshot
// (ErrLedgerNotPending otherwise).
func (l *Ledger) SetSnapshot(jobID string, entries []SnapshotEntry) error {
	if !l.Pending(jobID) {
		return ErrLedgerNotPending
	}
	if !validSnapshotJobID(jobID) || !ValidSnapshotEntries(entries) {
		return ErrLedgerRecordInvalid
	}
	entries = append([]SnapshotEntry(nil), entries...)
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	digest := SnapshotDigest(entries)
	if err := l.snaps.write(jobID, entries); err != nil {
		return snapshotWriteErr(err)
	}
	err := l.mutateThen(jobID, func(rs, ps []Record) ([]Record, []Record, error) {
		return l.withSnapshotDigestLocked(jobID, digest, rs, ps)
	}, func() {
		l.snapshots[jobID] = entries
		delete(l.snapPrep, jobID) // never a prepared form of another snapshot
	})
	if err != nil && !l.holdsSnapshot(jobID) {
		if rerr := l.snaps.remove(jobID); rerr != nil {
			l.logf("install ledger: an unused snapshot file could not be removed (job %s): %v", jobID, rerr)
		}
	}
	return err
}

// withSnapshotDigestLocked is SetSnapshot's mutate fn: it sets digest on
// jobID's pending record in ps after validating it and refusing an id that
// folds together with another snapshot holder. Runs inside mutateThen, so
// the caller holds mu.
func (l *Ledger) withSnapshotDigestLocked(jobID, digest string, rs, ps []Record) ([]Record, []Record, error) {
	for i := range ps {
		if ps[i].JobID != jobID {
			continue
		}
		r := ps[i]
		r.SnapshotDigest = digest
		if err := l.validate(r, true); err != nil {
			return nil, nil, err
		}
		if l.snapshotIDFoldsLocked(jobID, rs, ps) {
			return nil, nil, ErrLedgerConflict
		}
		ps[i] = r
		return rs, ps, nil
	}
	return nil, nil, ErrLedgerNotPending
}

// snapshotIDFoldsLocked reports whether another record of rs, ps or the
// dormant sets holds a snapshot under an id that folds together with jobID.
// Snapshot files are named by job id; on a case-insensitive volume two ids
// that fold together would share one. Runs inside a mutate fn, so the caller
// holds mu (it reads l.dormant and l.dormantP).
func (l *Ledger) snapshotIDFoldsLocked(jobID string, rs, ps []Record) bool {
	for _, set := range [][]Record{rs, ps, l.dormant, l.dormantP} {
		for _, o := range set {
			if o.JobID != jobID && o.SnapshotDigest != "" && strings.EqualFold(o.JobID, jobID) {
				return true
			}
		}
	}
	return false
}

// holdsSnapshot reports whether any record of jobID still holds a
// SnapshotDigest (its snapshot file must stay).
func (l *Ledger) holdsSnapshot(jobID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, ok := l.snapshotJobsLocked()[jobID]
	return ok
}

// Snapshot returns the snapshot of jobID's committed or pending record (a
// copy), if it holds one. Dormant records have none.
func (l *Ledger) Snapshot(jobID string) ([]SnapshotEntry, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	s, ok := l.snapshots[jobID]
	if !ok {
		return nil, false
	}
	return append([]SnapshotEntry(nil), s...), true
}

// Commit turns the job's pending record into a committed one. A scripting
// record needs its snapshot first (SetSnapshot; ErrLedgerRecordInvalid
// otherwise); its Phase is cleared.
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
		if r.Phase == PhaseScripting && r.SnapshotDigest == "" {
			return nil, nil, ErrLedgerRecordInvalid
		}
		r.Phase = ""
		if err := l.validate(r, false); err != nil {
			return nil, nil, err
		}
		ps = without(ps, jobID)
		if l.conflicts(r, rs) {
			return nil, nil, ErrLedgerConflict
		}
		return append(rs, r), ps, nil
	})
}

// Abort drops the job's pending record (a rolled-back install) and its
// snapshot file, if any. Absent is not an error.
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

// ReconciledAtOpen returns what OpenLedger did with each pending record it
// found (a copy, keyed by job id): committed after verifying the tree,
// dropped, or interrupted (a scripted install whose tree was removed). A WSL
// pending record is settled later, at the first call into its distro
// (SettleWSL), and reported here from then on. The
// installer reports a committed job done through its committed record
// (Committed), which also covers an install whose done report was lost
// across a restart.
func (l *Ledger) ReconciledAtOpen() map[string]ReconcileOutcome {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make(map[string]ReconcileOutcome, len(l.reconciled))
	for k, v := range l.reconciled {
		out[k] = v
	}
	return out
}

// WSLPending is a pending WSL record as the installer settles it with its
// distro's helper (Installer.ReconcileWSLPending): OpenLedger leaves WSL
// pending records as they are, since settling them needs the distro.
type WSLPending struct {
	Record Record
	// Overlaps: the record's path equals, lies below or lies above the path
	// of another record (committed, pending or dormant) of the same target.
	// Such a record is never settled through the disk.
	Overlaps bool
}

// PendingWSL returns the pending records of target ("wsl:<distro>"), by job
// id, each with whether its path overlaps another record of that target.
func (l *Ledger) PendingWSL(target string) []WSLPending {
	l.mu.Lock()
	defer l.mu.Unlock()
	all := append(append(append(append([]Record(nil), l.records...), l.pending...), l.dormant...), l.dormantP...)
	var out []WSLPending
	for _, p := range l.pending {
		if p.Target == "" || p.Target != target {
			continue
		}
		w := WSLPending{Record: cloneRecord(p)}
		for _, o := range all {
			if o.JobID != p.JobID && o.Target == target && linuxPathsNest(o.Path, p.Path) {
				w.Overlaps = true
			}
		}
		out = append(out, w)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Record.JobID < out[j].Record.JobID })
	return out
}

// linuxPathsNest reports whether the clean absolute Linux paths a and b are
// equal or one lies below the other (compared exactly).
func linuxPathsNest(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// SettleWSL records what the installer's reconcile did with jobID's pending
// WSL record (ReconciledAtOpen then reports it, so a listed job of that id
// reports its outcome): ReconcileCommitted commits it (its tree verified);
// any other outcome drops it unless keep (a removal that failed keeps it, so
// the next reconcile retries). Only a pending WSL record is settled
// (ErrLedgerNotPending otherwise).
func (l *Ledger) SettleWSL(jobID string, outcome ReconcileOutcome, keep bool) error {
	l.mu.Lock()
	found := false
	for _, p := range l.pending {
		if p.JobID == jobID && p.Target != "" {
			found = true
		}
	}
	l.mu.Unlock()
	if !found {
		return ErrLedgerNotPending
	}
	var err error
	switch {
	case outcome == ReconcileCommitted:
		err = l.Commit(jobID)
	case !keep:
		err = l.Abort(jobID)
	}
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.reconciled[jobID] = outcome
	return nil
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

// Remove drops the job's committed (and any pending) record and its snapshot
// file, if any. Absent is not an error. The job's deleting mark is cleared
// on every path (absent record, failed write, success), so a mark never
// outlives the call that consumes it; a failed write leaves the record as it
// was, findable again.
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
// ClearDeleting or Remove, Lookup, VerifyInstalledBinary,
// CheckInstalledBinaryWarm and CheckInstalledEntrypoint (for a WSL record
// LookupWSL, VerifyInstalledWSL and CheckInstalledWSLWarm) answer "not
// installed" for its files, so Permit refuses a start from the package
// however fresh its last result (the mark drops it), and the binary inventory
// does not probe it. A delete sets it before it asks the runtime which
// binaries are in use: Permit (its entry-point check) and the exec of a
// start run in one turn of the runtime's event loop, and that query is
// answered on the same loop, so a start either ran before the answer (and is
// counted in use) or is refused. A start that waited for an off-loop check
// makes the entry-point check again in the turn that execs, so a mark set
// during that check refuses it too. Setting a mark that was not set signals
// the subscribers
// (the binary inventory rescans and lists the package's binaries
// allowed:false while it is being deleted).
func (l *Ledger) MarkDeleting(jobID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, marked := l.deleting[jobID]; marked {
		return
	}
	l.deleting[jobID] = struct{}{}
	l.dropFreshLocked(jobID)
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

// Records returns a copy of the committed records, native and WSL (Target
// "wsl:<distro>", Path a Linux path in that distro), sorted by InstalledAt.
func (l *Ledger) Records() []Record {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]Record, 0, len(l.records))
	for _, r := range l.records {
		out = append(out, cloneRecord(r))
	}
	return out
}

// Entrypoints lists, sorted, the absolute paths the binary inventory shows
// for the native committed binary records: for a record with a descriptor
// exactly <Path>/<entry point> for each declared entry point (none when it
// declares none), for a record without one every executable file. Pending,
// dormant and WSL records contribute nothing.
// Listing says nothing about whether one may run, which
// VerifyInstalledBinary decides per path.
func (l *Ledger) Entrypoints() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, r := range l.records {
		if r.Target != "" || r.Kind != pkgfmt.KindBinary {
			continue
		}
		if r.Descriptor != nil {
			for _, ep := range r.Descriptor.Entrypoints {
				out = append(out, filepath.Join(r.Path, filepath.FromSlash(ep)))
			}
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

// ExecutablePaths is Entrypoints.
//
// Deprecated: use Entrypoints.
func (l *Ledger) ExecutablePaths() []string { return l.Entrypoints() }

// Lookup finds the committed record whose entry point (entrypointFilesLocked)
// lives at exactly binaryPath. The path must be absolute, already clean (a
// lexical alias such as link/../x is not the recorded path), strictly below
// the binaries dir, and equal to the recorded path (ASCII case-insensitive on
// Windows and macOS only). A record a delete has marked (MarkDeleting) is not
// found.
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
	return cloneRecord(r), e.file, true
}

// VerifyInstalledBinary reports whether path is an executable file of a
// committed package under the binaries dir (installed=false otherwise: a
// non-canonical path, a path outside the dir, an unlisted path, or a path that
// does not name the recorded file through the recorded directories). If it is,
// the package must be exactly what the record lists: the path is a regular
// file (no symlink) and the very file recorded (os.SameFile), every directory
// on the way to it is the very directory recorded (sameDirs), every directory
// down to the package is real, the tree holds no unlisted entry, and every
// listed file is a regular file of the recorded size and SHA-256. A snapshot
// record's tree must instead be exactly its snapshot (VerifySnapshot). err is
// one of the typed Err values above.
//
// It hashes every file whose hash is not cached for the file now on disk, so
// it may take as long as reading the package: the runtime calls it off its
// event loop (after CheckInstalledBinaryWarm found the cache cold), and on
// the loop checks only CheckInstalledEntrypoint against the result it
// leaves.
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
	return l.verifyInstalled(path, true)
}

// CheckInstalledBinaryWarm is VerifyInstalledBinary without hashing: the same
// lookup (a record marked deleting is not installed), the same path, directory
// and tree checks, and every file's size, type and mode as now, but a file's
// hash only from the cache, valid for exactly the key the hashing path stores
// (sameCachedFile: identity, size, mtime and, on Linux and macOS, ctime). A
// file the cache does not cover as it is now is ErrVerificationCold. It costs
// stat calls and directory reads only -- but over the whole tree, so the
// runtime makes it off its event loop too, before falling back to
// VerifyInstalledBinary on ErrVerificationCold.
func (l *Ledger) CheckInstalledBinaryWarm(path string) (installed bool, err error) {
	return l.verifyInstalled(path, false)
}

// CheckInstalledEntrypoint is the only check the runtime makes on its event
// loop, right before a start: no tree walk, no directory read, no hashing.
// installed=false when Lookup refuses path (not an entry point, removed, or
// marked deleting). Otherwise verifiedAt is when the last successful
// off-loop check of the package that saw this entry point ended
// (VerifyInstalledBinary, CheckInstalledBinaryWarm, Reverify) -- the end, so
// a check that took longer than the caller's freshness window still lets
// the start it was made for go ahead -- and err is:
//   - ErrVerificationCold when there is no such result (never checked, or
//     dropped by a failed check, a delete mark or a ledger change);
//   - ErrEntrypointChanged when the entry point (os.Lstat) is no longer the
//     regular file that check saw (sameCachedFile: identity, size, mtime,
//     and ctime on Linux and macOS);
//   - nil otherwise. How old a result may be is the caller's rule.
func (l *Ledger) CheckInstalledEntrypoint(path string) (installed bool, verifiedAt time.Time, err error) {
	rec, _, ok := l.Lookup(path)
	if !ok {
		return false, time.Time{}, nil
	}
	l.mu.Lock()
	fr, have := l.fresh[l.key(path)]
	l.mu.Unlock()
	if !have || fr.jobID != rec.JobID {
		return true, time.Time{}, ErrVerificationCold
	}
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || !sameCachedFile(fr.fi, fi) {
		return true, fr.end, ErrEntrypointChanged
	}
	return true, fr.end, nil
}

// freshResult is one entry of Ledger.fresh.
type freshResult struct {
	jobID string
	fi    os.FileInfo // the entry point as the check saw it, before checking
	at    time.Time   // when the check began: orders results (storeFresh)
	end   time.Time   // when it ended: what freshness is measured from
}

// freshGenOf returns jobID's drop count (freshGen).
func (l *Ledger) freshGenOf(jobID string) uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.freshGen[jobID]
}

// storeFresh records a successful check of jobID's package that began at at
// and ended at end, with drop count gen, for each entry-point key in seen
// (the entry point as the check saw it before it began). Nothing is stored
// when jobID is marked deleting or had a result dropped since gen was read
// (which includes leaving the committed set); a key is stored only while it
// still indexes jobID, and never over a result of a check that began later.
func (l *Ledger) storeFresh(jobID string, gen uint64, seen map[string]os.FileInfo, at, end time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, marked := l.deleting[jobID]; marked || l.freshGen[jobID] != gen {
		return
	}
	for k, fi := range seen {
		if id, ok := l.indexedJobLocked(k); !ok || id != jobID {
			continue
		}
		if old, had := l.fresh[k]; had && old.jobID == jobID && at.Before(old.at) {
			continue
		}
		l.fresh[k] = freshResult{jobID: jobID, fi: fi, at: at, end: end}
	}
}

// dropFresh forgets every fresh result of jobID's package (a failed check).
func (l *Ledger) dropFresh(jobID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.dropFreshLocked(jobID)
}

// dropFreshLocked is dropFresh for a caller holding mu.
func (l *Ledger) dropFreshLocked(jobID string) {
	for k, fr := range l.fresh {
		if fr.jobID == jobID {
			delete(l.fresh, k)
		}
	}
	l.freshGen[jobID]++
}

// entrypointStats is what a check of rec sees of its indexed entry points
// before it begins (os.Lstat; a missing or non-regular one is left out),
// keyed like the index.
func (l *Ledger) entrypointStats(rec Record) map[string]os.FileInfo {
	l.mu.Lock()
	var keys []string
	for _, e := range l.index {
		if l.records[e.rec].JobID == rec.JobID {
			keys = append(keys, filepath.Join(rec.Path, filepath.FromSlash(e.file.RelPath)))
		}
	}
	l.mu.Unlock()
	out := make(map[string]os.FileInfo, len(keys))
	for _, p := range keys {
		if fi, err := os.Lstat(p); err == nil && fi.Mode().IsRegular() {
			out[l.key(p)] = fi
		}
	}
	return out
}

// verifyInstalled is VerifyInstalledBinary (hash true) and
// CheckInstalledBinaryWarm (hash false). A success stores the entry point as
// it was seen before the check as a fresh result (storeFresh); a failure
// drops the package's fresh results. A failure of a path that Lookup no
// longer finds (a delete marked or removed it meanwhile) is not installed,
// so such a start gets the not-in-the-list refusal, not a class.
func (l *Ledger) verifyInstalled(path string, hash bool) (installed bool, err error) {
	rec, _, ok := l.Lookup(path)
	if !ok {
		return false, nil
	}
	gen := l.freshGenOf(rec.JobID)
	at := time.Now()
	pfi, err := l.checkInstalled(path, hash)
	switch {
	case err == nil:
		l.storeFresh(rec.JobID, gen, map[string]os.FileInfo{l.key(path): pfi}, at, time.Now())
		return true, nil
	case errors.Is(err, errNotInstalled):
		return false, nil
	}
	if _, _, ok := l.Lookup(path); !ok {
		return false, nil
	}
	if !errors.Is(err, ErrVerificationCold) {
		l.dropFresh(rec.JobID)
	}
	return true, err
}

// errNotInstalled is checkInstalled's "the path is not the installed binary".
var errNotInstalled = errors.New("install: not an installed binary")

// checkInstalled is verifyInstalled's check: path must be the very entry
// point recorded, through the very directories recorded, and its package
// exactly what the record (or its snapshot) lists. It returns what it saw of
// the entry point before checking the package.
func (l *Ledger) checkInstalled(path string, hash bool) (os.FileInfo, error) {
	rec, f, ok := l.Lookup(path)
	if !ok {
		return nil, errNotInstalled
	}
	recorded := filepath.Join(rec.Path, filepath.FromSlash(f.RelPath))
	pfi, err := os.Lstat(path)
	if err != nil {
		return nil, ErrInstalledFileMissing
	}
	if !pfi.Mode().IsRegular() {
		return nil, ErrInstalledFileChanged
	}
	rfi, err := os.Lstat(recorded)
	if err != nil {
		return nil, ErrInstalledFileMissing
	}
	if same, err := l.sameDirs(path, recorded); err != nil {
		return nil, err
	} else if !same {
		return nil, errNotInstalled // directories that only fold onto the recorded ones
	}
	if !os.SameFile(pfi, rfi) {
		return nil, errNotInstalled // a different file under a name that only folds onto the record
	}
	if rec.SnapshotDigest != "" {
		if !hash {
			return pfi, l.verifySnapshotRecord(context.Background(), rec, false)
		}
		// A start's full verification is a re-verification too: it stores
		// the state, and the digest when the tree verified (a failure stops
		// at the first difference, so no digest was computed).
		at := time.Now()
		err := l.verifySnapshotRecord(context.Background(), rec, true)
		l.storeVerification(rec, at, err, rec.SnapshotDigest, err == nil)
		return pfi, err
	}
	if err := l.checkTree(rec); err != nil {
		return pfi, err
	}
	mode := checkWarm
	if hash {
		mode = checkCached
	}
	for _, f := range rec.Files {
		if err := l.checkFile(filepath.Join(rec.Path, filepath.FromSlash(f.RelPath)), f, mode, nil); err != nil {
			return pfi, err
		}
	}
	return pfi, nil
}

// verifySnapshotRecord checks a committed snapshot record's tree: every
// directory from the binaries dir down to the package is real, and the tree
// is exactly its snapshot (VerifySnapshot, with the ledger's snapshot hash
// cache; without hash, a file the cache does not cover is
// ErrVerificationCold). Hashing happens outside the ledger lock. A cancelled
// ctx stops the walk and returns its error.
func (l *Ledger) verifySnapshotRecord(ctx context.Context, rec Record, hash bool) error {
	prep, ok := l.preparedSnapshotFor(rec.JobID)
	if !ok {
		return ErrInstalledFileMissing // removed since Lookup
	}
	if err := l.checkPackageDirs(rec); err != nil {
		return err
	}
	return verifyPrepared(ctx, rec.Path, prep, l.snapCache, hash)
}

// preparedSnapshotFor returns jobID's snapshot prepared for verification,
// building it on first use (snapPrep). Snapshots are immutable once stored,
// so the prepared form never goes stale; it is pruned with them.
func (l *Ledger) preparedSnapshotFor(jobID string) (*preparedSnapshot, bool) {
	l.mu.Lock()
	snap, ok := l.snapshots[jobID]
	prep := l.snapPrep[jobID]
	l.mu.Unlock()
	if !ok {
		return nil, false
	}
	if prep != nil {
		return prep, true
	}
	prep = prepareSnapshot(snap)
	l.mu.Lock()
	if cur, still := l.snapshots[jobID]; still && sameEntries(cur, snap) {
		if cur := l.snapPrep[jobID]; cur != nil {
			prep = cur
		} else {
			l.snapPrep[jobID] = prep
		}
	}
	l.mu.Unlock()
	return prep, true
}

// sameEntries reports whether a and b are the very same stored snapshot
// slice (not merely equal): a snapshot replaced while its prepared form was
// built must not get that form.
func sameEntries(a, b []SnapshotEntry) bool {
	if len(a) != len(b) {
		return false
	}
	return len(a) == 0 || &a[0] == &b[0]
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

// Prewarm hashes the archive files of every committed native BINARY record
// without a snapshot into the file cache, so a later start's off-loop warm check
// (CheckInstalledBinaryWarm) hits. Snapshot records are left to Reverify,
// which verifies their trees through the snapshot cache and so warms it (the
// prewarm loop runs both). Model records are never hashed here: nothing
// consults them, nor is a record whose descriptor declares no entry points:
// nothing of it can start. Failures are ignored; verification reports them.
// A cancelled ctx stops it between files.
func (l *Ledger) Prewarm(ctx context.Context) {
	for _, rec := range l.Records() {
		if rec.Target != "" || rec.Kind != pkgfmt.KindBinary || rec.SnapshotDigest != "" {
			continue
		}
		if rec.Descriptor != nil && len(rec.Descriptor.Entrypoints) == 0 {
			continue
		}
		for _, f := range rec.Files {
			if ctx.Err() != nil {
				return
			}
			_ = l.checkFile(filepath.Join(rec.Path, filepath.FromSlash(f.RelPath)), f, checkCached, nil)
		}
	}
}

// Verification states of PackageVerification.
const (
	VerificationOK     = "ok"
	VerificationFailed = "failed"
)

// TargetNative is the inventory's Target of a package on the agent's own host.
const TargetNative = "native"

// verificationClassOther is the class of a failure outside
// verificationClasses.
const verificationClassOther = "verification error"

// verificationClasses are the failure classes a verification result may
// name: the same allowlist as the runtime's refusal message
// (installedReasonClasses), so neither ever carries a verifier's own wording,
// which could hold a path.
var verificationClasses = map[string]bool{"file missing": true, "file changed": true, "unexpected file": true, "link changed": true}

// verificationClass maps a verification failure to its allowlisted class,
// anything else to "verification error".
func verificationClass(err error) string {
	var rc interface{ ReasonClass() string }
	if errors.As(err, &rc) && verificationClasses[rc.ReasonClass()] {
		return rc.ReasonClass()
	}
	return verificationClassOther
}

// PackageVerification is the last verification result of a committed
// snapshot record: State (VerificationOK or VerificationFailed), the failure
// Class (verificationClasses or "verification error"; empty when ok), the
// snapshot Digest recomputed from the tree on disk (empty when the tree could
// not be read as a snapshot) and At, since when this result holds: the
// beginning of the first check that produced it (a later check with the same
// state, class and digest keeps it).
type PackageVerification struct {
	State  string
	Class  string
	Digest string
	At     time.Time
	// recordDigest is the record's SnapshotDigest the result belongs to.
	recordDigest string
	// checkedAt is when the last check that stored or confirmed the result
	// began: a check that began before it is older and is dropped.
	checkedAt time.Time
}

// Reverify re-checks every committed native snapshot record against its
// snapshot through the snapshot hash cache (only files changed since they
// were hashed are read again) and stores each result: state, class and the
// digest recomputed from the disk (on success the record's own, which the
// verified tree reproduces exactly; on failure the tree is snapshotted
// again, through the same cache). A result whose state, class or digest
// changed signals the subscribers; one that confirms the stored result
// changes nothing (storeVerification). A verified record seeds the fresh
// results of its entry points (CheckInstalledEntrypoint), a failed one drops
// them. Records a delete has marked are skipped. It hashes, so it never runs
// on the runtime's event
// loop. A cancelled ctx stops it inside a tree's walk, storing nothing for
// that record.
//
// Then the committed WSL snapshot records are re-checked through their
// distro's install helper (reverifyWSL), but only while the distro runs:
// a re-verification never starts a stopped distro (spec 5.4).
func (l *Ledger) Reverify(ctx context.Context) {
	defer l.reverifyWSL(ctx)
	for _, rec := range l.Records() {
		if rec.Target != "" || rec.SnapshotDigest == "" {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		if l.isDeleting(rec.JobID) {
			continue
		}
		if !l.reverifyNativeRecord(ctx, rec) {
			return
		}
	}
}

// reverifyNativeRecord re-checks one committed native snapshot record for
// Reverify and stores the result. It reports false when ctx was cancelled
// mid-check (nothing is stored then and Reverify stops).
func (l *Ledger) reverifyNativeRecord(ctx context.Context, rec Record) bool {
	gen := l.freshGenOf(rec.JobID)
	seen := l.entrypointStats(rec)
	at := time.Now()
	err := l.verifySnapshotRecord(ctx, rec, true)
	if ctx.Err() != nil {
		return false
	}
	// A verified tree seeds the fresh results of its entry points (a
	// start within the runtime's freshness window needs no check of its
	// own); a failed one drops them.
	if err == nil {
		l.storeFresh(rec.JobID, gen, seen, at, time.Now())
	} else {
		l.dropFresh(rec.JobID)
	}
	digest := rec.SnapshotDigest
	if err != nil {
		digest = l.diskDigest(ctx, rec)
		if ctx.Err() != nil {
			return false
		}
	}
	l.storeVerification(rec, at, err, digest, true)
	return true
}

// diskDigest is the snapshot digest of rec's tree as it is on disk, or ""
// when it cannot be taken (a directory down to the package is not real, a
// special file, an unreadable entry, too many entries).
func (l *Ledger) diskDigest(ctx context.Context, rec Record) string {
	if l.checkPackageDirs(rec) != nil {
		return ""
	}
	entries, err := takeSnapshot(ctx, rec.Path, l.snapCache)
	if err != nil {
		return ""
	}
	return SnapshotDigest(entries)
}

func (l *Ledger) isDeleting(jobID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, marked := l.deleting[jobID]
	return marked
}

// storeVerification stores the result of a check of rec that began at at
// (err nil: ok). With digestKnown, digest is the recomputed digest;
// otherwise the stored one is kept. Nothing is stored when rec is no longer
// a committed record with the same snapshot, or a check that began later
// already stored or confirmed its result. A result with the stored state,
// class and digest only confirms it: At (since when it holds) stays, nothing
// is signalled and VerificationGen stays, so the inventory is not resent for
// every start, probe or periodic pass. A real change sets At, bumps
// VerificationGen and signals the subscribers.
func (l *Ledger) storeVerification(rec Record, at time.Time, err error, digest string, digestKnown bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.committedSnapshotLocked(rec.JobID, rec.SnapshotDigest) {
		return
	}
	old, had := l.verif[rec.JobID]
	if had && at.Before(old.checkedAt) {
		return
	}
	v := PackageVerification{State: VerificationOK, At: at, recordDigest: rec.SnapshotDigest, checkedAt: at}
	if err != nil {
		v.State, v.Class = VerificationFailed, verificationClass(err)
	}
	switch {
	case digestKnown:
		v.Digest = digest
	case had:
		v.Digest = old.Digest
	}
	if had && old.State == v.State && old.Class == v.Class && old.Digest == v.Digest {
		old.checkedAt = at
		l.verif[rec.JobID] = old
		return
	}
	l.verif[rec.JobID] = v
	l.verifGen++
	l.notify()
}

// committedSnapshotLocked reports whether jobID is a committed record whose
// SnapshotDigest is digest. Caller holds mu.
func (l *Ledger) committedSnapshotLocked(jobID, digest string) bool {
	for _, r := range l.records {
		if r.JobID == jobID {
			return r.SnapshotDigest != "" && r.SnapshotDigest == digest
		}
	}
	return false
}

// Verifications returns a copy of the last verification result of each
// committed snapshot record, by job id. A record without one has not been
// checked yet.
func (l *Ledger) Verifications() map[string]PackageVerification {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make(map[string]PackageVerification, len(l.verif))
	for id, v := range l.verif {
		out[id] = v
	}
	return out
}

// VerificationGen counts the changes of the stored verification results
// (a result that only confirms the stored one is not a change).
func (l *Ledger) VerificationGen() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.verifGen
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
		if err := l.checkFile(filepath.Join(r.Path, filepath.FromSlash(f.RelPath)), f, checkUncached, into); err != nil {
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
	if err := l.checkPackageDirs(r); err != nil {
		return err
	}
	return checkListedTree(r.Path, r.Files)
}

// checkListedTree is checkTree's walk of the package directory pkg: no file
// whose exact on-disk name files does not list, and no symlink or special
// file. It is the tree check of every archive record, the ledger's and the
// WSL helper's (VerifyArchivePackage).
func checkListedTree(pkg string, files []RecordFile) error {
	// The listing is matched byte-exactly against the names the walk reports:
	// those are the real on-disk names, and the record was written
	// from them. Folding here would let LIB.so stand in for a listed lib.so on
	// a case-sensitive volume (macOS case-sensitive APFS, a Windows directory
	// with per-directory case sensitivity), where they are two files and only
	// the listed spelling is hashed. ASCII folding stays for the caller's path
	// lookup only.
	names := make(map[string]struct{}, len(files))
	for _, f := range files {
		names[filepath.FromSlash(f.RelPath)] = struct{}{}
	}
	w := &listedTreeWalk{root: pkg, prefix: pkg + string(filepath.Separator), files: names}
	return filepath.WalkDir(pkg, w.visit)
}

// checkPackageDirs requires the install dir of r's kind to be a directory
// and every directory below it down to (and including) the package to be a
// real directory.
func (l *Ledger) checkPackageDirs(r Record) error {
	dir := l.nativeDir(r.Kind)
	if !pathStrictlyWithin(r.Path, dir, l.fold) {
		return ErrInstalledUnexpectedFile
	}
	// ASCII folding keeps byte lengths, so the remainder is a plain slice.
	return checkPackageDirsIn(dir, strings.TrimLeft(r.Path[len(filepath.Clean(dir)):], string(filepath.Separator)))
}

// checkPackageDirsIn requires rel (OS-separated, the package path inside
// dir) to be a clean local path, the install dir dir to be a directory and
// every component of rel to be a real directory.
func checkPackageDirsIn(dir, rel string) error {
	// Defence in depth: rel is computed by the caller, but a ".." or an
	// absolute rel must never let the walk below start above dir.
	if rel == "" || rel == "." || filepath.Clean(rel) != rel || !filepath.IsLocal(rel) {
		return ErrInstalledUnexpectedFile
	}
	cur := filepath.Clean(dir)
	// The configured dir itself is followed (os.Stat): like runtime_allowed_dirs
	// it is operator-trusted and may be a symlink. Only what lies below
	// it must be real directories.
	if fi, err := os.Stat(cur); err != nil || !fi.IsDir() {
		return ErrInstalledUnexpectedFile
	}
	return checkRealDirs(cur, rel)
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

// fileCheck selects how checkFile treats a file's hash.
type fileCheck int

const (
	// checkCached takes the hash from the cache on a hit, hashes and stores
	// it on a miss.
	checkCached fileCheck = iota
	// checkWarm takes the hash from the cache only: a miss is
	// ErrVerificationCold (CheckInstalledBinaryWarm).
	checkWarm
	// checkUncached always hashes and never touches the cache (reconcile,
	// which collects the observed hashes into a seed instead).
	checkUncached
)

// checkFile verifies abs against f with the ledger's hash cache
// (checkListedFile). A non-nil seed receives the observed hash (reconcile).
func (l *Ledger) checkFile(abs string, f RecordFile, mode fileCheck, seed map[string]cacheEntry) error {
	fi, sum, hashed, err := checkListedFile(abs, f, mode, ledgerFileCache{l}, l.hashFn)
	if hashed && seed != nil {
		seed[l.key(abs)] = cacheEntry{fi: fi, sha: sum}
	}
	return err
}

// checkListedFile verifies abs is a regular file (os.Lstat; symlinks are
// refused) of f's size and SHA-256, its hash as mode says: checkCached and
// checkWarm accept a cache hit (cache.lookup; every implementation applies
// sameCachedFile's rule: same file, size, mtime and, on Linux and macOS,
// change time); on a miss checkCached hashes (hashFn) and stores the result,
// checkWarm answers ErrVerificationCold, and checkUncached always hashes and
// never touches the cache. It returns what it observed and, when it hashed
// (hashed), the hash -- also for a file whose hash did not match. It is the
// file check of every archive record, the ledger's and the WSL helper's
// (VerifyArchivePackage).
func checkListedFile(abs string, f RecordFile, mode fileCheck, cache fileHashCache, hashFn func(*os.File) (string, error)) (fi os.FileInfo, sum string, hashed bool, err error) {
	fi, err = os.Lstat(abs)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, "", false, ErrInstalledFileMissing
	}
	if err != nil || !fi.Mode().IsRegular() || fi.Size() != f.Size {
		return nil, "", false, ErrInstalledFileChanged
	}
	if mode != checkUncached {
		if sum, hit := cache.lookup(abs, fi); hit {
			if sum != f.SHA256 {
				return fi, "", false, ErrInstalledFileChanged
			}
			return fi, "", false, nil
		}
	}
	if mode == checkWarm {
		return fi, "", false, ErrVerificationCold
	}
	fh, err := os.Open(abs)
	if err != nil {
		return fi, "", false, ErrInstalledFileChanged
	}
	defer fh.Close()
	sum, err = hashSameFile(fh, fi, hashFn)
	if err != nil {
		return fi, "", false, err
	}
	if mode == checkCached {
		cache.store(abs, fi, sum)
	}
	if sum != f.SHA256 {
		return fi, sum, true, ErrInstalledFileChanged
	}
	return fi, sum, true, nil
}

// ledgerFileCache is the ledger's archive-record hash cache (Ledger.cache,
// keyed like the index) as a fileHashCache.
type ledgerFileCache struct{ l *Ledger }

func (c ledgerFileCache) lookup(abs string, fi os.FileInfo) (string, bool) {
	c.l.mu.Lock()
	e, ok := c.l.cache[c.l.key(abs)]
	c.l.mu.Unlock()
	if !ok || !sameCachedFile(e.fi, fi) {
		return "", false
	}
	return e.sha, true
}

func (c ledgerFileCache) store(abs string, fi os.FileInfo, sum string) {
	c.l.storeCached(c.l.key(abs), fi, sum)
}

// hashSameFile hashes the opened file fh with hashFn after confirming it is
// the file Lstat observed (fi); any failure is ErrInstalledFileChanged.
func hashSameFile(fh *os.File, fi os.FileInfo, hashFn func(*os.File) (string, error)) (string, error) {
	if st, err := fh.Stat(); err != nil || !os.SameFile(fi, st) {
		return "", ErrInstalledFileChanged
	}
	sum, err := hashFn(fh)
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
