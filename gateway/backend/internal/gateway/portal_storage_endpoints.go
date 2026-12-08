// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"strconv"
	"strings"
	"time"
)

const (
	codeStorageCatalogFailed    = "storage.catalog_failed"
	codeStorageJobFailed        = "storage.job_failed"
	codeStorageUploadFailed     = "storage.upload_failed"
	codeStorageAgentUnreachable = "storage.agent_unreachable"
	codeStorageAgentBadResponse = "storage.agent_bad_response"
	codeStorageUploadPending    = "storage.upload_pending"
	codeStorageLengthRequired   = "storage.length_required"
	msgStorageAgentUnreachable  = "the storage server's listener cannot be reached"
)

var portalStorageErrRows = []errRow{
	{err: portal.ErrStorageManageForbidden, status: http.StatusForbidden, code: "storage.manage_forbidden", msg: "managing this storage server is not allowed"},
	{err: portal.ErrStoragePackageBusy, status: http.StatusConflict, code: "storage.package_busy", msg: "the package is being changed and cannot be deleted now"},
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
	{err: portal.ErrSMTPKeyRequired, status: http.StatusConflict, code: "storage.secret_key_required", msg: "an encryption key is required to keep upload secrets on a disk-backed store"},
}

// storageUploadInvalidMsg is the validation detail wrapped in an
// ErrStorageUploadInvalid.
func storageUploadInvalidMsg(err error) string {
	return strings.TrimPrefix(err.Error(), portal.ErrStorageUploadInvalid.Error()+": ")
}

func writePortalStorageError(w http.ResponseWriter, err error, defaultCode string) {
	writeMappedError(w, err, portalStorageErrRows, http.StatusInternalServerError, defaultCode, "storage request failed")
}

// handlePortalStorageServerItem backs the storage catalog routes under
// /api/portal/storage-servers/{id}: GET .../packages, DELETE
// .../packages/{pkg}, GET .../jobs?active=1&limit=N, and the upload routes
// POST .../uploads, GET .../uploads/{job} and PUT
// .../uploads/{job}/files/{index}?offset=N.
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
		if !requireMethod(w, r, http.MethodGet) {
			return
		}
		dto, err := s.Portal.StorageCatalog(r.Context(), token, serverID)
		if err != nil {
			writePortalStorageError(w, err, codeStorageCatalogFailed)
			return
		}
		writeJSON(w, http.StatusOK, dto)
	case len(parts) == 3 && parts[1] == "packages" && parts[2] != "":
		if !requireMethod(w, r, http.MethodDelete) {
			return
		}
		job, err := s.Portal.DeleteStoragePackage(r.Context(), token, serverID, parts[2])
		if err != nil {
			writePortalStorageError(w, err, codeStorageJobFailed)
			return
		}
		writeJSON(w, http.StatusOK, job)
	case len(parts) == 2 && parts[1] == "jobs":
		if !requireMethod(w, r, http.MethodGet) {
			return
		}
		q := r.URL.Query()
		active := q.Get("active") == "1" || q.Get("active") == "true"
		limit := 0
		if v := q.Get("limit"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				writeJSON(w, http.StatusBadRequest, apierror.Response("storage.invalid_limit", "limit must be a non-negative integer", ""))
				return
			}
			limit = n
		}
		jobs, err := s.Portal.StorageJobs(r.Context(), token, serverID, active, limit)
		if err != nil {
			writePortalStorageError(w, err, codeStorageJobFailed)
			return
		}
		for i := range jobs {
			if jobs[i].State != routing.StorageJobRunning {
				continue
			}
			if p, ok := s.storageProgress.Get(jobs[i].ID); ok {
				jobs[i].Progress = &p
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": jobs})
	case len(parts) >= 2 && parts[1] == "uploads":
		s.handlePortalStorageUploads(w, r, token, serverID, parts[2:])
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
	case len(rest) == 1 && rest[0] != "":
		if !requireMethod(w, r, http.MethodGet) {
			return
		}
		t, err := s.Portal.StorageUploadTarget(r.Context(), token, serverID, rest[0])
		if err != nil {
			writePortalStorageError(w, err, codeStorageUploadFailed)
			return
		}
		status, err := s.storageListenerClient().Status(r.Context(), t, rest[0])
		if err != nil {
			writeStorageListenerError(w, r, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, status)
	case len(rest) == 3 && rest[0] != "" && rest[1] == "files":
		if !requireMethod(w, r, http.MethodPut) {
			return
		}
		s.relayStorageUploadChunk(w, r, token, serverID, rest[0], rest[2])
	default:
		http.NotFound(w, r)
	}
}

// relayStorageUploadChunk streams one chunk (PUT .../files/{index}?offset=N)
// to the storage listener: the body is capped at StorageUploadChunkBytes and
// passed through as it arrives with its Content-Length, never buffered. A
// relayed chunk feeds the upload's idle timeout.
func (s *Server) relayStorageUploadChunk(w http.ResponseWriter, r *http.Request, token auth.Token, serverID, jobID, rawIndex string) {
	index, err := strconv.Atoi(rawIndex)
	offsets := r.URL.Query()["offset"]
	if err != nil || index < 0 || len(offsets) != 1 {
		writeStorageListenerCode(w, http.StatusBadRequest, "upload.invalid_request", nil, "")
		return
	}
	offset, err := strconv.ParseInt(offsets[0], 10, 64)
	if err != nil || offset < 0 {
		writeStorageListenerCode(w, http.StatusBadRequest, "upload.invalid_request", nil, "")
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
	body := http.MaxBytesReader(w, r.Body, portal.StorageUploadChunkBytes)
	defer body.Close()
	res, err := s.storageListenerClient().PutChunk(r.Context(), t, jobID, index, offset, body, r.ContentLength)
	if err != nil {
		writeStorageListenerError(w, r, err)
		return
	}
	s.Portal.NoteUploadChunk(jobID, time.Now().UTC())
	writeJSON(w, http.StatusOK, res)
}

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
// may see; the code is relayed as the listener sent it.
var storageListenerMessages = map[string]string{
	"upload.invalid_request": "the chunk request is invalid",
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
func writeStorageListenerCode(w http.ResponseWriter, status int, code string, receivedBytes *int64, errorCode string) {
	msg := storageListenerMessages[code]
	if msg == "" {
		msg = "the storage server refused the request"
	}
	writeJSON(w, status, storageListenerErrorBody{
		Error:         apierror.ErrorBody{Code: code, Message: msg},
		Code:          code,
		ReceivedBytes: receivedBytes,
		ErrorCode:     errorCode,
	})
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
// and 507 answers are relayed with their status and codes; its 500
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
	case le.Code == "":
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
