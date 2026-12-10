// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package files is the mirror adapter for plain file downloads below a base
// URL (GitHub release assets, for one). Every path below /<source>/ is a
// file: the store key is the decoded path and the upstream URL is the base
// URL plus the escaped path.
//
// The files have no published hash, so what is fetched on demand is stored
// as unverified. A prefill run that knows the hash sends it in
// X-OP-Mirror-Expect-SHA256; the content is then verified against it (and a
// stored entry with another hash is replaced). Paths that name a moving
// pointer (releases/latest, a branch archive) are refused, as a cached copy
// would silently go stale.
package files

import (
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/store"
	"op-ai-server-agent/internal/sample"
	"path"
	"strings"
)

const (
	// BaseURLField and MutablePathsField are the source's config fields:
	// the upstream base URL and the comma-separated patterns of moving
	// pointers (see MutablePath).
	BaseURLField      = "base_url"
	MutablePathsField = "mutable_paths"

	// maxPath bounds a decoded request path.
	maxPath = 1024

	codeBadRequest  = "mirror.bad_request"
	codeMutablePath = "mirror.mutable_path"
)

type adapter struct{}

// New returns the files adapter.
func New() mirror.Adapter { return adapter{} }

func (adapter) BaseURLField() string { return BaseURLField }

func (adapter) Type() sample.MirrorType {
	return sample.MirrorType{
		Type: "files", AdapterVersion: 1, Primary: true, Unverified: true,
		ConfigFields: []sample.MirrorField{
			{Name: BaseURLField, Kind: "url", Required: true},
			{Name: MutablePathsField, Kind: "pattern", Pattern: "[A-Za-z0-9._*/,-]{0,1024}"},
		},
		TargetFields: []sample.MirrorField{},
		Presets: []sample.MirrorPreset{{
			Name: "github",
			Config: map[string]string{
				BaseURLField:      "https://github.com",
				MutablePathsField: "*/*/releases/latest,*/*/archive/refs/heads",
			},
			// GitHub release downloads redirect to release-assets today
			// (checked 2026-12-10); objects stays for older links.
			RedirectHosts: []string{"objects.githubusercontent.com", "release-assets.githubusercontent.com"},
		}},
	}
}

func (adapter) Handler(env mirror.Env) http.Handler {
	if _, err := env.Source.BaseHost(); err != nil {
		slog.Default().Error("mirror: files source has no usable base URL", "source", env.Source.Name)
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			mirror.WriteError(w, mirror.ErrHostNotAllowed)
		})
	}
	h := &handler{
		env:     env,
		base:    strings.TrimSuffix(env.Source.Config[env.Source.BaseURLField], "/"),
		mutable: env.Source.Config[MutablePathsField],
		log:     slog.Default(),
	}
	h.remove = env.Cache.Remove
	return h
}

type handler struct {
	env     mirror.Env
	base    string // the base URL without a trailing slash
	mutable string // the mutable_paths patterns
	log     *slog.Logger
	// remove deletes a stored entry (Cache.Remove; a seam for tests).
	remove func(src mirror.Source, key string) error
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	key := strings.TrimPrefix(r.URL.Path, "/")
	if r.URL.RawQuery != "" || r.URL.ForceQuery || !validPath(key) {
		mirror.WriteCode(w, http.StatusBadRequest, codeBadRequest)
		return
	}
	if MutablePath(h.mutable, key) {
		mirror.WriteCode(w, http.StatusConflict, codeMutablePath)
		return
	}
	upstream := h.base + "/" + escapePath(key)
	s, err := h.open(r, key, upstream)
	if err != nil {
		writeError(w, err)
		return
	}
	if e, ok := mirror.StreamEntry(s); ok {
		w.Header().Set(mirror.HeaderSHA256, e.SHA256)
		if e.Unverified {
			w.Header().Set(mirror.HeaderUnverified, "1")
		}
	}
	mirror.ServeStream(w, r, s)
}

// open returns the stream of key. A prefill request that carries the
// expected hash is checked against it: a stored entry of another hash
// (unverified, or verified under another hash) is removed and the file is
// fetched again, once.
func (h *handler) open(r *http.Request, key, upstream string) (mirror.Stream, error) {
	want := ""
	if h.env.Origin == store.OriginPrefill {
		raw := r.Header.Get(mirror.HeaderExpectSHA256)
		if want = expectedHash(raw); want == "" && raw != "" {
			h.log.Debug("mirror: malformed expected hash ignored", "source", h.env.Source.Name, "key", key)
		}
	}
	if want == "" {
		return h.env.Cache.ArtifactUnverified(r.Context(), h.env.Source, key, upstream, h.env.Origin)
	}
	for attempt := 0; ; attempt++ {
		s, err := h.openChecked(r, key, upstream, want)
		if !errors.Is(err, mirror.ErrUnverifiedMismatch) {
			return s, err
		}
		if attempt > 0 {
			return nil, err // the entry came back with another hash: refuse
		}
		if err := h.remove(h.env.Source, key); err != nil {
			return nil, err
		}
	}
}

// openChecked opens key checked against want. A verified hit is served
// without a comparison by the cache, so its hash is compared here.
func (h *handler) openChecked(r *http.Request, key, upstream, want string) (mirror.Stream, error) {
	s, err := h.env.Cache.ArtifactChecked(r.Context(), h.env.Source, key, upstream, mirror.Check{SHA256: want}, h.env.Origin)
	if err != nil {
		return s, err
	}
	if e, ok := mirror.StreamEntry(s); ok && e.SHA256 != want {
		_ = s.Close()
		return s, mirror.ErrUnverifiedMismatch
	}
	return s, nil
}

// expectedHash is v lower-cased when it is a SHA-256 in hex, else "".
func expectedHash(v string) string {
	v = strings.ToLower(v)
	if len(v) != 64 {
		return ""
	}
	for i := range len(v) {
		if c := v[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return ""
		}
	}
	return v
}

// validPath reports whether p (a decoded path without its leading slash) is
// a usable file path: not empty, at most 1024 bytes of UTF-8, no empty, "."
// or ".." segment, no "?" and no control character (store.ValidKeyText, the
// gateway's rule for a cache key).
func validPath(p string) bool {
	if p == "" || len(p) > maxPath || strings.Contains(p, "?") || !store.ValidKeyText(p) {
		return false
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// escapePath escapes every segment of p.
func escapePath(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

// MutablePath reports whether decodedPath names a moving pointer: whether
// path.Match(p, prefix) holds for any comma-separated pattern p of patterns
// and any segment prefix of the path ("a", "a/b", ...). A malformed pattern
// matches nothing.
func MutablePath(patterns, decodedPath string) bool {
	if patterns == "" {
		return false
	}
	segs := strings.Split(decodedPath, "/")
	for p := range strings.SplitSeq(patterns, ",") {
		if p == "" {
			continue
		}
		for i := 1; i <= len(segs); i++ {
			if ok, err := path.Match(p, strings.Join(segs[:i], "/")); err == nil && ok {
				return true
			}
		}
	}
	return false
}

// writeError answers err: an upstream 404 or 410 is a plain native 404 (no
// miss-offline header, so a forwarder does not fail over), anything else the
// mirror's answer.
func writeError(w http.ResponseWriter, err error) {
	var se *mirror.StatusError
	if errors.As(err, &se) && (se.Status == http.StatusNotFound || se.Status == http.StatusGone) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	mirror.WriteError(w, err)
}
