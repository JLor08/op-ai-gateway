// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package huggingface is the mirror adapter for the Hugging Face Hub
// (huggingface.co or a compatible endpoint), as huggingface_hub and the
// libraries built on it use it with HF_ENDPOINT pointing at the mirror.
//
// Routes below /<source>/ (routes.go):
//
//	api/{models,datasets}/<repo>[/revision/<rev>]  repo metadata, passed through
//	api/{models,datasets}/<repo>/tree/<rev>[/<dir>] a tree page at the commit
//	[datasets/]<repo>/resolve/<rev>/<path>          a file at the commit
//
// A mutable revision is resolved to its commit through the revision
// document (10 minutes fresh, then the last good copy offline). A file is
// answered from the store: its hash and size come from the tree page of its
// parent directory at the commit (lfs.oid for LFS files, the git blob id
// otherwise), it is fetched (following the hub's redirects to its CDN) and
// verified against that hash, and the client is never redirected. Tree
// pages are stored without xetHash, so a client cannot leave the mirror for
// Xet storage.
package huggingface

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/store"
	"op-ai-server-agent/internal/sample"
	"strconv"
	"strings"
	"time"
)

const (
	// BaseURLField is the source's config field holding the hub endpoint.
	BaseURLField = "endpoint"
	// KindModels and KindDatasets are the repo kinds as the API paths name
	// them.
	KindModels   = "models"
	KindDatasets = "datasets"

	// metaTTL keeps repo metadata of a mutable revision fresh;
	// immutableTTL is "forever" for documents at a commit.
	metaTTL      = 10 * time.Minute
	immutableTTL = 100 * 365 * 24 * time.Hour

	// maxPath bounds a decoded request path.
	maxPath = 1024

	codeBadRequest = "mirror.bad_request"

	headerErrorCode    = "X-Error-Code"
	headerErrorMessage = "X-Error-Message"
	headerContentType  = "Content-Type"
)

// adapter holds the parsed tree pages its handlers share (all sources,
// on-demand and prefill handlers alike).
type adapter struct {
	pages *treePageCache
}

// New returns the huggingface adapter.
func New() mirror.Adapter { return adapter{pages: newTreePageCache(maxCachedTreeEntries)} }

func (adapter) BaseURLField() string { return BaseURLField }

func (adapter) Type() sample.MirrorType {
	return sample.MirrorType{
		Type: "huggingface", AdapterVersion: 1, Primary: true,
		ConfigFields: []sample.MirrorField{{Name: BaseURLField, Kind: "url", Required: true}},
		TargetFields: []sample.MirrorField{},
		Presets: []sample.MirrorPreset{{
			Name:   "hf",
			Config: map[string]string{BaseURLField: "https://huggingface.co"},
			// The hub redirects LFS downloads to regional CDN hosts below
			// hf.co (us.aws.cdn.hf.co seen on 2026-12-10); the cdn-lfs hosts
			// serve older links.
			RedirectHosts: []string{"*.hf.co", "cdn-lfs.huggingface.co", "cdn-lfs-us-1.huggingface.co", "cdn-lfs-eu-1.huggingface.co"},
		}},
	}
}

func (a adapter) Handler(env mirror.Env) http.Handler {
	if _, err := env.Source.BaseHost(); err != nil {
		slog.Default().Error("mirror: huggingface source has no usable endpoint", "source", env.Source.Name)
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			mirror.WriteError(w, mirror.ErrHostNotAllowed)
		})
	}
	pages := a.pages
	if pages == nil { // the zero adapter
		pages = newTreePageCache(maxCachedTreeEntries)
	}
	return &handler{env: env, endpoint: strings.TrimSuffix(env.Source.Config[env.Source.BaseURLField], "/"), pages: pages}
}

type handler struct {
	env      mirror.Env
	endpoint string // the endpoint URL without a trailing slash
	pages    *treePageCache
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !validDecoded(strings.TrimPrefix(r.URL.Path, "/")) {
		mirror.WriteCode(w, http.StatusBadRequest, codeBadRequest)
		return
	}
	rt, ok := parseRoute(strings.TrimPrefix(r.URL.EscapedPath(), "/"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	switch rt.what {
	case routeInfo:
		h.serveInfo(w, r, rt)
	case routeTree:
		h.serveTree(w, r, rt)
	default:
		h.serveResolve(w, r, rt)
	}
}

// validDecoded reports whether a decoded request path is acceptable: at most
// 1024 bytes of UTF-8, no "?" and no control character (unicode.IsControl,
// the gateway's rule for a cache key, so every stored key can be listed).
func validDecoded(p string) bool {
	return len(p) <= maxPath && !strings.Contains(p, "?") && store.ValidKeyText(p)
}

// serveInfo passes a repo's metadata through, under its canonical query.
func (h *handler) serveInfo(w http.ResponseWriter, r *http.Request, rt route) {
	qs, ok := infoQuery(r.URL.Query())
	if !ok {
		mirror.WriteCode(w, http.StatusBadRequest, codeBadRequest)
		return
	}
	key, upstream := "api/"+rt.kind+"/"+rt.repo, h.endpoint+"/api/"+rt.kind+"/"+rt.repo
	if rt.rev != "" {
		key, upstream = RevisionKey(rt.kind, rt.repo, rt.rev), h.revisionURL(rt.kind, rt.repo, rt.rev)
	}
	if qs != "" {
		key, upstream = key+"?"+qs, upstream+"?"+qs
	}
	ttl := metaTTL
	if isSHA(rt.rev) {
		ttl = immutableTTL
	}
	e, body, err := h.env.Meta(r.Context(), key, upstream, nil, ttl, nil)
	if err != nil {
		writeError(w, err)
		return
	}
	servePage(w, r, e, body)
}

// serveTree answers a tree page at the revision's commit, with a Link to the
// next page when the stored page has one.
func (h *handler) serveTree(w http.ResponseWriter, r *http.Request, rt route) {
	q, ok := ParseTreeQuery(r.URL.Query())
	if !ok {
		mirror.WriteCode(w, http.StatusBadRequest, codeBadRequest)
		return
	}
	sha, err := h.commit(r.Context(), rt.kind, rt.repo, rt.rev)
	if err != nil {
		writeError(w, err)
		return
	}
	e, body, err := h.treePage(r.Context(), rt.kind, rt.repo, sha, rt.rest, q)
	if err != nil {
		writeError(w, err)
		return
	}
	next, ok, err := nextTreeQuery(e.Meta[mirror.MetaLink])
	if err != nil {
		writeError(w, err)
		return
	}
	if ok {
		w.Header().Set("Link", h.nextLink(r, rt, sha, next))
	}
	servePage(w, r, e, body)
}

// serveResolve answers a file at the revision's commit. HEAD answers from
// the metadata alone; GET serves the stored file, fetching and verifying it
// on a miss.
func (h *handler) serveResolve(w http.ResponseWriter, r *http.Request, rt route) {
	sha, err := h.commit(r.Context(), rt.kind, rt.repo, rt.rev)
	if err != nil {
		writeError(w, err)
		return
	}
	fi, err := h.fileInfo(r.Context(), rt.kind, rt.repo, sha, rt.rest)
	if err != nil {
		writeError(w, err)
		return
	}
	size := strconv.FormatInt(fi.size, 10)
	if r.Method == http.MethodHead {
		setFileHeaders(w.Header(), sha, fi.etag, size)
		w.Header().Set("Content-Length", size)
		w.WriteHeader(http.StatusOK)
		return
	}
	upstream := h.endpoint + "/" + repoPrefix(rt.kind) + rt.repo + "/resolve/" + sha + "/" + escapePath(rt.rest)
	s, err := h.env.Cache.ArtifactChecked(r.Context(), h.env.Source, ResolveKey(rt.kind, rt.repo, sha, rt.rest), upstream, fi.check, h.env.Origin)
	if err != nil {
		writeError(w, err)
		return
	}
	serveFile(w, r, s, sha, fi.etag, size)
}

// serveFile serves the file stream s with the file headers. Accept-Ranges
// comes from mirror.ServeStream, which sends it only for a stored blob. When
// the stream fails before its first byte, the error answer goes without the
// file headers.
func serveFile(w http.ResponseWriter, r *http.Request, s mirror.Stream, sha, etag, size string) {
	// The headers are set before ServeStream: http.ServeContent compares
	// If-None-Match and If-Range with the ETag already set.
	setFileHeaders(w.Header(), sha, etag, size)
	mirror.ServeStream(&fileAnswer{ResponseWriter: w}, r, s)
}

// fileHeaders are the headers huggingface_hub reads of a file answer.
var fileHeaders = []string{"X-Repo-Commit", "ETag", "X-Linked-Etag", "X-Linked-Size"}

// setFileHeaders sets what huggingface_hub reads of a file answer: the
// commit, the published hash as ETag and the size.
func setFileHeaders(hd http.Header, sha, etag, size string) {
	hd.Set(fileHeaders[0], sha)
	hd.Set(fileHeaders[1], `"`+etag+`"`)
	hd.Set(fileHeaders[2], `"`+etag+`"`)
	hd.Set(fileHeaders[3], size)
}

// fileAnswer drops the file headers from an error answer (status >= 400),
// so a client never takes an error for a file at that commit.
type fileAnswer struct {
	http.ResponseWriter
	wrote bool
}

func (f *fileAnswer) WriteHeader(code int) {
	if !f.wrote && code >= http.StatusBadRequest {
		for _, k := range fileHeaders {
			f.Header().Del(k)
		}
	}
	f.wrote = true
	f.ResponseWriter.WriteHeader(code)
}

// Unwrap lets http.ResponseController reach the underlying writer (Flush).
func (f *fileAnswer) Unwrap() http.ResponseWriter { return f.ResponseWriter }

// errNoCommit: the revision document names no commit id.
var errNoCommit = fmt.Errorf("%w: revision document without a commit id", mirror.ErrUpstream)

// commit resolves rev to its commit id: a commit id is itself; otherwise the
// revision document's sha, read from a copy at most 10 minutes old (any age
// when the refresh fails).
func (h *handler) commit(ctx context.Context, kind, repo, rev string) (string, error) {
	if isSHA(rev) {
		return rev, nil
	}
	_, body, err := h.env.Meta(ctx, RevisionKey(kind, repo, rev), h.revisionURL(kind, repo, rev), nil, metaTTL, nil)
	if err != nil {
		return "", err
	}
	var doc struct {
		SHA string `json:"sha"`
	}
	if json.Unmarshal(body, &doc) != nil || !isSHA(doc.SHA) {
		return "", errNoCommit
	}
	return doc.SHA, nil
}

// revisionURL is the upstream URL of a revision document; the revision is
// sent as one escaped segment (refs%2Fpr%2F1), as huggingface_hub does.
func (h *handler) revisionURL(kind, repo, rev string) string {
	return h.endpoint + "/api/" + kind + "/" + repo + "/revision/" + url.PathEscape(rev)
}

// servePage answers a stored metadata document with its stored content type.
func servePage(w http.ResponseWriter, r *http.Request, e store.Entry, body []byte) {
	ctype := e.Meta["content-type"]
	if ctype == "" {
		ctype = "application/json"
	}
	w.Header().Set(headerContentType, ctype)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
}

// writeError answers err. An upstream 401, 403 or 404 of the hub itself
// keeps its status and the hub's X-Error-Code and X-Error-Message, which
// huggingface_hub turns into GatedRepoError, RepositoryNotFoundError and the
// like. The same status from a redirect host (a CDN refusing an expired
// signed URL) is not the hub's answer: it stays 502 mirror.upstream_failed.
//
// The X-Error-Message passthrough is the one place upstream text reaches an
// answer: only the client's answer, cut by the fetcher to 256 bytes of
// printable ASCII; it is never logged and never put in a report.
func writeError(w http.ResponseWriter, err error) {
	var se *mirror.StatusError
	switch {
	case errors.As(err, &se) && !se.OffBase && hubStatus(se.Status):
		writeHubError(w, se.Status, se.Header.Get(headerErrorCode), se.Header.Get(headerErrorMessage))
	case errors.Is(err, errEntryNotFound):
		writeHubError(w, http.StatusNotFound, "EntryNotFound", "Entry not found")
	default:
		mirror.WriteError(w, err)
	}
}

// hubStatus reports whether status is one the hub's error answer is passed
// through with: 401, 403 or 404.
func hubStatus(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusNotFound
}

// writeHubError answers status the way the hub does: the error headers when
// known and {"error": message}.
func writeHubError(w http.ResponseWriter, status int, code, message string) {
	if code != "" {
		w.Header().Set(headerErrorCode, code)
	}
	if message != "" {
		w.Header().Set(headerErrorMessage, message)
	} else {
		message = http.StatusText(status)
	}
	w.Header().Set(headerContentType, "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Error string `json:"error"`
	}{message})
}
