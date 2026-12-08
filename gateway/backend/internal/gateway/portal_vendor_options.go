// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"errors"
	"net/http"
	"op-ai-gateway/internal/portal"
)

// handlePortalUsableVendorAccounts supplies account pickers, not management views.
// A service_id selects that service's permissions only after its token-management
// object gate; otherwise the caller's own user identity is used.
func (s *Server) handlePortalUsableVendorAccounts(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireWebScope(w, r, scopeGatewayUse)
	if !ok {
		return
	}
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	query := r.URL.Query()
	serviceID := query.Get("service_id")
	if query.Has("service_id") && serviceID == "" {
		writePortalServiceError(w, portal.ErrServiceNotFound, codeVendorAccountListFailed)
		return
	}
	resp, err := s.Portal.ListUsableVendorAccounts(r.Context(), principal, serviceID)
	if err != nil {
		if errors.Is(err, portal.ErrServiceNotFound) {
			writePortalServiceError(w, err, codeVendorAccountListFailed)
		} else {
			writePortalVendorAccountError(w, err, codeVendorAccountListFailed)
		}
		return
	}
	writeJSON(w, http.StatusOK, resp)
}
