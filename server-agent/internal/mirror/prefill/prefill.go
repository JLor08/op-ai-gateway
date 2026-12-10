// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package prefill resolves mirror prefill runs against a run's internal
// endpoint (http://127.0.0.1:<port>/r/<token>/, below it /<source>/...),
// which routes each source to this server's store or to a peer holding it.
//
// A pypi entry is resolved by one `uv pip compile` against the profile's
// pypi sources on the endpoint (handed to uv in its environment, so the run
// token is not in the process's argv; a spec that is not plain name-based
// requirements is refused first, as uv would otherwise reach other hosts or
// local files); then, per pin, the project page is read
// from the pypi sources in profile order, and the first source listing
// wheels of the pinned version that pypi.WheelMatches accepts for the
// target has every such wheel downloaded in full (the endpoint verifies and
// stores it). The stored paths are reported per source and holder, the
// holder taken from each wheel answer's X-OP-Mirror-Holder.
//
// Options.Timeout bounds each uv call. Page and wheel fetches are bounded by
// the run's context and by stall limits: the response header within
// headerTimeout, then no read may wait longer than idleTimeout.
//
// Run state: a run is "failed" when it was cancelled (without a code; the
// entry in progress is not reported), when it has entries and every one
// failed (its code is then the first entry's code), or when its artifacts
// outgrow transfer.MaxPrefillArtifactBytes (mirror.prefill_too_large: it
// stops after that entry and reports no paths); otherwise it is "done",
// with the failures in the entry results.
package prefill

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/pypi"
	"op-ai-server-agent/internal/transfer"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Run and entry states.
const (
	stateRunning = "running"
	stateDone    = "done"
	stateFailed  = "failed"
	entryOK      = "ok"
)

// Entry error codes.
const (
	codeNoWheel         = "mirror.prefill_no_wheel"
	codeResolveFailed   = "mirror.prefill_resolve_failed"
	codeToolMissing     = "mirror.prefill_tool_missing"
	codeTypeUnsupported = "mirror.prefill_type_unsupported"
	codeUpstreamFailed  = "mirror.upstream_failed"
)

// messages are the fixed English entry messages per code.
var messages = map[string]string{
	codeNoWheel:         "no wheel for this platform",
	codeResolveFailed:   "the resolver failed",
	codeToolMissing:     "the resolver tool is not available",
	codeTypeUnsupported: "prefill does not support this source type",
	codeUpstreamFailed:  "a file could not be fetched",
}

const (
	typePyPI = "pypi"
	// defaultTimeout bounds one uv call.
	defaultTimeout = 30 * time.Minute
	// headerTimeout bounds the wait for an endpoint answer's header.
	headerTimeout = 120 * time.Second
	// idleTimeout ends a fetch that receives nothing for this long, as the
	// core fetcher does.
	idleTimeout = 2 * time.Minute
	// pageAccept is the pypi adapter's own Accept; the endpoint serves the
	// stored form either way, and both forms are read.
	pageAccept = "application/vnd.pypi.simple.v1+json, text/html;q=0.1"
	// maxPageBytes caps a project page read.
	maxPageBytes = 64 << 20
	// stderrLogBytes is how much of a failed resolver's stderr is logged.
	stderrLogBytes = 512
	maxRedirects   = 5
)

// Options configure a Runner.
type Options struct {
	// UV is the absolute path of uv (mirror_tool_uv); "" means pypi entries
	// fail with mirror.prefill_tool_missing.
	UV string
	// Run runs the resolver with exactly env and stdin and returns its
	// stdout and stderr; nil means os/exec. Tests replace it.
	Run func(ctx context.Context, name string, args, env []string, stdin []byte) (stdout, stderr []byte, err error)
	// HTTP fetches from the internal endpoint; nil means a client that
	// never uses a proxy, waits at most headerTimeout for a header and
	// follows redirects only on the endpoint's host.
	HTTP *http.Client
	// Timeout bounds one uv call; 0 means 30m.
	Timeout time.Duration
}

// Runner resolves prefill runs. It satisfies serve.PrefillRunner.
type Runner struct {
	opts Options
	log  *slog.Logger
	idle time.Duration // idleTimeout; tests shorten it
}

// New returns a Runner with o's defaults filled in.
func New(o Options) *Runner {
	if o.Run == nil {
		o.Run = execRun
	}
	if o.HTTP == nil {
		o.HTTP = defaultClient()
	}
	if o.Timeout <= 0 {
		o.Timeout = defaultTimeout
	}
	return &Runner{opts: o, log: slog.Default(), idle: idleTimeout}
}

func defaultClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.ResponseHeaderTimeout = headerTimeout
	return &http.Client{
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects || req.URL.Scheme != via[0].URL.Scheme || req.URL.Host != via[0].URL.Host {
				return errors.New("prefill: redirect refused")
			}
			return nil
		},
	}
}

// Run resolves run against the internal endpoint at internalBase, entry by
// entry in document order, calling progress with a "running" result after
// each entry, and returns the terminal result.
func (r *Runner) Run(ctx context.Context, run transfer.MirrorPrefillRun, internalBase string, progress func(transfer.MirrorPrefillResult)) transfer.MirrorPrefillResult {
	res := transfer.MirrorPrefillResult{
		RunID: run.RunID, State: stateRunning,
		Entries: []transfer.MirrorPrefillEntryResult{}, Artifacts: []transfer.MirrorArtifacts{},
	}
	arts := &artifacts{seen: map[string]bool{}, groups: map[string]int{}}
	py := sync.OnceValue(func() *pypiRun { return r.newPyPIRun(run, internalBase) }) // built on the first pypi entry
	for _, e := range run.Entries {
		if ctx.Err() != nil {
			break
		}
		code := r.runEntry(ctx, e, py, arts)
		if ctx.Err() != nil {
			// Cancelled during the entry: it did not finish, so it gets no
			// result (its failures would only be the cancellation's).
			break
		}
		res.Entries = append(res.Entries, entryResult(e.Index, code))
		res.Artifacts = arts.list()
		if bounded, cut := transfer.BoundPrefillResult(res); cut {
			// Over the report's artifact bound: the run cannot be
			// reported whole, so it ends here.
			r.log.Warn("mirror: prefill run stored more artifacts than a report can carry", "run", run.RunID)
			return bounded
		}
		if progress != nil {
			p := res
			p.Entries = slices.Clone(res.Entries)
			progress(p)
		}
	}
	return finishRun(ctx, res)
}

// runEntry resolves one entry and returns its error code ("" = ok). py
// builds the run's pypi state on its first call.
func (r *Runner) runEntry(ctx context.Context, e transfer.MirrorPrefillEntry, py func() *pypiRun, arts *artifacts) string {
	if e.Type == typePyPI {
		return r.pypiEntry(ctx, py(), e, arts)
	}
	return codeTypeUnsupported
}

// finishRun sets the terminal state of res: failed when the run was
// cancelled or every entry failed (with the first entry's code), else done.
func finishRun(ctx context.Context, res transfer.MirrorPrefillResult) transfer.MirrorPrefillResult {
	res.State = stateDone
	allFailed := len(res.Entries) > 0
	for _, e := range res.Entries {
		allFailed = allFailed && e.State == stateFailed
	}
	switch {
	case ctx.Err() != nil:
		res.State = stateFailed
	case allFailed:
		res.State, res.Code = stateFailed, res.Entries[0].Code
	}
	return res
}

func entryResult(index int, code string) transfer.MirrorPrefillEntryResult {
	if code == "" {
		return transfer.MirrorPrefillEntryResult{Index: index, State: entryOK}
	}
	return transfer.MirrorPrefillEntryResult{Index: index, State: stateFailed, Code: code, Message: messages[code]}
}

// pypiRun is what every pypi entry of a run shares.
type pypiRun struct {
	runID   string
	base    *url.URL // the internal endpoint base, ending in /
	sources []string // the pypi sources in profile order
	primary string
	target  pypi.Target
	triple  string
	python  string
	// invalid says why the run's pypi entries cannot resolve ("" = they can).
	invalid string
}

func (r *Runner) newPyPIRun(run transfer.MirrorPrefillRun, internalBase string) *pypiRun {
	p := &pypiRun{runID: run.RunID}
	base, err := url.Parse(internalBase)
	if err != nil || !strings.HasSuffix(base.Path, "/") {
		p.invalid = "the internal endpoint URL is not usable"
		return p
	}
	p.base = base
	for _, s := range run.Sources {
		if s.Type != typePyPI || slices.Contains(p.sources, s.Name) {
			continue
		}
		p.sources = append(p.sources, s.Name)
		if s.Primary && p.primary == "" {
			p.primary = s.Name
		}
	}
	if len(p.sources) == 0 {
		p.invalid = "the profile has no pypi source"
		return p
	}
	if p.primary == "" {
		p.primary = p.sources[0]
	}
	p.target, p.triple, err = pypi.ParseTarget(run.Target)
	if err != nil {
		p.invalid = err.Error()
		return p
	}
	p.python = "3." + strconv.Itoa(p.target.PyMinor)
	return p
}

// simpleURL is the index URL of a source on the endpoint.
func (p *pypiRun) simpleURL(source string) string { return p.base.String() + source + "/simple/" }

// pypiEntry resolves one pypi entry and fetches its wheels, returning its
// error code ("" = ok). Wheels fetched before a failure stay reported.
func (r *Runner) pypiEntry(ctx context.Context, p *pypiRun, e transfer.MirrorPrefillEntry, arts *artifacts) string {
	if r.opts.UV == "" {
		r.log.Warn("mirror: prefill needs uv, which is not configured", "run", p.runID, "entry", e.Index)
		return codeToolMissing
	}
	if p.invalid != "" {
		r.log.Warn("mirror: prefill entry cannot be resolved", "run", p.runID, "entry", e.Index, "reason", p.invalid)
		return codeResolveFailed
	}
	if line, reason := checkSpec(e.Spec); reason != "" {
		r.log.Warn("mirror: prefill spec refused", "run", p.runID, "entry", e.Index, "line", line, "reason", reason)
		return codeResolveFailed
	}
	pins, code := r.compile(ctx, p, e)
	if code != "" {
		return code
	}
	if len(pins) == 0 && hasRequirements(e.Spec) {
		r.log.Warn("mirror: prefill resolver returned no pins", "run", p.runID, "entry", e.Index)
	}
	first := ""
	for _, pn := range pins {
		if ctx.Err() != nil {
			return ""
		}
		if c := r.fetchPin(ctx, p, pn, arts); c != "" && first == "" {
			first = c
		}
	}
	return first
}

// compile runs uv for an entry, bounded by Options.Timeout, and returns the
// pinned list.
func (r *Runner) compile(ctx context.Context, p *pypiRun, e transfer.MirrorPrefillEntry) ([]pin, string) {
	uvCtx, cancel := context.WithTimeout(ctx, r.opts.Timeout)
	defer cancel()
	home, err := os.MkdirTemp("", "op-mirror-uv-")
	if err != nil {
		r.log.Warn("mirror: prefill could not create the resolver's home", "run", p.runID, "error", err)
		return nil, codeResolveFailed
	}
	defer func() { _ = os.RemoveAll(home) }()
	var extra []string
	for _, s := range p.sources {
		if s != p.primary {
			extra = append(extra, p.simpleURL(s))
		}
	}
	args := compileArgs(p.triple, p.python)
	r.log.Debug("mirror: prefill resolving", "run", p.runID, "entry", e.Index, "spec", e.Spec)
	out, stderr, err := r.opts.Run(uvCtx, r.opts.UV, args, uvEnv(home, p.simpleURL(p.primary), extra), []byte(e.Spec))
	if err != nil {
		switch {
		case ctx.Err() != nil:
			// The run was cancelled: no resolver failure to report.
			r.log.Debug("mirror: prefill resolver stopped, the run was cancelled", "run", p.runID, "entry", e.Index)
			return nil, codeResolveFailed
		case toolNotFound(err):
			r.log.Warn("mirror: prefill tool uv not found", "run", p.runID, "entry", e.Index)
			return nil, codeToolMissing
		case ctx.Err() == nil && errors.Is(uvCtx.Err(), context.DeadlineExceeded):
			r.log.Warn("mirror: prefill resolver timed out", "run", p.runID, "entry", e.Index, "timeout", r.opts.Timeout)
		default:
			r.log.Warn("mirror: prefill resolver failed", "run", p.runID, "entry", e.Index, "error", redact(err.Error()))
		}
		if len(stderr) > stderrLogBytes {
			stderr = stderr[:stderrLogBytes]
		}
		r.log.Debug("mirror: prefill resolver stderr", "run", p.runID, "entry", e.Index, "stderr", redact(string(stderr)))
		return nil, codeResolveFailed
	}
	return parsePins(out), ""
}

// errPageNotFound: a source's endpoint answered 404 for a project page.
var errPageNotFound = errors.New("prefill: project page not found")

// wheelFile is one wheel link of a project page.
type wheelFile struct {
	url      *url.URL // absolute, without fragment
	path     string   // decoded, below /<source>/ (the store key)
	filename string
}

// fetchPin fetches the matching wheels of one pin from the first pypi
// source that lists any, returning the pin's error code ("" = ok).
func (r *Runner) fetchPin(ctx context.Context, p *pypiRun, pn pin, arts *artifacts) string {
	pageFailed := false
	for _, src := range p.sources {
		files, err := r.page(ctx, p, src, pn.name)
		if ctx.Err() != nil {
			return ""
		}
		if err != nil {
			if !errors.Is(err, errPageNotFound) {
				pageFailed = true
				r.log.Debug("mirror: prefill page fetch failed", "run", p.runID, "source", src, "project", pn.name, "error", redact(err.Error()))
			}
			continue
		}
		match := matchingWheels(files, p.target, pn)
		if len(match) == 0 {
			continue
		}
		code, ok := r.fetchWheels(ctx, p, src, match, arts)
		if !ok {
			return "" // cancelled
		}
		return code
	}
	if pageFailed {
		return codeUpstreamFailed
	}
	r.log.Debug("mirror: prefill found no wheel", "run", p.runID, "project", pn.name, "version", pn.version)
	return codeNoWheel
}

// matchingWheels selects the wheels of files that are builds of pn and fit
// target.
func matchingWheels(files []wheelFile, target pypi.Target, pn pin) []wheelFile {
	var match []wheelFile
	for _, f := range files {
		if wheelOf(f.filename, pn) && pypi.WheelMatches(f.filename, target) {
			match = append(match, f)
		}
	}
	return match
}

// fetchWheels downloads the wheels of match from src and returns the pin's
// error code ("" = ok). ok is false when ctx ended, which leaves no code.
func (r *Runner) fetchWheels(ctx context.Context, p *pypiRun, src string, match []wheelFile, arts *artifacts) (code string, ok bool) {
	for _, f := range match {
		holder, err := r.fetchFile(ctx, f.url)
		if ctx.Err() != nil {
			return "", false
		}
		if err != nil {
			r.log.Debug("mirror: prefill wheel fetch failed", "run", p.runID, "source", src, "file", f.filename, "url", redact(f.url.String()), "error", redact(err.Error()))
			code = codeUpstreamFailed
			continue
		}
		arts.add(src, holder, f.path)
	}
	return code, true
}

// page reads a project's page from a source and returns its wheel links.
func (r *Runner) page(ctx context.Context, p *pypiRun, source, project string) ([]wheelFile, error) {
	pageURL, err := url.Parse(p.simpleURL(source) + normalizeProject(project) + "/")
	if err != nil {
		return nil, err
	}
	resp, body, done, err := r.get(ctx, pageURL.String(), pageAccept)
	if err != nil {
		return nil, err // names the URL; logged redacted
	}
	defer done()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, errPageNotFound
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return nil, fmt.Errorf("prefill: project page %s answered %d", redact(pageURL.String()), resp.StatusCode)
	}
	page, err := io.ReadAll(io.LimitReader(body, maxPageBytes+1))
	if err != nil {
		return nil, body.err(err)
	}
	if len(page) > maxPageBytes {
		return nil, errors.New("prefill: project page too large")
	}
	// Links resolve against the final page URL; the source's paths are
	// below <base><source>/.
	if resp.Request != nil && resp.Request.URL != nil {
		pageURL = resp.Request.URL
	}
	return p.wheelLinks(page, resp.Header.Get("Content-Type"), pageURL, source), nil
}

// wheelLinks lists the file links of a project page that are files of source
// on the endpoint. Links resolve against pageURL.
func (p *pypiRun) wheelLinks(page []byte, ctype string, pageURL *url.URL, source string) []wheelFile {
	prefix := p.base.EscapedPath() + source + "/"
	var files []wheelFile
	for _, href := range pypi.FileLinks(page, ctype) {
		ref, err := url.Parse(href)
		if err != nil {
			continue
		}
		u := pageURL.ResolveReference(ref)
		u.Fragment, u.RawFragment = "", ""
		rest, ok := strings.CutPrefix(u.EscapedPath(), prefix)
		if !ok || u.Scheme != p.base.Scheme || u.Host != p.base.Host {
			continue // not a file of this source on the endpoint
		}
		decoded, err := url.PathUnescape(rest)
		if err != nil || decoded == "" {
			continue
		}
		files = append(files, wheelFile{url: u, path: decoded, filename: decoded[strings.LastIndex(decoded, "/")+1:]})
	}
	return files
}

// fetchFile downloads u in full and discards the body, so the endpoint
// commits it to a store, and returns the answer's holder.
func (r *Runner) fetchFile(ctx context.Context, u *url.URL) (string, error) {
	resp, body, done, err := r.get(ctx, u.String(), "")
	if err != nil {
		return "", err
	}
	defer done()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return "", fmt.Errorf("prefill: file answered %d", resp.StatusCode)
	}
	if _, err := io.Copy(io.Discard, body); err != nil {
		return "", body.err(err)
	}
	return resp.Header.Get(mirror.HeaderHolder), nil
}

// errStalled: an endpoint answer sent nothing for the idle timeout.
var errStalled = errors.New("prefill: the endpoint sent nothing within the idle timeout")

// get sends a GET bounded by ctx and by r.idle: it is cancelled when no
// header or body byte arrives for that long. The caller reads the body
// through the returned reader and calls done when finished.
func (r *Runner) get(ctx context.Context, u, accept string) (*http.Response, *idleBody, func(), error) {
	gctx, cancel := context.WithCancelCause(ctx)
	b := &idleBody{ctx: gctx, idle: r.idle}
	b.timer = time.AfterFunc(r.idle, func() { cancel(errStalled) })
	stop := func() {
		b.timer.Stop()
		cancel(nil)
	}
	req, err := http.NewRequestWithContext(gctx, http.MethodGet, u, nil)
	if err != nil {
		stop()
		return nil, nil, nil, err
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := r.opts.HTTP.Do(req)
	if err != nil {
		err = b.err(err)
		stop()
		return nil, nil, nil, err
	}
	b.timer.Reset(r.idle)
	b.body = resp.Body
	return resp, b, func() { _ = resp.Body.Close(); stop() }, nil
}

// idleBody reads an answer's body, re-arming the idle timer on every read
// that returns bytes.
type idleBody struct {
	ctx   context.Context
	idle  time.Duration
	timer *time.Timer
	body  io.Reader
}

func (b *idleBody) Read(p []byte) (int, error) {
	n, err := b.body.Read(p)
	if n > 0 {
		b.timer.Reset(b.idle)
	}
	return n, err
}

// err names a stall as such; any other error (a cancelled run included) is
// returned as is.
func (b *idleBody) err(err error) error {
	if errors.Is(context.Cause(b.ctx), errStalled) {
		return errStalled
	}
	return err
}

// wheelOf reports whether filename is a wheel of pn's project and version.
func wheelOf(filename string, pn pin) bool {
	stem, ok := strings.CutSuffix(filename, ".whl")
	if !ok {
		return false
	}
	parts := strings.Split(stem, "-")
	if len(parts) != 5 && len(parts) != 6 {
		return false
	}
	return normalizeProject(parts[0]) == normalizeProject(pn.name) && canonicalVersion(parts[1]) == canonicalVersion(pn.version)
}

var separatorsRe = regexp.MustCompile(`[-_.]+`)

// normalizeProject is the PEP 503 normalized project name.
func normalizeProject(name string) string {
	return strings.ToLower(separatorsRe.ReplaceAllString(name, "-"))
}

// tokenRe matches the secret part of an internal endpoint URL.
var tokenRe = regexp.MustCompile(`/r/[^/\s"']+/`)

// redact removes the run token of internal endpoint URLs from s.
func redact(s string) string { return tokenRe.ReplaceAllString(s, "/r/<redacted>/") }

// artifacts collects the stored paths per (source, holder) in first-seen
// order, each path once.
type artifacts struct {
	seen   map[string]bool // source \x00 path
	groups map[string]int  // source \x00 holder → index in out
	out    []transfer.MirrorArtifacts
}

func (a *artifacts) add(source, holder, path string) {
	if a.seen[source+"\x00"+path] {
		return
	}
	a.seen[source+"\x00"+path] = true
	k := source + "\x00" + holder
	i, ok := a.groups[k]
	if !ok {
		i = len(a.out)
		a.groups[k] = i
		a.out = append(a.out, transfer.MirrorArtifacts{Source: source, HolderServerID: holder, Paths: []string{}})
	}
	a.out[i].Paths = append(a.out[i].Paths, path)
}

// list returns a copy of the groups.
func (a *artifacts) list() []transfer.MirrorArtifacts {
	out := make([]transfer.MirrorArtifacts, len(a.out))
	for i, g := range a.out {
		g.Paths = slices.Clone(g.Paths)
		out[i] = g
	}
	return out
}
