// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"context"
	"crypto/sha1" //nolint:gosec // git blob ids are SHA-1; this verifies them, it does not rely on SHA-1 for trust
	"errors"
	"log/slog"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/resumable"
	"op-ai-server-agent/internal/transfer"
	"os"
	"sort"
	"strconv"
	"sync"
	"time"
)

// Import limits and retry policy.
const (
	hfMaxImportFiles   = hfMaxListFiles
	hfMaxAttempts      = 8 // consecutive download attempts of one file without progress
	hfBackoffBase      = time.Second
	hfBackoffMax       = time.Minute
	hfRetryAfterMax    = 2 * time.Minute
	hfMaxListsInFlight = 2
	hfMaxRequestIDLen  = 128
)

// hfImportJob is one Hugging Face import of the document. The fields above
// mu are set before the job is published and never change afterwards; the
// ones below are guarded by mu.
type hfImportJob struct {
	jobID    string
	spec     transfer.HFImport
	pkg      transfer.PackageSpec // normalised: a model, files from the HF list
	root     *os.Root
	rootDir  string
	pkgDir   string
	staging  string
	files    []*hfFile
	validJob bool
	intent   *installIntent
	ctx      context.Context
	cancel   context.CancelFunc

	mu      sync.Mutex
	phase   string // a transfer.Phase* value
	errCode string
	errMsg  string
	result  *transfer.JobResult
	current string
	meter   rateMeter
	gone    bool // left the document
	running bool // the worker goroutine has not exited
	removed bool // staging was removed (or handed to discardStaging)
}

type hfFile struct {
	spec     transfer.HFFileSpec
	staged   string // .staging/<job>/files/<index>
	done     int64  // bytes on disk (mu)
	complete bool   // (mu)
	sum      string // SHA-256 once complete (mu)
}

// newHFImportJob validates spec and restores or creates its staging. It
// returns a job that is queued (a worker downloads), installing with an
// intent (a worker completes the interrupted install), done (a matching
// manifest exists) or failed.
func (s *Server) newHFImportJob(spec transfer.HFImport) *hfImportJob {
	ctx, cancel := context.WithCancel(s.ctx)
	j := &hfImportJob{jobID: spec.JobID, spec: spec, validJob: validID(spec.JobID), ctx: ctx, cancel: cancel, phase: transfer.PhaseQueued}
	if f := s.validateHFImport(j); f != nil {
		j.phase, j.errCode, j.errMsg = transfer.PhaseFailed, f.code, f.msg
		return j
	}
	ij := j.installJob()
	if done, f := s.matchingManifest(ij); f != nil {
		s.failHFSetup(j, f)
		return j
	} else if done != nil {
		j.phase, j.result = transfer.PhaseDone, done
		return j
	}
	if in, f := s.loadIntent(ij); f != nil {
		s.failHFSetup(j, f)
		return j
	} else if in != nil {
		j.intent = in
		for i, f := range j.files {
			f.done, f.complete, f.sum = f.spec.Size, true, in.Files[i].SHA256
		}
		j.phase = transfer.PhaseInstalling
		return j
	}
	if f := s.destinationFree(ij); f != nil {
		s.failHFSetup(j, f)
		return j
	}
	if f := s.restoreHFStaging(j); f != nil {
		s.failHFSetup(j, f)
		return j
	}
	if remaining := j.remainingLocked(); remaining > 0 {
		if f := reserveFailure(s.space.Reserve(j.jobID, j.rootDir, remaining), errHFNoSpace, "import"); f != nil {
			s.failHFSetup(j, f)
			return j
		}
	}
	return j
}

func (s *Server) failHFSetup(j *hfImportJob, f *jobFailure) {
	j.phase, j.errCode, j.errMsg = transfer.PhaseFailed, f.code, f.msg
	s.space.Release(j.jobID)
	if j.validJob && j.root != nil {
		s.discardStaging(j.root, j.jobID)
	}
	j.removed = true
}

func (s *Server) validateHFImport(j *hfImportJob) *jobFailure {
	if f := s.validateHFTarget(j); f != nil {
		return f
	}
	h, p := j.spec, j.spec.Package
	if len(h.Files) == 0 || len(h.Files) > hfMaxImportFiles {
		return hfInvalid("invalid number of files")
	}
	// The package's file list, when the document carries one, must be the
	// import's: same rel_paths and sizes in the same order.
	if len(p.Files) != 0 && len(p.Files) != len(h.Files) {
		return hfInvalid("package files do not match the import files")
	}
	if msg := checkHFFiles(h.Files, p.Files); msg != "" {
		return hfInvalid(msg)
	}
	j.pkg = transfer.PackageSpec{ID: p.ID, Kind: p.Kind, Category: p.Category, Name: p.Name}
	for i, f := range h.Files {
		j.pkg.Files = append(j.pkg.Files, transfer.FileSpec{RelPath: f.RelPath, Size: f.Size})
		j.files = append(j.files, &hfFile{spec: f, staged: j.staging + "/files/" + strconv.Itoa(i)})
	}
	return nil
}

// hfInvalid is an hf.invalid_request failure.
func hfInvalid(msg string) *jobFailure { return &jobFailure{errHFInvalidRequest, msg} }

// validateHFTarget checks the import's job id, repository, commit and
// package coordinates and resolves its storage root, package directory and
// staging directory into j.
func (s *Server) validateHFTarget(j *hfImportJob) *jobFailure {
	if !j.validJob {
		return hfInvalid("invalid job id")
	}
	h, p := j.spec, j.spec.Package
	if !validHFRepo(h.Repo) || !validHFCommit(h.Commit) {
		return &jobFailure{errHFInvalidRepo, "invalid repository or commit"}
	}
	if !validID(p.ID) {
		return hfInvalid("invalid package id")
	}
	if p.Kind != pkgfmt.KindModel {
		return hfInvalid("a hugging face import is a model package")
	}
	if p.Version != "" {
		// A model's layout has no version; its key is (category, name).
		return hfInvalid("a model package has no version")
	}
	rootName, pkgDir, err := packageDir(p.Kind, p.Category, p.Name, p.Version)
	if err != nil {
		return hfInvalid("invalid package coordinates")
	}
	root, dir := s.rootFor(rootName)
	if root == nil {
		return &jobFailure{errDirNotConfigured, "no storage directory is configured for this package kind"}
	}
	j.root, j.rootDir, j.pkgDir = root, dir, pkgDir
	j.staging = stagingDirName + "/" + j.jobID
	return nil
}

// checkHFFiles checks every import file and, when the package carries a file
// list (pkgFiles, already the same length), that it matches the import's in
// order; then the rel_paths as a set. It returns the first problem, "" when
// none.
func checkHFFiles(files []transfer.HFFileSpec, pkgFiles []transfer.FileSpec) string {
	rels := make([]string, 0, len(files))
	for i, f := range files {
		if msg := checkHFFile(f); msg != "" {
			return msg
		}
		if len(pkgFiles) != 0 && (pkgFiles[i].RelPath != f.RelPath || pkgFiles[i].Size != f.Size) {
			return "package files do not match the import files"
		}
		rels = append(rels, f.RelPath)
	}
	return checkRelPaths(rels)
}

// checkHFFile checks one import file's repository path, rel_path, size and
// content id (the LFS SHA-256, else the git blob id).
func checkHFFile(f transfer.HFFileSpec) string {
	if !validHFPath(f.Path) {
		return "invalid repository file path"
	}
	if !pkgfmt.ValidRelPath(f.RelPath) {
		return "invalid file path"
	}
	if f.Size < 0 || f.Size > maxUploadFileSize {
		return "invalid file size"
	}
	if f.LFSSHA256 != "" {
		if !pkgfmt.ValidSHA256(f.LFSSHA256) {
			return "invalid LFS SHA-256"
		}
	} else if !hfBlobIDRE.MatchString(f.BlobID) {
		return "a non-LFS file needs its git blob id"
	}
	return ""
}

// restoreHFStaging creates the staging directory and reads every file's
// checkpoint. A complete file gets its sum.
func (s *Server) restoreHFStaging(j *hfImportJob) *jobFailure {
	ioFail := &jobFailure{errHFIOFailed, "staging could not be prepared"}
	if err := j.root.MkdirAll(j.staging+"/files", 0o700); err != nil {
		slog.Warn("storage: import staging failed", "job", j.jobID, "error", err)
		return ioFail
	}
	for _, f := range j.files {
		rf, err := resumable.OpenIn(j.root, f.staged)
		if err != nil {
			slog.Warn("storage: import staging failed", "job", j.jobID, "error", err)
			return ioFail
		}
		if rf.Offset() > f.spec.Size {
			if err := rf.Reset(); err != nil {
				_ = rf.Close()
				return ioFail
			}
		}
		f.done = rf.Offset()
		if f.done == f.spec.Size {
			f.complete, f.sum = true, rf.Sum()
		}
		_ = rf.Close()
	}
	return nil
}

// installJob snapshots the import for the shared install path. An LFS file's
// SHA-256 is known in advance and pins the manifest; a non-LFS file's is
// computed.
func (j *hfImportJob) installJob() *installJob {
	ij := &installJob{
		ctx: j.ctx, jobID: j.jobID, spec: j.pkg, root: j.root, pkgDir: j.pkgDir,
		staging: j.staging, ioCode: errHFIOFailed, gone: j.isGone,
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, f := range j.files {
		ij.files = append(ij.files, installFile{rel: f.spec.RelPath, staged: f.staged, size: f.spec.Size, sum: f.sum, expected: f.spec.LFSSHA256})
	}
	return ij
}

func (j *hfImportJob) remainingLocked() int64 {
	var r int64
	for _, f := range j.files {
		r += f.spec.Size - f.done
	}
	return r
}

func (j *hfImportJob) isGone() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.gone
}

func (j *hfImportJob) needsWorker() bool {
	return j.phase == transfer.PhaseQueued || (j.phase == transfer.PhaseInstalling && j.intent != nil)
}

// fail records a terminal failure (a done or failed job stays as it is).
func (j *hfImportJob) fail(code, msg string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.phase == transfer.PhaseDone || j.phase == transfer.PhaseFailed {
		return
	}
	j.phase, j.errCode, j.errMsg, j.current = transfer.PhaseFailed, code, msg, ""
}

func (j *hfImportJob) setPhase(p string) {
	j.mu.Lock()
	j.phase = p
	if p != transfer.PhaseTransferring {
		j.current = ""
	}
	j.mu.Unlock()
}

// leave marks the job as gone from the document and aborts its worker. The
// staging goes now when no worker runs, else when the worker exits.
func (s *Server) leaveHFImport(j *hfImportJob) {
	j.mu.Lock()
	j.gone = true
	rm := !j.running && !j.removed && j.validJob && j.root != nil
	if rm {
		j.removed = true
	}
	j.mu.Unlock()
	j.cancel()
	s.space.Release(j.jobID)
	if rm {
		s.discardStaging(j.root, j.jobID)
	}
}

// exitWorker ends the worker; a terminal or leaving job's staging goes. After
// Close aborted the worker the staging stays for the next start.
func (s *Server) exitWorker(j *hfImportJob) {
	j.cancel() // nothing runs on the job's context any more
	j.mu.Lock()
	j.running = false
	terminal := j.phase == transfer.PhaseDone || j.phase == transfer.PhaseFailed
	rm := (j.gone || terminal) && !j.removed && j.validJob && j.root != nil
	if rm {
		j.removed = true
	}
	j.mu.Unlock()
	if rm {
		s.discardStaging(j.root, j.jobID)
	}
}

// spawnImport starts the worker of a job that needs one. Called before the
// job is published; after Close started nothing is spawned.
func (s *Server) spawnImport(j *hfImportJob) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing.Load() {
		return false
	}
	s.wg.Add(1)
	j.mu.Lock()
	j.running = true
	j.mu.Unlock()
	return true
}

// runImport downloads, verifies and installs one import. At most
// MaxConcurrent imports transfer at once (the gateway queues; this is
// defence in depth); completing an interrupted install needs no slot.
func (s *Server) runImport(j *hfImportJob) {
	defer s.wg.Done()
	defer s.exitWorker(j)
	if j.intent == nil {
		select {
		case s.importSem <- struct{}{}:
		case <-j.ctx.Done():
			return
		}
		f := s.transferHF(j)
		if f == nil {
			f = s.verifyHF(j)
		}
		<-s.importSem
		if j.ctx.Err() != nil || f == errAborted {
			return // Close (staging kept) or the job left (staging goes)
		}
		if f != nil {
			j.fail(f.code, f.msg)
			s.space.Release(j.jobID)
			return
		}
	}
	j.setPhase(transfer.PhaseInstalling)
	res, f := s.finalizePackage(j.installJob(), nil, j.intent)
	if f == errSimulatedCrash || f == errAborted {
		return
	}
	s.space.Release(j.jobID)
	if f != nil {
		j.fail(f.code, f.msg)
		return
	}
	j.mu.Lock()
	j.phase, j.result, j.current = transfer.PhaseDone, res, ""
	j.mu.Unlock()
	s.rescan()
}

// transferHF downloads every file not yet complete, retrying transient
// failures with backoff; each retry resumes from the file's checkpoint.
func (s *Server) transferHF(j *hfImportJob) *jobFailure {
	j.setPhase(transfer.PhaseTransferring)
	for _, f := range j.files {
		j.mu.Lock()
		complete := f.complete
		j.mu.Unlock()
		if complete {
			continue
		}
		if fl := s.downloadHFFile(j, f); fl != nil {
			return fl
		}
	}
	return nil
}

func (s *Server) downloadHFFile(j *hfImportJob, f *hfFile) *jobFailure {
	rf, err := resumable.OpenIn(j.root, f.staged)
	if err != nil {
		slog.Warn("storage: import staging failed", "job", j.jobID, "error", err)
		return &jobFailure{errHFIOFailed, "staging could not be opened"}
	}
	defer rf.Close()
	start := s.opts.Now()
	j.mu.Lock()
	f.done, j.current = rf.Offset(), f.spec.RelPath
	j.mu.Unlock()
	progress := func(off int64) {
		now := s.opts.Now()
		j.mu.Lock()
		if d := off - f.done; d > 0 {
			j.meter.add(start, now, d)
		}
		f.done = off
		s.space.Update(j.jobID, j.remainingLocked())
		j.mu.Unlock()
	}
	if fl := s.downloadWithRetries(j, f, rf, progress); fl != nil {
		return fl
	}
	if rf.Offset() != f.spec.Size {
		return &jobFailure{errHFSizeMismatch, "file size differs from its listed size"}
	}
	sum := rf.Sum()
	if f.spec.LFSSHA256 != "" && sum != f.spec.LFSSHA256 {
		// Fail fast; verifyHF checks every file again.
		return &jobFailure{errHFHashMismatch, "file content does not match its LFS SHA-256"}
	}
	j.mu.Lock()
	f.done, f.complete, f.sum = f.spec.Size, true, sum
	j.mu.Unlock()
	return nil
}

// downloadWithRetries runs download attempts of f into rf until one
// succeeds, a failure is final, the job is aborted, or hfMaxAttempts
// consecutive attempts made no progress.
func (s *Server) downloadWithRetries(j *hfImportJob, f *hfFile, rf *resumable.File, progress func(int64)) *jobFailure {
	failures := 0
	for {
		before := rf.Offset()
		err := s.hf.download(j.ctx, j.spec.Repo, j.spec.Commit, f.spec, rf, progress)
		if err == nil {
			return nil
		}
		he, fl := retryableHFFailure(j, rf, err)
		if fl != nil {
			return fl
		}
		if rf.Offset() > before {
			failures = 0
		}
		failures++
		if failures >= hfMaxAttempts {
			return &jobFailure{he.code, he.msg + " (retries exhausted)"}
		}
		if !s.waitHFRetry(j, failures, he) {
			return errAborted
		}
	}
}

// retryableHFFailure classifies a failed download attempt: the retryable
// hfError (with what arrived checkpointed), or the failure that ends the
// download (an aborted job keeps what arrived for the next start).
func retryableHFFailure(j *hfImportJob, rf *resumable.File, err error) (*hfError, *jobFailure) {
	if j.ctx.Err() != nil {
		_ = rf.Checkpoint() // keep what arrived for the next start
		return nil, errAborted
	}
	var he *hfError
	if !errors.As(err, &he) {
		return nil, &jobFailure{errHFIOFailed, "download failed"}
	}
	if !he.retryable {
		return nil, &jobFailure{he.code, he.msg}
	}
	if cerr := rf.Checkpoint(); cerr != nil {
		wf := writeFailure(cerr)
		return nil, &jobFailure{wf.code, wf.msg}
	}
	return he, nil
}

// waitHFRetry waits before the n-th retry; false when the job ended first.
func (s *Server) waitHFRetry(j *hfImportJob, n int, he *hfError) bool {
	t := time.NewTimer(s.retryWait(n, he))
	select {
	case <-t.C:
		return true
	case <-j.ctx.Done():
		t.Stop()
		return false
	}
}

// retryWait is the wait before the n-th retry: the answer's Retry-After
// (capped at hfRetryAfterMax) or an exponential backoff.
func (s *Server) retryWait(n int, he *hfError) time.Duration {
	if he.retryAfter > 0 {
		return min(he.retryAfter, hfRetryAfterMax)
	}
	return s.hfBackoff(n)
}

func (s *Server) hfBackoff(n int) time.Duration {
	if h := s.opts.hooks.hfBackoff; h != nil {
		return h(n)
	}
	d := hfBackoffBase << min(n-1, 10)
	return min(d, hfBackoffMax)
}

// verifyHF checks every file: an LFS file's SHA-256 against the LFS oid, a
// non-LFS file's git blob id (SHA-1 over "blob <size>\0" + content) against
// the listed one. The SHA-256 of every file is already known from staging.
func (s *Server) verifyHF(j *hfImportJob) *jobFailure {
	j.setPhase(transfer.PhaseVerifying)
	for _, f := range j.files {
		j.mu.Lock()
		sum := f.sum
		j.mu.Unlock()
		if f.spec.LFSSHA256 != "" {
			if sum != f.spec.LFSSHA256 {
				return &jobFailure{errHFHashMismatch, "file content does not match its LFS SHA-256"}
			}
			continue
		}
		blob, err := hashFilePrefixed(j.ctx, j.root, f.staged, sha1.New(), gitBlobPrefix(f.spec.Size)) //nolint:gosec // git blob id
		if j.ctx.Err() != nil {
			return errAborted
		}
		if err != nil {
			return &jobFailure{errHFIOFailed, "staged file could not be read"}
		}
		if blob != f.spec.BlobID {
			return &jobFailure{errHFHashMismatch, "file content does not match its git blob id"}
		}
	}
	return nil
}

func (j *hfImportJob) report(now time.Time) transfer.JobReport {
	j.mu.Lock()
	defer j.mu.Unlock()
	r := transfer.JobReport{JobID: j.jobID, Phase: j.phase, CurrentFile: j.current}
	for _, f := range j.files {
		r.BytesDone += f.done
		r.BytesTotal += f.spec.Size
	}
	switch j.phase {
	case transfer.PhaseTransferring:
		r.RateBPS = j.meter.value(now)
	case transfer.PhaseDone:
		r.Result, r.CurrentFile = j.result, ""
		r.BytesDone, r.BytesTotal = 0, 0
		for _, f := range j.result.Files {
			r.BytesDone += f.Size
			r.BytesTotal += f.Size
		}
	case transfer.PhaseFailed:
		r.ErrorCode, r.ErrorMessage, r.CurrentFile = j.errCode, j.errMsg, ""
	}
	return r
}

// hfList is one list request of the document: run once, its result kept
// until the request leaves the document.
type hfList struct {
	req    transfer.HFListRequest
	cancel context.CancelFunc
	done   bool                  // s.mu
	result transfer.HFListResult // s.mu
}

// validHFRequestID bounds a list request id (it is only a key and echoed).
func validHFRequestID(id string) bool {
	if id == "" || len(id) > hfMaxRequestIDLen {
		return false
	}
	for i := 0; i < len(id); i++ {
		if c := id[i]; c <= 0x20 || c >= 0x7f {
			return false
		}
	}
	return true
}

// spawnList runs one list request in the background, at most
// hfMaxListsInFlight at once.
func (s *Server) spawnList(ctx context.Context, l *hfList) {
	if s.closing.Load() {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		select {
		case s.listSem <- struct{}{}:
		case <-ctx.Done():
			return
		}
		defer func() { <-s.listSem }()
		res := transfer.HFListResult{RequestID: l.req.RequestID}
		rev := l.req.Revision
		if rev == "" {
			rev = "main"
		}
		commit, files, truncated, err := s.hf.List(ctx, l.req.Repo, rev)
		if ctx.Err() != nil {
			return // left the document or Close
		}
		if err != nil {
			var he *hfError
			if errors.As(err, &he) {
				res.ErrorCode, res.ErrorMessage = he.code, he.msg
			} else {
				res.ErrorCode, res.ErrorMessage = errHFUnavailable, "hugging face could not be listed"
			}
		} else {
			res.Commit, res.Files, res.Truncated = commit, files, truncated
		}
		s.mu.Lock()
		l.done, l.result = true, res
		s.mu.Unlock()
	}()
}

// applyHFListsLocked starts the list requests new in the document and forgets the
// ones that left it (aborting a running one). Called with s.mu held.
func (s *Server) applyHFListsLocked(reqs []transfer.HFListRequest) {
	want := map[string]transfer.HFListRequest{}
	for _, r := range reqs {
		if !validHFRequestID(r.RequestID) {
			continue
		}
		if _, dup := want[r.RequestID]; !dup {
			want[r.RequestID] = r
		}
	}
	for id, l := range s.lists {
		if _, ok := want[id]; !ok {
			l.cancel()
			delete(s.lists, id)
		}
	}
	ids := make([]string, 0, len(want))
	for id := range want {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if _, held := s.lists[id]; held {
			continue
		}
		ctx, cancel := context.WithCancel(s.ctx)
		l := &hfList{req: want[id], cancel: cancel}
		s.lists[id] = l
		s.spawnList(ctx, l)
	}
}
