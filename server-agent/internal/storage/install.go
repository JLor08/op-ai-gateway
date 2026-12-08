// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path"
	"sort"
)

// intentFileName is the install intent inside a job's staging directory.
const intentFileName = "intent.json"

// installIntent is written into staging, durably, right before an install
// starts moving files into the layout. If the agent stops between the first
// rename and the manifest, a restart finds it and completes the install
// (adopting destinations whose size and SHA-256 match) instead of asking for
// the bytes again and then refusing its own files as an occupied path.
type installIntent struct {
	PackageID     string          `json:"package_id"`
	Files         []intentFile    `json:"files"`
	Entries       json.RawMessage `json:"entries,omitempty"`
	UnpackedBytes int64           `json:"unpacked_bytes,omitempty"`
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
}

// errSimulatedCrash is returned by install when testHooks.crashAfterRename
// fired; finalize then leaves everything as a crash would.
var errSimulatedCrash = &uploadFailure{code: "test.simulated_crash"}

// installLocked runs fn while holding the server-wide install lock. Every
// move of files into the storage layout (uploads here, Hugging Face imports
// later) runs under it, from its destination checks through its manifest
// write, so two installs can never claim the same path.
func (s *Server) installLocked(fn func()) {
	s.installMu.Lock()
	defer s.installMu.Unlock()
	fn()
}

// finalize inspects a binary archive, then installs the package (or completes
// an interrupted install from its intent). It runs as a session operation
// (begin was called) and never holds u.mu across file operations.
func (s *Server) finalize(u *uploadSession) {
	defer s.wg.Done()
	defer u.end()
	var listing *pkgfmt.Listing
	if u.intent == nil && u.spec.Kind == pkgfmt.KindBinary {
		l, err := s.inspectStaged(u)
		if s.isClosing() || u.isGone() {
			// Shutdown or the job leaving aborted the inspection; after a
			// shutdown a restart finalizes again from staging.
			return
		}
		if err != nil {
			u.mu.Lock()
			var ae *pkgfmt.ArchiveError
			if errors.As(err, &ae) {
				u.failLocked(ae.Code, "archive refused: "+ae.Code)
			} else {
				slog.Warn("storage: archive inspection failed", "job", u.jobID, "error", err)
				u.failLocked(errUploadIOFailed, "archive could not be read")
			}
			u.mu.Unlock()
			s.space.Release(u.jobID)
			return
		}
		listing = &l
	}
	u.mu.Lock()
	if u.gone || u.state != uploadFinalizing {
		u.mu.Unlock()
		return
	}
	u.state = uploadInstalling
	u.mu.Unlock()

	var (
		res *transfer.JobResult
		f   *uploadFailure
	)
	s.installLocked(func() {
		if u.intent != nil {
			res, f = s.recoverInstall(u)
		} else {
			res, f = s.install(u, listing)
		}
	})
	if f == errSimulatedCrash {
		return
	}
	u.mu.Lock()
	if f != nil {
		u.failLocked(f.code, f.msg)
	} else {
		u.state, u.result, u.current = uploadDone, res, ""
		u.drop = true // only checkpoint files and the intent are left in staging
	}
	u.mu.Unlock()
	s.space.Release(u.jobID)
	if f == nil {
		s.rescan()
	}
}

func (s *Server) inspectStaged(u *uploadSession) (pkgfmt.Listing, error) {
	f, err := u.root.Open(u.files[0].staged)
	if err != nil {
		return pkgfmt.Listing{}, err
	}
	u.mu.Lock()
	u.inspecting = f
	u.mu.Unlock()
	if s.isClosing() {
		_ = f.Close()
		return pkgfmt.Listing{}, errors.New("storage: closing")
	}
	l, err := pkgfmt.InspectFile(f, u.spec.ArchiveFormat, pkgfmt.DefaultLimits)
	u.mu.Lock()
	u.inspecting = nil
	u.mu.Unlock()
	_ = f.Close()
	return l, err
}

// abortInspection closes a running inspection's file (Close, or the job
// leaving the document), which makes the inspection fail at once.
func (u *uploadSession) abortInspection() {
	u.mu.Lock()
	f := u.inspecting
	u.mu.Unlock()
	if f != nil {
		_ = f.Close()
	}
}

func (u *uploadSession) dests() []string {
	d := make([]string, len(u.files))
	for i, f := range u.files {
		d[i] = path.Join(u.pkgDir, f.rel)
	}
	return d
}

func (u *uploadSession) intentPath() string { return u.staging + "/" + intentFileName }

// destinationFree checks that the package's place in the layout is free: a
// model owns its whole <category>/<name> directory (an existing empty one is
// accepted); every destination file must be absent. Anything else, including
// an unexpected lookup error, is refused as an occupied path.
func (s *Server) destinationFree(u *uploadSession) *uploadFailure {
	exists := &uploadFailure{errPackagePathExists, "the package's place in the storage layout is taken"}
	if u.spec.Kind == pkgfmt.KindModel {
		fi, err := u.root.Lstat(u.pkgDir)
		switch {
		case err == nil:
			if !fi.IsDir() || !dirEmpty(u.root, u.pkgDir) {
				return exists
			}
		case !errors.Is(err, os.ErrNotExist):
			return exists
		}
	}
	for _, d := range u.dests() {
		if _, err := u.root.Lstat(d); !errors.Is(err, os.ErrNotExist) {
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

// install writes the intent, moves every staged file to its place and writes
// the manifest; on a failure it moves back what it moved and drops the
// intent. Runs under installLocked.
func (s *Server) install(u *uploadSession, listing *pkgfmt.Listing) (*transfer.JobResult, *uploadFailure) {
	ioFail := &uploadFailure{errUploadIOFailed, "the package could not be moved into place"}
	if u.isGone() {
		return nil, &uploadFailure{errUploadIOFailed, "the job left the document"}
	}
	root := u.root
	if _, ok, err := readCatalogEntry(root, u.spec.ID); err != nil || ok {
		return nil, &uploadFailure{errPackagePathExists, "a package with this id is installed"}
	}
	if f := s.destinationFree(u); f != nil {
		return nil, f
	}
	if h := s.opts.hooks.afterDestCheck; h != nil {
		h(u.jobID)
	}
	in := &installIntent{PackageID: u.spec.ID}
	for _, f := range u.files {
		in.Files = append(in.Files, intentFile{RelPath: f.rel, Size: f.size, SHA256: f.sum})
	}
	if listing != nil {
		raw, err := json.Marshal(listing.Entries)
		if err != nil {
			return nil, ioFail
		}
		in.Entries, in.UnpackedBytes = raw, listing.UnpackedBytes
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return nil, ioFail
	}
	if err := writeFileAtomic(root, u.staging, intentFileName, raw); err != nil {
		slog.Warn("storage: writing an install intent failed", "job", u.jobID, "error", err)
		return nil, ioFail
	}
	dests := u.dests()
	var moved []int
	rollback := func() {
		for _, i := range moved {
			_ = root.Rename(dests[i], u.files[i].staged)
		}
		removeEmptyDirs(root, u.pkgDir, dests)
		_ = root.Remove(u.intentPath())
	}
	for i, f := range u.files {
		if err := root.MkdirAll(path.Dir(dests[i]), 0o755); err != nil {
			rollback()
			return nil, ioFail
		}
		if err := root.Rename(f.staged, dests[i]); err != nil {
			slog.Warn("storage: moving an upload into place failed", "job", u.jobID, "error", err)
			rollback()
			return nil, ioFail
		}
		moved = append(moved, i)
		if h := s.opts.hooks.crashAfterRename; h != nil && h(u.jobID, i) {
			return nil, errSimulatedCrash
		}
	}
	res, f := s.writeInstalledManifest(u, dests, in)
	if f != nil {
		rollback()
		return nil, f
	}
	return res, nil
}

// loadIntent reads the session's install intent, if any. One that does not
// describe exactly this session fails it.
func (s *Server) loadIntent(u *uploadSession) (*installIntent, *uploadFailure) {
	bad := &uploadFailure{errUploadIOFailed, "the install intent in staging does not match the session"}
	raw, err := u.root.ReadFile(u.intentPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, &uploadFailure{errUploadIOFailed, "the install intent in staging is unreadable"}
	}
	var in installIntent
	if json.Unmarshal(raw, &in) != nil || in.PackageID != u.spec.ID || len(in.Files) != len(u.files) {
		return nil, bad
	}
	for i, f := range u.files {
		fi := in.Files[i]
		if fi.RelPath != f.rel || fi.Size != f.size || !validHexSHA256(fi.SHA256) || (f.expected != "" && fi.SHA256 != f.expected) {
			return nil, bad
		}
	}
	return &in, nil
}

// recoverInstall completes an install interrupted after its intent was
// written: every destination either already holds the intended bytes (size
// and SHA-256) and is adopted, or is absent while its staged file is intact
// and is moved now. Anything else fails the job. Nothing moves until every
// file was checked. Runs under installLocked.
func (s *Server) recoverInstall(u *uploadSession) (*transfer.JobResult, *uploadFailure) {
	ioFail := &uploadFailure{errUploadIOFailed, "the interrupted install could not be completed"}
	mismatch := &uploadFailure{errPackagePathExists, "the package's place holds files that do not match the interrupted install"}
	if res, f := s.matchingManifest(u); f != nil || res != nil {
		return res, f // the manifest was written before the stop
	}
	root, in, dests := u.root, u.intent, u.dests()
	move := make([]bool, len(dests))
	for i, f := range u.files {
		want := in.Files[i].SHA256
		fi, err := root.Lstat(dests[i])
		switch {
		case err == nil:
			if !fi.Mode().IsRegular() || fi.Size() != f.size {
				return nil, mismatch
			}
			if sum, err := hashFile(root, dests[i]); err != nil {
				return nil, ioFail
			} else if sum != want {
				return nil, mismatch
			}
		case errors.Is(err, os.ErrNotExist):
			sfi, err := root.Lstat(f.staged)
			if err != nil || !sfi.Mode().IsRegular() || sfi.Size() != f.size {
				return nil, &uploadFailure{errUploadIOFailed, "staged data of the interrupted install is missing"}
			}
			if sum, err := hashFile(root, f.staged); err != nil || sum != want {
				return nil, &uploadFailure{errUploadIOFailed, "staged data of the interrupted install is damaged"}
			}
			move[i] = true
		default:
			return nil, ioFail
		}
	}
	for i, f := range u.files {
		if !move[i] {
			continue
		}
		if err := root.MkdirAll(path.Dir(dests[i]), 0o755); err != nil {
			return nil, ioFail
		}
		if err := root.Rename(f.staged, dests[i]); err != nil {
			return nil, ioFail
		}
	}
	return s.writeInstalledManifest(u, dests, in)
}

// writeInstalledManifest records the installed files (size, SHA-256, mtime)
// in the package's manifest and builds the job result.
func (s *Server) writeInstalledManifest(u *uploadSession, dests []string, in *installIntent) (*transfer.JobResult, *uploadFailure) {
	ioFail := &uploadFailure{errUploadIOFailed, "the package manifest could not be written"}
	e := catalogEntry{ID: u.spec.ID, Kind: u.spec.Kind, Category: u.spec.Category, Name: u.spec.Name, Version: u.spec.Version, ArchiveFormat: u.spec.ArchiveFormat, Entries: in.Entries, UnpackedBytes: in.UnpackedBytes}
	res := &transfer.JobResult{Entries: in.Entries, UnpackedBytes: in.UnpackedBytes}
	for i, f := range in.Files {
		fi, err := u.root.Lstat(dests[i])
		if err != nil || !fi.Mode().IsRegular() || fi.Size() != f.Size {
			return nil, ioFail
		}
		e.Files = append(e.Files, catalogFile{RelPath: f.RelPath, Size: f.Size, SHA256: f.SHA256, MTimeNS: fi.ModTime().UnixNano()})
		res.Files = append(res.Files, transfer.FileSpec{RelPath: f.RelPath, Size: f.Size, SHA256: f.SHA256})
	}
	syncDir(u.root, u.pkgDir)
	if err := writeCatalogEntry(u.root, e); err != nil {
		slog.Warn("storage: writing an upload's manifest failed", "job", u.jobID, "error", err)
		return nil, ioFail
	}
	return res, nil
}

func hashFile(root *os.Root, rel string) (string, error) {
	f, err := root.Open(rel)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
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

// syncDir makes renames into dir durable where directories can be fsynced
// (best effort; not on Windows).
func syncDir(root *os.Root, dir string) {
	if d, err := root.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}
