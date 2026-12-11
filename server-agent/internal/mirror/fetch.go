// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mirror

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

var (
	// ErrOffline: effective internet is off; no request was made.
	ErrOffline = errors.New("mirror: internet access is off")
	// ErrHostNotAllowed: the URL or a redirect leaves https or the source's
	// allowed hosts.
	ErrHostNotAllowed = errors.New("mirror: upstream host not allowed")
	// ErrUpstream: the upstream is unreachable or failed (5xx, too many
	// redirects, a broken body).
	ErrUpstream = errors.New("mirror: upstream failed")
)

const maxRedirects = 5

// credentialEnvRE is the only namespace a source credential may be read
// from. The gateway names the variable, so without it a gateway admin could
// make the agent send its own secrets (OP_AGENT_*) or the variable
// storage_hf_token_env names to a host of the admin's choosing. The gateway
// refuses other names as well; this check does not rely on it.
var credentialEnvRE = regexp.MustCompile(`^OP_MIRROR_CRED_[A-Za-z0-9_]+$`)

// FetcherOptions configure a Fetcher.
type FetcherOptions struct {
	// Internet reports whether effective internet is on; it is asked before
	// every request. Nil means off.
	Internet func() bool
	// Transport replaces the production transport (tests).
	Transport http.RoundTripper
	// Getenv reads credential variables; nil means os.Getenv.
	Getenv func(string) string
	// Logger receives refused hosts; nil means slog.Default().
	Logger *slog.Logger
}

// Fetcher makes upstream requests for mirror sources: https only, only to a
// source's base host and redirect hosts, never through an environment proxy,
// with the source's credential sent to the base host alone.
type Fetcher struct {
	client   *http.Client
	internet func() bool
	getenv   func(string) string
	log      *slog.Logger
	// refusedEnv holds the credential names already warned about, so a
	// refused name logs once, not on every request.
	refusedEnv sync.Map
}

type fetchCtxKey struct{}

// fetchState is what CheckRedirect needs to know about the request it
// follows; it travels in the request context.
type fetchState struct {
	src     Source
	allowed func(host string) bool
	base    string
}

// NewFetcher returns a fetcher.
func NewFetcher(o FetcherOptions) *Fetcher {
	f := &Fetcher{internet: o.Internet, getenv: o.Getenv, log: o.Logger}
	if f.internet == nil {
		f.internet = func() bool { return false }
	}
	if f.getenv == nil {
		f.getenv = os.Getenv
	}
	if f.log == nil {
		f.log = slog.Default()
	}
	rt := o.Transport
	if rt == nil {
		rt = newTransport()
	}
	f.client = &http.Client{Transport: rt, CheckRedirect: f.checkRedirect}
	return f
}

// newTransport is the production transport. Proxy stays nil, so no
// environment proxy is ever read; compression is off, so the bytes hashed
// are the bytes the upstream sent.
func newTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		DisableCompression:    true,
		ForceAttemptHTTP2:     true,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       90 * time.Second,
	}
}

// Get requests rawURL for src. A response with status >= 500 is an
// ErrUpstream; any other response is returned and the caller owns its body.
// h is copied into the request, except Authorization: the only credential
// sent is the source's own, and only to the base host.
func (f *Fetcher) Get(ctx context.Context, src Source, rawURL string, h http.Header) (*http.Response, error) {
	if !f.internet() {
		return nil, ErrOffline
	}
	base, err := src.BaseHost()
	if err != nil {
		return nil, err
	}
	st := &fetchState{src: src, base: base}
	st.allowed = func(host string) bool { return HostAllowed(base, src.RedirectHosts, host) }
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || !st.allowed(u.Host) {
		f.refused(src, u)
		return nil, ErrHostNotAllowed
	}
	req, err := http.NewRequestWithContext(context.WithValue(ctx, fetchCtxKey{}, st), http.MethodGet, u.String(), http.NoBody)
	if err != nil {
		return nil, ErrHostNotAllowed
	}
	for k, v := range h {
		req.Header[k] = slices.Clone(v)
	}
	f.setCredential(req, st)
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, upstreamError(err, u.Host)
	}
	if resp.StatusCode >= 500 {
		_ = resp.Body.Close()
		se := newStatusError(resp)
		se.OffBase = offBase(resp, base)
		return nil, se
	}
	return resp, nil
}

// ResponseError is the StatusError of resp, a non-200 upstream answer to a
// request for src (Fetcher.Get, Cache.Get): OffBase when another host than
// the base host answered (the last hop of a followed redirect), and the
// Challenge of a 401 only from the base host. An adapter that reads a raw
// answer builds its error with it, as the cache does.
func ResponseError(src Source, resp *http.Response) *StatusError {
	se := newStatusError(resp)
	base, err := src.BaseHost()
	se.OffBase = err != nil || offBase(resp, base)
	if !se.OffBase {
		se.Challenge = challenge(resp)
	}
	return se
}

// offBase reports whether resp was answered by a host other than base (the
// normalized base host): the last hop of a followed redirect.
func offBase(resp *http.Response, base string) bool {
	return resp.Request != nil && resp.Request.URL != nil && NormalizeHost(resp.Request.URL.Host) != base
}

// HostAllowed reports whether host is a source's normalized base host or
// matches one of its redirect host patterns (RedirectHostMatches). host and
// the patterns are normalized here; base must be already (Source.BaseHost).
// The fetcher and every adapter that rewrites or serves links to other hosts
// share this rule, so a host the fetcher would follow is never refused by an
// adapter, nor the other way round.
func HostAllowed(base string, redirectHosts []string, host string) bool {
	host = NormalizeHost(host)
	return host == base || slices.ContainsFunc(redirectHosts, func(r string) bool { return RedirectHostMatches(NormalizeHost(r), host) })
}

// RedirectHostMatches reports whether the allowed host pattern matches host
// (both normalized). A pattern "*.d" matches "x.d" with one or more labels
// before ".d", never "d" itself, and only when d has at least two labels
// (so "*.co" matches nothing); any other pattern matches exactly.
func RedirectHostMatches(pattern, host string) bool {
	domain, wild := strings.CutPrefix(pattern, "*.")
	if !wild {
		return pattern == host
	}
	if !strings.Contains(domain, ".") || slices.Contains(strings.Split(domain, "."), "") {
		return false
	}
	prefix, ok := strings.CutSuffix(host, "."+domain)
	return ok && !slices.Contains(strings.Split(prefix, "."), "")
}

// upstreamError maps a transport error of a request to host. A *url.Error's
// text carries the full URL, signed query included: only its cause and the
// host (of the hop that failed) are kept.
func upstreamError(err error, host string) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
		if pu, perr := url.Parse(ue.URL); perr == nil {
			host = pu.Host
		}
	}
	if errors.Is(err, ErrHostNotAllowed) || errors.Is(err, ErrUpstream) {
		return err
	}
	return fmt.Errorf("%w: %s: %w", ErrUpstream, host, err)
}

// checkRedirect allows at most maxRedirects hops, each to an https URL on an
// allowed host, and keeps Authorization on the base host only.
func (f *Fetcher) checkRedirect(req *http.Request, via []*http.Request) error {
	st, _ := req.Context().Value(fetchCtxKey{}).(*fetchState)
	if st == nil {
		return ErrHostNotAllowed
	}
	if st.src.NoRedirects {
		return fmt.Errorf("%w: unexpected redirect", ErrUpstream)
	}
	if len(via) > maxRedirects {
		return fmt.Errorf("%w: more than %d redirects", ErrUpstream, maxRedirects)
	}
	if req.URL.Scheme != "https" || !st.allowed(req.URL.Host) {
		f.refused(st.src, req.URL)
		return ErrHostNotAllowed
	}
	f.setCredential(req, st)
	return nil
}

// setCredential sets the source's bearer token on a request to the base host
// and removes any Authorization from every other request. A variable outside
// the OP_MIRROR_CRED_ namespace is never read.
func (f *Fetcher) setCredential(req *http.Request, st *fetchState) {
	req.Header.Del("Authorization")
	if NormalizeHost(req.URL.Host) != st.base {
		return
	}
	if st.src.CredentialEnv != "" {
		f.setCredentialHeader(req, st.src)
	}
	if st.src.UpstreamHeaders != nil {
		st.src.UpstreamHeaders(req.Header)
	}
}

// setCredentialHeader sets src's credential on req. A variable outside the
// OP_MIRROR_CRED_ namespace is never read.
func (f *Fetcher) setCredentialHeader(req *http.Request, src Source) {
	if !credentialEnvRE.MatchString(src.CredentialEnv) {
		if _, seen := f.refusedEnv.LoadOrStore(src.CredentialEnv, true); !seen {
			f.log.Warn("mirror: credential variable outside OP_MIRROR_CRED_ refused; no credential sent",
				"source", src.Name, "variable", src.CredentialEnv)
		}
		return
	}
	if v := f.credentialHeader(src); v != "" {
		req.Header.Set("Authorization", v)
	}
}

// credentialHeader is the Authorization value of src's credential, "" when
// there is none. A basic credential without ':' sends nothing and warns once
// per variable (the value is never logged).
func (f *Fetcher) credentialHeader(src Source) string {
	tok := f.getenv(src.CredentialEnv)
	if tok == "" {
		return ""
	}
	if src.CredentialScheme != CredentialBasic {
		return "Bearer " + tok
	}
	if !strings.Contains(tok, ":") {
		if _, seen := f.refusedEnv.LoadOrStore(src.CredentialEnv, true); !seen {
			f.log.Warn("mirror: basic credential is not user:token; no credential sent",
				"source", src.Name, "variable", src.CredentialEnv)
		}
		return ""
	}
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(tok))
}

// refused logs a refused destination: the source and the host, never the
// full URL (it may carry a signed query).
func (f *Fetcher) refused(src Source, u *url.URL) {
	host, scheme := "", ""
	if u != nil {
		host, scheme = u.Host, u.Scheme
	}
	f.log.Warn("mirror: upstream destination refused", "source", src.Name, "scheme", scheme, "host", host)
}

// StatusError is an upstream answer the mirror cannot use: a 5xx from the
// fetcher, or any status but 200 for an artifact. It is an ErrUpstream.
//
// Header holds only the upstream's X-Error-Code and X-Error-Message, each cut
// to 256 bytes of printable ASCII, so an adapter can pass the native error
// reason of the upstream on to its client. OffBase is set when the answer
// came from a host other than the source's base host (a redirect target such
// as a CDN), whose status is not the upstream's own answer; it is never set
// for a peer's answer.
type StatusError struct {
	Status  int
	Header  http.Header
	OffBase bool
	// Challenge is the WWW-Authenticate value of a 401 from the base host
	// (at most 1024 printable ASCII bytes); "" otherwise.
	Challenge string
}

// maxChallenge bounds the kept WWW-Authenticate value.
const maxChallenge = 1024

// challenge returns the WWW-Authenticate header of a 401 resp.
func challenge(resp *http.Response) string {
	if resp.StatusCode != http.StatusUnauthorized {
		return ""
	}
	return printableASCII(resp.Header.Get("WWW-Authenticate"), maxChallenge)
}

// maxErrHeader bounds a passed-through upstream error header value.
const maxErrHeader = 256

// newStatusError builds the StatusError of resp, keeping only the two error
// headers.
func newStatusError(resp *http.Response) *StatusError {
	e := &StatusError{Status: resp.StatusCode}
	for _, name := range []string{"X-Error-Code", "X-Error-Message"} {
		v := printableASCII(resp.Header.Get(name), maxErrHeader)
		if v == "" {
			continue
		}
		if e.Header == nil {
			e.Header = http.Header{}
		}
		e.Header.Set(name, v)
	}
	return e
}

// printableASCII drops every byte outside 0x20..0x7e from v and cuts the
// result to max bytes.
func printableASCII(v string, limit int) string {
	var b strings.Builder
	for i := range len(v) {
		if c := v[i]; c >= 0x20 && c < 0x7f {
			b.WriteByte(c)
			if b.Len() == limit {
				break
			}
		}
	}
	return b.String()
}

func (e *StatusError) Error() string { return fmt.Sprintf("mirror: upstream answered %d", e.Status) }

// Unwrap makes a StatusError match ErrUpstream.
func (e *StatusError) Unwrap() error { return ErrUpstream }
