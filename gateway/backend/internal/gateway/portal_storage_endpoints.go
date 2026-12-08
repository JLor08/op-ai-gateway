// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"net/http"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"strconv"
	"strings"
)

const (
	codeStorageCatalogFailed = "storage.catalog_failed"
	codeStorageJobFailed     = "storage.job_failed"
)

var portalStorageErrRows = []errRow{
	{err: portal.ErrStorageManageForbidden, status: http.StatusForbidden, code: "storage.manage_forbidden", msg: "managing this storage server is not allowed"},
	{err: portal.ErrStoragePackageBusy, status: http.StatusConflict, code: "storage.package_busy", msg: "the package is being changed and cannot be deleted now"},
	{err: routing.ErrStoragePackageNotFound, status: http.StatusNotFound, code: "storage.package_not_found", msg: "package not found"},
	{err: routing.ErrStorageJobFinished, status: http.StatusConflict, code: "storage.job_finished", msg: "the job has already finished"},
}

func writePortalStorageError(w http.ResponseWriter, err error, defaultCode string) {
	writeMappedError(w, err, portalStorageErrRows, http.StatusInternalServerError, defaultCode, "storage request failed")
}

// handlePortalStorageServerItem backs the storage catalog routes under
// /api/portal/storage-servers/{id}: GET .../packages, DELETE
// .../packages/{pkg} and GET .../jobs?active=1&limit=N.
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
