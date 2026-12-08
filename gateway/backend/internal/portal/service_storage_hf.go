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
	// hfMaxAnsweredListingsPerServer bounds the answered (ready or failed)
	// listings one server keeps: its own oldest makes room first, so one
	// server's churn does not evict another server's listings.
	hfMaxAnsweredListingsPerServer = 4
	// hfMaxCachedListingBytes is the budget for the agent-supplied data of
	// all cached listings (hfListing.bytes); the oldest answered listings
	// leave first when a result would exceed it.
	hfMaxCachedListingBytes = 32 << 20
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
	// bytes approximates the memory the listing's files hold.
	bytes int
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
	slices.SortFunc(out, func(a, b AgentHFListRequestDTO) int { return strings.Compare(a.RequestID, b.RequestID) })
	return out
}

// recordHFListResults stores the agent's list results. A result counts only
// from the server whose document carried the request and only while the
// request is pending: the agent re-sends a result in every report until the
// request leaves its document, so it is recorded once and the repeats are
// ignored (a map lookup). A result is judged outside storageRuntime.mu, which
// also serves every relayed upload chunk, and swapped in only if the request
// is still the same pending entry. Recording takes the request out of the
// document, which is republished.
func (s *Service) recordHFListResults(_ context.Context, serverID string, results []AgentHFListResult) {
	changed := false
	for _, res := range results {
		if s.recordHFListResult(serverID, res) {
			changed = true
		}
	}
	if changed {
		s.transferDocumentChanged(serverID)
	}
}

func (s *Service) recordHFListResult(serverID string, res AgentHFListResult) bool {
	pendingNow := func(now time.Time) (*hfListing, bool) {
		l, ok := s.storage.hfListings[res.RequestID]
		return l, ok && l.serverID == serverID && l.state == HFListingPending && now.Before(l.expiresAt)
	}
	s.storage.mu.Lock()
	l, ok := pendingNow(s.clock().UTC())
	s.storage.mu.Unlock()
	if !ok {
		return false
	}
	next := *l
	next.state, next.commit, next.files, next.truncated, next.errorCode = judgeHFListResult(res)
	next.bytes = hfListingBytes(next.files)
	now := s.clock().UTC()
	// The listing stays importable for a full TTL after it arrived.
	next.expiresAt = now.Add(hfListingTTL)
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	if cur, ok := pendingNow(now); !ok || cur != l {
		return false
	}
	s.storage.hfListings[res.RequestID] = &next
	s.trimHFListingsLocked(next.serverID, next.requestID)
	return true
}

// hfListingBytes approximates the memory a listing's files hold.
func hfListingBytes(files []AgentHFFileSpecDTO) int {
	n := 0
	for _, f := range files {
		n += len(f.Path) + len(f.LFSSHA256) + len(f.BlobID) + 64
	}
	return n
}

// trimHFListingsLocked enforces the answered-listing bounds after keep (an
// answered listing of serverID) was stored: serverID keeps at most
// hfMaxAnsweredListingsPerServer answered listings (its oldest leave), and
// all listings together stay within hfMaxCachedListingBytes (the oldest
// answered listings of any server leave). keep itself is never evicted.
// Call with storageRuntime.mu held.
func (s *Service) trimHFListingsLocked(serverID, keep string) {
	for s.answeredListingsOfLocked(serverID) > hfMaxAnsweredListingsPerServer {
		victim := s.oldestAnsweredListingLocked(keep, func(e *hfListing) bool { return e.serverID == serverID })
		if victim == nil {
			break
		}
		delete(s.storage.hfListings, victim.requestID)
	}
	for s.cachedListingBytesLocked() > hfMaxCachedListingBytes {
		victim := s.oldestAnsweredListingLocked(keep, func(*hfListing) bool { return true })
		if victim == nil {
			return
		}
		delete(s.storage.hfListings, victim.requestID)
	}
}

// oldestAnsweredListingLocked is the oldest answered listing other than keep
// that match accepts (nil when there is none). Call with storageRuntime.mu held.
func (s *Service) oldestAnsweredListingLocked(keep string, match func(*hfListing) bool) *hfListing {
	var oldest *hfListing
	for _, e := range s.storage.hfListings {
		if e.state == HFListingPending || e.requestID == keep || !match(e) {
			continue
		}
		if oldest == nil || e.createdAt.Before(oldest.createdAt) {
			oldest = e
		}
	}
	return oldest
}

// answeredListingsOfLocked counts serverID's answered listings. Call with
// storageRuntime.mu held.
func (s *Service) answeredListingsOfLocked(serverID string) int {
	answered := 0
	for _, e := range s.storage.hfListings {
		if e.serverID == serverID && e.state != HFListingPending {
			answered++
		}
	}
	return answered
}

// cachedListingBytesLocked sums the bytes of every cached listing. Call with
// storageRuntime.mu held.
func (s *Service) cachedListingBytesLocked() int {
	total := 0
	for _, e := range s.storage.hfListings {
		total += e.bytes
	}
	return total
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
	files, reason := judgeHFListFiles(res.Files)
	if reason != "" {
		return bad(reason)
	}
	return HFListingReady, res.Commit, files, res.Truncated, ""
}

// judgeHFListFiles checks every listed file (valid path and size, an LFS
// SHA-256 or else a blob id, no duplicate path) and returns them stripped to
// their listed fields, or the reason the first bad one is unusable.
func judgeHFListFiles(in []AgentHFFileSpecDTO) ([]AgentHFFileSpecDTO, string) {
	seen := make(map[string]struct{}, len(in))
	files := make([]AgentHFFileSpecDTO, 0, len(in))
	for _, f := range in {
		if reason := hfListFileProblem(f); reason != "" {
			return nil, reason
		}
		if _, dup := seen[f.Path]; dup {
			return nil, "duplicate file"
		}
		seen[f.Path] = struct{}{}
		files = append(files, AgentHFFileSpecDTO{Path: f.Path, Size: f.Size, LFSSHA256: f.LFSSHA256, BlobID: f.BlobID})
	}
	return files, ""
}

// hfListFileProblem is why one listed file is unusable ("" when it is fine).
func hfListFileProblem(f AgentHFFileSpecDTO) string {
	if !validHFPath(f.Path) || f.Size < 0 || f.Size > maxStorageUploadFileSize {
		return "invalid file"
	}
	if f.LFSSHA256 != "" {
		if !validStorageSHA256(f.LFSSHA256) {
			return "invalid LFS SHA-256"
		}
		return ""
	}
	if !hfBlobIDRE.MatchString(f.BlobID) {
		return "invalid blob id"
	}
	return ""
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
	if s.pendingListingsOfLocked(l.serverID) >= hfMaxPendingListingsPerServer {
		return ErrStorageHFListingLimit
	}
	for len(s.storage.hfListings) >= hfMaxCachedListings {
		oldest := s.oldestAnsweredListingLocked("", func(*hfListing) bool { return true })
		if oldest == nil {
			return ErrStorageHFListingLimit
		}
		delete(s.storage.hfListings, oldest.requestID)
	}
	s.storage.hfListings[l.requestID] = l
	return nil
}

// pendingListingsOfLocked counts serverID's pending listings. Call with
// storageRuntime.mu held.
func (s *Service) pendingListingsOfLocked(serverID string) int {
	pending := 0
	for _, e := range s.storage.hfListings {
		if e.serverID == serverID && e.state == HFListingPending {
			pending++
		}
	}
	return pending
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
	if err := validateHFImportNaming(req); err != nil {
		return StorageJobDTO{}, err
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
	// Queued and running imports will need their bytes too: each import is
	// checked against the free space minus theirs, so a queue of imports does
	// not all pass against the same free bytes and fail late on the agent
	// (hf.no_space). A running import's downloaded part is counted twice,
	// which errs on the safe side.
	pending, err := s.activeImportBytes(ctx, srv.ID)
	if err != nil {
		return StorageJobDTO{}, err
	}
	if err := s.checkStorageSpace(ctx, srv.ID, storageDirModels, total+pending); err != nil {
		return StorageJobDTO{}, err
	}

	pkg, job, err := s.hfImportRecords(principal, req, srv.ID, listing, files, total)
	if err != nil {
		return StorageJobDTO{}, err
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

// validateHFImportNaming checks the category and name of an import request.
func validateHFImportNaming(req CreateHFImportRequest) error {
	if !routing.ValidStorageCategory(req.Category) {
		return storageHFImportInvalid("category must be one of %s", strings.Join(routing.StorageModelCategories, ", "))
	}
	if !routing.ValidStorageSegment(req.Name) {
		return storageHFImportInvalid("name must be a safe segment")
	}
	return nil
}

// hfImportRecords builds the ingesting package and the queued hf_import job of
// an import: the LFS SHA-256 of a file is known from the listing, so the
// outcome must report exactly it (recordIngestOutcome checks).
func (s *Service) hfImportRecords(principal auth.Token, req CreateHFImportRequest, serverID string, listing hfListing, files []AgentHFFileSpecDTO, total int64) (routing.StoragePackage, routing.StorageJob, error) {
	now := s.clock().UTC()
	pkg := routing.StoragePackage{
		ID: "spk_" + compactRandomHex(16), ServerID: serverID, Kind: routing.StorageKindModel, Category: req.Category,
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
		// report exactly it (recordIngestOutcome checks).
		snap.Files = append(snap.Files, StorageSnapshotFile{RelPath: f.RelPath, Size: f.Size, SHA256: f.LFSSHA256})
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return routing.StoragePackage{}, routing.StorageJob{}, err
	}
	job := routing.StorageJob{
		ID: "sjb_" + compactRandomHex(16), Kind: routing.StorageJobHFImport, State: routing.StorageJobQueued,
		InitiatedBy: principal.UserID, SourceServerID: serverID, PackageID: pkg.ID,
		PackageSnapshot: string(raw), BytesTotal: total, CreatedAt: now,
	}
	return pkg, job, nil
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

// activeImportBytes sums the BytesTotal of serverID's queued and running
// Hugging Face imports.
func (s *Service) activeImportBytes(ctx context.Context, serverID string) (int64, error) {
	jobs, err := s.routes.ActiveStorageJobs(ctx)
	if err != nil {
		return 0, err
	}
	var n int64
	for _, j := range jobs {
		if j.SourceServerID == serverID && j.Kind == routing.StorageJobHFImport {
			n += j.BytesTotal
		}
	}
	return n, nil
}
