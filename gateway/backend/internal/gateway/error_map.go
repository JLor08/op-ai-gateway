// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"errors"
	"net/http"
	"op-ai-gateway/internal/account"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/portal"
)

// The codes of POST /v1/images/edits' own request-shape refusals
// (images_edit_handler.go). Like validateImagesRequest's, they are written
// through writeRequestError as *inference.Error values -- a 400 with the code as
// given -- rather than as sentinel rows in the tables below, so they are
// constants here. model, prompt, stream and response_format reuse the
// generations twin's own codes; these are the edit-specific ones.
const (
	// imagesImageRequired: the edit form carries no source image -- no non-empty
	// part under either `image` or `image[]`, the two spellings OpenAI's clients
	// use.
	imagesImageRequired = "images.image_required"
	// imagesMaskInvalid: the mask cannot be used with this source image -- its
	// size is not the source's, it is larger than the conversion will decode, or
	// it has no transparent pixel, so it selects nothing to edit
	// (convertImageEditMask).
	imagesMaskInvalid = "images.mask_invalid"
	// imagesEditUnsupportedFormat: a mask that is not a readable PNG, or -- when
	// a mask is sent -- a source image that is not a readable PNG or JPEG, which
	// is all sd-server's edit route takes and all the size check can read.
	imagesEditUnsupportedFormat = "images.edit_unsupported_format"
	// imagesSourceUnsupported: an edit bound for an sglang_omni target names its
	// source in a way that target would resolve on its own -- a url or url[] field,
	// an image or image[] part that is no uploaded file -- or carries a part whose
	// Content-Disposition the gateway and the upstream could read differently
	// (sglangOmniEditPartHeader). It is answered after routing, with a usage row.
	imagesSourceUnsupported = "images.source_unsupported"
)

// errRow is one (sentinel -> HTTP response) mapping row consumed by
// writeMappedError. msg is the static response message; a row that must
// surface the underlying error's own text (rather than a fixed string) sets
// msgFn instead, which is called with the matched error to compute the
// message at write time.
type errRow struct {
	err    error
	status int
	code   string
	msg    string
	msgFn  func(err error) string
}

// sharedErrorMap holds sentinel mappings that are IDENTICAL (same HTTP status
// + apierror code + message) across every write*Error mapper in this package
// that handles them today (GW-7). A sentinel that maps differently in even
// one mapper -- store.ErrNotFound (different code per mapper),
// portal.ErrTokenNotFound (portal.token_not_found /
// service.token_not_found / token.not_found), and
// portal.ErrMappingStatusInvalid (mapping.status_invalid /
// model_group.status_invalid) are the known cases -- MUST NOT appear here;
// it stays a per-mapper row in that mapper's own extra list instead. Order
// does not matter: writeMappedError checks a mapper's extra rows before this
// table, so a mapper can still special-case a sentinel that would otherwise
// hit a shared row.
var sharedErrorMap = []errRow{
	{err: portal.ErrApplicationNotFound, status: http.StatusNotFound, code: portal.CodeApplicationNotFound, msg: msgApplicationNotFound},
	{err: portal.ErrServerNotFound, status: http.StatusNotFound, code: portal.CodeServerNotFound, msg: msgServerNotFound},
	{err: portal.ErrMappingNotFound, status: http.StatusNotFound, code: portal.CodeMappingNotFound, msg: msgMappingNotFound},
	{err: portal.ErrPathSuffixInvalid, status: http.StatusBadRequest, code: "application.path_suffix_invalid", msg: "path suffix must be a path, not a URL"},
	{err: portal.ErrChatNotFound, status: http.StatusNotFound, code: "portal.chat_not_found", msg: "chat not found"},
	{err: portal.ErrChatTooLarge, status: http.StatusBadRequest, code: "portal.chat_too_large", msg: "chat content is too large"},
	// The three refusals of an inline chat image at a run commit (the extraction
	// into chat_blobs, portal.PrepareChatRun/CommitAssistant). Only the run start
	// can return them to a client; a commit that fails with one ends the run with
	// the generic commit-failure code instead (see commitFailureCode).
	{err: portal.ErrChatBlobTypeUnsupported, status: http.StatusBadRequest, code: "images.blob_type_unsupported", msg: "image must be a base64 data URL of type png, jpeg, webp or gif"},
	{err: portal.ErrChatBlobTooLarge, status: http.StatusBadRequest, code: "images.blob_too_large", msg: "image is too large"},
	{err: portal.ErrChatBlobNotOwned, status: http.StatusBadRequest, code: "images.blob_not_owned", msg: "image reference does not belong to this chat"},
	// A run refused because the stored images its history would carry exceed
	// MaxRunHistoryBytes (portal.PrepareChatRun, before the turn is stored). The
	// thread itself is fine and not lost: the user can remove images or start a
	// new chat, so it is a request refusal like the rows above, not a 5xx.
	{err: portal.ErrChatRunHistoryTooLarge, status: http.StatusBadRequest, code: "portal.chat_run_history_too_large", msg: "the images in this conversation are too large to send to the model"},
	// The serving endpoint's not-found (GET /api/portal/chat-blobs/{id}): no
	// such blob, someone else's, its chat gone, or a type that is not servable --
	// one answer for all of them (no existence leak). A code of its own, not
	// portal.chat_not_found, so a client can tell a missing image from a missing
	// chat.
	{err: portal.ErrChatBlobNotFound, status: http.StatusNotFound, code: "portal.chat_blob_not_found", msg: "image not found"},
	// ErrRunAlreadyActive: writePortalRunError (run start) and
	// writePortalChatError (PUT /chats/{id}, task 9) both refuse an
	// already-active run identically -- 409 portal.chat_run_active -- so this
	// is the row's single definition rather than one per mapper.
	{err: ErrRunAlreadyActive, status: http.StatusConflict, code: "portal.chat_run_active", msg: "a run is already active for this chat"},
	{err: account.ErrUserNotFound, status: http.StatusNotFound, code: "admin.user_not_found", msg: "user not found"},
	{err: portal.ErrLimitValidation, status: http.StatusBadRequest, code: "limit.validation_failed", msg: "limit configuration is invalid"},
	// A rejected vendor cost limit: the vendor budget of a user or service and the
	// account limits (PUT .../limits) share this code. Answered after any 404/403 gate.
	{err: portal.ErrVendorLimitInvalid, status: http.StatusBadRequest, code: "vendor_limit.invalid", msg: "a vendor cost limit needs an amount above zero, a currency of EUR or USD, a period of day, week or month, and a tolerance_pct from 0 to 100"},
	{err: portal.ErrGroupNameConflict, status: http.StatusConflict, code: "group.name_conflict", msg: "a group with this name already exists"},
	{err: portal.ErrGroupNameInvalid, status: http.StatusBadRequest, code: "group.name_invalid", msg: "group name is invalid"},
	{err: portal.ErrGroupParentInvalid, status: http.StatusBadRequest, code: "group.parent_invalid", msg: "parent group is invalid"},
	{err: portal.ErrGroupTierInvalid, status: http.StatusBadRequest, code: "group.tier_invalid", msg: "group tier is invalid"},
	{err: portal.ErrGroupForbidden, status: http.StatusForbidden, code: "group.forbidden", msg: "not allowed"},
	{err: portal.ErrProjectNotFound, status: http.StatusNotFound, code: "project.not_found", msg: "project not found"},
	{err: errAgentUnknownServer, status: http.StatusNotFound, code: "agent.unknown_server", msg: "unknown server"},
	{err: portal.ErrPrincipalForbidden, status: http.StatusForbidden, code: portal.CodePrincipalForbidden, msg: notAllowedMsg},
}

// writeMappedError matches err against extra (a mapper's own rows, checked
// first and in order) and then sharedErrorMap, via errors.Is; the first
// matching row's response is written and true is returned.
//
// If nothing matches and fallbackStatus > 0, the generic
// (fallbackStatus, fallbackCode, fallbackMsg) response is written. Passing
// fallbackStatus == 0 writes nothing on a miss instead, so a caller that
// needs a non-trivial fallback -- a dynamic errors.As-typed error, or a side
// effect (logging) that must run only on the unmapped path -- can apply it
// itself after checking the returned bool.
func writeMappedError(w http.ResponseWriter, err error, extra []errRow, fallbackStatus int, fallbackCode, fallbackMsg string) bool {
	for _, row := range extra {
		if errors.Is(err, row.err) {
			msg := row.msg
			if row.msgFn != nil {
				msg = row.msgFn(err)
			}
			writeJSON(w, row.status, apierror.Response(row.code, msg, ""))
			return true
		}
	}
	for _, row := range sharedErrorMap {
		if errors.Is(err, row.err) {
			writeJSON(w, row.status, apierror.Response(row.code, row.msg, ""))
			return true
		}
	}
	if fallbackStatus > 0 {
		writeJSON(w, fallbackStatus, apierror.Response(fallbackCode, fallbackMsg, ""))
	}
	return false
}
