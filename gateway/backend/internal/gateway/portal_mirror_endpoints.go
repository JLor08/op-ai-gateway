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
// The 400 rows answer with the service's detail (mirrorDetailRow).
var portalMirrorErrRows = []errRow{
	{err: portal.ErrStorageManageForbidden, status: http.StatusForbidden, code: "storage.manage_forbidden", msg: "managing this storage server is not allowed"},
	{err: portal.ErrMirrorCacheListUnsupported, status: http.StatusConflict, code: "mirror.cache_list_unsupported", msg: "the agent of this storage server cannot list its mirror cache or delete single entries; update it"},
	{err: portal.ErrMirrorCacheListLimit, status: http.StatusTooManyRequests, code: "mirror.cache_list_limit", msg: "too many cache listings are pending; try again shortly"},
	{err: portal.ErrMirrorCacheListExpired, status: http.StatusNotFound, code: "mirror.cache_list_expired", msg: "the cache listing is unknown or has expired; list again"},
	{err: portal.ErrMirrorNotFound, status: http.StatusNotFound, code: "mirror.not_found", msg: "mirror object not found"},
	{err: portal.ErrMirrorNameTaken, status: http.StatusConflict, code: "mirror.name_taken", msg: "a mirror object with this name already exists"},
	mirrorDetailRow(portal.ErrMirrorNameInvalid, "mirror.name_invalid", "the name is invalid or reserved"),
	mirrorDetailRow(portal.ErrMirrorTypeUnknown, "mirror.type_unknown", "no server agent reports this source type"),
	mirrorDetailRow(portal.ErrMirrorConfigInvalid, "mirror.config_invalid", "the mirror configuration is invalid"),
	mirrorDetailRow(portal.ErrMirrorProfileConflict, "mirror.profile_conflict", "a profile holds at most one source per variant group"),
	mirrorDetailRow(portal.ErrMirrorProfilePrimary, "mirror.profile_primary", "exactly one source of the profile must be the primary index"),
	mirrorDetailRow(portal.ErrMirrorProfileTargetInvalid, "mirror.profile_target_invalid", "the profile target is invalid"),
	{err: portal.ErrMirrorSourceInUse, status: http.StatusConflict, code: "mirror.source_in_use", msg: "the source is still used by a profile or a storage server"},
	{err: portal.ErrMirrorProfileInUse, status: http.StatusConflict, code: "mirror.profile_in_use", msg: "the profile is still assigned to a server"},
	{err: portal.ErrMirrorPrefillRunning, status: http.StatusConflict, code: "mirror.prefill_running", msg: "a prefill run of this profile is already active"},
	{err: portal.ErrMirrorNoResolver, status: http.StatusConflict, code: "mirror.no_resolver", msg: "no storage server can resolve this profile's prefill"},
	{err: portal.ErrMirrorSecretKeyRequired, status: http.StatusConflict, code: "mirror.secret_key_required", msg: "an encryption key is required to keep mirror read keys on a disk-backed store"},
	{err: portal.ErrMirrorNotAIServer, status: http.StatusConflict, code: "mirror.not_ai_server", msg: "the server does not have the ai role"},
	{err: portal.ErrMirrorNotStorageServer, status: http.StatusConflict, code: "mirror.not_storage_server", msg: "the server does not have the storage role"},
}

// mirrorDetailRow is a 400 row whose message is the detail the service wraps
// around the sentinel ("<sentinel>: <detail>"): the field, the entry index or
// the reference at fault, built from request values only (never a key). The
// context the service puts before the sentinel stays (a source recheck's
// `profile "p": `, a stored profile name), so the refusal names the profile
// it breaks; only the sentinel's own text goes, as the code carries it. A
// bare sentinel answers with msg.
func mirrorDetailRow(sentinel error, code, msg string) errRow {
	prefix := sentinel.Error() + ": "
	return errRow{err: sentinel, status: http.StatusBadRequest, code: code, msgFn: func(err error) string {
		text := err.Error()
		if i := strings.Index(text, prefix); i >= 0 && len(text) > i+len(prefix) {
			return text[:i] + text[i+len(prefix):]
		}
		return msg
	}}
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
// /api/portal/storage-servers/{id}/mirror/cache-deletes with {source, prefix,
// exact}: with exact the delete removes the one entry whose key is prefix.
func (s *Server) handleStorageMirrorCacheDeletes(w http.ResponseWriter, r *http.Request, token auth.Token, serverID string) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var req struct {
		Source string `json:"source"`
		Prefix string `json:"prefix"`
		Exact  bool   `json:"exact"`
	}
	if !decodeMirrorBody(w, r, &req) {
		return
	}
	dto, err := s.Portal.DeleteMirrorCache(r.Context(), token, serverID, req.Source, req.Prefix, req.Exact)
	if err != nil {
		writePortalMirrorError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, dto)
}

// handleStorageMirrorCacheListings serves POST
// /api/portal/storage-servers/{id}/mirror/cache-listings (202, a pending
// listing) and GET .../cache-listings/{listing} (200). rest is the path after
// cache-listings. The catalog gate applies: viewers may list.
func (s *Server) handleStorageMirrorCacheListings(w http.ResponseWriter, r *http.Request, token auth.Token, serverID string, rest []string) {
	switch {
	case len(rest) == 0:
		if !requireMethod(w, r, http.MethodPost) {
			return
		}
		var req portal.MirrorCacheListRequest
		if !decodeMirrorBody(w, r, &req) {
			return
		}
		dto, err := s.Portal.RequestMirrorCacheListing(r.Context(), token, serverID, req)
		if err != nil {
			writePortalMirrorError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusAccepted, dto)
	case len(rest) == 1 && rest[0] != "":
		if !requireMethod(w, r, http.MethodGet) {
			return
		}
		dto, err := s.Portal.MirrorCacheListing(r.Context(), token, serverID, rest[0])
		if err != nil {
			writePortalMirrorError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, dto)
	default:
		http.NotFound(w, r)
	}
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
