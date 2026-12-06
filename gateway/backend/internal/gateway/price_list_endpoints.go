// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/portal"
)

// priceListUploadMaxBody bounds the whole upload request: the 20 MB file plus
// room for the multipart framing. The portal service enforces the exact file
// limit while it reads.
const priceListUploadMaxBody = 21 << 20

// codePriceListInvalid is the error code of a price list (or upload request)
// that cannot be read.
const codePriceListInvalid = "price_list.invalid"

// writePriceListError maps the price-list service errors to HTTP statuses.
func writePriceListError(w http.ResponseWriter, err error) {
	var tooLarge *http.MaxBytesError
	switch {
	case errors.Is(err, portal.ErrPrincipalForbidden):
		writeJSON(w, http.StatusForbidden, apierror.Response(portal.CodePrincipalForbidden, notAllowedMsg, ""))
	case errors.Is(err, portal.ErrPriceListTooLarge), errors.As(err, &tooLarge):
		writeJSON(w, http.StatusBadRequest, apierror.Response("price_list.too_large", "price list exceeds the 20 MB limit", ""))
	case errors.Is(err, portal.ErrPriceListInvalid):
		writeJSON(w, http.StatusBadRequest, apierror.Response(codePriceListInvalid, err.Error(), ""))
	case errors.Is(err, portal.ErrPricingSourceURLInvalid):
		writeJSON(w, http.StatusBadRequest, apierror.Response("system.pricing_source_url_invalid", "price list URL must be an absolute http or https URL", ""))
	case errors.Is(err, portal.ErrPriceListFetchFailed):
		writeJSON(w, http.StatusBadGateway, apierror.Response("price_list.fetch_failed", err.Error(), ""))
	case errors.Is(err, portal.ErrPriceListOverridesUnreadable):
		writeJSON(w, http.StatusInternalServerError, apierror.Response("price_list.overrides_unreadable", "the stored model price overrides cannot be read", ""))
	case errors.Is(err, portal.ErrPriceListUnavailable):
		writeJSON(w, http.StatusServiceUnavailable, apierror.Response("price_list.unavailable", "this deployment cannot store a price list", ""))
	default:
		writeJSON(w, http.StatusInternalServerError, apierror.Response("price_list.failed", "price list operation failed", ""))
	}
}

// handlePriceList serves GET (status) and DELETE (reset to built-in).
func (s *Server) handlePriceList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodDelete {
		w.Header().Set("Allow", "GET, DELETE")
		writeJSON(w, http.StatusMethodNotAllowed, apierror.Response(codeRequestMethodNotAllowed, msgMethodNotAllowed, ""))
		return
	}
	token, ok := s.requireWebScope(w, r, "system")
	if !ok {
		return
	}
	var dto portal.PriceListStatusDTO
	var err error
	if r.Method == http.MethodGet {
		dto, err = s.settingsPortal().PriceListStatus(r.Context(), token)
	} else {
		dto, err = s.settingsPortal().ResetPriceList(r.Context(), token)
	}
	if err != nil {
		writePriceListError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

// handlePriceListModels lists the active price list's models with the admin
// overrides.
func (s *Server) handlePriceListModels(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	token, ok := s.requireWebScope(w, r, "system")
	if !ok {
		return
	}
	models, err := s.settingsPortal().PriceListModels(r.Context(), token)
	if err != nil {
		writePriceListError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": models})
}

// handlePriceListLoad fetches the list from the stored source URL. It is the
// only place the gateway contacts a price source, and only on an admin's call.
func (s *Server) handlePriceListLoad(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	token, ok := s.requireWebScope(w, r, "system")
	if !ok {
		return
	}
	dto, err := s.settingsPortal().LoadPriceListFromURL(r.Context(), token)
	if err != nil {
		writePriceListError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

// handlePriceListUpload takes a multipart form whose part "file" is a LiteLLM
// price list, streamed (never buffered whole by the multipart parser).
func (s *Server) handlePriceListUpload(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	token, ok := s.requireWebScope(w, r, "system")
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, priceListUploadMaxBody)
	mr, err := r.MultipartReader()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, apierror.Response(codePriceListInvalid, "request must be multipart/form-data with a file field", ""))
		return
	}
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, apierror.Response(codePriceListInvalid, "multipart field \"file\" is missing", ""))
			return
		}
		if err != nil {
			writePriceListError(w, fmt.Errorf("%w: %v", portal.ErrPriceListInvalid, err))
			return
		}
		if part.FormName() != "file" {
			continue
		}
		dto, err := s.settingsPortal().UploadPriceList(r.Context(), token, part.FileName(), part)
		if err != nil {
			writePriceListError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, dto)
		return
	}
}
