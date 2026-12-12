// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package oci

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"op-ai-server-agent/internal/mirror"
	"strings"
	"sync"
)

// OCI error codes the mirror answers with.
const (
	codeManifestUnknown = "MANIFEST_UNKNOWN"
	codeBlobUnknown     = "BLOB_UNKNOWN"
	codeNameInvalid     = "NAME_INVALID"
	codeTagInvalid      = "TAG_INVALID"
	codeDigestInvalid   = "DIGEST_INVALID"
	codeUnauthorized    = "UNAUTHORIZED"
	codeDenied          = "DENIED"
	codeUnsupported     = "UNSUPPORTED"
	codeUnknown         = "UNKNOWN"
)

// ociMessages are the fixed message texts per code; an upstream's text is
// never passed on.
var ociMessages = map[string]string{
	codeManifestUnknown: "manifest unknown",
	codeBlobUnknown:     "blob unknown to registry",
	codeNameInvalid:     "invalid repository name",
	codeTagInvalid:      "invalid tag",
	codeDigestInvalid:   "invalid digest",
	codeUnauthorized:    "authentication required",
	codeDenied:          "requested access to the resource is denied",
	codeUnsupported:     "the operation is unsupported",
	codeUnknown:         "unknown error",
}

const (
	headerAPIVersion = "Docker-Distribution-API-Version"
	apiVersion       = "registry/2.0"
	headerDigest     = "Docker-Content-Digest"
	headerType       = "Content-Type"
	typeJSON         = "application/json"
	segManifests     = "manifests"
	segBlobs         = "blobs"
)

// errUnauthorized: the registry wants credentials the mirror cannot get (a
// 401 after the token refresh, or a non-Bearer challenge).
var errUnauthorized = errors.New("oci: registry refused the pull")

type handler struct {
	env     mirror.Env
	auth    *auth
	base    string // the base URL without a trailing slash
	library bool
}

type routeKind int

const (
	routePing routeKind = iota
	routeUnsupported
	routeManifest
	routeBlob
)

// route is a parsed request path; bad is the OCI code of an invalid name,
// tag or digest ("" = valid).
type route struct {
	kind      routeKind
	name, ref string
	bad       string
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set(headerAPIVersion, apiVersion)
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeOCI(w, http.StatusMethodNotAllowed, codeUnsupported, "")
		return
	}
	rt := parseRoute(r.URL.EscapedPath())
	switch {
	case rt.bad != "":
		writeOCI(w, http.StatusBadRequest, rt.bad, "")
	case rt.kind == routePing:
		w.Header().Set(headerType, typeJSON)
		_, _ = w.Write([]byte("{}"))
	case rt.kind == routeManifest && ValidDigest(rt.ref):
		h.serveDigestManifest(w, r, MapName(rt.name, h.library), rt.ref)
	case rt.kind == routeManifest:
		h.serveTag(w, r, MapName(rt.name, h.library), rt.ref)
	case rt.kind == routeBlob:
		h.serveBlob(w, r, MapName(rt.name, h.library), rt.ref)
	default:
		writeOCI(w, http.StatusNotFound, codeUnsupported, "")
	}
}

// parseRoute splits the escaped path into its segments, each unescaped on
// its own (an escaped "/" is never a separator): v2/ is the ping;
// v2/<name>/manifests/<ref> and v2/<name>/blobs/<digest> are served;
// everything else (tags, catalog, referrers, uploads, ...) is unsupported.
func parseRoute(escaped string) route {
	p := strings.TrimPrefix(escaped, "/")
	if p == "v2" || p == "v2/" {
		return route{kind: routePing}
	}
	rest, ok := strings.CutPrefix(p, "v2/")
	if !ok {
		return route{kind: routeUnsupported}
	}
	segs := strings.Split(rest, "/")
	n := len(segs)
	if n < 3 || isUploads(segs) {
		return route{kind: routeUnsupported}
	}
	rt := route{ref: segs[n-1]}
	switch segs[n-2] {
	case segManifests:
		rt.kind = routeManifest
	case segBlobs:
		rt.kind = routeBlob
	default:
		return route{kind: routeUnsupported}
	}
	name, ok := unescapeName(segs[:n-2])
	ref, err := url.PathUnescape(rt.ref)
	rt.name, rt.ref = name, ref
	switch {
	case !ok || !ValidName(name):
		rt.bad = codeNameInvalid
	case err != nil || rt.kind == routeBlob || strings.Contains(ref, ":"):
		if err != nil || !ValidDigest(ref) {
			rt.bad = codeDigestInvalid
		}
	case !ValidTag(ref):
		rt.bad = codeTagInvalid
	}
	return rt
}

// isUploads reports whether segs end in an upload route: blobs/uploads,
// blobs/uploads/ or blobs/uploads/<id>.
func isUploads(segs []string) bool {
	n := len(segs)
	return (segs[n-2] == segBlobs && segs[n-1] == "uploads") || (n >= 4 && segs[n-3] == segBlobs && segs[n-2] == "uploads")
}

// unescapeName joins the unescaped name segments; false when one does not
// unescape or holds a "/".
func unescapeName(segs []string) (string, bool) {
	out := make([]string, len(segs))
	for i, s := range segs {
		u, err := url.PathUnescape(s)
		if err != nil || strings.Contains(u, "/") {
			return "", false
		}
		out[i] = u
	}
	return strings.Join(out, "/"), true
}

// writeOCI answers status with the OCI error body of code (its fixed text)
// and, when set, the mirror's code in the detail.
func writeOCI(w http.ResponseWriter, status int, code, mirrorCode string) {
	type ociError struct {
		Code    string            `json:"code"`
		Message string            `json:"message"`
		Detail  map[string]string `json:"detail,omitempty"`
	}
	e := ociError{Code: code, Message: ociMessages[code]}
	if mirrorCode != "" {
		e.Detail = map[string]string{"mirror_code": mirrorCode}
	}
	hd := w.Header()
	hd.Del(headerDigest)
	hd.Del("Content-Length")
	hd.Del("WWW-Authenticate")
	hd.Del("Location")
	hd.Set(headerType, typeJSON)
	hd.Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Errors []ociError `json:"errors"`
	}{[]ociError{e}})
}

// writeErr answers err in the OCI format. notFound is the route's "not
// found" code (MANIFEST_UNKNOWN or BLOB_UNKNOWN): for an upstream 404 and
// for a miss offline (with X-OP-Mirror: miss-offline). Upstream 401 and 403
// become UNAUTHORIZED and DENIED; everything else maps through
// mirror.ErrorStatus to UNKNOWN with the mirror's code.
func writeErr(w http.ResponseWriter, err error, notFound string) {
	var se *mirror.StatusError
	switch {
	case errors.Is(err, errUnauthorized), errors.Is(err, errAuthDenied):
		writeOCI(w, http.StatusUnauthorized, codeUnauthorized, "")
		return
	case errors.As(err, &se) && !se.OffBase:
		if status, code, ok := upstreamCode(se.Status, notFound); ok {
			writeOCI(w, status, code, "")
			return
		}
	}
	status, code := mirror.ErrorStatus(err)
	if status == http.StatusNotFound { // a miss offline
		w.Header().Set(mirror.HeaderMirror, mirror.MissOffline)
		writeOCI(w, status, notFound, code)
		return
	}
	writeOCI(w, status, codeUnknown, code)
}

// authFailure reports whether err is the registry or its token realm
// refusing the pull: errUnauthorized, errAuthDenied, a realm the refresh
// refused (realmRefusedError), or the registry's own 401 or 403 (an answer of
// the base host, not of a redirect target). The client must see such an
// error, never a stale copy. Outages (a transport error, a 5xx, a redirect
// to a host outside the source's hosts) are not auth failures.
func authFailure(err error) bool {
	if errors.Is(err, errUnauthorized) || errors.Is(err, errAuthDenied) {
		return true
	}
	var rr *realmRefusedError
	if errors.As(err, &rr) {
		return true
	}
	var se *mirror.StatusError
	return errors.As(err, &se) && !se.OffBase &&
		(se.Status == http.StatusUnauthorized || se.Status == http.StatusForbidden)
}

// realmRefusedError marks the refresh refusing the challenge's token realm
// (a realm outside the source's hosts, mirror.ErrHostNotAllowed): part of
// the auth flow, so an auth failure, unlike the same sentinel from a
// manifest redirect. It unwraps to the refresh's error, so the answer stays
// mirror.host_not_allowed.
type realmRefusedError struct{ err error }

func (e *realmRefusedError) Error() string { return e.err.Error() }
func (e *realmRefusedError) Unwrap() error { return e.err }

// upstreamCode maps the registry's own status (an answer of the base host)
// to the client's.
func upstreamCode(status int, notFound string) (int, string, bool) {
	switch status {
	case http.StatusUnauthorized:
		return http.StatusUnauthorized, codeUnauthorized, true
	case http.StatusForbidden:
		return http.StatusForbidden, codeDenied, true
	case http.StatusNotFound:
		// By route, never NAME_UNKNOWN: the registry's 404 body (which may
		// name the code) is not read, so the answer keeps to fixed texts.
		return http.StatusNotFound, notFound, true
	}
	return 0, "", false
}

// withAuth runs call with the registry-facing env of repo; when the
// registry answers 401 with a Bearer challenge it fetches a fresh pull token
// and runs call once more. A non-Bearer challenge is errUnauthorized; a
// realm the refresh refuses is a realmRefusedError.
func (h *handler) withAuth(ctx context.Context, repo, accept string, call func(env mirror.Env) error) error {
	err := call(h.registryEnv(ctx, repo, accept, ""))
	var se *mirror.StatusError
	if !errors.As(err, &se) || se.Status != http.StatusUnauthorized || se.Challenge == "" {
		return err
	}
	if scheme, _, _ := strings.Cut(strings.TrimSpace(se.Challenge), " "); !strings.EqualFold(scheme, "Bearer") {
		return errUnauthorized
	}
	// The unmodified env: the token source takes the credential from it.
	tok, rerr := h.auth.refresh(ctx, h.env, repo, se.Challenge)
	if errors.Is(rerr, mirror.ErrHostNotAllowed) {
		return &realmRefusedError{rerr}
	}
	if rerr != nil {
		return rerr
	}
	if tok == "" {
		return errUnauthorized
	}
	return call(h.registryEnv(ctx, repo, accept, tok))
}

// registryEnv is the env of a request to the registry: the source without
// its credential (which goes to the token realm alone) and with the call's
// headers -- accept for a manifest, and the pull token: tok, else the cached
// one, else (only when a request is made at all) one fetched through the
// challenge learned for the source.
func (h *handler) registryEnv(ctx context.Context, repo, accept, tok string) mirror.Env {
	env := h.env
	env.Source.CredentialEnv = ""
	if tok == "" {
		tok = h.auth.bearer(h.env, repo)
	}
	var once sync.Once
	env.Source.UpstreamHeaders = func(hd http.Header) {
		if accept != "" {
			hd.Set("Accept", accept)
		}
		once.Do(func() {
			if tok == "" {
				tok = h.auth.prefetch(ctx, h.env, repo)
			}
		})
		if tok != "" {
			hd.Set("Authorization", "Bearer "+tok)
		}
	}
	return env
}

// serveBlob answers a blob from the store, fetching and verifying it
// against its digest on a miss. A HEAD of a blob not stored starts its
// download.
func (h *handler) serveBlob(w http.ResponseWriter, r *http.Request, name, digest string) {
	key := BlobKey(name, digest)
	upstream := h.base + "/v2/" + name + "/blobs/" + digest
	var s mirror.Stream
	err := h.withAuth(r.Context(), name, "", func(env mirror.Env) error {
		var err error
		s, err = env.Cache.ArtifactChecked(r.Context(), env.Source, key, upstream, mirror.Check{SHA256: digest[len(digestPrefix):]}, env.Origin)
		return err
	})
	if err != nil {
		writeErr(w, err, codeBlobUnknown)
		return
	}
	w.Header().Set(headerDigest, digest)
	serveStream(w, r, s)
}

// serveStream is mirror.ServeStream with a failure before the first byte
// answered in the OCI format instead of the mirror's.
func serveStream(w http.ResponseWriter, r *http.Request, s mirror.Stream) {
	c := &errorCatcher{ResponseWriter: w}
	mirror.ServeStream(c, r, s)
	if c.status == 0 {
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(c.buf.Bytes(), &body)
	writeOCI(w, c.status, codeUnknown, body.Code)
}

// errorCatcher holds back a server error (status >= 500) ServeStream
// writes, so it can be answered in the OCI format.
type errorCatcher struct {
	http.ResponseWriter
	status int
	buf    bytes.Buffer
}

func (c *errorCatcher) WriteHeader(code int) {
	if code >= http.StatusInternalServerError {
		c.status = code
		return
	}
	c.ResponseWriter.WriteHeader(code)
}

func (c *errorCatcher) Write(b []byte) (int, error) {
	if c.status != 0 {
		return c.buf.Write(b)
	}
	return c.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (c *errorCatcher) Unwrap() http.ResponseWriter { return c.ResponseWriter }

// acceptAllows reports whether the client's Accept values allow the media
// type mt: no Accept at all, "*/*", "<type>/*" or mt itself. Each media
// range is trimmed and its parameters (q included) dropped.
func acceptAllows(values []string, mt string) bool {
	ranged := false
	for _, v := range values {
		for _, rng := range strings.Split(v, ",") {
			rng, _, _ = strings.Cut(rng, ";")
			rng = strings.ToLower(strings.TrimSpace(rng))
			if rng == "" {
				continue
			}
			ranged = true
			if rng == "*/*" || rng == mt || (strings.HasSuffix(rng, "/*") && strings.HasPrefix(mt, strings.TrimSuffix(rng, "*"))) {
				return true
			}
		}
	}
	return !ranged
}

// mediaType is a Content-Type value without its parameters, lower-cased.
func mediaType(ct string) string {
	mt, _, _ := strings.Cut(ct, ";")
	return strings.ToLower(strings.TrimSpace(mt))
}
