// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"io"
	"log/slog"
	"net/http"
	"op-ai-server-agent/internal/diskspace"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/resumable"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
)

// UploadChunkBytes is the largest body one PUT may carry (the gateway's
// StorageUploadChunkBytes).
const UploadChunkBytes = 8 << 20

// Upload session limits, mirroring the gateway's CreateStorageUpload checks.
const (
	maxUploadFiles    = 64
	maxUploadFileSize = int64(1) << 40
)

// Error codes of the upload API and of upload job reports. The gateway relays
// the API codes verbatim (R9).
const (
	errUploadSessionUnknown = "upload.session_unknown"
	errUploadUnauthorized   = "upload.unauthorized"
	errUploadOffsetMismatch = "upload.offset_mismatch"
	errUploadChunkTooLarge  = "upload.chunk_too_large"
	errUploadSizeExceeded   = "upload.size_exceeded"
	errUploadNoSpace        = "upload.no_space"
	errUploadHashMismatch   = "upload.hash_mismatch"
	errUploadInvalidRequest = "upload.invalid_request"
	errUploadSessionFailed  = "upload.session_failed"
	errUploadInvalidSession = "upload.invalid_session"
	errUploadIOFailed       = "upload.io_failed"
	errPackagePathExists    = "storage.package_path_exists"
	errDirNotConfigured     = "storage.dir_not_configured"
)

// Upload session states as the status endpoint reports them.
const (
	uploadReceiving  = "receiving"
	uploadFinalizing = "finalizing"
	uploadDone       = "done"
	uploadFailed     = "failed"
)

// stagedSuffix is appended to every staged data file. resumable keeps its
// checkpoint at <data>.state, so without a suffix a package holding both "x"
// and "x.state" would collide in staging; with it, data names end in ".part"
// and state names in ".part.state", which can never be equal.
const stagedSuffix = ".part"

// uploadSession is one upload job of the document. Fields below mu are guarded
// by it; a file's progress fields are written only while holding both the
// file's slot and mu, so either is enough to read them.
type uploadSession struct {
	jobID    string
	spec     transfer.PackageSpec
	secret   [sha256.Size]byte
	root     *os.Root
	rootDir  string // the storage directory, for space reservations
	pkgDir   string // package directory inside root
	staging  string // .staging/<job>
	files    []*uploadFile
	validJob bool // jobID passed ValidID, so its staging may be touched

	mu         sync.Mutex
	state      string
	errCode    string
	errMsg     string
	result     *transfer.JobResult
	current    string // rel_path of the last accepted chunk
	gone       bool   // left the document: no new operation may start
	drop       bool   // staging is to be removed once no operation runs
	removed    bool   // staging was removed
	active     int    // operations in flight (PUTs, finalize)
	inspecting *os.File
}

type uploadFile struct {
	slot     chan struct{} // capacity 1: serializes PUTs to this file
	rel      string
	staged   string // root-relative staging path
	size     int64
	expected string

	received int64
	complete bool
	sum      string
	last     chunkRecord
}

// chunkRecord is the last chunk accepted for a file, so an exact re-send (a
// lost response) is answered without writing.
type chunkRecord struct {
	offset int64
	n      int64
	sum    [sha256.Size]byte
}

// uploadFailure is a job-level failure decided while setting a session up.
type uploadFailure struct{ code, msg string }

func (s *Server) rootFor(name string) (*os.Root, string) {
	if name == rootBinaries {
		return s.bin, s.opts.BinariesDir
	}
	return s.mod, s.opts.ModelsDir
}

// newUploadSession validates spec and restores or creates its staging. It
// returns a session in state receiving, finalizing (every file already
// complete), done (a matching manifest exists: a finalize that completed
// before a restart) or failed.
func (s *Server) newUploadSession(spec transfer.UploadSession) *uploadSession {
	u := &uploadSession{jobID: spec.JobID, spec: spec.Package, state: uploadReceiving, validJob: validID(spec.JobID)}
	if f := s.validateUpload(u, spec); f != nil {
		u.state, u.errCode, u.errMsg = uploadFailed, f.code, f.msg
		return u
	}
	if done, f := s.matchingManifest(u); f != nil {
		u.state, u.errCode, u.errMsg = uploadFailed, f.code, f.msg
		return u
	} else if done != nil {
		u.state, u.result = uploadDone, done
		return u
	}
	if f := s.restoreStaging(u); f != nil {
		s.failSetup(u, f)
		return u
	}
	var remaining int64
	for _, f := range u.files {
		remaining += f.size - f.received
	}
	if err := s.space.Reserve(u.jobID, u.rootDir, remaining); err != nil {
		msg := "not enough free space for the upload"
		if errors.Is(err, diskspace.ErrSpaceUnknown) {
			msg = "free space could not be determined; refusing the upload (fail closed)"
		} else if !errors.Is(err, diskspace.ErrInsufficientSpace) {
			msg = "free space check failed; refusing the upload (fail closed)"
		}
		s.failSetup(u, &uploadFailure{errUploadNoSpace, msg})
		return u
	}
	for _, f := range u.files {
		if f.complete && f.expected != "" && f.sum != f.expected {
			s.failSetup(u, &uploadFailure{errUploadHashMismatch, "file content does not match its expected SHA-256"})
			return u
		}
	}
	if u.allComplete() {
		u.state = uploadFinalizing
	}
	return u
}

// failSetup fails a session whose staging may already exist and removes it.
func (s *Server) failSetup(u *uploadSession, f *uploadFailure) {
	u.state, u.errCode, u.errMsg = uploadFailed, f.code, f.msg
	s.space.Release(u.jobID)
	if u.validJob {
		removeStagingDir(u.root, u.jobID)
	}
	u.removed = true
}

func (s *Server) validateUpload(u *uploadSession, spec transfer.UploadSession) *uploadFailure {
	invalid := func(msg string) *uploadFailure { return &uploadFailure{errUploadInvalidSession, msg} }
	if !u.validJob {
		return invalid("invalid job id")
	}
	raw, err := hex.DecodeString(spec.SecretSHA256)
	if err != nil || len(raw) != sha256.Size {
		return invalid("invalid session secret hash")
	}
	copy(u.secret[:], raw)
	p := spec.Package
	if !validID(p.ID) {
		return invalid("invalid package id")
	}
	rootName, pkgDir, err := packageDir(p.Kind, p.Category, p.Name, p.Version)
	if err != nil {
		return invalid("invalid package coordinates")
	}
	root, dir := s.rootFor(rootName)
	if root == nil {
		return &uploadFailure{errDirNotConfigured, "no storage directory is configured for this package kind"}
	}
	u.root, u.rootDir, u.pkgDir = root, dir, pkgDir
	u.staging = stagingDirName + "/" + u.jobID
	if len(p.Files) == 0 || len(p.Files) > maxUploadFiles {
		return invalid("invalid number of files")
	}
	if p.Kind == pkgfmt.KindBinary {
		fn, err := archiveFileName(p.Version, p.ArchiveFormat)
		if err != nil {
			return invalid("invalid archive format")
		}
		if len(p.Files) != 1 || p.Files[0].RelPath != fn {
			return invalid("a binary package is exactly its archive file")
		}
	} else {
		// A model is never an archive; whatever the document says is not used.
		u.spec.ArchiveFormat = ""
	}
	known := map[string]struct{}{}
	for _, f := range p.Files {
		known[f.RelPath] = struct{}{}
	}
	for rel, h := range spec.ExpectedSHA256 {
		if _, ok := known[rel]; !ok || !validHexSHA256(h) {
			return invalid("invalid expected SHA-256")
		}
	}
	files := map[string]struct{}{}
	for _, f := range p.Files {
		if !pkgfmt.ValidRelPath(f.RelPath) {
			return invalid("invalid file path")
		}
		if f.Size <= 0 || f.Size > maxUploadFileSize {
			return invalid("invalid file size")
		}
		low := strings.ToLower(f.RelPath)
		if _, dup := files[low]; dup {
			return invalid("duplicate file path")
		}
		files[low] = struct{}{}
	}
	// A file may not also be a directory of another file (case-insensitive,
	// as the layout may live on a case-insensitive filesystem).
	for low := range files {
		for d := path.Dir(low); d != "."; d = path.Dir(d) {
			if _, clash := files[d]; clash {
				return invalid("a file path is also a directory")
			}
		}
	}
	for _, f := range p.Files {
		u.files = append(u.files, &uploadFile{
			slot:     make(chan struct{}, 1),
			rel:      f.RelPath,
			staged:   u.staging + "/files/" + f.RelPath + stagedSuffix,
			size:     f.Size,
			expected: spec.ExpectedSHA256[f.RelPath],
		})
	}
	return nil
}

func validHexSHA256(h string) bool {
	if h == "" {
		return true
	}
	if len(h) != 2*sha256.Size {
		return false
	}
	for i := 0; i < len(h); i++ {
		if c := h[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// matchingManifest handles a manifest already present for the package id: one
// that describes exactly this upload means a finalize completed before a
// restart (done); any other is a conflict.
func (s *Server) matchingManifest(u *uploadSession) (*transfer.JobResult, *uploadFailure) {
	e, ok, err := readCatalogEntry(u.root, u.spec.ID)
	if err != nil {
		return nil, &uploadFailure{errPackagePathExists, "an unreadable manifest exists for this package"}
	}
	if !ok {
		return nil, nil
	}
	conflict := &uploadFailure{errPackagePathExists, "a different package with this id is installed"}
	p := u.spec
	if e.Kind != p.Kind || e.Category != p.Category || e.Name != p.Name || e.Version != p.Version || e.ArchiveFormat != p.ArchiveFormat || len(e.Files) != len(u.files) {
		return nil, conflict
	}
	res := &transfer.JobResult{Entries: e.Entries, UnpackedBytes: e.UnpackedBytes}
	for i, f := range u.files {
		mf := e.Files[i]
		if mf.RelPath != f.rel || mf.Size != f.size || (f.expected != "" && mf.SHA256 != f.expected) {
			return nil, conflict
		}
		res.Files = append(res.Files, transfer.FileSpec{RelPath: mf.RelPath, Size: mf.Size, SHA256: mf.SHA256})
	}
	return res, nil
}

// restoreStaging creates the staging directories and reads every file's
// checkpoint (resumable.OpenIn truncates to it). A complete file gets its sum.
func (s *Server) restoreStaging(u *uploadSession) *uploadFailure {
	ioFail := &uploadFailure{errUploadIOFailed, "staging could not be prepared"}
	for _, f := range u.files {
		if err := u.root.MkdirAll(path.Dir(f.staged), 0o700); err != nil {
			slog.Warn("storage: upload staging failed", "job", u.jobID, "error", err)
			return ioFail
		}
		rf, err := resumable.OpenIn(u.root, f.staged)
		if err != nil {
			slog.Warn("storage: upload staging failed", "job", u.jobID, "error", err)
			return ioFail
		}
		if rf.Offset() > f.size {
			// Never checkpointed by us: start the file over.
			_ = rf.Close()
			if err := resumable.RemoveIn(u.root, f.staged); err != nil {
				return ioFail
			}
			if rf, err = resumable.OpenIn(u.root, f.staged); err != nil {
				return ioFail
			}
		}
		f.received = rf.Offset()
		if f.received == f.size {
			f.complete, f.sum = true, rf.Sum()
		}
		_ = rf.Close()
	}
	return nil
}

func (u *uploadSession) allComplete() bool {
	for _, f := range u.files {
		if !f.complete {
			return false
		}
	}
	return true
}

// begin registers an operation; false once the session left the document.
func (u *uploadSession) begin() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.gone {
		return false
	}
	u.active++
	return true
}

// end finishes an operation and removes the staging when it is due and this
// was the last operation, so no write can recreate a removed staging.
func (u *uploadSession) end() {
	u.mu.Lock()
	u.active--
	rm := u.dropDueLocked()
	u.mu.Unlock()
	if rm {
		removeStagingDir(u.root, u.jobID)
	}
}

func (u *uploadSession) dropDueLocked() bool {
	if u.drop && !u.removed && u.active == 0 && u.validJob && u.root != nil {
		u.removed = true
		return true
	}
	return false
}

// leave marks the session as gone from the document and drops its staging
// as soon as nothing runs on it.
func (u *uploadSession) leave() {
	u.mu.Lock()
	u.gone, u.drop = true, true
	rm := u.dropDueLocked()
	u.mu.Unlock()
	if rm {
		removeStagingDir(u.root, u.jobID)
	}
}

// failLocked fails the session; the staging goes once no operation runs.
func (u *uploadSession) failLocked(code, msg string) {
	if u.state == uploadFailed || u.state == uploadDone {
		return
	}
	u.state, u.errCode, u.errMsg = uploadFailed, code, msg
	u.drop = true
}

// authorized compares the bearer token's SHA-256 with the session's secret
// hash in constant time.
func (u *uploadSession) authorized(header string) bool {
	scheme, token, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return false
	}
	sum := sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(sum[:], u.secret[:]) == 1
}

// uploadStatus is the GET /v1/uploads/{job} answer.
type uploadStatus struct {
	Files     []uploadFileStatus `json:"files"`
	State     string             `json:"state"`
	ErrorCode string             `json:"error_code,omitempty"`
}

type uploadFileStatus struct {
	RelPath       string `json:"rel_path"`
	ReceivedBytes int64  `json:"received_bytes"`
	Complete      bool   `json:"complete"`
}

func (u *uploadSession) status() uploadStatus {
	u.mu.Lock()
	defer u.mu.Unlock()
	st := uploadStatus{Files: make([]uploadFileStatus, 0, len(u.files)), State: u.state, ErrorCode: u.errCode}
	for _, f := range u.files {
		st.Files = append(st.Files, uploadFileStatus{RelPath: f.rel, ReceivedBytes: f.received, Complete: f.complete})
	}
	return st
}

func (u *uploadSession) report() transfer.JobReport {
	u.mu.Lock()
	defer u.mu.Unlock()
	r := transfer.JobReport{JobID: u.jobID, CurrentFile: u.current}
	for _, f := range u.files {
		r.BytesDone += f.received
		r.BytesTotal += f.size
	}
	switch u.state {
	case uploadReceiving:
		r.Phase = transfer.PhaseTransferring
	case uploadFinalizing:
		r.Phase = transfer.PhaseVerifying
	case uploadDone:
		// A session restored as done from its manifest has no progress of its
		// own; the result carries the sizes.
		r.Phase, r.Result, r.CurrentFile = transfer.PhaseDone, u.result, ""
		r.BytesDone, r.BytesTotal = 0, 0
		for _, f := range u.result.Files {
			r.BytesDone += f.Size
			r.BytesTotal += f.Size
		}
	default:
		r.Phase, r.ErrorCode, r.ErrorMessage, r.CurrentFile = transfer.PhaseFailed, u.errCode, u.errMsg, ""
	}
	return r
}

// chunkResult is a PUT's answer.
type chunkResult struct {
	status   int
	code     string
	received int64
	complete bool
	jobCode  string
}

// putChunk applies one PUT to file index i. The caller holds the file's slot
// and an operation on the session; body is already capped at
// UploadChunkBytes. clen is the request's Content-Length (-1 when unknown).
func (s *Server) putChunk(u *uploadSession, f *uploadFile, offset int64, body io.Reader, clen int64) (chunkResult, bool) {
	ok := func() chunkResult { return chunkResult{status: 200, received: f.received, complete: f.complete} }
	errRes := func(status int, code string) chunkResult {
		return chunkResult{status: status, code: code, received: f.received, complete: f.complete}
	}
	u.mu.Lock()
	state, jobCode := u.state, u.errCode
	u.mu.Unlock()
	if state == uploadFailed {
		r := errRes(409, errUploadSessionFailed)
		r.jobCode = jobCode
		return r, false
	}

	if offset != f.received {
		// An exact re-send of the last accepted chunk is a no-op.
		if f.last.n > 0 && offset == f.last.offset && (clen < 0 || clen == f.last.n) {
			n, sum, err := hashBody(body)
			if err != nil {
				return bodyError(err, f), false
			}
			if n == f.last.n && sum == f.last.sum {
				return ok(), false
			}
		}
		return errRes(409, errUploadOffsetMismatch), false
	}
	remaining := f.size - f.received
	if clen > remaining {
		return errRes(409, errUploadSizeExceeded), false
	}
	if clen == 0 {
		return ok(), false
	}
	if f.complete {
		// offset == size with a body of unknown length: anything is too much.
		n, _, err := hashBody(io.LimitReader(body, 1))
		if err != nil {
			return bodyError(err, f), false
		}
		if n > 0 {
			return errRes(409, errUploadSizeExceeded), false
		}
		return ok(), false
	}

	rf, err := resumable.OpenIn(u.root, f.staged)
	if err != nil {
		slog.Warn("storage: upload file open failed", "job", u.jobID, "error", err)
		return errRes(500, errUploadIOFailed), false
	}
	defer rf.Close()
	if rf.Offset() != f.received {
		// The checkpoint on disk disagrees (changed underneath): resync.
		u.mu.Lock()
		f.received, f.last = rf.Offset(), chunkRecord{}
		u.mu.Unlock()
		return errRes(409, errUploadOffsetMismatch), false
	}
	h := sha256.New()
	n, err := io.Copy(&teeWriter{w: rf, h: h}, io.LimitReader(body, remaining+1))
	if err != nil {
		var we *writeError
		if errors.As(err, &we) {
			if isNoSpace(we.err) {
				return errRes(507, errUploadNoSpace), false
			}
			slog.Warn("storage: upload write failed", "job", u.jobID, "error", we.err)
			return errRes(500, errUploadIOFailed), false
		}
		// Not checkpointed: the next OpenIn truncates the partial bytes.
		return bodyError(err, f), false
	}
	if n > remaining {
		return errRes(409, errUploadSizeExceeded), false
	}
	if n == 0 {
		return ok(), false
	}
	if err := rf.Checkpoint(); err != nil {
		if isNoSpace(err) {
			return errRes(507, errUploadNoSpace), false
		}
		slog.Warn("storage: upload checkpoint failed", "job", u.jobID, "error", err)
		return errRes(500, errUploadIOFailed), false
	}
	var rec chunkRecord
	rec.offset, rec.n = offset, n
	copy(rec.sum[:], h.Sum(nil))

	u.mu.Lock()
	defer u.mu.Unlock()
	f.received += n
	f.last = rec
	u.current = f.rel
	s.space.Update(u.jobID, u.remainingLocked())
	if f.received < f.size {
		return ok(), false
	}
	sum := rf.Sum()
	if f.expected != "" && sum != f.expected {
		u.failLocked(errUploadHashMismatch, "file content does not match its expected SHA-256")
		s.space.Release(u.jobID)
		r := errRes(409, errUploadHashMismatch)
		r.jobCode = errUploadHashMismatch
		return r, false
	}
	f.complete, f.sum = true, sum
	if u.state == uploadReceiving && u.allComplete() {
		u.state = uploadFinalizing
		return ok(), true
	}
	return ok(), false
}

func (u *uploadSession) remainingLocked() int64 {
	var r int64
	for _, f := range u.files {
		r += f.size - f.received
	}
	return r
}

// teeWriter writes to the file first and hashes exactly what was written;
// a write failure is wrapped so it is told apart from a body read failure.
type teeWriter struct {
	w io.Writer
	h hash.Hash
}

type writeError struct{ err error }

func (e *writeError) Error() string { return e.err.Error() }

func (t *teeWriter) Write(p []byte) (int, error) {
	n, err := t.w.Write(p)
	t.h.Write(p[:n])
	if err != nil {
		return n, &writeError{err}
	}
	return n, nil
}

func hashBody(r io.Reader) (int64, [sha256.Size]byte, error) {
	h := sha256.New()
	n, err := io.Copy(h, r)
	var sum [sha256.Size]byte
	copy(sum[:], h.Sum(nil))
	return n, sum, err
}

func bodyError(err error, f *uploadFile) chunkResult {
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		return chunkResult{status: 413, code: errUploadChunkTooLarge, received: f.received, complete: f.complete}
	}
	return chunkResult{status: 400, code: errUploadInvalidRequest, received: f.received, complete: f.complete}
}

// isNoSpace reports a full volume (ENOSPC; ERROR_DISK_FULL or
// ERROR_HANDLE_DISK_FULL on Windows).
func isNoSpace(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	if errno == syscall.ENOSPC {
		return true
	}
	return runtime.GOOS == "windows" && (errno == 112 || errno == 39)
}

// finalize inspects a binary archive, moves the files into the layout and
// writes the manifest. It runs as a session operation (begin was called).
func (s *Server) finalize(u *uploadSession) {
	defer s.wg.Done()
	defer u.end()
	var listing *pkgfmt.Listing
	if u.spec.Kind == pkgfmt.KindBinary {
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
	res, f := s.install(u, listing)
	if f != nil {
		u.failLocked(f.code, f.msg)
	} else {
		u.state, u.result, u.current = uploadDone, res, ""
		u.drop = true // only checkpoint files are left in staging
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

func (u *uploadSession) isGone() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.gone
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

// install moves every staged file to its place in the layout and writes the
// manifest; on any failure it moves back what it moved. Called with u.mu held.
func (s *Server) install(u *uploadSession, listing *pkgfmt.Listing) (*transfer.JobResult, *uploadFailure) {
	exists := &uploadFailure{errPackagePathExists, "the package's place in the storage layout is taken"}
	ioFail := &uploadFailure{errUploadIOFailed, "the package could not be moved into place"}
	root := u.root
	if _, ok, err := readCatalogEntry(root, u.spec.ID); err != nil || ok {
		return nil, exists
	}
	if u.spec.Kind == pkgfmt.KindModel {
		// A model owns its whole <category>/<name> directory.
		if fi, err := root.Lstat(u.pkgDir); err == nil {
			if !fi.IsDir() || root.Remove(u.pkgDir) != nil {
				return nil, exists
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, ioFail
		}
	}
	dests := make([]string, len(u.files))
	for i, f := range u.files {
		dests[i] = path.Join(u.pkgDir, f.rel)
		if _, err := root.Lstat(dests[i]); err == nil {
			return nil, exists
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, ioFail
		}
	}
	var moved []int
	rollback := func() {
		for _, i := range moved {
			_ = root.Rename(dests[i], u.files[i].staged)
		}
		removeEmptyDirs(root, u.pkgDir, dests)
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
	}
	e := catalogEntry{ID: u.spec.ID, Kind: u.spec.Kind, Category: u.spec.Category, Name: u.spec.Name, Version: u.spec.Version, ArchiveFormat: u.spec.ArchiveFormat}
	res := &transfer.JobResult{}
	for i, f := range u.files {
		fi, err := root.Lstat(dests[i])
		if err != nil || !fi.Mode().IsRegular() || fi.Size() != f.size {
			rollback()
			return nil, ioFail
		}
		e.Files = append(e.Files, catalogFile{RelPath: f.rel, Size: f.size, SHA256: f.sum, MTimeNS: fi.ModTime().UnixNano()})
		res.Files = append(res.Files, transfer.FileSpec{RelPath: f.rel, Size: f.size, SHA256: f.sum})
	}
	if listing != nil {
		raw, err := json.Marshal(listing.Entries)
		if err != nil {
			rollback()
			return nil, ioFail
		}
		e.Entries, e.UnpackedBytes = raw, listing.UnpackedBytes
		res.Entries, res.UnpackedBytes = raw, listing.UnpackedBytes
	}
	if err := writeCatalogEntry(root, e); err != nil {
		slog.Warn("storage: writing an upload's manifest failed", "job", u.jobID, "error", err)
		rollback()
		return nil, ioFail
	}
	syncDir(root, u.pkgDir)
	return res, nil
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
