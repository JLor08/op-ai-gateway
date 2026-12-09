// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"io"
	"io/fs"
	"log/slog"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path"
	"sort"
	"strings"
	"time"
)

// intentFileName is the install intent inside a job's staging directory.
const intentFileName = "intent.json"

// installIntent is written into staging, durably, right before an install
// starts moving files into the layout. If the agent stops between the first
// rename and the manifest, a restart finds it and completes the install
// (adopting destinations whose size and SHA-256 match) instead of asking for
// the bytes again and then refusing its own files as an occupied path. When
// the job instead leaves the document, the intent tells discardStaging which
// layout files are this job's partial install. The package coordinates are
// recorded so that a staging directory alone locates its package directory.
type installIntent struct {
	PackageID     string             `json:"package_id"`
	Kind          string             `json:"kind"`
	Category      string             `json:"category,omitempty"`
	Name          string             `json:"name"`
	Version       string             `json:"version"`
	Files         []intentFile       `json:"files"`
	Entries       json.RawMessage    `json:"entries,omitempty"`
	UnpackedBytes int64              `json:"unpacked_bytes,omitempty"`
	Descriptor    *pkgfmt.Descriptor `json:"descriptor,omitempty"`
}

type intentFile struct {
	RelPath string `json:"rel_path"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256"`
}

// testHooks are injection points for tests only (zero in production).
type testHooks struct {
	// afterDestCheck runs inside the install lock after the destination
	// checks and before anything moves.
	afterDestCheck func(jobID string)
	// crashAfterRename, when it returns true after the i-th rename, makes the
	// install stop right there as if the process had died.
	crashAfterRename func(jobID string, i int) bool
	// hfBackoff replaces the wait before the n-th retry of a download.
	hfBackoff func(n int) time.Duration
	// hfCheckpointEvery replaces the checkpoint interval of downloads.
	hfCheckpointEvery int64
	// hfIdle replaces the idle read timeout of downloads.
	hfIdle time.Duration
	// onRehash runs before a served file is hashed afresh.
	onRehash func(rel string)
}

// jobFailure is a job-level failure: an error code and a short English
// message without paths, URLs or secrets.
type jobFailure struct{ code, msg string }

// errSimulatedCrash is returned by install when testHooks.crashAfterRename
// fired; the caller then leaves everything as a crash would.
var errSimulatedCrash = &jobFailure{code: "test.simulated_crash"}

// errAborted is returned when Close or the job leaving the document aborted
// hashing during a recovery; the caller leaves everything as it is (a
// restart recovers again, a discard undoes the partial install).
var errAborted = &jobFailure{code: "storage.aborted"}

// installJob is what the shared install path needs from a job, whether an
// upload session or a Hugging Face import. It is a snapshot taken when the
// job's files no longer change.
type installJob struct {
	ctx     context.Context // aborts hashing (Close, the job leaving)
	jobID   string
	spec    transfer.PackageSpec
	root    *os.Root
	pkgDir  string // package directory inside root
	staging string // .staging/<job>
	files   []installFile
	ioCode  string      // error code of an I/O failure (upload.io_failed, hf.io_failed)
	gone    func() bool // the job left the document
}

type installFile struct {
	rel      string
	staged   string // root-relative staging path
	size     int64
	sum      string // computed SHA-256 (once complete)
	expected string // SHA-256 the file must have ("" = none known in advance)
}

// installLocked runs fn while holding the server-wide install lock. Every
// move of files into the storage layout (uploads, Hugging Face imports), every
// package delete and every undo of a partial install runs under it, from its
// checks through its manifest write, so two of them can never claim or remove
// the same path concurrently.
func (s *Server) installLocked(fn func()) {
	s.installMu.Lock()
	defer s.installMu.Unlock()
	fn()
}

// finalizePackage moves a job's verified staged files into the layout and
// writes its manifest, or completes an install interrupted after its intent
// was written. It takes the install lock; uploads and imports share it, so
// both go through the same destination checks, intent, renames and manifest.
func (s *Server) finalizePackage(j *installJob, listing *pkgfmt.Listing, intent *installIntent) (res *transfer.JobResult, f *jobFailure) {
	s.installLocked(func() {
		if intent != nil {
			res, f = s.recoverInstall(j, intent)
		} else {
			res, f = s.install(j, listing)
		}
	})
	return res, f
}

func (j *installJob) dests() []string {
	d := make([]string, len(j.files))
	for i, f := range j.files {
		d[i] = path.Join(j.pkgDir, f.rel)
	}
	return d
}

func (j *installJob) intentPath() string { return j.staging + "/" + intentFileName }

func (j *installJob) ioFail(msg string) *jobFailure { return &jobFailure{j.ioCode, msg} }

// matchingManifest handles a manifest already present for the package id: one
// that describes exactly this job means an install completed before a
// restart (done); any other is a conflict.
func (s *Server) matchingManifest(j *installJob) (*transfer.JobResult, *jobFailure) {
	e, ok, err := readCatalogEntry(j.root, j.spec.ID)
	if err != nil {
		return nil, &jobFailure{errPackagePathExists, "an unreadable manifest exists for this package"}
	}
	if !ok {
		return nil, nil
	}
	conflict := &jobFailure{errPackagePathExists, "a different package with this id is installed"}
	p := j.spec
	if e.Kind != p.Kind || e.Category != p.Category || e.Name != p.Name || e.Version != p.Version || e.ArchiveFormat != p.ArchiveFormat || len(e.Files) != len(j.files) {
		return nil, conflict
	}
	res := &transfer.JobResult{Entries: e.Entries, UnpackedBytes: e.UnpackedBytes, Descriptor: e.Descriptor}
	for i, f := range j.files {
		mf := e.Files[i]
		if mf.RelPath != f.rel || mf.Size != f.size || (f.expected != "" && mf.SHA256 != f.expected) {
			return nil, conflict
		}
		res.Files = append(res.Files, transfer.FileSpec{RelPath: mf.RelPath, Size: mf.Size, SHA256: mf.SHA256})
	}
	return res, nil
}

// destinationFree checks that the package's place in the layout is free: a
// model owns its whole <category>/<name> directory (an existing empty one is
// accepted); every destination file must be absent. Anything else, including
// an unexpected lookup error, is refused as an occupied path.
func (s *Server) destinationFree(j *installJob) *jobFailure {
	exists := &jobFailure{errPackagePathExists, "the package's place in the storage layout is taken"}
	if j.spec.Kind == pkgfmt.KindModel {
		fi, err := j.root.Lstat(j.pkgDir)
		switch {
		case err == nil:
			if !fi.IsDir() || !dirEmpty(j.root, j.pkgDir) {
				return exists
			}
		case !errors.Is(err, os.ErrNotExist):
			return exists
		}
	}
	for _, d := range j.dests() {
		if _, err := j.root.Lstat(d); !errors.Is(err, os.ErrNotExist) {
			return exists
		}
	}
	return nil
}

func dirEmpty(root *os.Root, dir string) bool {
	d, err := root.Open(dir)
	if err != nil {
		return false
	}
	defer d.Close()
	_, err = d.Readdirnames(1)
	return errors.Is(err, io.EOF)
}

// maxOwnedDepth bounds ownedOnly's walk (a rel_path has at most 8 segments).
const maxOwnedDepth = 16

// ownedOnly reports whether dir holds nothing but the given files and the
// directories leading to them (an absent dir holds nothing). Symlinks and
// other non-regular entries are foreign. It is a model's whole-directory
// ownership, applied while some of the package's own files may already be
// in place.
func ownedOnly(root *os.Root, dir string, files []string) bool {
	w := ownedWalk{root: root, want: make(map[string]struct{}, len(files)), dirs: map[string]struct{}{}}
	for _, f := range files {
		w.want[f] = struct{}{}
		for d := path.Dir(f); len(d) > len(dir) && d != "."; d = path.Dir(d) {
			w.dirs[d] = struct{}{}
		}
	}
	fi, err := root.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil || !fi.IsDir() {
		return false
	}
	return w.walk(dir, 0)
}

// ownedWalk is one ownedOnly walk: the wanted files and the directories
// leading to them.
type ownedWalk struct {
	root *os.Root
	want map[string]struct{}
	dirs map[string]struct{}
}

// walk reports whether d (at depth below the walk's start) holds only wanted
// files and directories leading to them, recursively.
func (w *ownedWalk) walk(d string, depth int) bool {
	if depth > maxOwnedDepth {
		return false
	}
	f, err := w.root.Open(d)
	if err != nil {
		return false
	}
	entries, err := f.ReadDir(-1)
	_ = f.Close()
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !w.owned(d+"/"+e.Name(), e, depth) {
			return false
		}
	}
	return true
}

// owned reports whether the entry e at p is a wanted file, or a directory
// leading to one that holds only owned entries itself.
func (w *ownedWalk) owned(p string, e fs.DirEntry, depth int) bool {
	switch {
	case e.IsDir():
		_, ok := w.dirs[p]
		return ok && w.walk(p, depth+1)
	case e.Type().IsRegular():
		_, ok := w.want[p]
		return ok
	default:
		return false
	}
}

// newIntent describes the job's install for its staging directory.
func newIntent(j *installJob, listing *pkgfmt.Listing) (*installIntent, error) {
	in := &installIntent{PackageID: j.spec.ID, Kind: j.spec.Kind, Category: j.spec.Category, Name: j.spec.Name, Version: j.spec.Version}
	for _, f := range j.files {
		in.Files = append(in.Files, intentFile{RelPath: f.rel, Size: f.size, SHA256: f.sum})
	}
	if listing != nil {
		raw, err := json.Marshal(listing.Entries)
		if err != nil {
			return nil, err
		}
		in.Entries, in.UnpackedBytes, in.Descriptor = raw, listing.UnpackedBytes, listing.Descriptor
	}
	return in, nil
}

// install writes the intent, moves every staged file to its place and writes
// the manifest; on a failure it moves back what it moved and drops the
// intent. Runs under installLocked.
func (s *Server) install(j *installJob, listing *pkgfmt.Listing) (*transfer.JobResult, *jobFailure) {
	ioFail := j.ioFail("the package could not be moved into place")
	if j.gone() {
		return nil, j.ioFail("the job left the document")
	}
	root := j.root
	if _, ok, err := readCatalogEntry(root, j.spec.ID); err != nil || ok {
		return nil, &jobFailure{errPackagePathExists, "a package with this id is installed"}
	}
	if f := s.destinationFree(j); f != nil {
		return nil, f
	}
	if h := s.opts.hooks.afterDestCheck; h != nil {
		h(j.jobID)
	}
	in, err := newIntent(j, listing)
	if err != nil {
		return nil, ioFail
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return nil, ioFail
	}
	if err := writeFileAtomic(root, j.staging, intentFileName, raw); err != nil {
		slog.Warn("storage: writing an install intent failed", "job", j.jobID, "error", err)
		return nil, ioFail
	}
	dests := j.dests()
	moved, f := s.moveStagedIntoPlace(j, dests, ioFail)
	if f != nil {
		return nil, f
	}
	res, f := s.writeInstalledManifest(j, dests, in)
	if f != nil {
		rollbackInstall(j, dests, moved)
		return nil, f
	}
	// Installed: the intent has nothing left to recover or undo.
	_ = root.Remove(j.intentPath())
	return res, nil
}

// moveStagedIntoPlace moves every staged file to its destination, creating
// the directories on the way, and returns the indexes it moved. On a failure
// it rolls back what it moved (see rollbackInstall) and returns ioFail; a
// simulated crash returns errSimulatedCrash without a rollback.
func (s *Server) moveStagedIntoPlace(j *installJob, dests []string, ioFail *jobFailure) ([]int, *jobFailure) {
	root := j.root
	var moved []int
	for i, f := range j.files {
		if err := root.MkdirAll(path.Dir(dests[i]), 0o755); err != nil {
			rollbackInstall(j, dests, moved)
			return nil, ioFail
		}
		if err := root.Rename(f.staged, dests[i]); err != nil {
			slog.Warn("storage: moving a package file into place failed", "job", j.jobID, "error", err)
			rollbackInstall(j, dests, moved)
			return nil, ioFail
		}
		moved = append(moved, i)
		if h := s.opts.hooks.crashAfterRename; h != nil && h(j.jobID, i) {
			return nil, errSimulatedCrash
		}
	}
	return moved, nil
}

// rollbackInstall moves the moved files back to staging, removes the
// directories the install left empty and drops the intent.
func rollbackInstall(j *installJob, dests []string, moved []int) {
	root := j.root
	for _, i := range moved {
		_ = root.Rename(dests[i], j.files[i].staged)
	}
	removeEmptyDirs(root, j.pkgDir, dests)
	_ = root.Remove(j.intentPath())
}

// loadIntent reads the job's install intent, if any. One that does not
// describe exactly this job fails it.
func (s *Server) loadIntent(j *installJob) (*installIntent, *jobFailure) {
	bad := j.ioFail("the install intent in staging does not match the job")
	raw, err := j.root.ReadFile(j.intentPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, j.ioFail("the install intent in staging is unreadable")
	}
	var in installIntent
	p := j.spec
	if json.Unmarshal(raw, &in) != nil || in.PackageID != p.ID || in.Kind != p.Kind || in.Category != p.Category ||
		in.Name != p.Name || in.Version != p.Version || len(in.Files) != len(j.files) {
		return nil, bad
	}
	for i, f := range j.files {
		fi := in.Files[i]
		if fi.RelPath != f.rel || fi.Size != f.size || !pkgfmt.ValidSHA256(fi.SHA256) || (f.expected != "" && fi.SHA256 != f.expected) {
			return nil, bad
		}
	}
	return &in, nil
}

// recoverInstall completes an install interrupted after its intent was
// written: every destination either already holds the intended bytes (size
// and SHA-256) and is adopted, or is absent while its staged file is intact
// and is moved now. A model's directory may hold nothing but the intent's
// files. Anything else fails the job. Nothing moves until every file was
// checked. Runs under installLocked.
func (s *Server) recoverInstall(j *installJob, in *installIntent) (*transfer.JobResult, *jobFailure) {
	if j.gone() {
		return nil, j.ioFail("the job left the document")
	}
	ioFail := j.ioFail("the interrupted install could not be completed")
	mismatch := &jobFailure{errPackagePathExists, "the package's place holds files that do not match the interrupted install"}
	if res, f := s.matchingManifest(j); f != nil || res != nil {
		return res, f // the manifest was written before the stop
	}
	root, dests := j.root, j.dests()
	if j.spec.Kind == pkgfmt.KindModel && !ownedOnly(root, j.pkgDir, dests) {
		return nil, mismatch
	}
	move := make([]bool, len(dests))
	for i, f := range j.files {
		m, fl := recoverFile(j, f, dests[i], in.Files[i].SHA256, ioFail, mismatch)
		if fl != nil {
			return nil, fl
		}
		move[i] = m
	}
	if fl := moveRecovered(j, dests, move, ioFail); fl != nil {
		return nil, fl
	}
	res, f := s.writeInstalledManifest(j, dests, in)
	if f == nil {
		_ = root.Remove(j.intentPath())
	}
	return res, f
}

// recoverFile checks one file of an interrupted install: a destination that
// exists must hold the intended bytes (adopted); an absent one needs an
// intact staged file, and reports move. Anything else fails the job.
func recoverFile(j *installJob, f installFile, dest, want string, ioFail, mismatch *jobFailure) (move bool, _ *jobFailure) {
	fi, err := j.root.Lstat(dest)
	switch {
	case err == nil:
		return false, adoptRecoveredDest(j, fi, f.size, dest, want, ioFail, mismatch)
	case errors.Is(err, os.ErrNotExist):
		if fl := checkRecoveredStaging(j, f, want); fl != nil {
			return false, fl
		}
		return true, nil
	default:
		return false, ioFail
	}
}

// adoptRecoveredDest checks that an existing destination is a regular file
// of the intended size and SHA-256.
func adoptRecoveredDest(j *installJob, fi fs.FileInfo, size int64, dest, want string, ioFail, mismatch *jobFailure) *jobFailure {
	if !fi.Mode().IsRegular() || fi.Size() != size {
		return mismatch
	}
	sum, err := hashFile(j.ctx, j.root, dest, sha256.New())
	if j.ctx.Err() != nil {
		return errAborted
	}
	if err != nil {
		return ioFail
	}
	if sum != want {
		return mismatch
	}
	return nil
}

// checkRecoveredStaging checks that a file's staged data is a regular file
// of the intended size and SHA-256.
func checkRecoveredStaging(j *installJob, f installFile, want string) *jobFailure {
	sfi, err := j.root.Lstat(f.staged)
	if err != nil || !sfi.Mode().IsRegular() || sfi.Size() != f.size {
		return j.ioFail("staged data of the interrupted install is missing")
	}
	sum, err := hashFile(j.ctx, j.root, f.staged, sha256.New())
	if j.ctx.Err() != nil {
		return errAborted
	}
	if err != nil || sum != want {
		return j.ioFail("staged data of the interrupted install is damaged")
	}
	return nil
}

// moveRecovered moves the staged files marked in move to their destinations.
func moveRecovered(j *installJob, dests []string, move []bool, ioFail *jobFailure) *jobFailure {
	for i, f := range j.files {
		if !move[i] {
			continue
		}
		if err := j.root.MkdirAll(path.Dir(dests[i]), 0o755); err != nil {
			return ioFail
		}
		if err := j.root.Rename(f.staged, dests[i]); err != nil {
			return ioFail
		}
	}
	return nil
}

// writeInstalledManifest records the installed files (size, SHA-256, mtime)
// in the package's manifest and builds the job result. Every directory that
// gained an entry is fsynced first, deepest first, so the manifest never
// becomes durable before the files it lists.
func (s *Server) writeInstalledManifest(j *installJob, dests []string, in *installIntent) (*transfer.JobResult, *jobFailure) {
	ioFail := j.ioFail("the package manifest could not be written")
	p := j.spec
	e := catalogEntry{ID: p.ID, Kind: p.Kind, Category: p.Category, Name: p.Name, Version: p.Version, ArchiveFormat: p.ArchiveFormat, Entries: in.Entries, UnpackedBytes: in.UnpackedBytes, Descriptor: in.Descriptor}
	res := &transfer.JobResult{Entries: in.Entries, UnpackedBytes: in.UnpackedBytes, Descriptor: in.Descriptor}
	for i, f := range in.Files {
		fi, err := j.root.Lstat(dests[i])
		if err != nil || !fi.Mode().IsRegular() || fi.Size() != f.Size {
			return nil, ioFail
		}
		e.Files = append(e.Files, catalogFile{RelPath: f.RelPath, Size: f.Size, SHA256: f.SHA256, MTimeNS: fi.ModTime().UnixNano()})
		res.Files = append(res.Files, transfer.FileSpec{RelPath: f.RelPath, Size: f.Size, SHA256: f.SHA256})
	}
	syncParents(j.root, dests)
	if err := writeCatalogEntry(j.root, e); err != nil {
		slog.Warn("storage: writing a package manifest failed", "job", j.jobID, "error", err)
		return nil, ioFail
	}
	return res, nil
}

// hashBufSize is the read size of hashFile; ctx is checked between reads.
const hashBufSize = 1 << 20

// hashFile returns the hex digest h computes over rel's content. It stops
// with ctx's error as soon as ctx is done, so Close or a leaving job never
// waits for a large file to be hashed to the end.
func hashFile(ctx context.Context, root *os.Root, rel string, h hash.Hash) (string, error) {
	return hashFilePrefixed(ctx, root, rel, h, nil)
}

func hashFilePrefixed(ctx context.Context, root *os.Root, rel string, h hash.Hash, prefix []byte) (string, error) {
	f, err := root.Open(rel)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h.Write(prefix)
	buf := make([]byte, hashBufSize)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, err := f.Read(buf)
		h.Write(buf[:n])
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// removeEmptyDirs removes the now-empty directories between the given files
// and the package directory (inclusive), deepest first. A non-empty one stays.
func removeEmptyDirs(root *os.Root, pkgDir string, files []string) {
	dirs := map[string]struct{}{pkgDir: {}}
	for _, f := range files {
		for d := path.Dir(f); len(d) > len(pkgDir) && d != "."; d = path.Dir(d) {
			dirs[d] = struct{}{}
		}
	}
	ordered := make([]string, 0, len(dirs))
	for d := range dirs {
		ordered = append(ordered, d)
	}
	sort.Slice(ordered, func(i, k int) bool { return len(ordered[i]) > len(ordered[k]) })
	for _, d := range ordered {
		_ = root.Remove(d)
	}
}

// syncParents fsyncs every directory from the files' parents up to the root,
// deepest first (best effort; not on Windows).
func syncParents(root *os.Root, files []string) {
	dirs := map[string]struct{}{".": {}}
	for _, f := range files {
		for d := path.Dir(f); d != "." && d != "/"; d = path.Dir(d) {
			dirs[d] = struct{}{}
		}
	}
	ordered := make([]string, 0, len(dirs))
	for d := range dirs {
		ordered = append(ordered, d)
	}
	sort.Slice(ordered, func(i, k int) bool {
		di, dk := strings.Count(ordered[i], "/"), strings.Count(ordered[k], "/")
		if ordered[i] == "." {
			di = -1
		}
		if ordered[k] == "." {
			dk = -1
		}
		if di != dk {
			return di > dk
		}
		return ordered[i] < ordered[k]
	})
	for _, d := range ordered {
		syncDir(root, d)
	}
}

// syncDir makes renames into dir durable where directories can be fsynced
// (best effort; not on Windows).
func syncDir(root *os.Root, dir string) {
	if d, err := root.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

// discardStaging removes a job's staging directory in root. When it holds an
// install intent, the job stopped somewhere between its first rename and its
// manifest: the layout files the intent describes (same size and SHA-256)
// are this job's partial install and are removed first, in the background
// and under the install lock, unless a manifest claims them. Nothing that
// does not match is ever removed. After Close started nothing is spawned; the
// next start's sweep finds the staging again.
func (s *Server) discardStaging(root *os.Root, jobID string) {
	if !validID(jobID) || root == nil {
		return
	}
	if fi, err := root.Lstat(stagingDirName + "/" + jobID); err != nil || !fi.IsDir() {
		return // absent, or not ours to follow (a symlink)
	}
	if _, err := root.Lstat(stagingDirName + "/" + jobID + "/" + intentFileName); err != nil {
		removeStagingDir(root, jobID)
		return
	}
	s.mu.Lock()
	if s.closing.Load() {
		s.mu.Unlock()
		return
	}
	s.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
		var done bool
		s.installLocked(func() { done = s.undoIntent(root, jobID) })
		if done {
			removeStagingDir(root, jobID)
		}
	}()
}

// claimedPaths returns every file path (root-relative, lower-cased, as the
// volume may be case-insensitive) that a manifest in root lists. ok is false
// when any manifest cannot be read or validated: its files are unknown, so
// nothing may be treated as unclaimed.
func claimedPaths(root *os.Root) (map[string]struct{}, bool) {
	d, err := root.Open(catalogDirName)
	if err != nil {
		return nil, false
	}
	names, err := d.Readdirnames(-1)
	_ = d.Close()
	if err != nil {
		return nil, false
	}
	claimed := map[string]struct{}{}
	for _, n := range names {
		id, isManifest := strings.CutSuffix(n, ".json")
		if !isManifest {
			continue // temp files of an atomic write
		}
		e, ok, err := readCatalogEntry(root, id)
		if err != nil || !ok {
			return nil, false
		}
		_, rels, valid := e.fileRels()
		if !valid {
			return nil, false
		}
		for _, r := range rels {
			claimed[strings.ToLower(r)] = struct{}{}
		}
	}
	return claimed, true
}

// undoIntent removes the layout files a staging directory's intent moved
// into place. It reports false when the staging must stay for a later retry:
// Close aborted it, or a manifest was unreadable so the claimed files are
// unknown.
// Runs under installLocked.
func (s *Server) undoIntent(root *os.Root, jobID string) bool {
	plan, ok := s.readUndoIntent(root, jobID)
	if !ok {
		return true
	}
	claimed, ok := claimedPaths(root)
	if !ok {
		// Which files other packages claim is unknown: keep the layout and
		// the staging with its intent, so a later sweep retries the undo.
		if _, warned := s.undoWarned.LoadOrStore(jobID, struct{}{}); !warned {
			slog.Warn("storage: a package manifest is unreadable; keeping a partial install and its staging until it reads again", "job", jobID)
		}
		return false
	}
	s.undoWarned.Delete(jobID)
	for _, d := range plan.dests {
		if _, ok := claimed[strings.ToLower(d)]; ok {
			return true
		}
	}
	for i, f := range plan.in.Files {
		if !s.undoIntentFile(root, jobID, plan.dests[i], f) {
			return false
		}
	}
	removeEmptyDirs(root, plan.pkgDir, plan.dests)
	return true
}

// undoPlan is a staging intent that undoIntent may act on: the intent, its
// package directory and its files' layout paths.
type undoPlan struct {
	in     installIntent
	pkgDir string
	dests  []string
}

// readUndoIntent reads and checks jobID's staging intent. It reports false
// when there is nothing to undo: no readable, well-formed intent for this
// root, a manifest for the package exists (or is unreadable), or a file entry
// is invalid.
func (s *Server) readUndoIntent(root *os.Root, jobID string) (undoPlan, bool) {
	raw, err := root.ReadFile(stagingDirName + "/" + jobID + "/" + intentFileName)
	if err != nil {
		return undoPlan{}, false
	}
	var in installIntent
	if json.Unmarshal(raw, &in) != nil || !validID(in.PackageID) {
		return undoPlan{}, false
	}
	rootName, pkgDir, err := packageDir(in.Kind, in.Category, in.Name, in.Version)
	if err != nil || s.rootByName(rootName) != root {
		return undoPlan{}, false
	}
	// A manifest for the package (the install completed) or any manifest
	// listing one of the files keeps the layout as it is.
	if _, ok, err := readCatalogEntry(root, in.PackageID); err != nil || ok {
		return undoPlan{}, false
	}
	dests := make([]string, 0, len(in.Files))
	for _, f := range in.Files {
		if !pkgfmt.ValidRelPath(f.RelPath) || !pkgfmt.ValidSHA256(f.SHA256) {
			return undoPlan{}, false
		}
		dests = append(dests, path.Join(pkgDir, f.RelPath))
	}
	return undoPlan{in: in, pkgDir: pkgDir, dests: dests}, true
}

// undoIntentFile removes dest when it is a regular file holding exactly the
// intent's bytes for f. It reports false when Close aborted the hashing.
func (s *Server) undoIntentFile(root *os.Root, jobID, dest string, f intentFile) bool {
	fi, err := root.Lstat(dest)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() != f.Size {
		return true
	}
	sum, err := hashFile(s.ctx, root, dest, sha256.New())
	if s.ctx.Err() != nil {
		return false
	}
	if err == nil && sum == f.SHA256 {
		if err := root.Remove(dest); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("storage: removing a partial install failed", "job", jobID, "error", err)
		}
	}
	return true
}
