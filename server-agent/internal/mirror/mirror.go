// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package mirror is the source-type core of the storage mirror: the source
// and adapter types, the allowlisted upstream fetcher (fetch.go), the
// single-flight fetch-verify-store cache (cache.go) and the helpers adapters
// answer with (serve_util.go). Source-type adapters (pypi, ...) build on it.
package mirror

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"op-ai-server-agent/internal/mirror/store"
	"op-ai-server-agent/internal/sample"
	"strings"
	"time"
)

// Source is one mirror source as the storage server serves it.
type Source struct {
	Name, Type string
	Config     map[string]string
	// RedirectHosts are the bare host names the fetcher may contact besides
	// the base host (redirect targets and file hosts).
	RedirectHosts []string
	// CredentialEnv names the environment variable holding the upstream
	// token ("" = none). The token is read per request and sent only to the
	// base host, and only from a name that starts with OP_MIRROR_CRED_.
	CredentialEnv string
	// BaseURLField is the Config key holding the upstream base URL, taken
	// from the type's Adapter.BaseURLField by whoever builds the Source.
	BaseURLField string
	// AllowUnverified lets ArtifactUnverified store content without a
	// published hash (set from the adapter type's Unverified descriptor).
	AllowUnverified bool
}

// BaseHost returns the normalized host of the source's base URL: lower case,
// with a default :443 port dropped. The base URL must be https.
func (s Source) BaseHost() (string, error) {
	if s.BaseURLField == "" {
		return "", errors.New("mirror: source has no base URL field")
	}
	u, err := url.Parse(s.Config[s.BaseURLField])
	if err != nil {
		return "", errors.New("mirror: invalid base URL")
	}
	if u.Scheme != "https" || u.Hostname() == "" {
		return "", errors.New("mirror: base URL must be an https URL with a host")
	}
	return normalizeHost(u.Host), nil
}

// normalizeHost lower-cases a URL host and drops a default :443 port, so
// "Hub.Example:443" and "hub.example" compare equal.
func normalizeHost(h string) string {
	return strings.TrimSuffix(strings.ToLower(h), ":443")
}

// Adapter implements one source type.
type Adapter interface {
	// Type is the descriptor reported in the agent's capabilities.
	Type() sample.MirrorType
	// BaseURLField names the config field holding the upstream base URL.
	BaseURLField() string
	// Handler serves the paths below /<source>/ (the prefix is stripped).
	Handler(env Env) http.Handler
}

// Env is what an adapter's handler works with: the source, the shared cache
// and the origin to record for fetched artifacts and metadata documents.
type Env struct {
	Source Source
	Cache  *Cache
	Origin store.Origin
}

// Meta is Cache.Meta for the env's source, storing a document it fetches
// with the env's origin (an on-demand refresh keeps a held copy's origin).
func (e Env) Meta(ctx context.Context, key, upstreamURL string, h http.Header, ttl time.Duration,
	transform func(body []byte, resp *http.Response) ([]byte, map[string]string, error),
) (store.Entry, []byte, error) {
	return e.Cache.meta(ctx, metaRequest{src: e.Source, key: key, url: upstreamURL, h: h, ttl: ttl, transform: transform, staleOK: true, origin: e.Origin})
}

// MetaFresh is Cache.MetaFresh for the env's source, recording the env's
// origin as Meta does.
func (e Env) MetaFresh(ctx context.Context, key, upstreamURL string, h http.Header, ttl time.Duration,
	transform func(body []byte, resp *http.Response) ([]byte, map[string]string, error),
) (store.Entry, []byte, error) {
	return e.Cache.meta(ctx, metaRequest{src: e.Source, key: key, url: upstreamURL, h: h, ttl: ttl, transform: transform, origin: e.Origin})
}

// maxBaseLen bounds a base URL taken from a request header.
const maxBaseLen = 512

// ValidBase reports whether v is usable as the client-visible base URL of
// source: http or https, a host without userinfo, a path ending in
// "/<source>/", at most 512 bytes of printable ASCII without space, quote,
// angle bracket, comma, semicolon or backslash (it is echoed into JSON, HTML
// and Link headers). It returns v and true, else "" and false.
func ValidBase(v, source string) (string, bool) {
	if v == "" || len(v) > maxBaseLen || strings.ContainsAny(v, "\"<>,;\\?#") {
		return "", false
	}
	for i := range len(v) {
		if c := v[i]; c <= ' ' || c >= 0x7f {
			return "", false
		}
	}
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return "", false
	}
	if !strings.HasSuffix(v, "/"+source+"/") || !strings.HasSuffix(u.Path, "/"+source+"/") {
		return "", false
	}
	return v, true
}
