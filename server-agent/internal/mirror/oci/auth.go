// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package oci is the OCI registry source type of the storage mirror. This
// file is the upstream authentication: the registry's Bearer challenge, the
// restriction of the token realm to the source's own hosts, and a bounded
// cache of pull tokens.
package oci

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"op-ai-server-agent/internal/mirror"
	"strings"
	"sync"
	"time"
)

// AuthHostField is the config field naming the host of the token realm when
// it differs from the registry's base host ("" = only the base host).
const AuthHostField = "auth_host"

// errAuthDenied: the token realm refused the pull token (401/403).
var errAuthDenied = errors.New("oci: token realm refused the pull token")

const (
	maxTokenBody      = 64 << 10
	maxTokenLen       = 8192
	maxTokenTTL       = 3600
	minTokenTTL       = 60
	tokenSkew         = 10 * time.Second
	maxCacheItems     = 1024
	maxWarned         = 256
	tokenFetchTimeout = 60 * time.Second
	tokenBaseKey      = "base_url"
)

// challenge is a parsed Bearer challenge; scope is deliberately dropped (the
// mirror asks for the pull scope of the repository it needs).
type challenge struct {
	realm   *url.URL
	service string
}

// parseChallenge parses a WWW-Authenticate value of the Bearer scheme. Any
// other scheme, or a Bearer value without a parseable realm, is false.
func parseChallenge(v string) (challenge, bool) {
	scheme, rest, _ := strings.Cut(strings.TrimSpace(v), " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return challenge{}, false
	}
	params := parseAuthParams(rest)
	realm, err := url.Parse(params["realm"])
	if err != nil || params["realm"] == "" {
		return challenge{}, false
	}
	return challenge{realm: realm, service: params["service"]}, true
}

// parseAuthParams reads key=value pairs separated by commas; a value is a
// quoted string (backslash escapes, commas allowed) or a bare token. Keys
// are lower-cased; the first occurrence of a key wins.
func parseAuthParams(s string) map[string]string {
	out := map[string]string{}
	for {
		s = strings.TrimLeft(s, " \t,")
		key, after, ok := strings.Cut(s, "=")
		if !ok {
			return out
		}
		key = strings.ToLower(strings.TrimSpace(key))
		var val string
		val, s = readAuthValue(strings.TrimLeft(after, " \t"))
		if _, dup := out[key]; !dup && key != "" {
			out[key] = val
		}
	}
}

// readAuthValue returns the value at the start of s and the rest after it.
func readAuthValue(s string) (val, rest string) {
	if !strings.HasPrefix(s, `"`) {
		val, rest, _ = strings.Cut(s, ",")
		return strings.TrimSpace(val), rest
	}
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\\' && i+1 < len(s):
			i++
			b.WriteByte(s[i])
		case c == '"':
			return b.String(), s[i+1:]
		default:
			b.WriteByte(c)
		}
	}
	return b.String(), ""
}

// realmAllowed reports whether realm may receive a request (and with it the
// source's credential): https, no userinfo, no fragment, and a host:port
// (a default :443 dropped) equal to the base host or the source's auth_host. A redirect
// host is never a realm host.
func realmAllowed(realm *url.URL, baseHost, authHost string) bool {
	if realm == nil || realm.Scheme != "https" || realm.User != nil || realm.Fragment != "" || realm.Opaque != "" {
		return false
	}
	host := mirror.NormalizeHost(realm.Host)
	if host == "" || realm.Hostname() == "" {
		return false
	}
	return host == mirror.NormalizeHost(baseHost) || (authHost != "" && host == mirror.NormalizeHost(authHost))
}

type tokenKey struct{ source, repo string }

type token struct {
	value   string
	expires time.Time
}

// auth holds the pull tokens, the challenges learned per source and the
// warn-once set of refused realm hosts. It is safe for concurrent use.
type auth struct {
	now func() time.Time
	log *slog.Logger

	mu       sync.Mutex
	tokens   map[tokenKey]token
	learned  map[string]challenge
	warnedOn map[string]bool
	flights  map[tokenKey]*tokenFlight
	// onJoin, when set (tests), is called when a caller joins a flight.
	onJoin func()
}

// tokenFlight is one in-progress token fetch the concurrent callers share.
type tokenFlight struct {
	done chan struct{}
	tok  string
	err  error
}

func newAuth(now func() time.Time) *auth {
	if now == nil {
		now = time.Now
	}
	return &auth{now: now, log: slog.Default(), tokens: map[tokenKey]token{}, learned: map[string]challenge{}, warnedOn: map[string]bool{}, flights: map[tokenKey]*tokenFlight{}}
}

// bearer returns the cached, unexpired pull token of repo, or "".
func (a *auth) bearer(env mirror.Env, repo string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	k := tokenKey{env.Source.Name, repo}
	t, ok := a.tokens[k]
	if !ok {
		return ""
	}
	if !a.now().Before(t.expires) {
		delete(a.tokens, k)
		return ""
	}
	return t.value
}

// refresh answers a registry's 401 challengeHeader: it fetches a pull token
// for repo from the challenge's realm and caches it. A realm outside the
// source's hosts is mirror.ErrHostNotAllowed (nothing is requested, the
// credential is not read). A cache without an upstream (a peer) returns
// "" and nil.
func (a *auth) refresh(ctx context.Context, env mirror.Env, repo, challengeHeader string) (string, error) {
	ch, ok := parseChallenge(challengeHeader)
	if !ok {
		return "", mirror.ErrUpstream
	}
	if !a.realmOK(env.Source, ch.realm) {
		a.warnRefused(env.Source.Name, ch.realm)
		return "", mirror.ErrHostNotAllowed
	}
	a.mu.Lock()
	a.learned[env.Source.Name] = ch
	a.mu.Unlock()
	return a.fetchToken(ctx, env, repo, ch)
}

// prefetch fetches a pull token for repo through the challenge learned for
// the source; "" without one or when the fetch fails.
func (a *auth) prefetch(ctx context.Context, env mirror.Env, repo string) string {
	a.mu.Lock()
	ch, ok := a.learned[env.Source.Name]
	a.mu.Unlock()
	if !ok || !a.realmOK(env.Source, ch.realm) {
		return ""
	}
	tok, err := a.fetchToken(ctx, env, repo, ch)
	if err != nil {
		return ""
	}
	return tok
}

func (a *auth) realmOK(src mirror.Source, realm *url.URL) bool {
	base, err := src.BaseHost()
	if err != nil {
		return false
	}
	return realmAllowed(realm, base, src.Config[AuthHostField])
}

// warnRefused logs a refused realm once per source and realm host; never
// the URL.
func (a *auth) warnRefused(source string, realm *url.URL) {
	host := ""
	if realm != nil {
		host = realm.Host
	}
	a.mu.Lock()
	key := source + "\x00" + host
	seen := a.warnedOn[key]
	if !seen && len(a.warnedOn) >= maxWarned {
		// Bounded: past the cap nothing more is recorded or logged.
		seen = true
	} else {
		a.warnedOn[key] = true
	}
	a.mu.Unlock()
	if !seen {
		a.log.Warn("mirror: oci token realm refused: not the source's registry or auth host", "source", source, "host", host)
	}
}

// fetchToken requests the token of repo from the (already allowed) realm,
// carrying the source's credential as Basic to the realm host alone.
func (a *auth) fetchToken(ctx context.Context, env mirror.Env, repo string, ch challenge) (string, error) {
	k := tokenKey{env.Source.Name, repo}
	a.mu.Lock()
	fl, ok := a.flights[k]
	if !ok {
		fl = &tokenFlight{done: make(chan struct{})}
		a.flights[k] = fl
		// The shared fetch outlives any one caller's cancellation (every
		// caller, the first included, waits on its own context below) and
		// is bounded by a timeout.
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tokenFetchTimeout)
		go func() {
			defer cancel()
			defer func() {
				a.mu.Lock()
				delete(a.flights, k)
				a.mu.Unlock()
				close(fl.done)
			}()
			fl.tok, fl.err = a.requestToken(fctx, env, repo, ch)
		}()
	}
	a.mu.Unlock()
	if ok && a.onJoin != nil {
		a.onJoin()
	}
	select {
	case <-fl.done:
		return fl.tok, fl.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// requestToken is the single fetch behind fetchToken.
func (a *auth) requestToken(ctx context.Context, env mirror.Env, repo string, ch challenge) (string, error) {
	src := env.Source
	tsrc := mirror.Source{
		Name: src.Name, Type: src.Type,
		Config:           map[string]string{tokenBaseKey: "https://" + ch.realm.Host},
		BaseURLField:     tokenBaseKey,
		CredentialEnv:    src.CredentialEnv,
		CredentialScheme: mirror.CredentialBasic,
		NoRedirects:      true,
	}
	q := ch.realm.Query()
	if ch.service != "" {
		q.Set("service", ch.service)
	}
	q.Set("scope", "repository:"+repo+":pull")
	u := *ch.realm
	u.RawQuery = q.Encode()
	resp, err := env.Cache.Get(ctx, tsrc, u.String(), http.Header{"Accept": {"application/json"}})
	if errors.Is(err, mirror.ErrNoUpstream) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return "", errAuthDenied
	default:
		return "", fmt.Errorf("%w: token realm answered %d", mirror.ErrUpstream, resp.StatusCode)
	}
	tok, ttl, err := readToken(resp.Body)
	if err != nil {
		return "", err
	}
	a.store(env.Source.Name, repo, tok, ttl)
	return tok, nil
}

// readToken decodes the realm's JSON answer: token (else access_token) of
// 1..8192 printable ASCII bytes and the lifetime in seconds (0 = absent).
func readToken(body io.Reader) (string, int64, error) {
	raw, err := io.ReadAll(io.LimitReader(body, maxTokenBody+1))
	if err != nil || len(raw) > maxTokenBody {
		return "", 0, fmt.Errorf("%w: unusable token answer", mirror.ErrUpstream)
	}
	var doc struct {
		Token       string   `json:"token"`
		AccessToken string   `json:"access_token"`
		ExpiresIn   *float64 `json:"expires_in"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", 0, fmt.Errorf("%w: unusable token answer", mirror.ErrUpstream)
	}
	tok := doc.Token
	if tok == "" {
		tok = doc.AccessToken
	}
	if !validToken(tok) {
		return "", 0, fmt.Errorf("%w: unusable token", mirror.ErrUpstream)
	}
	var ttl int64
	if doc.ExpiresIn != nil && *doc.ExpiresIn > 0 {
		ttl = int64(min(*doc.ExpiresIn, maxTokenTTL))
	}
	return tok, ttl, nil
}

// validToken: 1..8192 bytes of visible ASCII (no space, no control byte).
func validToken(t string) bool {
	if t == "" || len(t) > maxTokenLen {
		return false
	}
	for i := range len(t) {
		if t[i] <= ' ' || t[i] >= 0x7f {
			return false
		}
	}
	return true
}

// store caches tok until issued + min(ttl, 1h) - 10 s (ttl absent or under
// 60 s counts as 60 s) and evicts the soonest-expiring entries beyond the
// bound.
func (a *auth) store(source, repo, tok string, ttl int64) {
	switch {
	case ttl < minTokenTTL:
		ttl = minTokenTTL
	case ttl > maxTokenTTL:
		ttl = maxTokenTTL
	}
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tokens[tokenKey{source, repo}] = token{value: tok, expires: now.Add(time.Duration(ttl)*time.Second - tokenSkew)}
	for len(a.tokens) > maxCacheItems {
		var victim tokenKey
		var soonest time.Time
		first := true
		for k, t := range a.tokens {
			if first || t.expires.Before(soonest) {
				victim, soonest, first = k, t.expires, false
			}
		}
		delete(a.tokens, victim)
	}
}
