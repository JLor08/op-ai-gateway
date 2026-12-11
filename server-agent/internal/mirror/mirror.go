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
	// UpstreamHeaders, when set, is called for every request to the base host
	// (the first request and any redirect hop back to it), after the
	// credential is set; it adds the call's headers (Accept, Authorization
	// with a pull token). Never called for another host.
	UpstreamHeaders func(h http.Header)
	// CredentialScheme: "" sends the CredentialEnv value as "Bearer <v>";
	// CredentialBasic sends a "user:token" value as "Basic base64(v)" (a value
	// without ':' sends nothing and warns once per variable).
	CredentialScheme string
	// NoRedirects makes the fetcher refuse to follow any redirect (the
	// answer is an ErrUpstream): for a token endpoint, which is never
	// followed anywhere.
	NoRedirects bool
}

// CredentialBasic is the CredentialScheme of a "user:token" credential.
const CredentialBasic = "basic"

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
	return NormalizeHost(u.Host), nil
}

// NormalizeHost lower-cases a URL host and drops a default :443 port, so
// "Hub.Example:443" and "hub.example" compare equal.
func NormalizeHost(h string) string {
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

// FetchRecord is one fetch a prefill run's internal endpoint answered 200:
// the source, the holder (the X-OP-Mirror-Holder value it sent, "" for this
// server's store) and the store key served (the answer's X-OP-Mirror-Key,
// else the decoded path below the source).
type FetchRecord struct{ Source, Holder, Key string }

// Env is what an adapter's handler works with: the source, the shared cache
// and the origin to record for fetched artifacts and metadata documents.
type Env struct {
	Source Source
	Cache  *Cache
	Origin store.Origin
}

// Meta returns the env's source's metadata document stored under key,
// refreshing it from upstreamURL when it is older than ttl. A refresh sends
// If-None-Match from the stored etag; a 304 only renews the entry's
// FetchedAt. Offline, or when the upstream fails, a stale copy is served; a
// miss offline is ErrMissOffline. What transform returns (body and meta) is
// what is stored; the upstream content-type and etag are kept unless
// transform overrides them. A nil transform stores the body as fetched.
//
// Concurrent callers that need a fetch for the same key share one upstream
// request (made with the first caller's h and transform) and its result,
// whose body they must not modify; a fresh entry is read without touching
// the shared fetch.
//
// A panic in transform is recovered and logged; the callers get an error and
// nothing is stored.
//
// A document Meta fetches is stored with the env's origin (an on-demand
// refresh keeps a held copy's origin).
func (e Env) Meta(ctx context.Context, key, upstreamURL string, h http.Header, ttl time.Duration,
	transform func(body []byte, resp *http.Response) ([]byte, map[string]string, error),
) (store.Entry, []byte, error) {
	return e.Cache.meta(ctx, metaRequest{src: e.Source, key: key, url: upstreamURL, h: h, ttl: ttl, transform: transform, staleOK: true, origin: e.Origin})
}

// MetaFresh is Meta without the stale fallback: when the stored copy is
// older than ttl and the refresh fails, it returns the refresh's error
// (ErrMissOffline when internet is off) instead of the stale copy. Adapters
// use it when a stale copy cannot answer the request, so the client learns
// why. It shares Meta's single flight and records the env's origin as Meta
// does.
func (e Env) MetaFresh(ctx context.Context, key, upstreamURL string, h http.Header, ttl time.Duration,
	transform func(body []byte, resp *http.Response) ([]byte, map[string]string, error),
) (store.Entry, []byte, error) {
	return e.Cache.meta(ctx, metaRequest{src: e.Source, key: key, url: upstreamURL, h: h, ttl: ttl, transform: transform, origin: e.Origin})
}

// PutArtifact stores body as the KindArtifact entry of key with the env's
// origin, after checking its SHA-256 against sha256Hex (a mismatch is
// store.ErrIntegrity and nothing is stored; an empty or malformed hash is
// ErrIntegrityUnknown, and upper-case hex is accepted). A key already stored returns
// that entry unchanged: the first commit of an artifact wins.
func (e Env) PutArtifact(key string, body []byte, sha256Hex string, meta map[string]string) (store.Entry, error) {
	return e.Cache.putArtifact(e.Source.Name, key, body, sha256Hex, meta, e.Origin)
}

// Find returns the stored entries of the env's source whose key starts with
// prefix and ends with suffix, sorted by key, at most limit of them.
func (e Env) Find(prefix, suffix string, limit int) []store.Entry {
	return e.Cache.st.Find(e.Source.Name, prefix, suffix, limit)
}

// Held returns the stored entry of key without reading its body -- for an
// adapter that keeps what it parsed from the body and only needs to know the
// entry is still the one it parsed -- touching it for retention and
// recording the env's origin as a fresh Meta hit does. False when nothing is
// stored under key, and always on a cache whose metadata reads must fetch
// (NewPeerCache with refetchMeta), so the caller goes through Meta.
func (e Env) Held(key string) (store.Entry, bool) {
	return e.Cache.held(e.Source.Name, key, e.Origin)
}

// Stored returns the entry of key as the local store holds it, on every
// cache -- also on a peer cache with refetchMeta, where Held is always false
// -- without touching it. It is for an adapter that must see what is already
// stored locally whatever the cache's metadata mode: the apt pool lookup on
// a fill's refetch handler reads the Packages files the fill wrote.
func (e Env) Stored(key string) (store.Entry, bool) {
	return e.Cache.st.Lookup(e.Source.Name, key)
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
