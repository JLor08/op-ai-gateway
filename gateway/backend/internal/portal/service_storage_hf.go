// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// Hugging Face listing and import bounds. The storage agent lists and
// downloads itself (the token never leaves the storage server); the gateway
// only puts list requests and imports into its transfer document.
const (
	// hfListingTTL is how long a list request and its result stay cached: a
	// pending request leaves the document when it expires, a ready listing
	// can be imported from until then.
	hfListingTTL = 5 * time.Minute
	// hfMaxPendingListingsPerServer bounds the pending list requests of one
	// storage server (the agent runs two at a time).
	hfMaxPendingListingsPerServer = 8
	// hfMaxCachedListings bounds the listings held in memory over all servers
	// (a ready one holds up to hfMaxListingFiles files).
	hfMaxCachedListings = 64
	// hfMaxListingFiles is the agent's listing cap (it truncates there).
	hfMaxListingFiles = 2000
	// hfMaxPathLen is the agent's bound on a repository file path.
	hfMaxPathLen = 1024
	// hfDefaultRevision is the revision listed when none is given.
	hfDefaultRevision = "main"
	// defaultMaxConcurrentTransfers is the import cap of a storage server
	// whose capabilities do not say (the agent's default).
	defaultMaxConcurrentTransfers = 2
)

// States of a Hugging Face listing.
const (
	HFListingPending = "pending"
	HFListingReady   = "ready"
	HFListingFailed  = "failed"
)

// Error codes the gateway records on a Hugging Face import or listing.
const (
	// StorageErrHFResultMismatch fails an import whose reported files are not
	// the files the job asked for, or whose SHA-256 differs from the
	// listing's LFS hash.
	StorageErrHFResultMismatch = "hf.result_mismatch"
	// storageErrHFBadResponse is the listing code of a result the gateway
	// cannot use (the agent's own code for an unusable Hugging Face answer).
	storageErrHFBadResponse = "hf.bad_response"
)

var (
	// ErrStorageHFInvalidRepo is a repository or revision outside Hugging
	// Face's alphabet (the agent's own validation).
	ErrStorageHFInvalidRepo = errors.New("storage.hf_invalid_repo")
	// ErrStorageHFListingExpired is a listing that is unknown, belongs to
	// another server or has left the cache.
	ErrStorageHFListingExpired = errors.New("storage.hf_listing_expired")
	// ErrStorageHFListingNotReady is an import from a listing that is still
	// pending or failed.
	ErrStorageHFListingNotReady = errors.New("storage.hf_listing_not_ready")
	// ErrStorageHFListingLimit is a list request beyond the per-server or the
	// global bound of cached listings.
	ErrStorageHFListingLimit = errors.New("storage.hf_listing_limit")
	// ErrStorageHFImportInvalid is an import request that fails validation;
	// the wrapped message names the field.
	ErrStorageHFImportInvalid = errors.New("storage.hf_import_invalid")
)

func storageHFImportInvalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrStorageHFImportInvalid, fmt.Sprintf(format, args...))
}

// The agent's validation (server-agent/internal/storage/hf.go), mirrored: the
// modules share no code.
var (
	hfRepoRE     = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9._-]{0,95}/)?[A-Za-z0-9][A-Za-z0-9._-]{0,95}$`)
	hfRevisionRE = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,128}$`)
	hfCommitRE   = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
	hfBlobIDRE   = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

func validHFRepo(repo string) bool { return hfRepoRE.MatchString(repo) }

func validHFRevision(rev string) bool {
	return hfRevisionRE.MatchString(rev) && !strings.Contains(rev, "..")
}

// validHFPath mirrors the agent's validHFPath: 1..1024 printable bytes,
// slash-separated, no empty, "." or ".." segment, no backslash.
func validHFPath(p string) bool {
	if p == "" || len(p) > hfMaxPathLen {
		return false
	}
	for i := 0; i < len(p); i++ {
		if c := p[i]; c < 0x20 || c == 0x7f || c == '\\' {
			return false
		}
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// hfListCodes are the codes a failed listing keeps; any other agent code is
// shown as hf.bad_response (the browser sees a known set).
var hfListCodes = []string{
	"hf.invalid_repo", "hf.invalid_request", "hf.not_found", "hf.unauthorized",
	"hf.rate_limited", "hf.unavailable", storageErrHFBadResponse,
}

// HFListingRequest asks a storage server to list a Hugging Face repository at
// a revision (default main).
type HFListingRequest struct {
	Repo     string `json:"repo"`
	Revision string `json:"revision"`
}

// HFListingDTO is a listing as the portal shows it. State is pending, ready
// or failed; Commit and Files are set once ready, ErrorCode once failed.
type HFListingDTO struct {
	RequestID string      `json:"request_id"`
	State     string      `json:"state"`
	Repo      string      `json:"repo"`
	Revision  string      `json:"revision"`
	Commit    string      `json:"commit"`
	ErrorCode string      `json:"error_code"`
	Files     []HFFileDTO `json:"files"`
	Truncated bool        `json:"truncated"`
}

// HFFileDTO is one repository file of a listing. Importable is false for a
// path CreateHFImport refuses as a rel_path (routing.ValidStorageRelPath,
// e.g. ".gitattributes"); the clash rules between chosen paths are checked
// on import.
type HFFileDTO struct {
	Path       string `json:"path"`
	Size       int64  `json:"size"`
	LFS        bool   `json:"lfs"`
	Importable bool   `json:"importable"`
}

// CreateHFImportRequest imports the chosen files of a ready listing as the
// model (Category, Name); each file keeps its repository path as rel_path.
type CreateHFImportRequest struct {
	RequestID string   `json:"request_id"`
	Category  string   `json:"category"`
	Name      string   `json:"name"`
	Paths     []string `json:"paths"`
}

// hfListing is one cached list request and, once the agent answered, its
// result. Entries are replaced, never changed in place, so a copy read under
// storageRuntime.mu stays consistent.
type hfListing struct {
	requestID, serverID, repo, revision string
	state                               string
	commit                              string
	files                               []AgentHFFileSpecDTO
	truncated                           bool
	errorCode                           string
	createdAt, expiresAt                time.Time
}

func (l hfListing) dto() HFListingDTO {
	dto := HFListingDTO{
		RequestID: l.requestID, State: l.state, Repo: l.repo, Revision: l.revision,
		Commit: l.commit, ErrorCode: l.errorCode, Files: make([]HFFileDTO, 0, len(l.files)), Truncated: l.truncated,
	}
	for _, f := range l.files {
		dto.Files = append(dto.Files, HFFileDTO{Path: f.Path, Size: f.Size, LFS: f.LFSSHA256 != "", Importable: routing.ValidStorageRelPath(f.Path)})
	}
	return dto
}

// pruneHFListingsLocked drops the expired listings and returns the servers
// that lost a pending request (their document changed). Call with
// storageRuntime.mu held.
func (s *Service) pruneHFListingsLocked(now time.Time) map[string]struct{} {
	var changed map[string]struct{}
	for id, l := range s.storage.hfListings {
		if now.Before(l.expiresAt) {
			continue
		}
		delete(s.storage.hfListings, id)
		if l.state == HFListingPending {
			if changed == nil {
				changed = map[string]struct{}{}
			}
			changed[l.serverID] = struct{}{}
		}
	}
	return changed
}

// pruneHFListings drops the expired listings and republishes the documents
// that lost a pending request (the sweeper runs it).
func (s *Service) pruneHFListings() {
	s.storage.mu.Lock()
	changed := s.pruneHFListingsLocked(s.clock().UTC())
	s.storage.mu.Unlock()
	for id := range changed {
		s.transferDocumentChanged(id)
	}
}

// pendingHFListRequests returns serverID's unexpired pending list requests,
// ordered by request id (the document's ETag must be stable).
func (s *Service) pendingHFListRequests(serverID string) []AgentHFListRequestDTO {
	now := s.clock().UTC()
	s.storage.mu.Lock()
	var out []AgentHFListRequestDTO
	for _, l := range s.storage.hfListings {
		if l.serverID == serverID && l.state == HFListingPending && now.Before(l.expiresAt) {
			out = append(out, AgentHFListRequestDTO{RequestID: l.requestID, Repo: l.repo, Revision: l.revision})
		}
	}
	s.storage.mu.Unlock()
	sort.Slice(out, func(i, k int) bool { return out[i].RequestID < out[k].RequestID })
	return out
}

// recordHFListResults stores the agent's list results. A result counts only
// from the server whose document carried the request and only while the
// request is pending: the agent re-sends a result in every report until the
// request leaves its document, so it is recorded once and the repeats are
// ignored. Recording takes the request out of the document, which is
// republished.
func (s *Service) recordHFListResults(_ context.Context, serverID string, results []AgentHFListResult) {
	if len(results) == 0 {
		return
	}
	now := s.clock().UTC()
	changed := false
	s.storage.mu.Lock()
	for _, res := range results {
		l, ok := s.storage.hfListings[res.RequestID]
		if !ok || l.serverID != serverID || l.state != HFListingPending || !now.Before(l.expiresAt) {
			continue
		}
		next := *l
		next.state, next.commit, next.files, next.truncated, next.errorCode = judgeHFListResult(res)
		// The listing stays importable for a full TTL after it arrived.
		next.expiresAt = now.Add(hfListingTTL)
		s.storage.hfListings[res.RequestID] = &next
		changed = true
	}
	s.storage.mu.Unlock()
	if changed {
		s.transferDocumentChanged(serverID)
	}
}

// judgeHFListResult turns an agent's list result into a listing state. A
// failure keeps a known code; a success must carry a full commit id and at
// most hfMaxListingFiles well-formed, distinct files, else the listing fails
// with hf.bad_response.
func judgeHFListResult(res AgentHFListResult) (state, commit string, files []AgentHFFileSpecDTO, truncated bool, code string) {
	if res.ErrorCode != "" {
		code = res.ErrorCode
		if !slices.Contains(hfListCodes, code) {
			code = storageErrHFBadResponse
		}
		return HFListingFailed, "", nil, false, code
	}
	bad := func(reason string) (string, string, []AgentHFFileSpecDTO, bool, string) {
		slog.Warn("storage hf listing: unusable result", "request_id", res.RequestID, "reason", reason)
		return HFListingFailed, "", nil, false, storageErrHFBadResponse
	}
	if !hfCommitRE.MatchString(res.Commit) {
		return bad("invalid commit")
	}
	if len(res.Files) > hfMaxListingFiles {
		return bad("too many files")
	}
	seen := make(map[string]struct{}, len(res.Files))
	files = make([]AgentHFFileSpecDTO, 0, len(res.Files))
	for _, f := range res.Files {
		if !validHFPath(f.Path) || f.Size < 0 || f.Size > maxStorageUploadFileSize {
			return bad("invalid file")
		}
		if f.LFSSHA256 != "" {
			if !validStorageSHA256(f.LFSSHA256) {
				return bad("invalid LFS SHA-256")
			}
		} else if !hfBlobIDRE.MatchString(f.BlobID) {
			return bad("invalid blob id")
		}
		if _, dup := seen[f.Path]; dup {
			return bad("duplicate file")
		}
		seen[f.Path] = struct{}{}
		files = append(files, AgentHFFileSpecDTO{Path: f.Path, Size: f.Size, LFSSHA256: f.LFSSHA256, BlobID: f.BlobID})
	}
	return HFListingReady, res.Commit, files, res.Truncated, ""
}

// RequestHFListing asks the storage server to list a repository (manage gate;
// the storage role must be effective with a models directory). The request is
// cached for hfListingTTL, put into the server's document and pushed; the
// browser polls HFListing for the result. A failed listing is final: a retry
// is a new request.
func (s *Service) RequestHFListing(ctx context.Context, principal auth.Token, serverID string, req HFListingRequest) (HFListingDTO, error) {
	srv, err := s.authorizeStorageManage(ctx, principal, serverID)
	if err != nil {
		return HFListingDTO{}, err
	}
	rev := req.Revision
	if rev == "" {
		rev = hfDefaultRevision
	}
	if !validHFRepo(req.Repo) || !validHFRevision(rev) {
		return HFListingDTO{}, ErrStorageHFInvalidRepo
	}
	if st := s.storageStatus(ctx, srv); !st.Effective || !st.ModelsDir {
		return HFListingDTO{}, ErrStorageDirNotConfigured
	}
	now := s.clock().UTC()
	l := &hfListing{
		requestID: "hfl_" + compactRandomHex(16), serverID: srv.ID, repo: req.Repo, revision: rev,
		state: HFListingPending, createdAt: now, expiresAt: now.Add(hfListingTTL),
	}
	if err := s.addHFListing(l, now); err != nil {
		return HFListingDTO{}, err
	}
	s.transferDocumentChanged(srv.ID)
	return l.dto(), nil
}

// addHFListing caches a new pending listing within the bounds: at most
// hfMaxPendingListingsPerServer pending per server, at most
// hfMaxCachedListings in all (the oldest answered listings make room first).
func (s *Service) addHFListing(l *hfListing, now time.Time) error {
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	if s.storage.hfListings == nil {
		s.storage.hfListings = map[string]*hfListing{}
	}
	// Expired pending requests leave the document with the push that follows.
	s.pruneHFListingsLocked(now)
	pending := 0
	for _, e := range s.storage.hfListings {
		if e.serverID == l.serverID && e.state == HFListingPending {
			pending++
		}
	}
	if pending >= hfMaxPendingListingsPerServer {
		return ErrStorageHFListingLimit
	}
	for len(s.storage.hfListings) >= hfMaxCachedListings {
		var oldest *hfListing
		for _, e := range s.storage.hfListings {
			if e.state != HFListingPending && (oldest == nil || e.createdAt.Before(oldest.createdAt)) {
				oldest = e
			}
		}
		if oldest == nil {
			return ErrStorageHFListingLimit
		}
		delete(s.storage.hfListings, oldest.requestID)
	}
	s.storage.hfListings[l.requestID] = l
	return nil
}

// hfListingOf returns a copy of serverID's unexpired listing requestID.
func (s *Service) hfListingOf(serverID, requestID string) (hfListing, bool) {
	now := s.clock().UTC()
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	l, ok := s.storage.hfListings[requestID]
	if !ok || l.serverID != serverID || !now.Before(l.expiresAt) {
		return hfListing{}, false
	}
	return *l, true
}

// HFListing returns a listing of the server (manage gate); an unknown or
// expired one is ErrStorageHFListingExpired.
func (s *Service) HFListing(ctx context.Context, principal auth.Token, serverID, requestID string) (HFListingDTO, error) {
	srv, err := s.authorizeStorageManage(ctx, principal, serverID)
	if err != nil {
		return HFListingDTO{}, err
	}
	l, ok := s.hfListingOf(srv.ID, requestID)
	if !ok {
		return HFListingDTO{}, ErrStorageHFListingExpired
	}
	return l.dto(), nil
}

// CreateHFImport imports chosen files of a ready listing into the storage
// server as a model (manage gate; the storage role must be effective with a
// models directory). Every path must be in the listing and be a valid
// rel_path (the file keeps its repository path); the volume must hold the
// files with the safety margin. The package is created ingesting (source
// huggingface, the listing's repo and commit) behind an hf_import job that is
// queued and started by releaseQueuedStorageJobs while the server is below
// its import cap. A package of the same key follows the upload rules.
func (s *Service) CreateHFImport(ctx context.Context, principal auth.Token, serverID string, req CreateHFImportRequest) (StorageJobDTO, error) {
	srv, err := s.authorizeStorageManage(ctx, principal, serverID)
	if err != nil {
		return StorageJobDTO{}, err
	}
	if !routing.ValidStorageCategory(req.Category) {
		return StorageJobDTO{}, storageHFImportInvalid("category must be one of %s", strings.Join(routing.StorageModelCategories, ", "))
	}
	if !routing.ValidStorageSegment(req.Name) {
		return StorageJobDTO{}, storageHFImportInvalid("name must be a safe segment")
	}
	if st := s.storageStatus(ctx, srv); !st.Effective || !st.ModelsDir {
		return StorageJobDTO{}, ErrStorageDirNotConfigured
	}
	listing, ok := s.hfListingOf(srv.ID, req.RequestID)
	if !ok {
		return StorageJobDTO{}, ErrStorageHFListingExpired
	}
	if listing.state != HFListingReady {
		return StorageJobDTO{}, ErrStorageHFListingNotReady
	}
	files, err := hfImportFiles(listing, req.Paths)
	if err != nil {
		return StorageJobDTO{}, err
	}
	var total int64
	for _, f := range files {
		total += f.Size
	}
	if err := s.checkStorageSpace(ctx, srv.ID, storageDirModels, total); err != nil {
		return StorageJobDTO{}, err
	}

	now := s.clock().UTC()
	pkg := routing.StoragePackage{
		ID: "spk_" + compactRandomHex(16), ServerID: srv.ID, Kind: routing.StorageKindModel, Category: req.Category,
		Name: req.Name, Source: routing.StorageSourceHuggingFace, HFRepo: listing.repo, HFRevision: listing.commit,
		State: routing.StoragePackageIngesting, CreatedBy: principal.UserID, SizeBytes: total, CreatedAt: now, UpdatedAt: now,
	}
	snap := StorageJobSnapshot{
		ID: pkg.ID, Kind: pkg.Kind, Category: pkg.Category, Name: pkg.Name,
		Files: make([]StorageSnapshotFile, 0, len(files)), HFRepo: listing.repo, HFCommit: listing.commit, HFFiles: files,
	}
	for _, f := range files {
		pkg.Files = append(pkg.Files, routing.StoragePackageFile{RelPath: f.RelPath, Size: f.Size, HFPath: f.Path})
		// An LFS file's SHA-256 is known from the listing: the outcome must
		// report exactly it (R29).
		snap.Files = append(snap.Files, StorageSnapshotFile{RelPath: f.RelPath, Size: f.Size, SHA256: f.LFSSHA256})
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return StorageJobDTO{}, err
	}
	job := routing.StorageJob{
		ID: "sjb_" + compactRandomHex(16), Kind: routing.StorageJobHFImport, State: routing.StorageJobQueued,
		InitiatedBy: principal.UserID, SourceServerID: srv.ID, PackageID: pkg.ID,
		PackageSnapshot: string(raw), BytesTotal: total, CreatedAt: now,
	}
	if err := s.insertStorageIngest(ctx, pkg, job); err != nil {
		return StorageJobDTO{}, err
	}
	if err := s.releaseQueuedStorageJobs(context.WithoutCancel(ctx), srv.ID); err != nil {
		// The sweeper releases it on its next pass.
		slog.Warn("storage hf import: releasing queued jobs failed", "server_id", srv.ID, "err", err)
	}
	if cur, err := s.routes.StorageJob(ctx, job.ID); err == nil {
		job = cur
	}
	return s.storageJobDTOs(ctx, []routing.StorageJob{job})[0], nil
}

// hfImportFiles resolves the chosen paths against the listing, ordered by
// path: 1 to hfMaxListingFiles distinct paths, each in the listing and a
// valid rel_path (checked like an upload's: unique and no path the directory
// of another, case-insensitively). Zero-byte files are allowed.
func hfImportFiles(listing hfListing, paths []string) ([]AgentHFFileSpecDTO, error) {
	if len(paths) == 0 || len(paths) > hfMaxListingFiles {
		return nil, storageHFImportInvalid("an import has 1 to %d files", hfMaxListingFiles)
	}
	byPath := make(map[string]AgentHFFileSpecDTO, len(listing.files))
	for _, f := range listing.files {
		byPath[f.Path] = f
	}
	sorted := slices.Clone(paths)
	slices.Sort(sorted)
	files := make([]AgentHFFileSpecDTO, 0, len(sorted))
	check := make([]UploadFileRequest, 0, len(sorted))
	for _, p := range sorted {
		f, ok := byPath[p]
		if !ok {
			return nil, storageHFImportInvalid("every path must be a file of the listing")
		}
		f.RelPath = p
		files = append(files, f)
		check = append(check, UploadFileRequest{RelPath: p, Size: f.Size})
	}
	if msg := checkStorageRelPaths(check); msg != "" {
		return nil, storageHFImportInvalid("%s", msg)
	}
	return files, nil
}

// storageImportCap is the server's concurrent import cap: its reported
// max_concurrent_transfers, defaultMaxConcurrentTransfers when unknown.
func (s *Service) storageImportCap(ctx context.Context, serverID string) (int, error) {
	caps, ok, err := s.routes.TransferCapabilities(ctx, serverID)
	if err != nil {
		return 0, err
	}
	if !ok || caps.StorageJSON == "" {
		return defaultMaxConcurrentTransfers, nil
	}
	var raw StorageCaps
	if json.Unmarshal([]byte(caps.StorageJSON), &raw) != nil || raw.MaxConcurrentTransfers <= 0 {
		return defaultMaxConcurrentTransfers, nil
	}
	return raw.MaxConcurrentTransfers, nil
}

// releaseQueuedStorageJobs starts serverID's queued agent-driven jobs, oldest
// first, while its running Hugging Face imports are below the server's cap
// (storageImportCap). Uploads never count and never queue; deletes are
// created running. It runs on every outcome, on job creation, after a cancel
// and in the sweeper. Starting happens under catalogMu with the store's
// conditional queued -> running transition, so two concurrent releases never
// start a job twice nor exceed the cap; the document is pushed after the
// lock is released when anything started.
func (s *Service) releaseQueuedStorageJobs(ctx context.Context, serverID string) error {
	s.storage.catalogMu.Lock()
	started, err := s.startQueuedStorageJobsLocked(ctx, serverID)
	s.storage.catalogMu.Unlock()
	if started {
		s.transferDocumentChanged(serverID)
	}
	return err
}

func (s *Service) startQueuedStorageJobsLocked(ctx context.Context, serverID string) (bool, error) {
	jobs, err := s.routes.ActiveStorageJobs(ctx)
	if err != nil {
		return false, err
	}
	running := 0
	var queued []routing.StorageJob
	for _, j := range jobs {
		if j.SourceServerID != serverID || j.Kind != routing.StorageJobHFImport {
			continue
		}
		switch j.State {
		case routing.StorageJobRunning:
			running++
		case routing.StorageJobQueued:
			queued = append(queued, j)
		}
	}
	if len(queued) == 0 {
		return false, nil
	}
	limit, err := s.storageImportCap(ctx, serverID)
	if err != nil {
		return false, err
	}
	started := false
	for _, j := range queued { // ActiveStorageJobs is oldest first
		if running >= limit {
			break
		}
		err := s.routes.StartStorageJob(ctx, j.ID, s.clock().UTC(), nil)
		if errors.Is(err, routing.ErrStorageJobNotQueued) || errors.Is(err, routing.ErrStorageJobNotFound) {
			continue // cancelled or started meanwhile
		}
		if err != nil {
			return started, err
		}
		running++
		started = true
	}
	return started, nil
}

// releaseAllQueuedStorageJobs runs releaseQueuedStorageJobs for every server
// with a queued job (the sweeper's pass).
func (s *Service) releaseAllQueuedStorageJobs(ctx context.Context, jobs []routing.StorageJob) {
	seen := map[string]struct{}{}
	for _, j := range jobs {
		if j.State != routing.StorageJobQueued {
			continue
		}
		if _, ok := seen[j.SourceServerID]; ok {
			continue
		}
		seen[j.SourceServerID] = struct{}{}
		if err := s.releaseQueuedStorageJobs(ctx, j.SourceServerID); err != nil {
			slog.Error("storage sweep: releasing queued jobs failed", "server_id", j.SourceServerID, "err", err)
		}
	}
}
