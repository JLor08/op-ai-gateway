// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"net/http"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/portal"
	"strings"
)

const (
	codeMirrorFailed = "mirror.request_failed"

	msgMirrorFailed = "mirror request failed"
)

// portalMirrorErrRows maps the mirror service's sentinels. ErrPrincipalForbidden
// and ErrServerNotFound are answered by their shared rows. ErrStorageManageForbidden
// is the manage gate of a cache delete (a storage viewer), with the storage
// routes' answer. An unknown source or profile in a request body is
// ErrMirrorConfigInvalid (400); ErrMirrorNotFound (404) is for the id in the path.
var portalMirrorErrRows = []errRow{
	{err: portal.ErrStorageManageForbidden, status: http.StatusForbidden, code: "storage.manage_forbidden", msg: "managing this storage server is not allowed"},
	{err: portal.ErrMirrorNotFound, status: http.StatusNotFound, code: "mirror.not_found", msg: "mirror object not found"},
	{err: portal.ErrMirrorNameTaken, status: http.StatusConflict, code: "mirror.name_taken", msg: "a mirror object with this name already exists"},
	{err: portal.ErrMirrorNameInvalid, status: http.StatusBadRequest, code: "mirror.name_invalid", msg: "the name is invalid or reserved"},
	{err: portal.ErrMirrorTypeUnknown, status: http.StatusBadRequest, code: "mirror.type_unknown", msg: "no server agent reports this source type"},
	{err: portal.ErrMirrorConfigInvalid, status: http.StatusBadRequest, code: "mirror.config_invalid", msg: "the mirror configuration is invalid"},
	{err: portal.ErrMirrorProfileConflict, status: http.StatusBadRequest, code: "mirror.profile_conflict", msg: "a profile holds at most one source per variant group"},
	{err: portal.ErrMirrorProfilePrimary, status: http.StatusBadRequest, code: "mirror.profile_primary", msg: "exactly one source of the profile must be the primary index"},
	{err: portal.ErrMirrorProfileTargetInvalid, status: http.StatusBadRequest, code: "mirror.profile_target_invalid", msg: "the profile target is invalid"},
	{err: portal.ErrMirrorSourceInUse, status: http.StatusConflict, code: "mirror.source_in_use", msg: "the source is still used by a profile or a storage server"},
	{err: portal.ErrMirrorProfileInUse, status: http.StatusConflict, code: "mirror.profile_in_use", msg: "the profile is still assigned to a server"},
	{err: portal.ErrMirrorPrefillRunning, status: http.StatusConflict, code: "mirror.prefill_running", msg: "a prefill run of this profile is already active"},
	{err: portal.ErrMirrorNoResolver, status: http.StatusConflict, code: "mirror.no_resolver", msg: "no storage server can resolve this profile's prefill"},
	{err: portal.ErrMirrorSecretKeyRequired, status: http.StatusConflict, code: "mirror.secret_key_required", msg: "an encryption key is required to keep mirror read keys on a disk-backed store"},
	{err: portal.ErrMirrorNotAIServer, status: http.StatusConflict, code: "mirror.not_ai_server", msg: "the server does not have the ai role"},
	{err: portal.ErrMirrorNotStorageServer, status: http.StatusConflict, code: "mirror.not_storage_server", msg: "the server does not have the storage role"},
}

func writePortalMirrorError(w http.ResponseWriter, err error) {
	writeMappedError(w, err, portalMirrorErrRows, http.StatusInternalServerError, codeMirrorFailed, msgMirrorFailed)
}

func writeMirrorMethodNotAllowed(w http.ResponseWriter, allow ...string) {
	w.Header().Set("Allow", strings.Join(allow, ", "))
	writeJSON(w, http.StatusMethodNotAllowed, apierror.Response(codeRequestMethodNotAllowed, msgMethodNotAllowed, ""))
}

// decodeMirrorBody reads one JSON body into dst, answering 400 itself.
func decodeMirrorBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	raw, ok := readRawJSON(w, r)
	if !ok {
		return false
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		writeJSON(w, http.StatusBadRequest, apierror.Response(codeRequestInvalidJSON, err.Error(), ""))
		return false
	}
	return true
}

// handlePortalMirror backs /api/portal/mirror/...: GET types, sources and
// profiles (list, create, update, delete) and the prefill runs of a profile.
func (s *Server) handlePortalMirror(w http.ResponseWriter, r *http.Request) {
	token, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok {
		return
	}
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/portal/mirror/"), "/"), "/")
	switch {
	case len(parts) == 1 && parts[0] == "types":
		s.handleMirrorTypes(w, r, token)
	case len(parts) == 1 && parts[0] == "sources":
		s.handleMirrorSources(w, r, token)
	case len(parts) == 2 && parts[0] == "sources" && parts[1] != "":
		s.handleMirrorSourceItem(w, r, token, parts[1])
	case len(parts) == 1 && parts[0] == "profiles":
		s.handleMirrorProfiles(w, r, token)
	case len(parts) == 2 && parts[0] == "profiles" && parts[1] != "":
		s.handleMirrorProfileItem(w, r, token, parts[1])
	case len(parts) == 3 && parts[0] == "profiles" && parts[1] != "" && parts[2] == "prefill-runs":
		s.handleMirrorPrefillRuns(w, r, token, parts[1])
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handleMirrorTypes(w http.ResponseWriter, r *http.Request, token auth.Token) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	types, err := s.Portal.MirrorTypes(r.Context(), token)
	if err != nil {
		writePortalMirrorError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": types})
}

func (s *Server) handleMirrorSources(w http.ResponseWriter, r *http.Request, token auth.Token) {
	switch r.Method {
	case http.MethodGet:
		sources, err := s.Portal.MirrorSources(r.Context(), token)
		if err != nil {
			writePortalMirrorError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": sources})
	case http.MethodPost:
		var req portal.MirrorSourceRequest
		if !decodeMirrorBody(w, r, &req) {
			return
		}
		dto, err := s.Portal.CreateMirrorSource(r.Context(), token, req)
		if err != nil {
			writePortalMirrorError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, dto)
	default:
		writeMirrorMethodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}

func (s *Server) handleMirrorSourceItem(w http.ResponseWriter, r *http.Request, token auth.Token, id string) {
	switch r.Method {
	case http.MethodPut:
		var req portal.MirrorSourceRequest
		if !decodeMirrorBody(w, r, &req) {
			return
		}
		dto, err := s.Portal.UpdateMirrorSource(r.Context(), token, id, req)
		if err != nil {
			writePortalMirrorError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, dto)
	case http.MethodDelete:
		if err := s.Portal.DeleteMirrorSource(r.Context(), token, id); err != nil {
			writePortalMirrorError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		writeMirrorMethodNotAllowed(w, http.MethodPut, http.MethodDelete)
	}
}

func (s *Server) handleMirrorProfiles(w http.ResponseWriter, r *http.Request, token auth.Token) {
	switch r.Method {
	case http.MethodGet:
		profiles, err := s.Portal.MirrorProfiles(r.Context(), token)
		if err != nil {
			writePortalMirrorError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": profiles})
	case http.MethodPost:
		var req portal.MirrorProfileRequest
		if !decodeMirrorBody(w, r, &req) {
			return
		}
		dto, err := s.Portal.CreateMirrorProfile(r.Context(), token, req)
		if err != nil {
			writePortalMirrorError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, dto)
	default:
		writeMirrorMethodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}

func (s *Server) handleMirrorProfileItem(w http.ResponseWriter, r *http.Request, token auth.Token, id string) {
	switch r.Method {
	case http.MethodPut:
		var req portal.MirrorProfileRequest
		if !decodeMirrorBody(w, r, &req) {
			return
		}
		dto, err := s.Portal.UpdateMirrorProfile(r.Context(), token, id, req)
		if err != nil {
			writePortalMirrorError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, dto)
	case http.MethodDelete:
		if err := s.Portal.DeleteMirrorProfile(r.Context(), token, id); err != nil {
			writePortalMirrorError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		writeMirrorMethodNotAllowed(w, http.MethodPut, http.MethodDelete)
	}
}

func (s *Server) handleMirrorPrefillRuns(w http.ResponseWriter, r *http.Request, token auth.Token, profileID string) {
	switch r.Method {
	case http.MethodGet:
		runs, err := s.Portal.MirrorPrefillRuns(r.Context(), token, profileID)
		if err != nil {
			writePortalMirrorError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": runs})
	case http.MethodPost:
		run, err := s.Portal.StartMirrorPrefill(r.Context(), token, profileID)
		if err != nil {
			writePortalMirrorError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, run)
	default:
		writeMirrorMethodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}

// handleStorageMirror serves GET and PUT /api/portal/storage-servers/{id}/mirror.
func (s *Server) handleStorageMirror(w http.ResponseWriter, r *http.Request, token auth.Token, serverID string) {
	switch r.Method {
	case http.MethodGet:
		dto, err := s.Portal.StorageMirror(r.Context(), token, serverID)
		if err != nil {
			writePortalMirrorError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, dto)
	case http.MethodPut:
		var req portal.StorageMirrorRequest
		if !decodeMirrorBody(w, r, &req) {
			return
		}
		dto, err := s.Portal.PutStorageMirror(r.Context(), token, serverID, req)
		if err != nil {
			writePortalMirrorError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, dto)
	default:
		writeMirrorMethodNotAllowed(w, http.MethodGet, http.MethodPut)
	}
}

// handleStorageMirrorCacheDeletes serves POST
// /api/portal/storage-servers/{id}/mirror/cache-deletes with {source, prefix}.
func (s *Server) handleStorageMirrorCacheDeletes(w http.ResponseWriter, r *http.Request, token auth.Token, serverID string) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var req struct {
		Source string `json:"source"`
		Prefix string `json:"prefix"`
	}
	if !decodeMirrorBody(w, r, &req) {
		return
	}
	dto, err := s.Portal.DeleteMirrorCache(r.Context(), token, serverID, req.Source, req.Prefix)
	if err != nil {
		writePortalMirrorError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, dto)
}

// handleServerMirror serves GET and PUT /api/portal/servers/{id}/mirror.
func (s *Server) handleServerMirror(w http.ResponseWriter, r *http.Request, token auth.Token, serverID string) {
	switch r.Method {
	case http.MethodGet:
		dto, err := s.Portal.ServerMirror(r.Context(), token, serverID)
		if err != nil {
			writePortalMirrorError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, dto)
	case http.MethodPut:
		var req portal.ServerMirrorRequest
		if !decodeMirrorBody(w, r, &req) {
			return
		}
		dto, err := s.Portal.PutServerMirror(r.Context(), token, serverID, req)
		if err != nil {
			writePortalMirrorError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, dto)
	default:
		writeMirrorMethodNotAllowed(w, http.MethodGet, http.MethodPut)
	}
}

// handleServerMirrorRotateKey serves POST /api/portal/servers/{id}/mirror/rotate-key.
func (s *Server) handleServerMirrorRotateKey(w http.ResponseWriter, r *http.Request, token auth.Token, serverID string) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	if err := s.Portal.RotateServerMirrorKey(r.Context(), token, serverID); err != nil {
		writePortalMirrorError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
