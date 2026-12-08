// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"log/slog"
	"math"
	"net/http"
	"op-ai-server-agent/internal/diskspace"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/resumable"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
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
// the API codes verbatim.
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

// Upload session states. The status endpoint reports installing as
// finalizing (its contract has receiving|finalizing|done|failed).
const (
	uploadReceiving  = "receiving"
	uploadFinalizing = "finalizing"
	uploadInstalling = "installing"
	uploadDone       = "done"
	uploadFailed     = "failed"
)

// uploadSession is one upload job of the document. The fields above mu are
// set before the session is published and never change afterwards; the ones
// below are guarded by mu. A file's progress fields are written only while
// holding both the file's slot and mu, so either is enough to read them.
type uploadSession struct {
	srv      *Server
	jobID    string
	spec     transfer.PackageSpec
	secret   [sha256.Size]byte
	secretOK bool // secret holds a decoded hash; false refuses every bearer
	root     *os.Root
	rootDir  string // the storage directory, for space reservations
	pkgDir   string // package directory inside root
	staging  string // .staging/<job>
	files    []*uploadFile
	validJob bool // jobID passed ValidID, so its staging may be touched
	intent   *installIntent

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
	meter      rateMeter
}

type uploadFile struct {
	slot     chan struct{} // capacity 1: serializes PUTs to this file
	rel      string
	staged   string // root-relative staging path: .staging/<job>/files/<index>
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

func (s *Server) rootFor(name string) (*os.Root, string) {
	if name == rootBinaries {
		return s.bin, s.opts.BinariesDir
	}
	return s.mod, s.opts.ModelsDir
}

// newUploadSession validates spec and restores or creates its staging. It
// returns a session in state receiving; finalizing (every file already
// complete, or an install intent left by an interrupted install); done (a
// matching manifest exists: a finalize that completed before a restart); or
// failed.
func (s *Server) newUploadSession(spec transfer.UploadSession) *uploadSession {
	u := &uploadSession{srv: s, jobID: spec.JobID, spec: spec.Package, state: uploadReceiving, validJob: validID(spec.JobID)}
	if f := s.validateUpload(u, spec); f != nil {
		u.state, u.errCode, u.errMsg = uploadFailed, f.code, f.msg
		return u
	}
	j := u.installJob()
	if done, f := s.matchingManifest(j); f != nil {
		s.failSetup(u, f)
		return u
	} else if done != nil {
		u.state, u.result = uploadDone, done
		return u
	}
	if in, f := s.loadIntent(j); f != nil {
		s.failSetup(u, f)
		return u
	} else if in != nil {
		// An install was interrupted after its intent was written: finalize
		// completes it from the intent; no bytes are needed and no space is
		// reserved (only renames remain).
		u.adoptIntent(in)
		return u
	}
	if f := s.destinationFree(j); f != nil {
		s.failSetup(u, f)
		return u
	}
	if f := s.restoreStaging(u); f != nil {
		s.failSetup(u, f)
		return u
	}
	if remaining := u.remainingLocked(); remaining > 0 {
		if f := reserveFailure(s.space.Reserve(u.jobID, u.rootDir, remaining), errUploadNoSpace, "upload"); f != nil {
			s.failSetup(u, f)
			return u
		}
	}
	if u.completeFileMismatches() {
		s.failSetup(u, &jobFailure{errUploadHashMismatch, "file content does not match its expected SHA-256"})
		return u
	}
	if u.allComplete() {
		u.state = uploadFinalizing
	}
	return u
}

// adoptIntent makes the session finalize from an interrupted install's
// intent: every file counts as complete with the intent's SHA-256.
func (u *uploadSession) adoptIntent(in *installIntent) {
	u.intent = in
	for i, f := range u.files {
		f.received, f.complete, f.sum = f.size, true, in.Files[i].SHA256
	}
	u.state = uploadFinalizing
}

// reserveFailure turns a space reservation error into the job failure with
// code (nil for none). A volume whose free space cannot be determined, or a
// failed check, refuses the job too (fail closed); what names the job kind
// in the message.
func reserveFailure(err error, code, what string) *jobFailure {
	if err == nil {
		return nil
	}
	msg := "not enough free space for the " + what
	if errors.Is(err, diskspace.ErrSpaceUnknown) {
		msg = "free space could not be determined; refusing the " + what + " (fail closed)"
	} else if !errors.Is(err, diskspace.ErrInsufficientSpace) {
		msg = "free space check failed; refusing the " + what + " (fail closed)"
	}
	return &jobFailure{code, msg}
}

// completeFileMismatches reports whether a file already complete in staging
// does not match its expected SHA-256.
func (u *uploadSession) completeFileMismatches() bool {
	for _, f := range u.files {
		if f.complete && f.expected != "" && f.sum != f.expected {
			return true
		}
	}
	return false
}

// failSetup fails a session before it is published and removes its staging.
func (s *Server) failSetup(u *uploadSession, f *jobFailure) {
	u.state, u.errCode, u.errMsg = uploadFailed, f.code, f.msg
	s.space.Release(u.jobID)
	if u.validJob && u.root != nil {
		s.discardStaging(u.root, u.jobID)
	}
	u.removed = true
}

func (s *Server) validateUpload(u *uploadSession, spec transfer.UploadSession) *jobFailure {
	if f := s.validateUploadTarget(u, spec); f != nil {
		return f
	}
	p := spec.Package
	if f := u.validateUploadFiles(spec); f != nil {
		return f
	}
	for i, f := range p.Files {
		// Staging is flat and index-named, so no rel_path can collide there
		// (with another file, a directory or a checkpoint file).
		u.files = append(u.files, &uploadFile{
			slot:     make(chan struct{}, 1),
			rel:      f.RelPath,
			staged:   u.staging + "/files/" + strconv.Itoa(i),
			size:     f.Size,
			expected: spec.ExpectedSHA256[f.RelPath],
		})
	}
	return nil
}

// uploadInvalid is an upload.invalid_session failure.
func uploadInvalid(msg string) *jobFailure { return &jobFailure{errUploadInvalidSession, msg} }

// validateUploadTarget checks the session's job id, secret hash and package
// coordinates, records the secret, and resolves the storage root, package
// directory and staging directory into u.
func (s *Server) validateUploadTarget(u *uploadSession, spec transfer.UploadSession) *jobFailure {
	if !u.validJob {
		return uploadInvalid("invalid job id")
	}
	raw, err := hex.DecodeString(spec.SecretSHA256)
	if err != nil || len(raw) != sha256.Size {
		return uploadInvalid("invalid session secret hash")
	}
	copy(u.secret[:], raw)
	u.secretOK = true
	p := spec.Package
	if !validID(p.ID) {
		return uploadInvalid("invalid package id")
	}
	rootName, pkgDir, err := packageDir(p.Kind, p.Category, p.Name, p.Version)
	if err != nil {
		return uploadInvalid("invalid package coordinates")
	}
	if p.Kind == pkgfmt.KindModel && p.Version != "" {
		// A model's layout has no version; its key is (category, name).
		return uploadInvalid("a model package has no version")
	}
	root, dir := s.rootFor(rootName)
	if root == nil {
		return &jobFailure{errDirNotConfigured, "no storage directory is configured for this package kind"}
	}
	u.root, u.rootDir, u.pkgDir = root, dir, pkgDir
	u.staging = stagingDirName + "/" + u.jobID
	return nil
}

// validateUploadFiles checks the package's file list: its length, a binary's
// single archive file, the expected SHA-256 map, every size and the
// rel_paths.
func (u *uploadSession) validateUploadFiles(spec transfer.UploadSession) *jobFailure {
	p := spec.Package
	if len(p.Files) == 0 || len(p.Files) > maxUploadFiles {
		return uploadInvalid("invalid number of files")
	}
	if f := u.checkUploadArchive(p); f != nil {
		return f
	}
	if !validExpectedSHA256(p.Files, spec.ExpectedSHA256) {
		return uploadInvalid("invalid expected SHA-256")
	}
	rels := make([]string, 0, len(p.Files))
	for _, f := range p.Files {
		if f.Size <= 0 || f.Size > maxUploadFileSize {
			return uploadInvalid("invalid file size")
		}
		rels = append(rels, f.RelPath)
	}
	if msg := checkRelPaths(rels); msg != "" {
		return uploadInvalid(msg)
	}
	return nil
}

// checkUploadArchive checks that a binary package is exactly its archive
// file; a model's archive format is cleared (a model is never an archive).
func (u *uploadSession) checkUploadArchive(p transfer.PackageSpec) *jobFailure {
	if p.Kind != pkgfmt.KindBinary {
		// A model is never an archive; whatever the document says is not used.
		u.spec.ArchiveFormat = ""
		return nil
	}
	fn, err := archiveFileName(p.Version, p.ArchiveFormat)
	if err != nil {
		return uploadInvalid("invalid archive format")
	}
	if len(p.Files) != 1 || p.Files[0].RelPath != fn {
		return uploadInvalid("a binary package is exactly its archive file")
	}
	return nil
}

// validExpectedSHA256 reports whether every expected SHA-256 names a package
// file and is empty or a valid hex digest.
func validExpectedSHA256(files []transfer.FileSpec, expected map[string]string) bool {
	known := map[string]struct{}{}
	for _, f := range files {
		known[f.RelPath] = struct{}{}
	}
	for rel, h := range expected {
		if _, ok := known[rel]; !ok || (h != "" && !validHexSHA256(h)) {
			return false
		}
	}
	return true
}

// checkRelPaths validates a package's file paths: each passes
// pkgfmt.ValidRelPath, none repeats and none is also a directory of another
// (both compared case-insensitively, as the layout may live on a
// case-insensitive filesystem). It returns "" or the refusal message.
func checkRelPaths(rels []string) string {
	files := make(map[string]struct{}, len(rels))
	for _, rel := range rels {
		if !pkgfmt.ValidRelPath(rel) {
			return "invalid file path"
		}
		low := strings.ToLower(rel)
		if _, dup := files[low]; dup {
			return "duplicate file path"
		}
		files[low] = struct{}{}
	}
	for low := range files {
		for d := path.Dir(low); d != "."; d = path.Dir(d) {
			if _, clash := files[d]; clash {
				return "a file path is also a directory"
			}
		}
	}
	return ""
}

// validHexSHA256 reports whether h is 64 lowercase hex digits.
func validHexSHA256(h string) bool {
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

// restoreStaging creates the staging directory and reads every file's
// checkpoint (resumable.OpenIn truncates to it). A complete file gets its sum.
func (s *Server) restoreStaging(u *uploadSession) *jobFailure {
	ioFail := &jobFailure{errUploadIOFailed, "staging could not be prepared"}
	if err := u.root.MkdirAll(u.staging+"/files", 0o700); err != nil {
		slog.Warn("storage: upload staging failed", "job", u.jobID, "error", err)
		return ioFail
	}
	for _, f := range u.files {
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

// remainingLocked is the bytes still to be received (mu held, or the session
// not yet published).
func (u *uploadSession) remainingLocked() int64 {
	var r int64
	for _, f := range u.files {
		r += f.size - f.received
	}
	return r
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
		u.srv.discardStaging(u.root, u.jobID)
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
		u.srv.discardStaging(u.root, u.jobID)
	}
}

func (u *uploadSession) isGone() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.gone
}

func (u *uploadSession) stateOf() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.state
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
// hash in constant time. A session without a parsed secret refuses everyone.
func (u *uploadSession) authorized(header string) bool {
	if !u.secretOK {
		return false
	}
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
	state := u.state
	if state == uploadInstalling {
		state = uploadFinalizing
	}
	st := uploadStatus{Files: make([]uploadFileStatus, 0, len(u.files)), State: state, ErrorCode: u.errCode}
	for _, f := range u.files {
		st.Files = append(st.Files, uploadFileStatus{RelPath: f.rel, ReceivedBytes: f.received, Complete: f.complete})
	}
	return st
}

func (u *uploadSession) report(now time.Time) transfer.JobReport {
	u.mu.Lock()
	defer u.mu.Unlock()
	r := transfer.JobReport{JobID: u.jobID, CurrentFile: u.current}
	for _, f := range u.files {
		r.BytesDone += f.received
		r.BytesTotal += f.size
	}
	switch u.state {
	case uploadReceiving:
		r.Phase, r.RateBPS = transfer.PhaseTransferring, u.meter.value(now)
	case uploadFinalizing:
		r.Phase = transfer.PhaseVerifying
	case uploadInstalling:
		r.Phase = transfer.PhaseInstalling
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

// rateMeter is an exponentially weighted receive rate. Each accepted chunk
// contributes its bytes over the time since the previous chunk ended (the
// first one over its own transfer time), weighted by 1-exp(-dt/rateTau), so
// irregular chunk spacing is handled. While idle for longer than twice the
// last chunk interval (at least rateIdleGrace) the reported value decays
// with the same time constant, so a stalled upload's ETA grows.
type rateMeter struct {
	rate   float64
	at     time.Time
	gap    time.Duration
	seeded bool
}

const (
	rateTau       = 5 * time.Second
	rateIdleGrace = 2 * time.Second
	rateMinDT     = time.Millisecond
)

func (m *rateMeter) add(start, now time.Time, n int64) {
	ref := start
	if m.seeded {
		ref = m.at
	}
	dt := max(now.Sub(ref), rateMinDT)
	inst := float64(n) / dt.Seconds()
	if !m.seeded {
		m.rate, m.seeded = inst, true
	} else {
		alpha := 1 - math.Exp(-dt.Seconds()/rateTau.Seconds())
		m.rate += alpha * (inst - m.rate)
	}
	m.at, m.gap = now, dt
}

func (m *rateMeter) value(now time.Time) int64 {
	if !m.seeded {
		return 0
	}
	r := m.rate
	grace := max(rateIdleGrace, 2*m.gap)
	if idle := now.Sub(m.at); idle > grace {
		r *= math.Exp(-(idle - grace).Seconds() / rateTau.Seconds())
	}
	return int64(r)
}

// chunkResult is a PUT's answer.
type chunkResult struct {
	status   int
	code     string
	received int64
	complete bool
	jobCode  string
}

// putChunk applies one PUT to file f. The caller holds the file's slot and an
// operation on the session; body is already capped at UploadChunkBytes. clen
// is the request's Content-Length (-1 when unknown). The bool reports that
// this chunk completed the package, so finalize is due.
func (s *Server) putChunk(u *uploadSession, f *uploadFile, offset int64, body io.Reader, clen int64) (chunkResult, bool) {
	start := s.opts.Now()
	if u.stateOf() == uploadFailed {
		return chunkFailed(u, f), false
	}
	if offset != f.received {
		return resentChunk(f, offset, body, clen), false
	}
	remaining := f.size - f.received
	if r, answered := chunkWithoutWrite(f, body, clen, remaining); answered {
		return r, false
	}
	rf, err := resumable.OpenIn(u.root, f.staged)
	if err != nil {
		slog.Warn("storage: upload file open failed", "job", u.jobID, "error", err)
		return chunkErr(f, 500, errUploadIOFailed), false
	}
	defer rf.Close()
	if rf.Offset() != f.received {
		// The checkpoint on disk disagrees (changed underneath): resync.
		u.mu.Lock()
		f.received, f.last = rf.Offset(), chunkRecord{}
		u.mu.Unlock()
		return chunkErr(f, 409, errUploadOffsetMismatch), false
	}
	rec, r, answered := writeChunk(u, f, rf, offset, body, remaining)
	if answered {
		return r, false
	}
	return s.commitChunk(u, f, rf, rec, start)
}

// chunkOK is a 200 answer with f's progress.
func chunkOK(f *uploadFile) chunkResult {
	return chunkResult{status: 200, received: f.received, complete: f.complete}
}

// chunkErr is an error answer with f's progress.
func chunkErr(f *uploadFile, status int, code string) chunkResult {
	return chunkResult{status: status, code: code, received: f.received, complete: f.complete}
}

// chunkFailed is the answer for a session that failed: 409 with the job's
// error code.
func chunkFailed(u *uploadSession, f *uploadFile) chunkResult {
	u.mu.Lock()
	jobCode := u.errCode
	u.mu.Unlock()
	r := chunkErr(f, 409, errUploadSessionFailed)
	r.jobCode = jobCode
	return r
}

// resentChunk answers a PUT at another offset than the received one: an
// exact re-send of the last accepted chunk is a no-op, anything else an
// offset mismatch.
func resentChunk(f *uploadFile, offset int64, body io.Reader, clen int64) chunkResult {
	if f.last.n > 0 && offset == f.last.offset && (clen < 0 || clen == f.last.n) {
		n, sum, err := hashBody(body)
		if err != nil {
			return bodyError(err, f)
		}
		if n == f.last.n && sum == f.last.sum {
			return chunkOK(f)
		}
	}
	return chunkErr(f, 409, errUploadOffsetMismatch)
}

// chunkWithoutWrite answers a PUT at the received offset that writes nothing:
// a declared length past the file's end, an empty body, or a file already
// complete. answered is false when the chunk is to be written.
func chunkWithoutWrite(f *uploadFile, body io.Reader, clen, remaining int64) (_ chunkResult, answered bool) {
	if clen > remaining {
		return chunkErr(f, 409, errUploadSizeExceeded), true
	}
	if clen == 0 {
		return chunkOK(f), true
	}
	if f.complete {
		// offset == size with a body of unknown length: anything is too much.
		n, _, err := hashBody(io.LimitReader(body, 1))
		if err != nil {
			return bodyError(err, f), true
		}
		if n > 0 {
			return chunkErr(f, 409, errUploadSizeExceeded), true
		}
		return chunkOK(f), true
	}
	return chunkResult{}, false
}

// writeChunk appends the body (at most remaining bytes) to rf, hashing what
// was written, and checkpoints it. It returns the chunk's record, or the
// answer when the chunk is refused or writes nothing (answered).
func writeChunk(u *uploadSession, f *uploadFile, rf *resumable.File, offset int64, body io.Reader, remaining int64) (_ chunkRecord, _ chunkResult, answered bool) {
	h := sha256.New()
	n, err := io.Copy(&teeWriter{w: rf, h: h}, io.LimitReader(body, remaining+1))
	if err != nil {
		return chunkRecord{}, chunkCopyError(u, f, err), true
	}
	if n > remaining {
		return chunkRecord{}, chunkErr(f, 409, errUploadSizeExceeded), true
	}
	if n == 0 {
		return chunkRecord{}, chunkOK(f), true
	}
	if err := rf.Checkpoint(); err != nil {
		if isNoSpace(err) {
			return chunkRecord{}, chunkErr(f, 507, errUploadNoSpace), true
		}
		slog.Warn("storage: upload checkpoint failed", "job", u.jobID, "error", err)
		return chunkRecord{}, chunkErr(f, 500, errUploadIOFailed), true
	}
	var rec chunkRecord
	rec.offset, rec.n = offset, n
	copy(rec.sum[:], h.Sum(nil))
	return rec, chunkResult{}, false
}

// chunkCopyError answers a failed body copy: a staging write failure (full
// volume or I/O) or a body read failure.
func chunkCopyError(u *uploadSession, f *uploadFile, err error) chunkResult {
	var we *writeError
	if errors.As(err, &we) {
		if isNoSpace(we.err) {
			return chunkErr(f, 507, errUploadNoSpace)
		}
		slog.Warn("storage: upload write failed", "job", u.jobID, "error", we.err)
		return chunkErr(f, 500, errUploadIOFailed)
	}
	// Not checkpointed: the next OpenIn truncates the partial bytes.
	return bodyError(err, f)
}

// commitChunk records a written chunk under u.mu: progress, rate and space,
// then, when the file is complete, its SHA-256 against the expected one. The
// bool reports that this chunk completed the package.
func (s *Server) commitChunk(u *uploadSession, f *uploadFile, rf *resumable.File, rec chunkRecord, start time.Time) (chunkResult, bool) {
	u.mu.Lock()
	if u.state == uploadFailed {
		// Another file failed the session while this chunk was written; the
		// bytes went to staging that is about to be removed.
		u.mu.Unlock()
		return chunkFailed(u, f), false
	}
	defer u.mu.Unlock()
	f.received += rec.n
	f.last = rec
	u.current = f.rel
	u.meter.add(start, s.opts.Now(), rec.n)
	s.space.Update(u.jobID, u.remainingLocked())
	if f.received < f.size {
		return chunkOK(f), false
	}
	sum := rf.Sum()
	if f.expected != "" && sum != f.expected {
		u.failLocked(errUploadHashMismatch, "file content does not match its expected SHA-256")
		s.space.Release(u.jobID)
		r := chunkErr(f, 409, errUploadHashMismatch)
		r.jobCode = errUploadHashMismatch
		return r, false
	}
	f.complete, f.sum = true, sum
	if u.state == uploadReceiving && u.allComplete() {
		u.state = uploadFinalizing
		return chunkOK(f), true
	}
	return chunkOK(f), false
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

// installJob snapshots the session for the shared install path.
func (u *uploadSession) installJob() *installJob {
	j := &installJob{
		ctx: u.srv.ctx, jobID: u.jobID, spec: u.spec, root: u.root, pkgDir: u.pkgDir,
		staging: u.staging, ioCode: errUploadIOFailed, gone: u.isGone,
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, f := range u.files {
		j.files = append(j.files, installFile{rel: f.rel, staged: f.staged, size: f.size, sum: f.sum, expected: f.expected})
	}
	return j
}

// finalize inspects a binary archive, then installs the package (or completes
// an interrupted install from its intent) through finalizePackage. It runs as
// a session operation (begin was called) and never holds u.mu across file
// operations.
func (s *Server) finalize(u *uploadSession) {
	defer s.wg.Done()
	defer u.end()
	listing, ok := s.finalizeListing(u)
	if !ok {
		return
	}
	u.mu.Lock()
	if u.gone || u.state != uploadFinalizing {
		u.mu.Unlock()
		return
	}
	u.state = uploadInstalling
	u.mu.Unlock()

	res, f := s.finalizePackage(u.installJob(), listing, u.intent)
	if f == errSimulatedCrash || f == errAborted {
		return
	}
	u.mu.Lock()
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

// finalizeListing inspects a binary archive for finalize (an interrupted
// install's intent, or a model, needs none: nil). It reports false when
// finalize is to stop: shutdown or the job leaving aborted the inspection
// (after a shutdown a restart finalizes again from staging), or the archive
// was refused or unreadable (the session failed).
func (s *Server) finalizeListing(u *uploadSession) (*pkgfmt.Listing, bool) {
	if u.intent != nil || u.spec.Kind != pkgfmt.KindBinary {
		return nil, true
	}
	l, err := s.inspectStaged(u)
	if s.isClosing() || u.isGone() {
		return nil, false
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
		return nil, false
	}
	return &l, true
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
