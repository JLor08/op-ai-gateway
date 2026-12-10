// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package pypi is the mirror adapter for Python package indexes (the PEP 503
// / PEP 691 simple API): pypi.org and the PyTorch wheel indexes.
//
// Routes below /<source>/:
//
//	simple/                            the index root, stored as fetched
//	simple/<project>/                  a project page, file links rewritten
//	files/<project>/<host>/<path...>   a file, verified against the page's sha256
//
// File links are rewritten page-relative (../../files/...), so one stored
// page works under every mount: the forwarder, the storage listener and the
// internal endpoint.
package pypi

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"net/url"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/store"
	"op-ai-server-agent/internal/sample"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	// simplePath and filesPath are the store-key and request-path prefixes of
	// project pages and files; metaContentType is the metadata key of a stored
	// entry's content type, headerContentType the HTTP header.
	simplePath        = "simple/"
	filesPath         = "files/"
	metaContentType   = "content-type"
	headerContentType = "Content-Type"
	// accept asks for the PEP 691 JSON form, HTML as the fallback. Every
	// fetch of a key uses it, since concurrent callers share one fetch.
	accept = "application/vnd.pypi.simple.v1+json, text/html;q=0.1"

	projectTTL = 10 * time.Minute
	rootTTL    = time.Hour
	// anyAge reads a stored page whatever its age (the file route needs a
	// hash, not a fresh page).
	anyAge = time.Duration(math.MaxInt64)

	baseURLField = "index_url"
)

type adapter struct{}

// New returns the pypi adapter.
func New() mirror.Adapter { return adapter{} }

func (adapter) BaseURLField() string { return baseURLField }

func (adapter) Type() sample.MirrorType {
	pytorch := func(variant string) sample.MirrorPreset {
		return sample.MirrorPreset{
			Name:          "pytorch-" + variant,
			Config:        map[string]string{baseURLField: "https://download.pytorch.org/whl/" + variant},
			RedirectHosts: []string{"download.pytorch.org"},
			VariantGroup:  "pytorch",
		}
	}
	return sample.MirrorType{
		Type: "pypi", AdapterVersion: 2, Tool: "uv", Primary: true,
		ConfigFields: []sample.MirrorField{{Name: baseURLField, Kind: "url", Required: true}},
		TargetFields: []sample.MirrorField{
			{Name: "platform", Kind: "enum", Required: true, Enum: slices.Clone(platformEnum)},
			{Name: "python_version", Kind: "pattern", Required: true, Pattern: pythonPattern},
			{Name: "manylinux", Kind: "enum", Enum: slices.Clone(manylinuxEnum), Default: defaultManylinux},
		},
		Presets: []sample.MirrorPreset{
			{
				Name:          "pypi",
				Config:        map[string]string{baseURLField: "https://pypi.org/simple"},
				RedirectHosts: []string{"files.pythonhosted.org"},
			},
			pytorch("cu126"),
			pytorch("cu128"),
			pytorch("cpu"),
		},
	}
}

func (adapter) Handler(env mirror.Env) http.Handler {
	h := &handler{env: env, log: slog.Default()}
	base, err := env.Source.BaseHost()
	if err != nil {
		h.log.Error("mirror: pypi source has no usable index URL", "source", env.Source.Name)
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			mirror.WriteError(w, mirror.ErrHostNotAllowed)
		})
	}
	h.base, h.redirect = base, slices.Clone(env.Source.RedirectHosts)
	h.index = strings.TrimRight(env.Source.Config[env.Source.BaseURLField], "/")
	return h
}

type handler struct {
	env      mirror.Env
	log      *slog.Logger
	base     string   // the index URL's host, normalized
	redirect []string // the redirect host patterns ("*.<domain>" allowed)
	index    string   // the index URL without a trailing slash
}

// allowed reports whether a file link may point at host: the fetcher's rule
// (mirror.HostAllowed), wildcard redirect hosts included.
func (h *handler) allowed(host string) bool { return mirror.HostAllowed(h.base, h.redirect, host) }

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	p := strings.TrimPrefix(r.URL.Path, "/")
	switch {
	case p == "simple":
		redirect(w, simplePath)
	case p == simplePath:
		h.serveRoot(w, r)
	case strings.HasPrefix(p, simplePath):
		h.serveProject(w, r, strings.TrimPrefix(p, simplePath))
	case strings.HasPrefix(p, filesPath):
		h.serveFile(w, r, strings.TrimPrefix(p, filesPath))
	default:
		http.NotFound(w, r)
	}
}

// redirect answers 301 with a relative Location, which resolves against the
// request URL whatever the mount (http.Redirect would make it absolute from
// the stripped path).
func redirect(w http.ResponseWriter, location string) {
	w.Header().Set("Location", location)
	w.WriteHeader(http.StatusMovedPermanently)
}

func (h *handler) serveRoot(w http.ResponseWriter, r *http.Request) {
	e, body, err := h.env.Meta(r.Context(), simplePath, h.index+"/", acceptHeader(), rootTTL, nil)
	if err != nil {
		writeError(w, r, err)
		return
	}
	servePage(w, r, e, body)
}

func (h *handler) serveProject(w http.ResponseWriter, r *http.Request, rest string) {
	name, slash := strings.CutSuffix(rest, "/")
	if !validProject(name) {
		http.NotFound(w, r)
		return
	}
	norm := normalizeProject(name)
	switch {
	case !slash:
		redirect(w, norm+"/")
		return
	case norm != name:
		redirect(w, "../"+norm+"/")
		return
	}
	e, body, err := h.env.Meta(r.Context(), pageKey(norm), h.pageURL(norm), acceptHeader(), projectTTL, h.transform(norm))
	if err != nil {
		writeError(w, r, err)
		return
	}
	// One stored page, two forms: a client that does not accept the PEP 691
	// JSON form (pip before 22.2) gets the PEP 503 HTML rendered from it.
	w.Header().Add("Vary", "Accept")
	if isJSON(e.Meta[metaContentType]) && !acceptsJSON(r.Header.Get("Accept")) {
		page, err := renderHTML(body, norm)
		if err == nil {
			w.Header().Set(headerContentType, htmlPageType)
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(page))
			return
		}
		h.log.Warn("mirror: rendering the HTML form of a stored page failed; serving it as stored", "source", h.env.Source.Name, "error", err)
	}
	servePage(w, r, e, body)
}

// pageKey is the store key of a normalized project's page.
func pageKey(project string) string { return simplePath + project + "/" }

// pageURL is the upstream URL of a normalized project's page.
func (h *handler) pageURL(project string) string { return h.index + "/" + project + "/" }

// transform rewrites a fetched project page. It depends only on the project
// (and the source), as every fetch of a key must use the same transform.
func (h *handler) transform(project string) func([]byte, *http.Response) ([]byte, map[string]string, error) {
	pageURL := h.pageURL(project)
	return func(body []byte, resp *http.Response) ([]byte, map[string]string, error) {
		page, err := url.Parse(pageURL)
		if resp.Request != nil && resp.Request.URL != nil {
			page, err = resp.Request.URL, nil // the final URL, after redirects
		}
		if err != nil {
			return nil, nil, err
		}
		out, dropped, err := rewritePage(body, resp.Header.Get(headerContentType), project, page, h.allowed)
		if err != nil {
			return nil, nil, errors.Join(mirror.ErrUpstream, err)
		}
		for _, host := range slices.Sorted(maps.Keys(dropped)) {
			h.log.Warn("mirror: file links to a host not allowed dropped", "source", h.env.Source.Name, "host", host, "links", dropped[host])
		}
		return out, nil, nil
	}
}

func (h *handler) serveFile(w http.ResponseWriter, r *http.Request, rest string) {
	project, rest, ok1 := strings.Cut(rest, "/")
	host, path, ok2 := strings.Cut(rest, "/")
	if !ok1 || !ok2 || !validProject(project) || normalizeProject(project) != project || host == "" || !cleanPath(path) {
		http.NotFound(w, r)
		return
	}
	host = normalizeHost(host)
	if !h.allowed(host) {
		h.log.Warn("mirror: file request for a host not allowed", "source", h.env.Source.Name, "host", host)
		mirror.WriteError(w, mirror.ErrHostNotAllowed)
		return
	}
	want := host + "/" + path
	upstream, sum, err := h.lookupFile(r.Context(), project, want)
	if errors.Is(err, errNotListed) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		writeError(w, r, err)
		return
	}
	if sum == "" {
		mirror.WriteError(w, mirror.ErrIntegrityUnknown)
		return
	}
	s, err := h.env.Cache.Artifact(r.Context(), h.env.Source, filesPath+project+"/"+want, upstream, sum, h.env.Origin)
	if err != nil {
		writeError(w, r, err)
		return
	}
	mirror.ServeStream(w, r, s)
}

// errNotListed: a fresh project page does not list the requested file.
var errNotListed = errors.New("pypi: file not listed on the project page")

// lookupFile finds want (<host>/<decoded path>) on the stored project page
// and returns its upstream URL and published sha256 ("" = listed without
// one). A stored page of any age serves when it lists the file with a hash.
// Otherwise a stale page is refreshed once, without falling back to the stale
// copy: offline that is ErrMissOffline, an upstream failure its error. Only a
// fresh page (found fresh, just fetched or refreshed) yields errNotListed or
// an empty hash.
func (h *handler) lookupFile(ctx context.Context, project, want string) (upstreamURL, sum string, err error) {
	key, pageURL, tr := pageKey(project), h.pageURL(project), h.transform(project)
	e, body, err := h.env.Meta(ctx, key, pageURL, acceptHeader(), anyAge, tr)
	if err != nil {
		return "", "", err
	}
	upstreamURL, sum, found := findFile(pageLinks(body, e.Meta[metaContentType]), project, want)
	if (!found || sum == "") && !h.env.Cache.Fresh(e, projectTTL) {
		if e, body, err = h.env.MetaFresh(ctx, key, pageURL, acceptHeader(), projectTTL, tr); err != nil {
			return "", "", err
		}
		upstreamURL, sum, found = findFile(pageLinks(body, e.Meta[metaContentType]), project, want)
	}
	if !found {
		return "", "", errNotListed
	}
	return upstreamURL, sum, nil
}

// findFile matches want against the page's links. A link matches when its
// decoded <host>/<path> equals want; want may also name the link's core
// metadata file (<path>.metadata). The upstream URL keeps the link's own
// escaping, so it is exactly the URL the upstream published.
func findFile(links []pageLink, project, want string) (upstreamURL, sum string, found bool) {
	prefix := filesPrefix + project + "/"
	metaOf, isMeta := strings.CutSuffix(want, ".metadata")
	for _, l := range links {
		rest, ok := strings.CutPrefix(l.href, prefix)
		if !ok {
			continue
		}
		rest, _, _ = strings.Cut(rest, "#")
		dec, err := url.PathUnescape(rest)
		if err != nil {
			continue
		}
		switch {
		case dec == want:
			return "https://" + rest, l.sha256, true
		case isMeta && dec == metaOf && !found:
			upstreamURL, sum, found = "https://"+rest+".metadata", l.metaSHA256, true
		}
	}
	return upstreamURL, sum, found
}

// servePage answers a stored metadata document with its stored content type.
func servePage(w http.ResponseWriter, r *http.Request, e store.Entry, body []byte) {
	ctype := e.Meta[metaContentType]
	if ctype == "" {
		ctype = "text/html; charset=utf-8"
	}
	w.Header().Set(headerContentType, ctype)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
}

// writeError answers err: an upstream 404 is the index's own 404, anything
// else the mirror's answer.
func writeError(w http.ResponseWriter, r *http.Request, err error) {
	var se *mirror.StatusError
	if errors.As(err, &se) && se.Status == http.StatusNotFound {
		http.NotFound(w, r)
		return
	}
	mirror.WriteError(w, err)
}

func acceptHeader() http.Header { return http.Header{"Accept": {accept}} }

// projectRe is a valid project name (PEP 508), before normalization.
var projectRe = regexp.MustCompile(`^(?i:[a-z0-9]|[a-z0-9][a-z0-9._-]*[a-z0-9])$`)

var separatorsRe = regexp.MustCompile(`[-_.]+`)

func validProject(name string) bool { return len(name) <= 200 && projectRe.MatchString(name) }

// normalizeProject is the PEP 503 normalized name.
func normalizeProject(name string) string {
	return strings.ToLower(separatorsRe.ReplaceAllString(name, "-"))
}

// cleanPath reports whether p is a relative path without empty, "." or ".."
// segments.
func cleanPath(p string) bool {
	if p == "" {
		return false
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}
