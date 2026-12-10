// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	codeStorageCatalogFailed    = "storage.catalog_failed"
	codeStorageJobFailed        = "storage.job_failed"
	codeStorageCopyFailed       = "storage.copy_failed"
	codeStorageInstalledFailed  = "storage.installed_failed"
	codeStorageUploadFailed     = "storage.upload_failed"
	codeStorageAgentUnreachable = "storage.agent_unreachable"
	codeStorageAgentBadResponse = "storage.agent_bad_response"
	codeStorageUploadPending    = "storage.upload_pending"
	codeStorageLengthRequired   = "storage.length_required"
	codeStorageChunkIncomplete  = "storage.chunk_incomplete"
	codeStorageHFFailed         = "storage.hf_failed"
	// codeUploadInvalidRequest is the listener-style code of a malformed chunk
	// request (bad index, offset or query).
	codeUploadInvalidRequest = "upload.invalid_request"
	// maxStorageHFBodyBytes bounds an import request: up to 2 000 paths of
	// up to 512 bytes each.
	maxStorageHFBodyBytes      = 4 << 20
	msgStorageAgentUnreachable = "the storage server's listener cannot be reached"
)

var portalStorageErrRows = []errRow{
	{err: portal.ErrStorageManageForbidden, status: http.StatusForbidden, code: "storage.manage_forbidden", msg: "managing this storage server is not allowed"},
	{err: portal.ErrStoragePackageBusy, status: http.StatusConflict, code: "storage.package_busy", msg: "the package is being changed; try again once that is finished"},
	{err: routing.ErrStoragePackageNotFound, status: http.StatusNotFound, code: "storage.package_not_found", msg: "package not found"},
	{err: routing.ErrStorageJobFinished, status: http.StatusConflict, code: "storage.job_finished", msg: "the job has already finished"},
	{err: portal.ErrStorageUploadInvalid, status: http.StatusBadRequest, code: "storage.upload_invalid", msgFn: storageUploadInvalidMsg},
	{err: portal.ErrStorageVersionNotAllowed, status: http.StatusBadRequest, code: "storage.version_not_allowed", msg: "a model package has no version"},
	{err: portal.ErrStorageDirNotConfigured, status: http.StatusConflict, code: "storage.dir_not_configured", msg: "the storage server has no active storage directory for this package kind"},
	{err: portal.ErrStorageSpaceUnknown, status: http.StatusConflict, code: "storage.space_unknown", msg: "the free space of the storage directory is not known"},
	{err: portal.ErrStorageSpaceInsufficient, status: http.StatusConflict, code: "storage.space_insufficient", msg: "the storage directory does not have enough free space"},
	{err: portal.ErrStorageNoSecurePath, status: http.StatusConflict, code: "storage.no_secure_path", msg: "the gateway has no secure path to the storage server's listener (TLS, NetBird or loopback)"},
	{err: routing.ErrStoragePackageExists, status: http.StatusConflict, code: "storage.package_exists", msg: "a package with this name already exists"},
	{err: portal.ErrStorageUploadNotFound, status: http.StatusNotFound, code: "storage.upload_not_found", msg: "upload not found"},
	{err: portal.ErrStorageAgentUnreachable, status: http.StatusBadGateway, code: codeStorageAgentUnreachable, msg: msgStorageAgentUnreachable},
	{err: portal.ErrStorageHFInvalidRepo, status: http.StatusBadRequest, code: "storage.hf_invalid_repo", msg: "the repository or revision is not a valid Hugging Face name"},
	{err: portal.ErrStorageHFListingExpired, status: http.StatusGone, code: "storage.hf_listing_expired", msg: "the listing is unknown or has expired; list the repository again"},
	{err: portal.ErrStorageHFListingNotReady, status: http.StatusConflict, code: "storage.hf_listing_not_ready", msg: "the listing is still pending or has failed"},
	{err: portal.ErrStorageHFListingLimit, status: http.StatusTooManyRequests, code: "storage.hf_listing_limit", msg: "too many listings are pending; try again shortly"},
	{err: portal.ErrStorageHFImportInvalid, status: http.StatusBadRequest, code: "storage.hf_import_invalid", msgFn: storageHFImportInvalidMsg},
	{err: portal.ErrStoragePackageNotReady, status: http.StatusConflict, code: "storage.package_not_ready", msg: "the package is not ready to be copied"},
	{err: portal.ErrStorageCopyInvalid, status: http.StatusBadRequest, code: "storage.copy_invalid", msgFn: storageCopyInvalidMsg},
	{err: portal.ErrInstalledPackagesUnsupported, status: http.StatusConflict, code: "storage.installed_packages_unsupported", msg: "the agent of this server does not report installed packages"},
	{err: portal.ErrInstalledPackageNotFound, status: http.StatusNotFound, code: "storage.installed_package_not_found", msg: "installed package not found"},
	{err: portal.ErrSMTPKeyRequired, status: http.StatusConflict, code: "storage.secret_key_required", msg: "an encryption key is required to keep upload secrets on a disk-backed store"},
}

// storageUploadInvalidMsg is the validation detail wrapped in an
// ErrStorageUploadInvalid.
func storageUploadInvalidMsg(err error) string {
	return strings.TrimPrefix(err.Error(), portal.ErrStorageUploadInvalid.Error()+": ")
}

// storageHFImportInvalidMsg is the validation detail wrapped in an
// ErrStorageHFImportInvalid.
func storageHFImportInvalidMsg(err error) string {
	return strings.TrimPrefix(err.Error(), portal.ErrStorageHFImportInvalid.Error()+": ")
}

// storageCopyInvalidMsg is the validation detail wrapped in an
// ErrStorageCopyInvalid.
func storageCopyInvalidMsg(err error) string {
	return strings.TrimPrefix(err.Error(), portal.ErrStorageCopyInvalid.Error()+": ")
}

func writePortalStorageError(w http.ResponseWriter, err error, defaultCode string) {
	writeMappedError(w, err, portalStorageErrRows, http.StatusInternalServerError, defaultCode, "storage request failed")
}

// handlePortalStorageServerItem backs the storage catalog routes under
// /api/portal/storage-servers/{id}: GET .../packages, DELETE
// .../packages/{pkg}, GET .../jobs?active=1&limit=N, and the upload routes
// POST .../uploads, GET .../uploads/{job} and PUT
// .../uploads/{job}/files/{index}?offset=N, and the Hugging Face routes POST
// .../hf/listings, GET .../hf/listings/{rid} and POST .../hf/imports, and the
// copy routes GET .../packages/{pkg}/copy-targets and POST
// .../packages/{pkg}/copies.
func (s *Server) handlePortalStorageServerItem(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok {
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/portal/storage-servers/"), "/")
	parts := strings.Split(rest, "/")
	if parts[0] == "" {
		http.NotFound(w, r)
		return
	}
	serverID := parts[0]
	switch {
	case len(parts) == 2 && parts[1] == "packages":
		s.handleStorageCatalog(w, r, token, serverID)
	case len(parts) == 3 && parts[1] == "packages" && parts[2] != "":
		s.handleStoragePackageDelete(w, r, token, serverID, parts[2])
	case len(parts) == 2 && parts[1] == "jobs":
		s.handleStorageJobList(w, r, token, serverID)
	case len(parts) == 4 && parts[1] == "packages" && parts[2] != "" && parts[3] == "copy-targets":
		s.handleStorageCopyTargets(w, r, token, serverID, parts[2])
	case len(parts) == 4 && parts[1] == "packages" && parts[2] != "" && parts[3] == "copies":
		s.handleStorageCopies(w, r, token, serverID, parts[2])
	case len(parts) == 2 && parts[1] == "mirror":
		s.handleStorageMirror(w, r, token, serverID)
	case len(parts) == 3 && parts[1] == "mirror" && parts[2] == "cache-deletes":
		s.handleStorageMirrorCacheDeletes(w, r, token, serverID)
	case len(parts) >= 3 && parts[1] == "mirror" && parts[2] == "cache-listings":
		s.handleStorageMirrorCacheListings(w, r, token, serverID, parts[3:])
	case len(parts) >= 2 && parts[1] == "uploads":
		s.handlePortalStorageUploads(w, r, token, serverID, parts[2:])
	case len(parts) >= 3 && parts[1] == "hf":
		s.handlePortalStorageHF(w, r, token, serverID, parts[2:])
	default:
		http.NotFound(w, r)
	}
}

// handleStorageCatalog serves GET .../packages.
func (s *Server) handleStorageCatalog(w http.ResponseWriter, r *http.Request, token auth.Token, serverID string) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	dto, err := s.Portal.StorageCatalog(r.Context(), token, serverID)
	if err != nil {
		writePortalStorageError(w, err, codeStorageCatalogFailed)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

// handleStoragePackageDelete serves DELETE .../packages/{pkg}.
func (s *Server) handleStoragePackageDelete(w http.ResponseWriter, r *http.Request, token auth.Token, serverID, pkg string) {
	if !requireMethod(w, r, http.MethodDelete) {
		return
	}
	job, err := s.Portal.DeleteStoragePackage(r.Context(), token, serverID, pkg)
	if err != nil {
		writePortalStorageError(w, err, codeStorageJobFailed)
		return
	}
	writeJSON(w, http.StatusOK, job)
}

// handleStorageJobList serves GET .../jobs?active=1&limit=N.
func (s *Server) handleStorageJobList(w http.ResponseWriter, r *http.Request, token auth.Token, serverID string) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	active, limit, ok := parseStorageJobQuery(w, r)
	if !ok {
		return
	}
	jobs, err := s.Portal.StorageJobs(r.Context(), token, serverID, active, limit)
	if err != nil {
		writePortalStorageError(w, err, codeStorageJobFailed)
		return
	}
	s.overlayStorageProgress(jobs)
	writeJSON(w, http.StatusOK, map[string]any{"data": jobs})
}

// handleStorageCopyTargets serves GET .../packages/{pkg}/copy-targets.
func (s *Server) handleStorageCopyTargets(w http.ResponseWriter, r *http.Request, token auth.Token, serverID, pkg string) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	targets, err := s.Portal.CopyTargets(r.Context(), token, serverID, pkg)
	if err != nil {
		writePortalStorageError(w, err, codeStorageCopyFailed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": targets})
}

// handleStorageCopies serves POST .../packages/{pkg}/copies.
func (s *Server) handleStorageCopies(w http.ResponseWriter, r *http.Request, token auth.Token, serverID, pkg string) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var req portal.CreateCopyJobsRequest
	if !decodeStorageHFJSON(w, r, &req) {
		return
	}
	results, err := s.Portal.CreateCopyJobs(r.Context(), token, serverID, pkg, req)
	if err != nil {
		writePortalStorageError(w, err, codeStorageCopyFailed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": results})
}

// parseStorageJobQuery reads ?active=1&limit=N of a job list; a bad limit is
// answered 400 here.
func parseStorageJobQuery(w http.ResponseWriter, r *http.Request) (active bool, limit int, ok bool) {
	q := r.URL.Query()
	active = q.Get("active") == "1" || q.Get("active") == "true"
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			writeJSON(w, http.StatusBadRequest, apierror.Response("storage.invalid_limit", "limit must be a non-negative integer", ""))
			return false, 0, false
		}
		limit = n
	}
	return active, limit, true
}

// overlayStorageProgress sets the live progress of every running job.
func (s *Server) overlayStorageProgress(jobs []portal.StorageJobDTO) {
	for i := range jobs {
		if jobs[i].State != routing.StorageJobRunning {
			continue
		}
		if p, ok := s.storageProgress.Get(jobs[i].ID); ok {
			jobs[i].Progress = &p
		}
	}
}

// handlePortalServerStorageJobs backs GET
// /api/portal/servers/{id}/storage-jobs?active=1&limit=N: the copy jobs onto
// an AI server the caller can see, with live progress.
func (s *Server) handlePortalServerStorageJobs(w http.ResponseWriter, r *http.Request, token auth.Token, serverID string) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	active, limit, ok := parseStorageJobQuery(w, r)
	if !ok {
		return
	}
	jobs, err := s.Portal.ServerStorageJobs(r.Context(), token, serverID, active, limit)
	if err != nil {
		writePortalStorageError(w, err, codeStorageJobFailed)
		return
	}
	s.overlayStorageProgress(jobs)
	writeJSON(w, http.StatusOK, map[string]any{"data": jobs})
}

// handlePortalServerInstalledPackages backs GET
// /api/portal/servers/{id}/installed-packages (the agent's installed inventory)
// and DELETE .../installed-packages/{installJobId} (202 with the running
// delete_installed job). Both are behind authorizeServer.
func (s *Server) handlePortalServerInstalledPackages(w http.ResponseWriter, r *http.Request, token auth.Token, serverID string, rest []string) {
	switch {
	case len(rest) == 0:
		if !requireMethod(w, r, http.MethodGet) {
			return
		}
		dto, err := s.Portal.InstalledPackages(r.Context(), token, serverID)
		if err != nil {
			writePortalStorageError(w, err, codeStorageInstalledFailed)
			return
		}
		writeJSON(w, http.StatusOK, dto)
	case len(rest) == 1 && rest[0] != "":
		if !requireMethod(w, r, http.MethodDelete) {
			return
		}
		job, err := s.Portal.DeleteInstalledPackage(r.Context(), token, serverID, rest[0])
		if err != nil {
			writePortalStorageError(w, err, codeStorageInstalledFailed)
			return
		}
		s.overlayStorageProgress([]portal.StorageJobDTO{job})
		writeJSON(w, http.StatusAccepted, job)
	default:
		http.NotFound(w, r)
	}
}

// handlePortalStorageJobItem backs POST /api/portal/storage-jobs/{job}/cancel.
func (s *Server) handlePortalStorageJobItem(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok {
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/portal/storage-jobs/"), "/")
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] != "cancel" {
		http.NotFound(w, r)
		return
	}
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	if err := s.Portal.CancelStorageJob(r.Context(), token, parts[0]); err != nil {
		writePortalStorageError(w, err, codeStorageJobFailed)
		return
	}
	s.storageProgress.Forget(parts[0])
	w.WriteHeader(http.StatusNoContent)
}

// handlePortalStorageUploads backs the upload routes of one storage server;
// rest is the path after .../uploads. Every route is behind the manage gate.
func (s *Server) handlePortalStorageUploads(w http.ResponseWriter, r *http.Request, token auth.Token, serverID string, rest []string) {
	switch {
	case len(rest) == 0:
		s.handleStorageUploadCreate(w, r, token, serverID)
	case len(rest) == 1 && rest[0] != "":
		s.handleStorageUploadStatus(w, r, token, serverID, rest[0])
	case len(rest) == 3 && rest[0] != "" && rest[1] == "files":
		if !requireMethod(w, r, http.MethodPut) {
			return
		}
		s.relayStorageUploadChunk(w, r, token, serverID, rest[0], rest[2])
	default:
		http.NotFound(w, r)
	}
}

// handleStorageUploadCreate serves POST .../uploads.
func (s *Server) handleStorageUploadCreate(w http.ResponseWriter, r *http.Request, token auth.Token, serverID string) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	raw, ok := readRawJSON(w, r)
	if !ok {
		return
	}
	var req portal.CreateStorageUploadRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, apierror.Response(codeRequestInvalidJSON, err.Error(), ""))
		return
	}
	dto, err := s.Portal.CreateStorageUpload(r.Context(), token, serverID, req)
	if err != nil {
		writePortalStorageError(w, err, codeStorageUploadFailed)
		return
	}
	writeJSON(w, http.StatusCreated, dto)
}

// handleStorageUploadStatus serves GET .../uploads/{job}.
func (s *Server) handleStorageUploadStatus(w http.ResponseWriter, r *http.Request, token auth.Token, serverID, jobID string) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	t, err := s.Portal.StorageUploadTarget(r.Context(), token, serverID, jobID)
	if err != nil {
		writePortalStorageError(w, err, codeStorageUploadFailed)
		return
	}
	status, err := s.storageListenerClient().Status(r.Context(), t, jobID)
	if err != nil {
		writeStorageListenerError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, status)
}

// handlePortalStorageHF backs the Hugging Face routes of one storage server;
// rest is the path after .../hf. Every route is behind the manage gate.
func (s *Server) handlePortalStorageHF(w http.ResponseWriter, r *http.Request, token auth.Token, serverID string, rest []string) {
	switch {
	case len(rest) == 1 && rest[0] == "listings":
		s.handleStorageHFListingCreate(w, r, token, serverID)
	case len(rest) == 2 && rest[0] == "listings" && rest[1] != "":
		s.handleStorageHFListingGet(w, r, token, serverID, rest[1])
	case len(rest) == 1 && rest[0] == "imports":
		s.handleStorageHFImportCreate(w, r, token, serverID)
	default:
		http.NotFound(w, r)
	}
}

// handleStorageHFListingCreate serves POST .../hf/listings.
func (s *Server) handleStorageHFListingCreate(w http.ResponseWriter, r *http.Request, token auth.Token, serverID string) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var req portal.HFListingRequest
	if !decodeStorageHFJSON(w, r, &req) {
		return
	}
	dto, err := s.Portal.RequestHFListing(r.Context(), token, serverID, req)
	if err != nil {
		writePortalStorageError(w, err, codeStorageHFFailed)
		return
	}
	writeJSON(w, http.StatusCreated, dto)
}

// handleStorageHFListingGet serves GET .../hf/listings/{rid}.
func (s *Server) handleStorageHFListingGet(w http.ResponseWriter, r *http.Request, token auth.Token, serverID, rid string) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	dto, err := s.Portal.HFListing(r.Context(), token, serverID, rid)
	if err != nil {
		writePortalStorageError(w, err, codeStorageHFFailed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, dto)
}

// handleStorageHFImportCreate serves POST .../hf/imports.
func (s *Server) handleStorageHFImportCreate(w http.ResponseWriter, r *http.Request, token auth.Token, serverID string) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var req portal.CreateHFImportRequest
	if !decodeStorageHFJSON(w, r, &req) {
		return
	}
	job, err := s.Portal.CreateHFImport(r.Context(), token, serverID, req)
	if err != nil {
		writePortalStorageError(w, err, codeStorageHFFailed)
		return
	}
	writeJSON(w, http.StatusCreated, job)
}

// decodeStorageHFJSON reads a JSON body of at most maxStorageHFBodyBytes
// into v; a body that is not JSON is answered 400 here.
func decodeStorageHFJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	raw, ok := readRawJSONLimit(w, r, maxStorageHFBodyBytes)
	if !ok {
		return false
	}
	if err := json.Unmarshal(raw, v); err != nil {
		writeJSON(w, http.StatusBadRequest, apierror.Response(codeRequestInvalidJSON, err.Error(), ""))
		return false
	}
	return true
}

// relayStorageUploadChunk streams one chunk (PUT .../files/{index}?offset=N)
// to the storage listener: the body is capped at StorageUploadChunkBytes and
// passed through as it arrives with its Content-Length, never buffered. A
// relayed chunk feeds the upload's idle timeout.
func (s *Server) relayStorageUploadChunk(w http.ResponseWriter, r *http.Request, token auth.Token, serverID, jobID, rawIndex string) {
	index, err := strconv.Atoi(rawIndex)
	offsets := r.URL.Query()["offset"]
	if err != nil || index < 0 || len(offsets) != 1 {
		writeStorageListenerCode(w, http.StatusBadRequest, codeUploadInvalidRequest, nil, "")
		return
	}
	offset, err := strconv.ParseInt(offsets[0], 10, 64)
	if err != nil || offset < 0 {
		writeStorageListenerCode(w, http.StatusBadRequest, codeUploadInvalidRequest, nil, "")
		return
	}
	if r.ContentLength < 0 {
		writeJSON(w, http.StatusLengthRequired, apierror.Response(codeStorageLengthRequired, "a chunk needs a Content-Length", ""))
		return
	}
	if r.ContentLength > portal.StorageUploadChunkBytes {
		writeStorageListenerCode(w, http.StatusRequestEntityTooLarge, "upload.chunk_too_large", nil, "")
		return
	}
	t, err := s.Portal.StorageUploadTarget(r.Context(), token, serverID, jobID)
	if err != nil {
		writePortalStorageError(w, err, codeStorageUploadFailed)
		return
	}
	// The main server's whole-request read and write timeouts (30 s) would cut
	// any chunk slower than about 2 Mbit/s end to end, and nginx streams the
	// body at the browser's pace. They are lifted for this request only: the
	// body read deadline is re-armed before every read (a stalled browser is
	// still cut after storageRelayBodyIdle without a byte) and cleared once the
	// body is complete (the server's background read for a client hang-up
	// must not time out while the listener works), the write deadline is
	// cleared while the listener works (the transport bounds its answer) and
	// re-armed for writing the response. There is no overall deadline.
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})
	mb := http.MaxBytesReader(w, r.Body, portal.StorageUploadChunkBytes)
	defer mb.Close()
	body := &relayIdleReader{r: mb, rc: rc, idle: storageRelayBodyIdle}
	res, err := s.storageListenerClient().PutChunk(r.Context(), t, jobID, index, offset, body, r.ContentLength)
	_ = rc.SetWriteDeadline(time.Now().Add(storageRelayBodyIdle))
	if err != nil {
		if body.failed() {
			// The browser's body stopped or broke, not the listener. A read
			// timeout also cancels the request context, so this is checked
			// before the context; for a client that is gone the write is
			// simply lost.
			writeJSON(w, http.StatusRequestTimeout, apierror.Response(codeStorageChunkIncomplete, "the chunk body stopped arriving", ""))
			return
		}
		writeStorageListenerError(w, r, err)
		return
	}
	s.Portal.NoteUploadChunk(jobID, time.Now().UTC())
	writeJSON(w, http.StatusOK, res)
}

// storageRelayBodyIdle is the longest a relayed chunk body may go without a
// byte (the agent listener's own body idle limit is the same idea). A var so
// a test can shorten it.
var storageRelayBodyIdle = 60 * time.Second

// relayIdleReader re-arms the connection's read deadline before every read
// of a relayed chunk body, clears it at the end of the body, and remembers
// whether a read failed (anything but EOF), so a stalled or broken browser
// body is told apart from a listener failure.
type relayIdleReader struct {
	r    io.Reader
	rc   *http.ResponseController
	idle time.Duration
	bad  atomic.Bool
}

func (i *relayIdleReader) Read(p []byte) (int, error) {
	_ = i.rc.SetReadDeadline(time.Now().Add(i.idle))
	n, err := i.r.Read(p)
	switch {
	case errors.Is(err, io.EOF):
		_ = i.rc.SetReadDeadline(time.Time{})
	case err != nil:
		i.bad.Store(true)
	}
	return n, err
}

func (i *relayIdleReader) failed() bool { return i.bad.Load() }

// storageListenerClient returns the server's relay client, built on first
// use with the portal's CA bundle unless one was set already (tests).
func (s *Server) storageListenerClient() *storageListenerClient {
	s.storageListenerOnce.Do(func() {
		if s.storageListener == nil {
			s.storageListener = newStorageListenerClient(s.Portal.CertificateCABundlePEM)
		}
	})
	return s.storageListener
}

// storageListenerMessages are the messages of the listener codes the browser
// may see: a code listed here is relayed as the listener sent it, any other
// code (the agent is semi-trusted) becomes storage.agent_bad_response.
var storageListenerMessages = map[string]string{
	codeUploadInvalidRequest: "the chunk request is invalid",
	"upload.offset_mismatch": "the offset is not the number of bytes already received",
	"upload.chunk_too_large": "the chunk is larger than the chunk size",
	"upload.size_exceeded":   "the chunk would exceed the file's size",
	"upload.hash_mismatch":   "the file does not match its expected SHA-256",
	"upload.session_failed":  "the upload has failed",
	"upload.no_space":        "the storage server has no space for the upload",
	"upload.io_failed":       "the storage server could not write the chunk; retry",
	"upload.unauthorized":    "the storage server refused the gateway's upload secret",
}

// writeStorageListenerCode writes a listener answer to the browser: the
// gateway's error envelope (error.code, error.message) plus the listener's
// own fields as it sent them (code, received_bytes, error_code), so an
// offset mismatch carries the bytes to resume from and a failed session its
// job error code.
// The caller has checked that code is in storageListenerMessages; a job
// error code that does not look like one is dropped (storageJobErrorCodeShape).
func writeStorageListenerCode(w http.ResponseWriter, status int, code string, receivedBytes *int64, errorCode string) {
	if !storageJobErrorCodeShape(errorCode) {
		errorCode = ""
	}
	writeJSON(w, status, storageListenerErrorBody{
		Error:         apierror.ErrorBody{Code: code, Message: storageListenerMessages[code]},
		Code:          code,
		ReceivedBytes: receivedBytes,
		ErrorCode:     errorCode,
	})
}

// maxRelayedErrorCodeLen bounds a job error code relayed from the listener.
const maxRelayedErrorCodeLen = 64

// storageJobErrorCodeShape reports whether s looks like a job error code the
// browser may be shown: at most maxRelayedErrorCodeLen bytes of lowercase
// ASCII letters, digits, '.' and '_'.
func storageJobErrorCodeShape(s string) bool {
	if s == "" || len(s) > maxRelayedErrorCodeLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '.' && c != '_' {
			return false
		}
	}
	return true
}

type storageListenerErrorBody struct {
	Error         apierror.ErrorBody `json:"error"`
	Code          string             `json:"code"`
	ReceivedBytes *int64             `json:"received_bytes,omitempty"`
	ErrorCode     string             `json:"error_code,omitempty"`
}

// writeStorageListenerError maps a relay failure. A session the listener
// does not know yet (its document is still being applied) is 409
// storage.upload_pending with Retry-After: 1; the listener's 400, 409, 413
// and 507 answers are relayed with their status and codes when the code is
// one of storageListenerMessages (else 502 storage.agent_bad_response); its 500
// upload.io_failed and 401 upload.unauthorized become 502 with the same code
// (the browser can only retry; a 401 from a portal route would read as a lost
// session); no HTTP answer at all is 502 storage.agent_unreachable. A
// browser that went away gets nothing.
func writeStorageListenerError(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil && errors.Is(err, r.Context().Err()) {
		return
	}
	if errors.Is(err, errStorageAgentUnreachable) {
		writeJSON(w, http.StatusBadGateway, apierror.Response(codeStorageAgentUnreachable, msgStorageAgentUnreachable, ""))
		return
	}
	var le *storageListenerError
	if !errors.As(err, &le) {
		slog.Error("storage upload relay failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, apierror.Response(codeStorageUploadFailed, "the upload request could not be relayed", ""))
		return
	}
	switch {
	case le.Status == http.StatusNotFound && le.Code == "upload.session_unknown":
		w.Header().Set("Retry-After", "1")
		writeJSON(w, http.StatusConflict, apierror.Response(codeStorageUploadPending, "the storage server is not ready for this upload yet; retry", ""))
	case storageListenerMessages[le.Code] == "":
		// No code, or one the gateway does not know: never relayed verbatim.
		writeJSON(w, http.StatusBadGateway, apierror.Response(codeStorageAgentBadResponse, "the storage server's listener gave an unexpected answer", ""))
	case le.Status == http.StatusInternalServerError, le.Status == http.StatusUnauthorized:
		writeStorageListenerCode(w, http.StatusBadGateway, le.Code, le.ReceivedBytes, le.ErrorCode)
	case le.Status == http.StatusBadRequest, le.Status == http.StatusConflict,
		le.Status == http.StatusRequestEntityTooLarge, le.Status == http.StatusInsufficientStorage:
		writeStorageListenerCode(w, le.Status, le.Code, le.ReceivedBytes, le.ErrorCode)
	default:
		writeJSON(w, http.StatusBadGateway, apierror.Response(codeStorageAgentBadResponse, "the storage server's listener gave an unexpected answer", ""))
	}
}
