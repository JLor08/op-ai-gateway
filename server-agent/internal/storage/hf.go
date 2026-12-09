// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/resumable"
	"op-ai-server-agent/internal/transfer"
	"os"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Error codes of Hugging Face list results and import job reports.
const (
	errHFInvalidRepo    = "hf.invalid_repo"
	errHFInvalidRequest = "hf.invalid_request"
	errHFNotFound       = "hf.not_found"
	errHFUnauthorized   = "hf.unauthorized"
	errHFRateLimited    = "hf.rate_limited"
	errHFUnavailable    = "hf.unavailable"
	errHFBadResponse    = "hf.bad_response"
	errHFHashMismatch   = "hf.hash_mismatch"
	errHFSizeMismatch   = "hf.size_mismatch"
	errHFNoSpace        = "hf.no_space"
	errHFIOFailed       = "hf.io_failed"
)

// Hugging Face client limits.
const (
	defaultHFEndpoint    = "https://huggingface.co"
	hfMaxListFiles       = 2000
	hfMaxListPages       = 500
	hfMaxPageBytes       = 8 << 20
	hfListCallTimeout    = 30 * time.Second
	hfDialTimeout        = 30 * time.Second
	hfTLSTimeout         = 30 * time.Second
	hfHeaderTimeout      = 60 * time.Second
	hfIdleReadTimeout    = 60 * time.Second
	hfMaxRedirects       = 10
	hfCheckpointEvery    = 64 << 20
	hfCopyBufSize        = 1 << 20
	hfMaxPathLen         = 1024
	hfErrorBodyDrainSize = 64 << 10
)

var (
	hfRepoRE     = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9._-]{0,95}/)?[A-Za-z0-9][A-Za-z0-9._-]{0,95}$`)
	hfRevisionRE = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,128}$`)
	hfCommitRE   = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
	hfBlobIDRE   = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// validHFRepo reports whether repo is "[owner/]name" in Hugging Face's
// alphabet.
func validHFRepo(repo string) bool { return hfRepoRE.MatchString(repo) }

// validHFRevision reports whether rev is a branch, tag or commit name without
// a ".." component.
func validHFRevision(rev string) bool {
	return hfRevisionRE.MatchString(rev) && !strings.Contains(rev, "..")
}

// validHFCommit reports whether c is a full lowercase commit id.
func validHFCommit(c string) bool { return hfCommitRE.MatchString(c) }

// validHFPath reports whether p is a usable repository file path: 1..1024
// bytes of printable characters, slash-separated, without empty, "." or ".."
// segments and without a backslash. The layout name of the file is its
// RelPath (validated separately); this one only goes into a URL, escaped.
func validHFPath(p string) bool {
	if p == "" || len(p) > hfMaxPathLen {
		return false
	}
	for i := 0; i < len(p); i++ {
		if c := p[i]; c < 0x20 || c == 0x7f || c == '\\' {
			return false
		}
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// hfError is a classified Hugging Face failure. Its message is a fixed
// English text: never a URL, a response body or the token.
type hfError struct {
	code       string
	msg        string
	retryable  bool
	retryAfter time.Duration
}

func (e *hfError) Error() string { return e.code + ": " + e.msg }

func hfFail(code, msg string) *hfError { return &hfError{code: code, msg: msg} }

func hfRetryable(code, msg string) *hfError { return &hfError{code: code, msg: msg, retryable: true} }

// hfClient talks to the Hugging Face Hub (or a mirror at the configured
// endpoint). The token is read from the environment at every request and is
// sent only to the endpoint's host: a redirect to any other host loses the
// Authorization header, and a redirect from https to another scheme is
// refused.
type hfClient struct {
	endpoint, tokenEnv string
	http               *http.Client

	base            *url.URL
	checkpointEvery int64
	idle            time.Duration
}

func newHFClient(endpoint, tokenEnv string) *hfClient {
	endpoint = strings.TrimRight(endpoint, "/")
	if endpoint == "" {
		endpoint = defaultHFEndpoint
	}
	base, err := url.Parse(endpoint)
	if err != nil || base.Host == "" {
		// Config validation refuses such a value; keep the client inert.
		base = &url.URL{Scheme: "https", Host: "invalid.invalid"}
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = (&net.Dialer{Timeout: hfDialTimeout, KeepAlive: 30 * time.Second}).DialContext
	tr.TLSHandshakeTimeout = hfTLSTimeout
	tr.ResponseHeaderTimeout = hfHeaderTimeout
	c := &hfClient{
		endpoint:        endpoint,
		tokenEnv:        tokenEnv,
		base:            base,
		checkpointEvery: hfCheckpointEvery,
		idle:            hfIdleReadTimeout,
	}
	// No overall timeout: a download body may take hours. Listing calls get a
	// per-call context deadline, downloads an idle read deadline.
	c.http = &http.Client{Transport: tr, CheckRedirect: checkHFRedirect}
	return c
}

// checkHFRedirect caps redirects, refuses leaving https and drops the
// Authorization header whenever the target host differs from the original
// request's host (net/http keeps it for a subdomain such as a CDN host).
//
// A redirect may otherwise target any host the configured endpoint names,
// including loopback or link-local ones; such a request carries no token.
// This is residual risk accepted because the endpoint is trusted
// configuration: a download is bounded by the listed size and verified by
// its hash before anything enters the layout, and a listing only reports
// file names, sizes and ids.
func checkHFRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= hfMaxRedirects {
		return hfFail(errHFBadResponse, "too many redirects")
	}
	orig := via[0].URL
	if strings.EqualFold(orig.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
		return hfFail(errHFBadResponse, "redirect away from https refused")
	}
	if !strings.EqualFold(req.URL.Host, orig.Host) {
		req.Header.Del("Authorization")
	}
	return nil
}

// newRequest builds a GET for u with the token, when one is configured and
// set, and without transparent compression (ranges and sizes must be exact).
func (c *hfClient) newRequest(ctx context.Context, u string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, hfFail(errHFInvalidRequest, "request could not be built")
	}
	req.Header.Set("Accept-Encoding", "identity")
	if c.tokenEnv != "" {
		if tok := os.Getenv(c.tokenEnv); tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	}
	return req, nil
}

// do sends req and classifies a transport failure. The caller closes the
// body of a returned response.
func (c *hfClient) do(req *http.Request) (*http.Response, error) {
	resp, err := c.http.Do(req)
	if err == nil {
		return resp, nil
	}
	var he *hfError
	if errors.As(err, &he) {
		return nil, he
	}
	if ctxErr := req.Context().Err(); ctxErr != nil {
		return nil, ctxErr
	}
	// Only a classification is logged: the url.Error carries the URL, and
	// some causes embed URL text (a malformed Location header) or the
	// address.
	slog.Warn("storage: hugging face request failed", "kind", transportKind(err))
	return nil, hfRetryable(errHFUnavailable, "hugging face could not be reached")
}

// transportKind classifies a transport failure without any of its text:
// timeout, dns, tls, refused, reset, the net.OpError operation, or other.
func transportKind(err error) string {
	var dnsErr *net.DNSError
	var certErr *tls.CertificateVerificationError
	var hostErr x509.HostnameError
	var authErr x509.UnknownAuthorityError
	var invalidErr x509.CertificateInvalidError
	var recErr tls.RecordHeaderError
	var opErr *net.OpError
	var ne net.Error
	switch {
	case errors.As(err, &dnsErr):
		return "dns"
	case errors.As(err, &certErr), errors.As(err, &hostErr), errors.As(err, &authErr),
		errors.As(err, &invalidErr), errors.As(err, &recErr):
		return "tls"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "refused"
	case errors.Is(err, syscall.ECONNRESET):
		return "reset"
	case errors.As(err, &ne) && ne.Timeout():
		return "timeout"
	case errors.As(err, &opErr):
		return opErr.Op
	}
	return "other"
}

// statusError maps a non-success HTTP status to an hfError. The body is
// drained (bounded) and never looked at.
func statusError(resp *http.Response) *hfError {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, hfErrorBodyDrainSize))
	switch code := resp.StatusCode; {
	case code == http.StatusNotFound || code == http.StatusGone:
		return hfFail(errHFNotFound, "repository, revision or file not found")
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return hfFail(errHFUnauthorized, "access denied (gated repository or missing token)")
	case code == http.StatusTooManyRequests:
		e := hfRetryable(errHFRateLimited, "rate limited by hugging face")
		e.retryAfter = retryAfter(resp.Header.Get("Retry-After"))
		return e
	case code >= 500:
		e := hfRetryable(errHFUnavailable, "hugging face answered HTTP "+strconv.Itoa(code))
		e.retryAfter = retryAfter(resp.Header.Get("Retry-After"))
		return e
	default:
		return hfFail(errHFBadResponse, "unexpected HTTP status "+strconv.Itoa(code))
	}
}

// retryAfter parses a Retry-After value (seconds or an HTTP date); 0 when
// absent or invalid.
func retryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(v); err == nil && n >= 0 {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// getJSON fetches u (one listing call, bounded by hfListCallTimeout and
// hfMaxPageBytes) and decodes it into v. It returns the response's
// Link header.
func (c *hfClient) getJSON(ctx context.Context, u string, v any) (http.Header, error) {
	cctx, cancel := context.WithTimeout(ctx, hfListCallTimeout)
	defer cancel()
	interrupted := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return hfRetryable(errHFUnavailable, "hugging face listing timed out or was interrupted")
	}
	req, err := c.newRequest(cctx, u)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.do(req)
	if err != nil {
		var he *hfError
		if errors.As(err, &he) {
			return nil, he
		}
		return nil, interrupted()
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, statusError(resp)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, hfMaxPageBytes+1))
	if err != nil {
		return nil, interrupted()
	}
	if len(raw) > hfMaxPageBytes {
		return nil, hfFail(errHFBadResponse, "listing response too large")
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return nil, hfFail(errHFBadResponse, "listing response is not valid JSON")
	}
	return resp.Header, nil
}

// hfTreeEntry is one entry of the tree API.
type hfTreeEntry struct {
	Type string `json:"type"`
	Path string `json:"path"`
	Size int64  `json:"size"`
	OID  string `json:"oid"`
	LFS  *struct {
		OID  string `json:"oid"`
		Size int64  `json:"size"`
	} `json:"lfs"`
}

// List resolves revision to its commit and lists the repository's files at
// that commit (directories are skipped), at most hfMaxListFiles of them.
func (c *hfClient) List(ctx context.Context, repo, revision string) (commit string, files []transfer.HFFileSpec, truncated bool, err error) {
	if !validHFRepo(repo) || !validHFRevision(revision) {
		return "", nil, false, hfFail(errHFInvalidRepo, "invalid repository or revision")
	}
	var info struct {
		SHA string `json:"sha"`
	}
	if _, err := c.getJSON(ctx, c.endpoint+"/api/models/"+repo+"/revision/"+url.PathEscape(revision), &info); err != nil {
		return "", nil, false, err
	}
	if !validHFCommit(info.SHA) {
		return "", nil, false, hfFail(errHFBadResponse, "revision did not resolve to a commit")
	}
	commit = info.SHA
	files, truncated, err = c.listTree(ctx, c.endpoint+"/api/models/"+repo+"/tree/"+commit+"?recursive=true&expand=true")
	if err != nil {
		return "", nil, false, err
	}
	return commit, files, truncated, nil
}

// listTree walks the tree listing from its first page next, following
// rel="next" links: at most hfMaxListPages pages and hfMaxListFiles files
// (truncated past either), never the same page twice.
func (c *hfClient) listTree(ctx context.Context, next string) (files []transfer.HFFileSpec, truncated bool, err error) {
	files = []transfer.HFFileSpec{}
	seen := map[string]struct{}{}
	for page := 0; next != ""; page++ {
		if page == hfMaxListPages {
			return files, true, nil
		}
		if _, dup := seen[next]; dup {
			return nil, false, hfFail(errHFBadResponse, "listing pagination loops")
		}
		seen[next] = struct{}{}
		var entries []hfTreeEntry
		h, err := c.getJSON(ctx, next, &entries)
		if err != nil {
			return nil, false, err
		}
		var full bool
		if files, full, err = appendTreeFiles(files, entries); err != nil {
			return nil, false, err
		}
		if full {
			return files, true, nil
		}
		if next, err = c.nextPage(next, h.Get("Link")); err != nil {
			return nil, false, err
		}
	}
	return files, false, nil
}

// appendTreeFiles appends the file entries of one listing page to files
// (directories skipped). It reports full when hfMaxListFiles is reached
// before the page's files are all in, and fails on an invalid file entry.
func appendTreeFiles(files []transfer.HFFileSpec, entries []hfTreeEntry) (_ []transfer.HFFileSpec, full bool, _ error) {
	for _, e := range entries {
		if e.Type != "file" {
			continue
		}
		f, ok := hfFileOf(e)
		if !ok {
			return nil, false, hfFail(errHFBadResponse, "listing holds an invalid file entry")
		}
		if len(files) == hfMaxListFiles {
			return files, true, nil
		}
		files = append(files, f)
	}
	return files, false, nil
}

func hfFileOf(e hfTreeEntry) (transfer.HFFileSpec, bool) {
	if e.Path == "" || len(e.Path) > hfMaxPathLen || e.Size < 0 {
		return transfer.HFFileSpec{}, false
	}
	f := transfer.HFFileSpec{Path: e.Path, Size: e.Size}
	if e.LFS != nil {
		if !pkgfmt.ValidSHA256(e.LFS.OID) || e.LFS.Size < 0 {
			return transfer.HFFileSpec{}, false
		}
		f.LFSSHA256, f.Size = e.LFS.OID, e.LFS.Size
		return f, true
	}
	if !hfBlobIDRE.MatchString(e.OID) {
		return transfer.HFFileSpec{}, false
	}
	f.BlobID = e.OID
	return f, true
}

// nextPage returns the rel="next" target of a Link header, resolved against
// the current page as requested (not a redirect target); "" when there is
// none. A next page on another scheme or host than the endpoint is refused:
// the token would follow it. A mirror endpoint that passes upstream Link
// headers through (pointing at huggingface.co) is therefore unsupported for
// repositories longer than one page.
func (c *hfClient) nextPage(current, link string) (string, error) {
	for _, part := range strings.Split(link, ",") {
		part = strings.TrimSpace(part)
		if !strings.HasPrefix(part, "<") {
			continue
		}
		end := strings.Index(part, ">")
		if end < 0 {
			continue
		}
		target, params := part[1:end], part[end+1:]
		if !linkRelIsNext(params) {
			continue
		}
		return c.resolvePageLink(current, target)
	}
	return "", nil
}

// linkRelIsNext reports whether a Link entry's parameters carry rel="next".
func linkRelIsNext(params string) bool {
	isNext := false
	for _, p := range strings.Split(params, ";") {
		k, v, _ := strings.Cut(strings.TrimSpace(p), "=")
		if !strings.EqualFold(strings.TrimSpace(k), "rel") {
			continue
		}
		for _, r := range strings.Fields(strings.Trim(strings.TrimSpace(v), `"`)) {
			if strings.EqualFold(r, "next") {
				isNext = true
			}
		}
	}
	return isNext
}

// resolvePageLink resolves a next-page target against the current page,
// refusing one on another scheme or host than the endpoint, or with
// userinfo.
func (c *hfClient) resolvePageLink(current, target string) (string, error) {
	cur, err := url.Parse(current)
	if err != nil {
		return "", hfFail(errHFBadResponse, "invalid listing page link")
	}
	ref, err := url.Parse(target)
	if err != nil {
		return "", hfFail(errHFBadResponse, "invalid listing page link")
	}
	u := cur.ResolveReference(ref)
	if !strings.EqualFold(u.Scheme, c.base.Scheme) || !strings.EqualFold(u.Host, c.base.Host) || u.User != nil {
		return "", hfFail(errHFBadResponse, "listing page link leaves the endpoint")
	}
	return u.String(), nil
}

// fileURL is the resolve URL of a repository file at a commit, every path
// segment escaped.
func (c *hfClient) fileURL(repo, commit, p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return c.endpoint + "/" + repo + "/resolve/" + commit + "/" + strings.Join(segs, "/")
}

// download appends the rest of file f to dst. An LFS file resumes at
// dst.Offset() with a Range request (206 continues, 200 starts over at 0); a
// non-LFS file always starts at 0. It never writes past f.Size: a longer body
// is hf.size_mismatch. dst is checkpointed every checkpointEvery bytes and at
// the end; progress gets dst's offset after every write (and after a reset).
// A stalled body (no bytes for the idle timeout), a dropped connection, a 5xx
// and a 429 are retryable hfErrors; the caller resumes from dst.Offset().
func (c *hfClient) download(ctx context.Context, repo, commit string, f transfer.HFFileSpec, dst *resumable.File, progress func(int64)) error {
	reset := func() error { return resetDownload(dst, progress) }
	if done, err := prepareDownloadOffset(f, dst, reset); err != nil || done {
		return err
	}
	rctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	req, err := c.newRequest(rctx, c.fileURL(repo, commit, f.Path))
	if err != nil {
		return err
	}
	offset := dst.Offset()
	if offset > 0 {
		req.Header.Set("Range", "bytes="+strconv.FormatInt(offset, 10)+"-")
	}
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := acceptDownloadResponse(resp, offset, reset); err != nil {
		return err
	}
	remaining := f.Size - dst.Offset()
	if resp.ContentLength >= 0 && resp.ContentLength != remaining {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, hfErrorBodyDrainSize))
		return hfFail(errHFSizeMismatch, "file size differs from its listed size")
	}
	idle := time.AfterFunc(c.idle, func() { cancel(errDownloadStalled) })
	defer idle.Stop()
	if err := c.copyDownloadBody(ctx, rctx, resp.Body, dst, f.Size, progress, idle); err != nil {
		return err
	}
	// Exactly f.Size bytes are on disk; anything more in the body is a lie
	// about the size, never written.
	var one [1]byte
	if n, _ := io.ReadFull(resp.Body, one[:]); n > 0 {
		return hfFail(errHFSizeMismatch, "file is longer than its listed size")
	}
	if err := dst.Checkpoint(); err != nil {
		return writeFailure(err)
	}
	return nil
}

// resetDownload truncates dst to empty and reports offset 0.
func resetDownload(dst *resumable.File, progress func(int64)) error {
	if err := dst.Reset(); err != nil {
		return writeFailure(err)
	}
	progress(0)
	return nil
}

// prepareDownloadOffset settles where a download resumes: a non-LFS file
// always starts over, and so does one already past its listed size. It
// reports done when dst already holds exactly f.Size bytes.
func prepareDownloadOffset(f transfer.HFFileSpec, dst *resumable.File, reset func() error) (done bool, err error) {
	if f.LFSSHA256 == "" && dst.Offset() > 0 {
		if err := reset(); err != nil {
			return false, err
		}
	}
	if dst.Offset() > f.Size {
		if err := reset(); err != nil {
			return false, err
		}
	}
	return dst.Offset() == f.Size, nil
}

// acceptDownloadResponse checks the response status against the requested
// offset: a 206 must start exactly there (else the file restarts and the
// attempt is retryable), a 200 starts the file over, a 416 means the file is
// shorter than listed, and anything else is a status error.
func acceptDownloadResponse(resp *http.Response, offset int64, reset func() error) error {
	switch {
	case resp.StatusCode == http.StatusPartialContent && offset > 0:
		if start, ok := contentRangeStart(resp.Header.Get("Content-Range")); !ok || start != offset {
			// Not the range asked for: start over without a range.
			if err := reset(); err != nil {
				return err
			}
			return hfRetryable(errHFUnavailable, "unexpected partial response; restarting the file")
		}
	case resp.StatusCode == http.StatusOK:
		if offset > 0 {
			if err := reset(); err != nil {
				return err
			}
		}
	case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, hfErrorBodyDrainSize))
		return hfFail(errHFSizeMismatch, "file is shorter than its listed size")
	default:
		return statusError(resp)
	}
	return nil
}

// copyDownloadBody copies body into dst until dst holds size bytes, never
// past it, resetting the idle timer on every read that brings bytes and
// checkpointing every checkpointEvery bytes.
func (c *hfClient) copyDownloadBody(ctx, rctx context.Context, body io.Reader, dst *resumable.File, size int64, progress func(int64), idle *time.Timer) error {
	buf := make([]byte, hfCopyBufSize)
	var sinceCheckpoint int64
	for dst.Offset() < size {
		want := min(int64(len(buf)), size-dst.Offset())
		n, rerr := body.Read(buf[:want])
		if n > 0 {
			idle.Reset(c.idle)
			if err := c.writeDownloadChunk(dst, buf[:n], &sinceCheckpoint, progress); err != nil {
				return err
			}
		}
		if rerr != nil {
			return downloadReadEnd(ctx, rctx, rerr, dst.Offset() < size)
		}
	}
	return nil
}

// writeDownloadChunk appends p to dst, reports the new offset and
// checkpoints once sinceCheckpoint reaches checkpointEvery.
func (c *hfClient) writeDownloadChunk(dst *resumable.File, p []byte, sinceCheckpoint *int64, progress func(int64)) error {
	if _, err := dst.Write(p); err != nil {
		return writeFailure(err)
	}
	progress(dst.Offset())
	*sinceCheckpoint += int64(len(p))
	if *sinceCheckpoint >= c.checkpointEvery {
		if err := dst.Checkpoint(); err != nil {
			return writeFailure(err)
		}
		*sinceCheckpoint = 0
	}
	return nil
}

// downloadReadEnd classifies the read error that ended a body copy: an EOF
// short of the listed size is hf.size_mismatch, an EOF at it is no error, and
// anything else is the caller's cancellation or a retryable stall or drop.
func downloadReadEnd(ctx, rctx context.Context, rerr error, short bool) error {
	if errors.Is(rerr, io.EOF) && short {
		return hfFail(errHFSizeMismatch, "file is shorter than its listed size")
	}
	if errors.Is(rerr, io.EOF) {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(context.Cause(rctx), errDownloadStalled) {
		return hfRetryable(errHFUnavailable, "download stalled")
	}
	return hfRetryable(errHFUnavailable, "download interrupted")
}

var errDownloadStalled = errors.New("storage: download stalled")

// writeFailure classifies a local write or checkpoint error.
func writeFailure(err error) *hfError {
	if isNoSpace(err) {
		return hfFail(errHFNoSpace, "the storage volume is full")
	}
	slog.Warn("storage: writing a download to staging failed", "error", err)
	return hfFail(errHFIOFailed, "staging could not be written")
}

// contentRangeStart parses the first byte position of "bytes a-b/c".
func contentRangeStart(v string) (int64, bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(v), "bytes ")
	if !ok {
		return 0, false
	}
	a, _, ok := strings.Cut(rest, "-")
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(a), 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// gitBlobPrefix is the header git hashes in front of a blob's content.
func gitBlobPrefix(size int64) []byte { return fmt.Appendf(nil, "blob %d\x00", size) }
