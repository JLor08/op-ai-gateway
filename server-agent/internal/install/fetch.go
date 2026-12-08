// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"op-ai-server-agent/internal/resumable"
	"op-ai-server-agent/internal/transfer"
	"path"
	"strconv"
	"strings"
	"time"
)

// Error codes of a failed pull. 401/403, 404 copy.file_unknown and unexpected
// 4xx map to CodeRefused; 416 maps to CodeSourceChanged (the source file is
// shorter than what is staged).
const (
	CodeRefused          = "copy.refused"
	CodeGrantExpired     = "copy.grant_expired"
	CodeSourceChanged    = "copy.source_changed"
	CodeSourceUnreach    = "copy.source_unreachable"
	CodePlaintextRefused = "copy.plaintext_refused"
	CodeTLSFailed        = "copy.tls_verify_failed"
	CodeSizeMismatch     = "copy.size_mismatch"
	CodeHashMismatch     = "copy.hash_mismatch"
	CodeSecretMissing    = "copy.secret_missing"
	CodeBadResponse      = "copy.bad_response"
	CodeIOFailed         = "copy.io_failed"
	CodeInvalidJob       = "copy.invalid_job"
	// CodeKindNotConfigured: this agent has no install dir for the kind.
	CodeKindNotConfigured = "copy.kind_not_configured"
)

const (
	checkpointEvery = 64 << 20
	readWatchdog    = 60 * time.Second
	dialTimeout     = 10 * time.Second
	headerTimeout   = 30 * time.Second
	backoffStart    = 2 * time.Second
	backoffMax      = 30 * time.Second
	rateEvery       = 500 * time.Millisecond
	rateAlpha       = 0.3
)

// Error is a pull failure with its stable code.
type Error struct {
	Code string
	Err  error
}

func (e *Error) Error() string {
	if e.Err == nil {
		return e.Code
	}
	return e.Code + ": " + e.Err.Error()
}

func (e *Error) Unwrap() error { return e.Err }

// ctxDone is the context subset sleep needs.
type ctxDone = context.Context

func ctxSleep(ctx ctxDone, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// retryable marks an attempt failure that backoff may recover from.
type retryable struct{ err error }

func (r retryable) Error() string { return r.err.Error() }
func (r retryable) Unwrap() error { return r.err }

var meshPrefix = netip.MustParsePrefix("100.64.0.0/10")

// plaintextAllowed reports whether an unencrypted connection to host is
// acceptable: only mesh (100.64.0.0/10) and loopback addresses.
func plaintextAllowed(host string) bool {
	a, err := netip.ParseAddr(strings.Trim(host, "[]"))
	if err != nil {
		return false
	}
	a = a.Unmap()
	return a.IsLoopback() || meshPrefix.Contains(a)
}

// pull downloads every manifest file, in order, into staging and verifies it
// against the gateway manifest. It is resumable: a re-run continues from the
// checkpoints. Connection errors, 404 copy.grant_unknown and 5xx are retried
// with backoff 2 s to 30 s until RetryBudget has passed without progress.
// Every attempt dials the job's current source (endpointFor), so a source a
// later document changed is used from the next attempt on.
func (j *copyJob) pull(ctx context.Context) error {
	if !j.Runnable() {
		return &Error{Code: CodeSecretMissing, Err: errors.New("copy secret not available")}
	}
	ep, err := j.endpointFor(nil)
	if err != nil {
		return err
	}
	defer func() { ep.client.CloseIdleConnections() }()
	if err := j.root.MkdirAll(path.Join(stagingDir, j.spec.JobID), 0o700); err != nil {
		return &Error{Code: CodeIOFailed, Err: err}
	}
	j.mu.Lock()
	j.progress.Phase = "transferring"
	j.mu.Unlock()
	var before int64
	for i, f := range j.spec.Package.Files {
		if err := j.pullFile(ctx, &ep, i, before); err != nil {
			return err
		}
		before += f.Size
		if j.afterFile != nil {
			j.afterFile(before)
		}
	}
	return nil
}

// endpoint is a source endpoint and the HTTP client built for it.
type endpoint struct {
	src    transfer.SourceEndpoint
	client *http.Client
}

// endpointFor returns cur while the job's source is unchanged, and otherwise
// a client for the current source after the checks every source passes, the
// admitted one and every later one alike: a valid port, plaintext only to a
// mesh or loopback IP literal (copy.plaintext_refused, nothing dialed), TLS
// only with a server name the certificate is verified against. The old
// client's idle connections are closed, so no request reuses a connection to
// the previous endpoint.
func (j *copyJob) endpointFor(cur *endpoint) (*endpoint, error) {
	src := j.source()
	if cur != nil && cur.src == src {
		return cur, nil
	}
	if src.Port < 1 || src.Port > 65535 {
		return nil, &Error{Code: CodeInvalidJob, Err: errors.New("invalid source port")}
	}
	if !src.TLS && !plaintextAllowed(src.Host) {
		return nil, &Error{Code: CodePlaintextRefused, Err: errors.New("plaintext copy source is neither mesh nor loopback")}
	}
	client, err := j.client(src)
	if err != nil {
		return nil, err
	}
	if cur != nil {
		cur.client.CloseIdleConnections()
	}
	return &endpoint{src: src, client: client}, nil
}

func (j *copyJob) client(src transfer.SourceEndpoint) (*http.Client, error) {
	tr := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: dialTimeout}).DialContext,
		ResponseHeaderTimeout: headerTimeout,
		DisableCompression:    true,
		Proxy:                 nil,
		TLSHandshakeTimeout:   dialTimeout,
	}
	if src.TLS {
		if src.ServerName == "" {
			return nil, &Error{Code: CodeInvalidJob, Err: errors.New("TLS source without a server name")}
		}
		if j.in.opts.TLSConfig == nil {
			return nil, &Error{Code: CodeTLSFailed, Err: errors.New("no TLS configuration available")}
		}
		cfg := j.in.opts.TLSConfig(src.ServerName)
		if cfg == nil {
			return nil, &Error{Code: CodeTLSFailed, Err: errors.New("no TLS configuration available")}
		}
		cfg = cfg.Clone()
		cfg.ServerName = src.ServerName
		tr.TLSClientConfig = cfg
	}
	// A redirect would bypass the plaintext gate and forward the secret.
	return &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}, nil
}

func (j *copyJob) url(src transfer.SourceEndpoint, i int) string {
	scheme := "http"
	if src.TLS {
		scheme = "https"
	}
	u := url.URL{
		Scheme: scheme,
		Host:   net.JoinHostPort(strings.Trim(src.Host, "[]"), strconv.Itoa(src.Port)),
		Path:   "/v1/copies/" + j.spec.JobID + "/files/" + strconv.Itoa(i),
	}
	return u.String()
}

func (j *copyJob) pullFile(ctx context.Context, ep **endpoint, i int, before int64) error {
	spec := j.spec.Package.Files[i]
	rel := j.stagedRel(i)
	f, err := j.openStaged(rel)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	j.setFile(spec.RelPath, before, f.Offset())

	retry := pullRetry{lastProgress: j.in.opts.Now(), backoff: backoffStart}
	for {
		if f.Offset() > spec.Size {
			return j.discard(rel, &Error{Code: CodeSizeMismatch, Err: errors.New("staged file larger than manifest")})
		}
		if f.Offset() == spec.Size {
			return j.verify(f, rel, spec.SHA256)
		}
		start := f.Offset()
		next, err := j.endpointFor(*ep)
		if err != nil {
			return err
		}
		*ep = next
		err = j.attempt(ctx, next, i, f, rel, before)
		if err == nil {
			continue
		}
		if err := j.afterFailedAttempt(ctx, err, f, start, &retry); err != nil {
			return err
		}
	}
}

// openStaged opens (creating its directory) the resumable staged file rel.
func (j *copyJob) openStaged(rel string) (*resumable.File, error) {
	if err := j.root.MkdirAll(path.Dir(rel), 0o700); err != nil {
		return nil, &Error{Code: CodeIOFailed, Err: err}
	}
	f, err := resumable.OpenIn(j.root, rel)
	if err != nil {
		return nil, &Error{Code: CodeIOFailed, Err: err}
	}
	return f, nil
}

// pullRetry is a pull's retry state: when it last made progress and the
// next backoff.
type pullRetry struct {
	lastProgress time.Time
	backoff      time.Duration
}

// afterFailedAttempt decides on a failed attempt that started at offset
// start: a non-retryable error, or the job's cancellation, ends the pull; a
// retryable one waits out the backoff and returns nil (try again) until no
// progress was made for the retry budget (copy.source_unreachable). Progress
// resets the budget and the backoff.
func (j *copyJob) afterFailedAttempt(ctx context.Context, err error, f *resumable.File, start int64, r *pullRetry) error {
	now := j.in.opts.Now
	var re retryable
	if !errors.As(err, &re) {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if f.Offset() > start {
		r.lastProgress, r.backoff = now(), backoffStart
	}
	if now().Sub(r.lastProgress) >= j.in.opts.RetryBudget {
		return &Error{Code: CodeSourceUnreach, Err: re.err}
	}
	if err := j.in.sleep(ctx, r.backoff); err != nil {
		return err
	}
	r.backoff = min(r.backoff*2, backoffMax)
	return nil
}

// verify checks a complete staged file against the manifest hash.
func (j *copyJob) verify(f *resumable.File, rel, want string) error {
	if !strings.EqualFold(f.Sum(), want) {
		return j.discard(rel, &Error{Code: CodeHashMismatch})
	}
	if err := f.Checkpoint(); err != nil {
		return &Error{Code: CodeIOFailed, Err: err}
	}
	return nil
}

// discard removes the staged file and its checkpoint and returns err.
func (j *copyJob) discard(rel string, err error) error {
	_ = resumable.RemoveIn(j.root, rel)
	return err
}

// errBody is the storage listener's JSON error.
type errBody struct {
	Code string `json:"code"`
}

// attempt performs one request and streams its body into f. It returns nil
// when the body ended (the caller re-checks the offset), a retryable error for
// transient failures, and any other error as terminal.
func (j *copyJob) attempt(ctx context.Context, ep *endpoint, i int, f *resumable.File, rel string, before int64) error {
	size := j.spec.Package.Files[i].Size
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, j.url(ep.src, i), nil)
	if err != nil {
		return &Error{Code: CodeInvalidJob, Err: err}
	}
	req.Header.Set("Authorization", "Bearer "+j.spec.Secret)
	if f.Offset() > 0 {
		req.Header.Set("Range", "bytes="+strconv.FormatInt(f.Offset(), 10)+"-")
	}
	resp, err := ep.client.Do(req)
	if err != nil {
		return classifyTransport(err)
	}
	defer func() { _ = resp.Body.Close() }()
	// The watchdog covers the error-body read as well as the data body.
	wd := time.AfterFunc(j.in.watchdog, cancel)
	defer wd.Stop()

	switch {
	case resp.StatusCode == http.StatusOK:
		if err := j.restartFromZero(f, i, before); err != nil {
			return err
		}
	case resp.StatusCode == http.StatusPartialContent:
		if err := checkContentRange(resp, f.Offset(), size); err != nil {
			return err
		}
	default:
		serr := statusError(resp)
		if rctx.Err() != nil && ctx.Err() == nil {
			return retryable{errors.New("source stalled while answering")}
		}
		return serr
	}
	return j.streamBody(ctx, resp.Body, wd, f, rel, before, size)
}

// restartFromZero handles a 200 answer: a staged file that had bytes starts
// over at 0.
func (j *copyJob) restartFromZero(f *resumable.File, i int, before int64) error {
	if f.Offset() > 0 {
		if err := f.Reset(); err != nil {
			return &Error{Code: CodeIOFailed, Err: err}
		}
		j.setFile(j.spec.Package.Files[i].RelPath, before, 0)
	}
	return nil
}

// checkContentRange handles a 206 answer: it must continue exactly at the
// staged offset and describe the manifest size.
func checkContentRange(resp *http.Response, offset, size int64) error {
	start, end, total, ok := parseContentRange(resp.Header.Get("Content-Range"))
	if !ok || start != offset {
		return &Error{Code: CodeBadResponse, Err: errors.New("content-range does not continue at the staged offset")}
	}
	if total != size || end != size-1 {
		return &Error{Code: CodeSourceChanged, Err: errors.New("content-range does not match the manifest size")}
	}
	return nil
}

// streamBody streams the response body into f, never past the manifest
// size, re-arming the watchdog wd on every read that brings bytes. f is
// checkpointed periodically and once more when the stream ends. It returns
// nil when the body ended (the caller re-checks the offset), a retryable
// error for transient failures, and any other error as terminal.
func (j *copyJob) streamBody(ctx context.Context, body io.Reader, wd *time.Timer, f *resumable.File, rel string, before, size int64) (err error) {
	defer func() {
		if cerr := f.Checkpoint(); cerr != nil && err == nil {
			err = &Error{Code: CodeIOFailed, Err: cerr}
		}
	}()
	buf := make([]byte, 256<<10)
	sinceCheckpoint := int64(0)
	for {
		n, rerr := body.Read(buf)
		if n > 0 {
			wd.Reset(j.in.watchdog)
			if err := j.writeChunk(f, rel, buf[:n], before, size, &sinceCheckpoint); err != nil {
				return err
			}
		}
		if rerr != nil {
			return streamReadEnd(ctx, rerr, f.Offset() < size)
		}
	}
}

// writeChunk appends p to f unless that would pass the manifest size (the
// staged file is then discarded: copy.size_mismatch), records progress and
// checkpoints once sinceCheckpoint reaches checkpointEvery.
func (j *copyJob) writeChunk(f *resumable.File, rel string, p []byte, before, size int64, sinceCheckpoint *int64) error {
	n := int64(len(p))
	if f.Offset()+n > size {
		return j.discard(rel, &Error{Code: CodeSizeMismatch, Err: errors.New("source sent more bytes than the manifest size")})
	}
	if _, werr := f.Write(p); werr != nil {
		return &Error{Code: CodeIOFailed, Err: werr}
	}
	j.advance(before+f.Offset(), n)
	if *sinceCheckpoint += n; *sinceCheckpoint >= checkpointEvery {
		if cerr := f.Checkpoint(); cerr != nil {
			return &Error{Code: CodeIOFailed, Err: cerr}
		}
		*sinceCheckpoint = 0
	}
	return nil
}

// streamReadEnd classifies the read error that ended a body: EOF is the end
// (retryable when the file is still short), anything else the job's
// cancellation or a retryable drop.
func streamReadEnd(ctx context.Context, rerr error, short bool) error {
	if rerr == io.EOF {
		if short {
			return retryable{errors.New("response ended before the file was complete")}
		}
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return retryable{rerr}
}

func classifyTransport(err error) error {
	var cv *tls.CertificateVerificationError
	if errors.As(err, &cv) {
		return &Error{Code: CodeTLSFailed, Err: err}
	}
	if errors.Is(err, context.Canceled) {
		return err
	}
	return retryable{err}
}

func statusError(resp *http.Response) error {
	var b errBody
	_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&b)
	st := resp.StatusCode
	switch {
	case st == http.StatusUnauthorized || st == http.StatusForbidden:
		return &Error{Code: CodeRefused, Err: fmt.Errorf("source answered %d %s", st, b.Code)}
	case st == http.StatusGone:
		return &Error{Code: CodeGrantExpired}
	case st == http.StatusConflict, st == http.StatusRequestedRangeNotSatisfiable:
		return &Error{Code: CodeSourceChanged, Err: fmt.Errorf("source answered %d %s", st, b.Code)}
	case st == http.StatusNotFound && b.Code == "copy.grant_unknown":
		return retryable{errors.New("grant not yet known to the source")}
	case st >= 500:
		return retryable{fmt.Errorf("source answered %d %s", st, b.Code)}
	}
	return &Error{Code: CodeRefused, Err: fmt.Errorf("source answered %d %s", st, b.Code)}
}

// parseContentRange parses "bytes N-M/T".
func parseContentRange(h string) (start, end, total int64, ok bool) {
	rest, found := strings.CutPrefix(h, "bytes ")
	if !found {
		return 0, 0, 0, false
	}
	rng, tot, found := strings.Cut(rest, "/")
	if !found {
		return 0, 0, 0, false
	}
	a, b, found := strings.Cut(rng, "-")
	if !found {
		return 0, 0, 0, false
	}
	var err1, err2, err3 error
	start, err1 = strconv.ParseInt(a, 10, 64)
	end, err2 = strconv.ParseInt(b, 10, 64)
	total, err3 = strconv.ParseInt(tot, 10, 64)
	if err1 != nil || err2 != nil || err3 != nil || start < 0 || end < start {
		return 0, 0, 0, false
	}
	return start, end, total, true
}

func (j *copyJob) setFile(rel string, before, offset int64) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.progress.File = rel
	j.progress.BytesDone = before + offset
}

// advance records progress and folds a rate sample into the EWMA.
func (j *copyJob) advance(done, n int64) {
	now := j.in.opts.Now()
	j.mu.Lock()
	defer j.mu.Unlock()
	j.progress.BytesDone = done
	if j.lastTick.IsZero() {
		j.lastTick = now
	}
	j.tickDone += n
	if dt := now.Sub(j.lastTick); dt >= rateEvery {
		inst := float64(j.tickDone) / dt.Seconds()
		if j.progress.RateBps == 0 {
			j.progress.RateBps = inst
		} else {
			j.progress.RateBps = rateAlpha*inst + (1-rateAlpha)*j.progress.RateBps
		}
		j.lastTick, j.tickDone = now, 0
	}
}
