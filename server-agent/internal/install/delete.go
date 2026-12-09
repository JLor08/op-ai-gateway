// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"context"
	"errors"
	"io/fs"
	"op-ai-server-agent/internal/transfer"
	"op-ai-server-agent/internal/wslentry"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// Delete error codes.
const (
	// CodePackageInUse: a runtime instance that is not stopped or failed runs
	// a binary that is a file of the package.
	CodePackageInUse = "install.package_in_use"
	// CodeLedgerUnavailable: the installer runs without a ledger, so nothing
	// it installed is known and nothing can be deleted through it.
	CodeLedgerUnavailable = "install.ledger_unavailable"
	// CodePackageChanged: a snapshot package holds an entry its snapshot
	// does not record (a foreign file, a link where the snapshot records a
	// file). The delete removed the package's own entries, kept the foreign
	// ones and the record; once they are gone, the same delete completes.
	CodePackageChanged = "install.package_changed"
)

// maxPruneDepth bounds the empty-directory walk of a package tree.
const maxPruneDepth = 64

// deleteState is one delete entry of the current document. Its fields are
// guarded by Installer.mu unless noted.
type deleteState struct {
	// Immutable after creation.
	id           string
	installJobID string
	cancel       context.CancelFunc

	terminal *transfer.JobReport
}

// applyDeletesLocked adopts the document's delete entries: an entry that left
// it is cancelled (a removal already under way still completes, see
// runDelete) and forgotten; a new one starts at once. Delete jobs count
// against no copy concurrency: they are a handful of unlinks. An id that is
// also a copy job of the document is ignored (one id, one job). Caller holds
// mu and applyMu.
func (in *Installer) applyDeletesLocked(deletes []transfer.InstalledDelete, copies map[string]transfer.CopyJob) {
	want := make(map[string]transfer.InstalledDelete, len(deletes))
	order := make([]string, 0, len(deletes))
	for _, d := range deletes {
		if _, dup := want[d.JobID]; dup {
			continue
		}
		if _, isCopy := copies[d.JobID]; isCopy {
			continue
		}
		want[d.JobID] = d
		order = append(order, d.JobID)
	}
	for id, st := range in.deletes {
		if _, ok := want[id]; !ok {
			st.cancel()
			delete(in.deletes, id)
		}
	}
	for _, id := range order {
		if _, ok := in.deletes[id]; ok {
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		st := &deleteState{id: id, installJobID: want[id].InstallJobID, cancel: cancel}
		in.deletes[id] = st
		in.wg.Add(1)
		go in.deleteWorker(ctx, st)
	}
}

// deleteWorker runs one delete and records its outcome while the entry is
// still the document's. A cancelled delete reports nothing (the entry left
// the document, or Close).
func (in *Installer) deleteWorker(ctx context.Context, st *deleteState) {
	defer in.wg.Done()
	rep, ok := in.runDelete(ctx, st)
	in.mu.Lock()
	defer in.mu.Unlock()
	st.cancel()
	if ok && in.deletes[st.id] == st {
		st.terminal = &rep
	}
}

// runDelete removes the installed package the ledger records under the
// entry's install job id. Everything after the first lookup runs under
// installMu, so no copy can check or rename onto the same final path
// meanwhile:
//
//  1. no committed record for that job: done (idempotent: a delete that
//     already ran, also before a restart, or a package this agent never
//     installed);
//  2. the record is marked deleting: from here on the ledger answers
//     "not installed" for its binaries, so the runtime's Permit refuses a
//     start from the package and the inventory does not probe it;
//  3. the runtime is asked which binaries are in use (BinariesInUse). Permit
//     and the exec of a start run in one turn of its event loop, and the
//     query is answered on that loop, so every start either ran before the
//     answer (and is in it) or comes after the mark (and is refused). Any
//     file of the record in use: the mark is cleared, failed
//     install.package_in_use;
//  4. otherwise remove each file the record lists, only a regular file whose
//     every path component and leaf name is byte-exactly the recorded one,
//     reached through real directories inside the package's own
//     os.Root (removePackage); then the package's directories bottom-up, each
//     only when empty, never above the package path; then drop the ledger
//     record (last, so a failure leaves it deletable again; Remove clears the
//     mark, a failure clears it here); done. A snapshot record follows its
//     snapshot instead (removeSnapshotIn).
//
// A foreign file in the package survives, and with it every directory up to
// the package path. For a snapshot record that fails the delete with
// install.package_changed and keeps the record. A cancel before step 2
// reports nothing and changes nothing; once the mark is set the delete
// completes, because a half-removed package whose record is still listed is
// worse than either end state. ok=false means cancelled.
//
// A record in a WSL distro is deleted through its install helper instead
// (runWSLDelete), under its target's lock rather than installMu.
//
// Calling the runtime under installMu cannot deadlock: its event loop takes
// only the ledger's leaf lock, never an installer lock. A copy waiting for
// installMu meanwhile waits at most one event-loop turn longer.
func (in *Installer) runDelete(ctx context.Context, st *deleteState) (transfer.JobReport, bool) {
	done := transfer.JobReport{JobID: st.id, Phase: transfer.PhaseDone}
	led := in.opts.Ledger
	if led == nil {
		return failedReport(st.id, &Error{Code: CodeLedgerUnavailable}), true
	}
	if st.id == "" || st.installJobID == "" {
		return failedReport(st.id, &Error{Code: CodeInvalidJob, Err: errors.New("delete without a job id")}), true
	}
	first, ok := led.Committed(st.installJobID)
	if !ok {
		return done, true
	}
	if first.Target != "" {
		return in.runWSLDelete(ctx, st, first)
	}
	in.installMu.Lock()
	defer in.installMu.Unlock()
	if ctx.Err() != nil {
		return transfer.JobReport{}, false
	}
	// Re-read under installMu: a concurrent delete of the same package may
	// have finished meanwhile.
	rec, ok := led.Committed(st.installJobID)
	if !ok {
		return done, true
	}
	led.MarkDeleting(st.installJobID)
	var inUse []string
	if f := in.opts.BinariesInUse; f != nil {
		inUse = f()
	}
	var snap []SnapshotEntry
	if rec.SnapshotDigest != "" {
		snap, _ = led.Snapshot(st.installJobID)
	}
	if packageInUse(rec, snap, inUse) {
		led.ClearDeleting(st.installJobID)
		return failedReport(st.id, &Error{Code: CodePackageInUse}), true
	}
	if err := in.removePackage(rec); err != nil {
		led.ClearDeleting(st.installJobID)
		return failedReport(st.id, err), true
	}
	if err := led.Remove(st.installJobID); err != nil {
		led.ClearDeleting(st.installJobID)
		return failedReport(st.id, &Error{Code: CodeRecordFailed, Err: errors.New("the deletion could not be recorded")}), true
	}
	return done, true
}

// packageInUse reports whether a binary in inUse belongs to rec: any path
// below rec.Path (whether the record lists it or not: a file an install
// script or anyone else created after the snapshot counts too), or a file of
// rec by identity. The files of a snapshot record are its snapshot's files
// and links, of any other record its listed files. Paths are compared as the
// ledger keys them (clean, ASCII-folded only on Windows and macOS), files
// additionally by identity (os.SameFile), so a link or an alias spelling of
// a package file counts as in use too: the check errs toward refusing.
func packageInUse(rec Record, snap []SnapshotEntry, inUse []string) bool {
	if len(inUse) == 0 {
		return false
	}
	for _, b := range inUse {
		if filepath.IsAbs(b) && pathStrictlyWithin(filepath.Clean(b), rec.Path, foldPaths) {
			return true
		}
	}
	keys, infos := inUseIndex(inUse)
	rels := make([]string, 0, len(rec.Files)+len(snap))
	for _, f := range rec.Files {
		rels = append(rels, f.RelPath)
	}
	for _, e := range snap {
		if e.Type != EntryDir {
			rels = append(rels, e.Path)
		}
	}
	for _, rel := range rels {
		if fileInUse(filepath.Join(rec.Path, filepath.FromSlash(rel)), keys, infos) {
			return true
		}
	}
	return false
}

// inUseIndex indexes the absolute in-use binaries by ledger path key and by
// the file each resolves to (os.Stat; one that cannot be stat'ed is matched
// by key only).
func inUseIndex(inUse []string) (map[string]struct{}, []os.FileInfo) {
	keys := make(map[string]struct{}, len(inUse))
	var infos []os.FileInfo
	for _, b := range inUse {
		if !filepath.IsAbs(b) {
			continue
		}
		keys[pathKey(b, foldPaths)] = struct{}{}
		if fi, err := os.Stat(b); err == nil {
			infos = append(infos, fi)
		}
	}
	return keys, infos
}

// fileInUse reports whether the package file abs is one of the in-use
// binaries: by path key, or by file identity.
func fileInUse(abs string, keys map[string]struct{}, infos []os.FileInfo) bool {
	if _, hit := keys[pathKey(abs, foldPaths)]; hit {
		return true
	}
	fi, err := os.Lstat(abs)
	if err != nil {
		return false
	}
	for _, o := range infos {
		if os.SameFile(fi, o) {
			return true
		}
	}
	return false
}

// errNotOurs marks a path component or leaf that is missing or not what the
// record names (a link, a non-directory, a name that only folds onto the
// recorded one): nothing below it is ours, so it is skipped, not an error.
var errNotOurs = errors.New("not the recorded entry")

// exactNames reads directory names through a root, once per directory within
// one delete, so a component can be required to exist under exactly its
// recorded name.
type exactNames struct {
	root *os.Root
	dirs map[string]map[string]struct{}
}

// has reports whether dir (inside root, "." for the root itself) holds an
// entry named exactly name. A missing dir is false; another read error is an
// error.
func (x *exactNames) has(dir, name string) (bool, error) {
	names, ok := x.dirs[dir]
	if !ok {
		d, err := x.root.Open(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		list, err := d.Readdirnames(-1)
		_ = d.Close()
		if err != nil {
			return false, err
		}
		names = make(map[string]struct{}, len(list))
		for _, n := range list {
			names[n] = struct{}{}
		}
		x.dirs[dir] = names
	}
	_, hit := names[name]
	return hit, nil
}

// entry checks the component rel (slash-separated inside x.root): its parent
// lists exactly its last element by name, and it Lstats as a real directory
// (wantDir) or a regular file. It returns the checked Lstat, errNotOurs for a
// missing, renamed (only case-equal), linked or wrong-kind entry, and another
// error when it could not be checked (the delete then fails and keeps the
// record).
func (x *exactNames) entry(rel string, wantDir bool) (fs.FileInfo, error) {
	hit, err := x.has(path.Dir(rel), path.Base(rel))
	if err != nil {
		return nil, err
	}
	if !hit {
		return nil, errNotOurs
	}
	fi, err := x.root.Lstat(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errNotOurs
	}
	if err != nil {
		return nil, err
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		return nil, errNotOurs
	}
	if wantDir && !fi.IsDir() || !wantDir && !fi.Mode().IsRegular() {
		return nil, errNotOurs
	}
	return fi, nil
}

// removePackage removes rec's files and then its empty directories. The
// package path is recomputed from the record's validated segments
// (finalPath) and must be exactly rec.Path: the record never chooses a
// directory by itself. Every component of it must be a real directory under
// exactly its recorded name; one that is missing, linked or only case-equal
// holds nothing of ours, so nothing is removed and the record may go. Then
// all work happens inside an os.Root opened on the package directory itself,
// so nothing outside the package is reachable through a directory swapped
// later. The opened root must be the very directory the checks saw
// (os.SameFile against the last component's checked Lstat): os.Root
// re-resolves the path and follows a link that stays inside the install dir,
// so a directory swapped onto the package path between the checks and the
// open would otherwise have the recorded names removed from it. A mismatch
// removes nothing and fails copy.io_failed, keeping the record. A file that could not be removed, or checked, is an
// error after every other file was tried; the record then stays, so the
// delete can run again.
func (in *Installer) removePackage(rec Record) error {
	var snap []SnapshotEntry
	if rec.SnapshotDigest != "" {
		var ok bool
		if snap, ok = in.opts.Ledger.Snapshot(rec.JobID); !ok {
			return &Error{Code: CodeIOFailed, Err: errors.New("the snapshot of the installed package is not available")}
		}
	}
	rel, err := in.packageRel(rec)
	if err != nil {
		return err
	}
	if rec.SnapshotDigest != "" {
		return removeSnapshotIn(in.roots[rec.Kind], rel, snap, in.beforePackageOpen)
	}
	return removeArchiveIn(in.roots[rec.Kind], rel, rec.Files, in.beforePackageOpen)
}

// RemoveArchivePackage removes the package at rel (slash-separated) inside
// root by its archive file list, exactly as the agent deletes a native
// record without a snapshot (removePackage): only the listed regular files
// under their exact names, then the empty directories, never anything
// outside root/rel. A package that is not there is nil (idempotent). The
// WSL helper's remove in archive mode.
func RemoveArchivePackage(root *os.Root, rel string, files []RecordFile) error {
	if !localSlashRel(rel) {
		return errBadPackagePath
	}
	return removeArchiveIn(root, rel, files, nil)
}

// removeArchiveIn is removePackage for a record without a snapshot: the
// package directory rel inside root (openPackageIn), its listed files, then
// its empty directories. hook runs right before the package is opened (a
// test seam).
func removeArchiveIn(root *os.Root, rel string, files []RecordFile, hook func()) error {
	pkg, err := openPackageIn(root, rel, hook)
	if err != nil || pkg == nil {
		return err
	}
	x := &exactNames{root: pkg, dirs: map[string]map[string]struct{}{}}
	var failed bool
	for _, f := range files {
		if err := removeRecordedFile(x, f.RelPath); err != nil {
			failed = true
		}
	}
	pruneEmptyDirs(pkg, ".", 0)
	_ = pkg.Close()
	_ = root.Remove(rel) // the package directory itself, only when empty
	if failed {
		return &Error{Code: CodeIOFailed, Err: errors.New("an installed file could not be removed")}
	}
	return nil
}

// packageRel recomputes rec's package path from its validated segments
// (finalPath): it must name exactly rec.Path. rel is the path inside the
// install dir's root.
func (in *Installer) packageRel(rec Record) (string, error) {
	dir, rel, err := in.finalPath(nil, rec.Kind, rec.Category, rec.Name, rec.Version)
	if err != nil {
		return "", err
	}
	if filepath.Join(dir, filepath.FromSlash(rel)) != rec.Path {
		return "", &Error{Code: CodeInvalidJob, Err: errors.New("the installed record does not name its install path")}
	}
	return rel, nil
}

// openPackageIn opens the package directory rel inside root as an os.Root
// (removePackage's checks): every component a real directory under exactly
// its recorded name, and the opened root the very directory checked. A nil
// root with a nil error: no component is ours, nothing is there to remove.
func openPackageIn(root *os.Root, rel string, hook func()) (*os.Root, error) {
	checked, err := checkPackagePath(&exactNames{root: root, dirs: map[string]map[string]struct{}{}}, rel)
	if errors.Is(err, errNotOurs) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if hook != nil {
		hook()
	}
	pkg, err := root.OpenRoot(rel)
	if err != nil {
		return nil, &Error{Code: CodeIOFailed, Err: errors.New("the package directory could not be opened")}
	}
	if opened, err := pkg.Stat("."); err != nil || !os.SameFile(opened, checked) {
		_ = pkg.Close()
		return nil, &Error{Code: CodeIOFailed, Err: errors.New("the package directory changed while it was being opened")}
	}
	return pkg, nil
}

// removeSnapshotIn removes a snapshot record's sealed tree at rel inside root
// by following its snapshot, inside the package's own os.Root (openPackageIn:
// nothing outside the record's final path is reachable):
//
//  1. unseal: every real directory gets owner rwx back, parents first, links
//     never followed (unsealRoot);
//  2. walk the snapshot's entries in reverse path order (children before
//     their directory) and remove each one whose directory components are
//     real directories under exactly the recorded names and whose leaf is,
//     under exactly its recorded name, of the recorded type: a file a regular
//     file whatever its content, a link a link (removed as a link, never
//     followed) whatever its target, a directory a real directory, removed
//     only when empty. An entry of another type at a recorded path (a link
//     where a file was) is foreign and stays; an entry already gone is fine
//     (a delete that ran before);
//  3. prune empty directories the snapshot does not record (they hold
//     nothing, as for a legacy package), then the package directory itself.
//
// Anything left at the package path is foreign: install.package_changed
// (copy.io_failed when a recorded entry could not be removed), and the
// record stays, so the same delete runs again once the operator removed it.
func removeSnapshotIn(root *os.Root, rel string, snap []SnapshotEntry, hook func()) error {
	pkg, err := openPackageIn(root, rel, hook)
	if err != nil || pkg == nil {
		return err
	}
	unsealRoot(pkg)
	entries := append([]SnapshotEntry(nil), snap...)
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path > entries[j].Path })
	x := &exactNames{root: pkg, dirs: map[string]map[string]struct{}{}}
	realDirs := map[string]bool{}
	var failed bool
	for _, e := range entries {
		if err := removeSnapshotEntry(x, e, realDirs); err != nil {
			failed = true
		}
	}
	pruneEmptyDirs(pkg, ".", 0)
	_ = pkg.Close()
	_ = root.Remove(rel) // the package directory itself, only when empty
	switch _, err := root.Lstat(rel); {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil || failed:
		return &Error{Code: CodeIOFailed, Err: errors.New("an installed entry could not be removed")}
	default:
		return &Error{Code: CodePackageChanged, Err: errors.New("the installed package holds entries it did not install")}
	}
}

// RemoveSnapshotPackage removes the package at rel (slash-separated) inside
// root by its snapshot, exactly as the agent deletes a native snapshot
// record (removeSnapshotIn): unseal, entries in reverse path order, links as
// links, foreign entries kept (install.package_changed), idempotent. The WSL
// helper's remove in snapshot mode.
func RemoveSnapshotPackage(root *os.Root, rel string, entries []SnapshotEntry) error {
	if !localSlashRel(rel) {
		return errBadPackagePath
	}
	return removeSnapshotIn(root, rel, entries, nil)
}

// unsealRoot gives every real directory of the tree inside pkg owner rwx
// back, each before it is read (fs.WalkDir calls fn on a directory before
// listing it), so a directory sealed or left without read or write bits by
// an install script can be emptied. Links are never followed (a DirEntry of a
// link is not a directory) and files keep their mode. Best effort: what it
// cannot change fails the removal later.
func unsealRoot(pkg *os.Root) { _ = unsealRootErr(pkg) }

// unsealRootErr is unsealRoot that also returns the first error it met (a
// directory it could not read or change); it carries on past each one.
func unsealRootErr(pkg *os.Root) error {
	var first error
	keep := func(err error) {
		if first == nil {
			first = err
		}
	}
	_ = fs.WalkDir(pkg.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			keep(err)
			return nil
		}
		if d == nil || !d.IsDir() {
			return nil
		}
		fi, err := pkg.Lstat(p)
		if err != nil {
			keep(err)
			return nil
		}
		if fi.IsDir() {
			if err := pkg.Chmod(p, fi.Mode().Perm()|0o700); err != nil {
				keep(err)
			}
		}
		return nil
	})
	return first
}

// removeSnapshotEntry removes the snapshot entry e inside x.root when it is
// still the package's own (see removeSnapshotIn step 2); anything else
// is left as it is (nil). realDirs caches, within one delete, whether a
// directory component was found a real directory under its recorded name: the
// entries are removed children first, so a component is never removed before
// the last entry below it. An error: a component or the leaf could not be
// checked, or the leaf could not be removed.
func removeSnapshotEntry(x *exactNames, e SnapshotEntry, realDirs map[string]bool) error {
	if !filepath.IsLocal(filepath.FromSlash(e.Path)) {
		return nil // never a snapshot the ledger accepts; touch nothing
	}
	ours, err := snapshotParentsReal(x, e.Path, realDirs)
	if err != nil {
		return err
	}
	if !ours {
		return nil
	}
	hit, err := x.has(path.Dir(e.Path), path.Base(e.Path))
	if err != nil {
		return err
	}
	if !hit {
		return nil
	}
	fi, err := x.root.Lstat(e.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return removeSnapshotLeaf(x, e, fi.Mode())
}

// snapshotParentsReal reports whether every directory component above the
// snapshot path p is a real directory under its recorded name inside
// x.root, consulting and filling realDirs (see removeSnapshotEntry). false
// with a nil error: a component is not ours (nothing is removed); an error:
// a component could not be checked.
func snapshotParentsReal(x *exactNames, p string, realDirs map[string]bool) (bool, error) {
	parts := strings.Split(p, "/")
	cur := ""
	for _, part := range parts[:len(parts)-1] {
		if cur == "" {
			cur = part
		} else {
			cur = path.Join(cur, part)
		}
		if ok, seen := realDirs[cur]; seen {
			if !ok {
				return false, nil
			}
			continue
		}
		_, err := x.entry(cur, true)
		if errors.Is(err, errNotOurs) {
			realDirs[cur] = false
			return false, nil
		}
		if err != nil {
			return false, err
		}
		realDirs[cur] = true
	}
	return true, nil
}

// removeSnapshotLeaf removes the leaf of the snapshot entry e, whose Lstat
// mode is m, when it is still of the recorded type: a file or symlink is
// removed (already gone is not an error); a directory is removed only when
// empty (a failure is harmless); anything else is left as it is.
func removeSnapshotLeaf(x *exactNames, e SnapshotEntry, m fs.FileMode) error {
	switch e.Type {
	case EntryFile:
		if !m.IsRegular() {
			return nil
		}
	case EntrySymlink:
		if m&fs.ModeSymlink == 0 {
			return nil
		}
	case EntryDir:
		if m&fs.ModeSymlink == 0 && m.IsDir() {
			_ = x.root.Remove(e.Path) // fails, harmlessly, while it holds a foreign entry
		}
		return nil
	default:
		return nil
	}
	if err := x.root.Remove(e.Path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// checkPackagePath requires every component of the package path rel to be
// a real directory under exactly its recorded name, and returns the last
// component's checked Lstat. errNotOurs: a component is missing, linked or
// only case-equal (nothing of ours is there); another error is
// copy.io_failed.
func checkPackagePath(top *exactNames, rel string) (fs.FileInfo, error) {
	cur := ""
	var checked fs.FileInfo
	for _, part := range strings.Split(rel, "/") {
		if cur == "" {
			cur = part
		} else {
			cur = path.Join(cur, part)
		}
		fi, err := top.entry(cur, true)
		if errors.Is(err, errNotOurs) {
			return nil, errNotOurs
		} else if err != nil {
			return nil, &Error{Code: CodeIOFailed, Err: errors.New("the package path could not be checked")}
		}
		checked = fi
	}
	return checked, nil
}

// removeRecordedFile removes relFile inside the package root when every
// directory component and the leaf exist under byte-exactly the recorded
// names (on a case-insensitive volume a foreign LIB.so replacing lib.so
// resolves under either spelling, and must survive), every component is a
// real directory (Lstat, no link followed) and the leaf a regular file. A
// missing or foreign entry is skipped (nil: not, or no longer, ours). An
// entry that could not be checked, or a recorded file that could not be
// removed, is an error, so the record is kept.
func removeRecordedFile(x *exactNames, relFile string) error {
	if !filepath.IsLocal(filepath.FromSlash(relFile)) {
		return nil // never a record the ledger accepts; touch nothing
	}
	parts := strings.Split(relFile, "/")
	cur := ""
	for i, part := range parts {
		if cur == "" {
			cur = part
		} else {
			cur = path.Join(cur, part)
		}
		_, err := x.entry(cur, i < len(parts)-1)
		if errors.Is(err, errNotOurs) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	if err := x.root.Remove(cur); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// pruneEmptyDirs removes every real directory below rel that is empty once
// its own empty subdirectories are gone, bottom-up (post-order), and rel
// itself unless it is "." (the root's own directory, which the caller removes
// after closing the root); a directory holding anything else (a foreign file,
// a link) stays, and with it every directory above it. Links are never
// followed: only entries that Lstat as real directories are descended into.
// Directories the record does not list are pruned too when empty (an
// archive's empty directories): they carry no data, and leaving them
// would keep the package path in place so that installing the package again
// failed install.target_exists.
func pruneEmptyDirs(root *os.Root, rel string, depth int) {
	if depth > maxPruneDepth {
		return
	}
	if d, err := root.Open(rel); err == nil {
		entries, _ := d.ReadDir(-1)
		_ = d.Close()
		for _, e := range entries {
			if !e.IsDir() { // DirEntry types come from the directory, a link is not a dir
				continue
			}
			child := path.Join(rel, e.Name())
			if fi, err := root.Lstat(child); err == nil && fi.IsDir() && fi.Mode()&fs.ModeSymlink == 0 {
				pruneEmptyDirs(root, child, depth+1)
			}
		}
	}
	if rel != "." {
		_ = root.Remove(rel) // fails, harmlessly, while the directory is not empty
	}
}

// runWSLDelete is runDelete for a record in a WSL distro (rec0 as first
// read). It may start the distro (spec 5.4). Under the target's lock (which
// every job's Begin..rename..Commit there takes too), in order:
//
//  1. the distro's pending records are reconciled (a pending record waits
//     for the first call into the distro that may boot it);
//  2. the record is re-read (gone: done) and marked deleting, so the
//     runtime's Permit refuses a start from the package from here on;
//  3. the runtime is asked which binaries are in use: any running wsl://
//     path of the record's distro below rec.Path refuses the delete,
//     install.package_in_use, and the mark is cleared;
//  4. the helper removes the package in the record's mode (snapshot: the
//     recorded entries; script-less: the archive files; never tree mode,
//     which is only for installs that never committed), restoring the
//     owner write bit first; a foreign entry is kept and fails the delete
//     with install.package_changed, the record kept (a second delete
//     completes once it is gone);
//  5. the record is removed.
//
// A cancel before step 2 reports nothing and changes nothing; from the mark
// on the delete completes, its helper call on its own context bounded by
// wslCleanupTimeout.
func (in *Installer) runWSLDelete(ctx context.Context, st *deleteState, rec0 Record) (transfer.JobReport, bool) {
	done := transfer.JobReport{JobID: st.id, Phase: transfer.PhaseDone}
	led := in.opts.Ledger
	distro := wslDistroOf(rec0)
	key, t := in.wslTarget(distro)
	if t == nil {
		return failedReport(st.id, &Error{Code: CodeWSLTargetUnknown, Err: errors.New("no install_wsl_roots entry for the record's distro")}), true
	}
	lk := in.wslLock(key)
	lk.Lock()
	defer lk.Unlock()
	if ctx.Err() != nil {
		return transfer.JobReport{}, false
	}
	if err := in.reconcileWSLPendingLocked(ctx, t); err != nil || ctx.Err() != nil {
		return transfer.JobReport{}, false
	}
	rec, ok := led.Committed(st.installJobID)
	if !ok {
		return done, true
	}
	led.MarkDeleting(st.installJobID)
	var inUse []string
	if f := in.opts.BinariesInUse; f != nil {
		inUse = f()
	}
	if wslPackageInUse(rec, inUse) {
		led.ClearDeleting(st.installJobID)
		return failedReport(st.id, &Error{Code: CodePackageInUse}), true
	}
	rel, ok := wslPackageRel(t, rec)
	if !ok {
		led.ClearDeleting(st.installJobID)
		return failedReport(st.id, &Error{Code: CodeInvalidJob, Err: errors.New("the record is not at a path this agent computes")}), true
	}
	var snap []SnapshotEntry
	if rec.SnapshotDigest != "" {
		if snap, ok = led.Snapshot(st.installJobID); !ok {
			led.ClearDeleting(st.installJobID)
			return failedReport(st.id, &Error{Code: CodeRecordFailed, Err: errors.New("the package snapshot is not available")}), true
		}
	}
	rctx, cancel := context.WithTimeout(context.Background(), wslCleanupTimeout)
	err := t.Call(rctx, "remove", []string{"--rel", rel}, wslRecordHeader(rec, snap), nil, nil)
	cancel()
	if err != nil {
		led.ClearDeleting(st.installJobID)
		return failedReport(st.id, err), true
	}
	if err := led.Remove(st.installJobID); err != nil {
		led.ClearDeleting(st.installJobID)
		return failedReport(st.id, &Error{Code: CodeRecordFailed, Err: errors.New("the deletion could not be recorded")}), true
	}
	return done, true
}

// wslPackageInUse reports whether a running binary of inUse belongs to the
// WSL record rec: a wsl://<distro><path> entry (runtime.BinariesInUse's
// form for a WSL spec) of rec's distro (named case-insensitively, as wsl.exe
// does: the check errs toward refusing) whose path, cleaned, lies strictly
// below rec.Path (Linux paths, compared exactly: no case folding). Any such
// path counts, listed by the record or not.
func wslPackageInUse(rec Record, inUse []string) bool {
	distro := wslDistroOf(rec)
	for _, b := range inUse {
		d, p, ok := wslentry.Parse(b)
		if !ok || !strings.EqualFold(d, distro) {
			continue
		}
		if strings.HasPrefix(path.Clean(p), rec.Path+"/") {
			return true
		}
	}
	return false
}
