// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package serve is the storage side of the mirror: it serves the sources the
// transfer document assigns to this server on the storage listener
// (/v1/mirror/<source>/..., read keys checked in auth.go), runs prefill runs
// against a per-run internal endpoint (internal.go), takes fills from peer
// mirror servers (fills.go, over the peer clients of peer.go) and performs
// cache deletes (deletes.go). It is a transfer.Consumer.
package serve

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/clientcfg"
	"op-ai-server-agent/internal/mirror/store"
	"op-ai-server-agent/internal/sample"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// Report states.
const (
	stateRunning = "running"
	stateDone    = "done"
	stateFailed  = "failed"
)

// Error codes this package reports or answers.
const (
	codeUnauthorized       = "mirror.unauthorized"
	codeSourceUnknown      = "mirror.source_unknown"
	codeSourceForbidden    = "mirror.source_forbidden"
	codeUpstreamFailed     = "mirror.upstream_failed"
	codeIOFailed           = "mirror.io_failed"
	codePrefillToolMissing = "mirror.prefill_tool_missing"
	codeConfigInvalid      = "mirror.config_invalid"
)

// Key kinds of a MirrorKeyGrant.
const (
	kindAI      = "ai"
	kindStorage = "storage"
)

// The prefill tool keys: uv for the pypi type, apt-get for apt.
const (
	toolUV     = "uv"
	toolAptGet = "apt-get"
)

// Options configure a Service.
type Options struct {
	// Dir is the mirror store directory (mirror_dir).
	Dir string
	// AllowInternet is the local hard switch (mirror_allow_internet); the
	// effective switch is this AND the document's internet flag.
	AllowInternet bool
	// LocalMax is the local store cap (mirror_max_bytes; 0 = none).
	LocalMax int64
	// ToolUV is the absolute path of uv (mirror_tool_uv; "" = none).
	ToolUV string
	// ToolAptGet is the absolute path of apt-get (mirror_tool_apt_get; "" =
	// none). It is usable only on a Debian-family host.
	ToolAptGet string
	// DebianFamily reports whether the host is Debian-family; nil means
	// mirror.DebianFamily (its /etc/os-release).
	DebianFamily func() bool
	// Adapters implement the source types this agent serves.
	Adapters []mirror.Adapter
	// PeerTLS returns the TLS config for another mirror server's listener
	// whose certificate carries serverName (the gateway-issued leaf). Nil
	// means system roots.
	PeerTLS func(serverName string) *tls.Config
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Prefill resolves prefill runs (Task 6's prefill.Runner); nil means
	// every run fails with mirror.prefill_tool_missing.
	Prefill PrefillRunner

	// upstream replaces the upstream fetcher's transport (tests).
	upstream http.RoundTripper
}

// PrefillRunner resolves one prefill run against the internal endpoint at
// internalBase (http://127.0.0.1:<port>/r/<token>/; a source's paths are
// below <internalBase><source>/). It reports progress through progress and
// returns the run's terminal result. fetched returns a copy of what the
// endpoint served so far (mirror.FetchRecord: each GET answered 200 with
// its whole body, in request order, each once, at most 20 000 per run), for
// a resolver tool whose fetches the runner does not see itself (apt-get).
// It first waits (bounded) for the endpoint's requests in flight, so after
// the tool exits every answer it received is in.
//
// A progress result must already be within transfer.BoundPrefillResult's
// bound (prefill.Runner checks it before every call and ends the run when
// it would not be): the service takes progress as it comes, since checking
// it would encode the whole artifact list after every file. The terminal
// result is bounded by the service whatever the runner did.
//
// The paths a run reports without a holder are this server's store keys;
// the service marks them prefill (a copy stored on demand before included)
// as progress reports them, assuming each group's list only grows, and once
// more in full from the terminal result.
type PrefillRunner interface {
	Run(ctx context.Context, run transfer.MirrorPrefillRun, internalBase string, fetched func() []mirror.FetchRecord, progress func(transfer.MirrorPrefillResult)) transfer.MirrorPrefillResult
}

// Service is the storage-side mirror. It implements transfer.Consumer.
type Service struct {
	opts     Options
	log      *slog.Logger
	st       *store.Store
	cache    *mirror.Cache
	adapters map[string]mirror.Adapter
	peers    *peerClients

	// docInternet and retention are the document's settings, read by the
	// fetcher and the store without the service lock.
	docInternet atomic.Bool
	retention   atomic.Pointer[store.Retention]
	// cfg is what the listener serves; replaced whole by Apply.
	cfg atomic.Pointer[config]

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu      sync.Mutex
	closed  bool
	warned  map[string]bool // sources (name/type) already logged as not served
	prefill *results[transfer.MirrorPrefillResult]
	fills   *results[transfer.MirrorFillResult]
	deletes *results[transfer.MirrorCacheDeleteResult]
	lists   *results[transfer.MirrorCacheListResult]
}

var _ transfer.Consumer = (*Service)(nil)

// config is the served state derived from one document.
type config struct {
	sources map[string]*served
	keys    []keyGrant
	peerKey string
}

// served is one source this server serves, with its adapter handlers for
// on-demand and prefill origin.
type served struct {
	spec     transfer.MirrorSourceSpec
	src      mirror.Source
	adapter  mirror.Adapter
	onDemand http.Handler
	prefill  http.Handler
}

// New opens the store and returns the service, serving nothing until the
// first Apply.
func New(o Options) (*Service, error) {
	if o.Dir == "" {
		return nil, errors.New("mirror serve: no mirror directory")
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.DebianFamily == nil {
		o.DebianFamily = mirror.DebianFamily
	}
	adapters := map[string]mirror.Adapter{}
	for _, a := range o.Adapters {
		t := a.Type().Type
		if _, dup := adapters[t]; dup {
			return nil, fmt.Errorf("mirror serve: two adapters for type %q", t)
		}
		adapters[t] = a
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		opts:     o,
		log:      slog.Default(),
		adapters: adapters,
		peers:    newPeerClients(o.PeerTLS),
		ctx:      ctx,
		cancel:   cancel,
		warned:   map[string]bool{},
		prefill:  newResults[transfer.MirrorPrefillResult](),
		fills:    newResults[transfer.MirrorFillResult](),
		deletes:  newResults[transfer.MirrorCacheDeleteResult](),
		lists:    newResults[transfer.MirrorCacheListResult](),
	}
	s.retention.Store(&store.Retention{Mode: "keep"})
	s.cfg.Store(&config{sources: map[string]*served{}})
	st, err := store.Open(o.Dir, store.Options{Retention: s.currentRetention, LocalMax: o.LocalMax, Now: o.Now})
	if err != nil {
		cancel()
		return nil, err
	}
	s.st = st
	s.cache = mirror.NewCache(st, mirror.NewFetcher(mirror.FetcherOptions{Internet: s.effectiveInternet, Transport: o.upstream}))
	return s, nil
}

// effectiveInternet is the document's internet flag AND the local switch,
// asked before every upstream request.
func (s *Service) effectiveInternet() bool {
	return s.opts.AllowInternet && s.docInternet.Load()
}

func (s *Service) currentRetention() store.Retention { return *s.retention.Load() }

// Apply adopts a transfer document: the sources, keys, internet flag and
// retention of its storage mirror section, and the prefill runs, fills and
// cache deletes it holds. A document without that section serves nothing
// (keys that left must stop opening anything). Sources that leave stop
// being served but keep their store entries until a cache delete.
func (s *Service) Apply(doc transfer.Document) {
	var m transfer.MirrorServeSection
	if doc.Storage != nil && doc.Storage.Mirror != nil {
		m = *doc.Storage.Mirror
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.docInternet.Store(m.Internet)
	s.retention.Store(&store.Retention{Mode: m.Retention.Mode, MaxBytes: m.Retention.MaxBytes})
	s.cfg.Store(s.buildConfigLocked(m))
	s.applyPrefillLocked(m.Prefill)
	s.applyFillsLocked(m.Fills)
	s.applyDeletesLocked(m.CacheDeletes, m.CacheEntryDeletes)
	s.applyListsLocked(m.CacheLists)
}

// buildConfigLocked derives the served state from m, reusing the handlers of
// unchanged sources. Called with s.mu held.
func (s *Service) buildConfigLocked(m transfer.MirrorServeSection) *config {
	prev := s.cfg.Load()
	c := &config{sources: map[string]*served{}, peerKey: m.PeerKey, keys: parseKeys(m.Keys)}
	for _, spec := range m.Sources {
		if _, dup := c.sources[spec.Name]; dup {
			continue
		}
		if old := prev.sources[spec.Name]; old != nil && sameSpec(old.spec, spec) {
			c.sources[spec.Name] = old
			continue
		}
		a := s.adapters[spec.Type]
		if a == nil || !clientcfg.ValidSourceName(spec.Name) {
			if w := spec.Name + "/" + spec.Type; !s.warned[w] {
				s.warned[w] = true
				s.log.Warn("mirror: source not served: unsupported type or invalid name", "source", spec.Name, "type", spec.Type)
			}
			continue
		}
		src := mirror.Source{
			Name: spec.Name, Type: spec.Type,
			Config:          maps.Clone(spec.Config),
			RedirectHosts:   slices.Clone(spec.RedirectHosts),
			CredentialEnv:   spec.CredentialEnv,
			BaseURLField:    a.BaseURLField(),
			AllowUnverified: a.Type().Unverified,
		}
		c.sources[spec.Name] = &served{
			spec: spec, src: src, adapter: a,
			onDemand: a.Handler(mirror.Env{Source: src, Cache: s.cache, Origin: store.OriginOnDemand}),
			prefill:  a.Handler(mirror.Env{Source: src, Cache: s.cache, Origin: store.OriginPrefill}),
		}
	}
	return c
}

func sameSpec(a, b transfer.MirrorSourceSpec) bool {
	return a.Name == b.Name && a.Type == b.Type && a.CredentialEnv == b.CredentialEnv &&
		maps.Equal(a.Config, b.Config) && slices.Equal(a.RedirectHosts, b.RedirectHosts)
}

// Report is the mirror part of the transfer report: every prefill run, fill
// and cache delete still in the document, in document order; a terminal
// result repeats until its entry leaves the document. The prefill results
// are bounded (transfer.BoundPrefillReport) by what remains of their budget
// after the cache list results, each bounded itself, so the report fits one
// frame.
func (s *Service) Report() transfer.Report {
	s.mu.Lock()
	defer s.mu.Unlock()
	lists := s.lists.list()
	budget := max(transfer.MaxPrefillReportBytes-transfer.EncodedLen(lists), 0)
	pre, fills, dels := transfer.BoundPrefillReport(s.prefill.list(), budget), s.fills.list(), s.deletes.list()
	if len(pre) == 0 && len(fills) == 0 && len(dels) == 0 && len(lists) == 0 {
		return transfer.Report{}
	}
	return transfer.Report{Mirror: &transfer.MirrorReport{Prefill: pre, Fills: fills, CacheDeletes: dels, CacheLists: lists}}
}

// Caps reports the mirror's capabilities and store usage. Listening is left
// false: the caller sets it from the storage listener, which serves the
// handler.
func (s *Service) Caps() *sample.MirrorCaps {
	c := &sample.MirrorCaps{
		Types:          []sample.MirrorType{},
		Internet:       s.opts.AllowInternet,
		MaxBytes:       s.opts.LocalMax,
		Tools:          map[string]bool{},
		Usage:          []sample.MirrorSourceUsage{},
		UsedBytes:      s.st.TotalBytes(),
		SpaceExhausted: s.st.SpaceExhausted(),
	}
	for _, t := range slices.Sorted(maps.Keys(s.adapters)) {
		mt := s.adapters[t].Type()
		c.Types = append(c.Types, mt)
		if mt.Tool != "" {
			c.Tools[mt.Tool] = s.toolUsable(mt.Tool)
		}
	}
	for name, u := range s.st.Usage() {
		c.Usage = append(c.Usage, sample.MirrorSourceUsage{Source: name, Entries: u.Entries, Bytes: u.Bytes, PrefillBytes: u.PrefillBytes})
	}
	sort.Slice(c.Usage, func(i, j int) bool { return c.Usage[i].Source < c.Usage[j].Source })
	return c
}

// toolUsable reports whether the configured path of a prefill tool is an
// absolute path to an existing file, for apt-get on a Debian-family host.
func (s *Service) toolUsable(tool string) bool {
	switch tool {
	case toolUV:
		return regularFileAt(s.opts.ToolUV)
	case toolAptGet:
		return regularFileAt(s.opts.ToolAptGet) && s.opts.DebianFamily()
	}
	return false
}

// regularFileAt reports whether p is an absolute path to a regular file.
func regularFileAt(p string) bool {
	if p == "" || !filepath.IsAbs(p) {
		return false
	}
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}

// Close stops the prefill runs, fills and deletes, waits for them and closes
// the store. It is idempotent.
func (s *Service) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()
	s.cancel()
	s.wg.Wait()
	s.peers.closeIdle()
	return s.st.Close()
}

// goLocked runs f in the background under the service's context and wait
// group. Called with s.mu held (so Close cannot start waiting between the
// closed check and Add).
func (s *Service) goLocked(f func()) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		f()
	}()
}

// results holds the report entries of one kind, keyed by document id, in
// the order of the last document. Guarded by Service.mu.
type results[T any] struct {
	order []string
	byID  map[string]*job[T]
}

// job is one running or finished entry: its cancel ends its work when the
// entry leaves the document.
type job[T any] struct {
	cancel context.CancelFunc
	result T
}

func newResults[T any]() *results[T] { return &results[T]{byID: map[string]*job[T]{}} }

// sync adopts the document's ids: it forgets (and cancels) the entries that
// left and returns the ids not yet held, in document order.
func (r *results[T]) sync(ids []string) []string {
	want := map[string]bool{}
	var fresh []string
	r.order = r.order[:0]
	for _, id := range ids {
		if want[id] {
			continue
		}
		want[id] = true
		r.order = append(r.order, id)
		if r.byID[id] == nil {
			fresh = append(fresh, id)
		}
	}
	for id, j := range r.byID {
		if !want[id] {
			if j.cancel != nil {
				j.cancel()
			}
			delete(r.byID, id)
		}
	}
	return fresh
}

func (r *results[T]) list() []T {
	out := make([]T, 0, len(r.order))
	for _, id := range r.order {
		if j := r.byID[id]; j != nil {
			out = append(out, j.result)
		}
	}
	return out
}

// set records j's result unless j has left the document. Called with
// Service.mu held.
func (r *results[T]) set(id string, j *job[T], v T) {
	if r.byID[id] == j {
		j.result = v
	}
}

// applyPrefillLocked starts the prefill runs not yet held. Called with s.mu
// held.
func (s *Service) applyPrefillLocked(runs []transfer.MirrorPrefillRun) {
	ids := make([]string, len(runs))
	byID := map[string]transfer.MirrorPrefillRun{}
	for i, r := range runs {
		ids[i] = r.RunID
		if _, ok := byID[r.RunID]; !ok {
			byID[r.RunID] = r
		}
	}
	for _, id := range s.prefill.sync(ids) {
		run := byID[id]
		ctx, cancel := context.WithCancel(s.ctx)
		j := &job[transfer.MirrorPrefillResult]{cancel: cancel, result: prefillResult(id, stateRunning, "")}
		s.prefill.byID[id] = j
		s.goLocked(func() {
			defer cancel()
			res := s.runPrefill(ctx, j, run)
			s.mu.Lock()
			s.prefill.set(id, j, res)
			s.mu.Unlock()
		})
	}
}

func prefillResult(runID, state, code string) transfer.MirrorPrefillResult {
	return transfer.MirrorPrefillResult{
		RunID: runID, State: state, Code: code,
		Entries: []transfer.MirrorPrefillEntryResult{}, Artifacts: []transfer.MirrorArtifacts{},
	}
}

// runPrefill runs one prefill run against a fresh internal endpoint, which
// is closed when the run ends, and returns its terminal result.
func (s *Service) runPrefill(ctx context.Context, j *job[transfer.MirrorPrefillResult], run transfer.MirrorPrefillRun) transfer.MirrorPrefillResult {
	if s.opts.Prefill == nil {
		return prefillResult(run.RunID, stateFailed, codePrefillToolMissing)
	}
	ir, stop, err := s.startInternal(run.RunID, run.Sources)
	if err != nil {
		s.log.Warn("mirror: internal endpoint failed to start", "run", run.RunID, "error", err)
		return prefillResult(run.RunID, stateFailed, codeIOFailed)
	}
	defer stop()
	marked := map[string]int{} // source → paths of its holderless group marked
	res := s.opts.Prefill.Run(ctx, run, ir.base, ir.fetched, func(p transfer.MirrorPrefillResult) {
		// Within the bound by the PrefillRunner contract.
		p = clonePrefill(p, run.RunID)
		s.markReported(p.Artifacts, marked)
		p.State = stateRunning
		s.mu.Lock()
		s.prefill.set(run.RunID, j, p)
		s.mu.Unlock()
	})
	// Whatever runner resolved it, no result outgrows a report.
	res, _ = transfer.BoundPrefillResult(clonePrefill(res, run.RunID))
	s.markReported(res.Artifacts, map[string]int{})
	if res.State != stateDone && res.State != stateFailed {
		res.State = stateFailed
	}
	return res
}

// markReported marks the paths of arts held by this server (no holder) as
// prefill, skipping per source the first marked[source] paths, which an
// earlier report of the same run marked, and records the new counts.
func (s *Service) markReported(arts []transfer.MirrorArtifacts, marked map[string]int) {
	for _, g := range arts {
		if g.HolderServerID != "" {
			continue
		}
		from := marked[g.Source]
		if from > len(g.Paths) {
			from = 0 // not the list marked before: mark it whole
		}
		for _, p := range g.Paths[from:] {
			s.markPrefill(g.Source, p)
		}
		marked[g.Source] = len(g.Paths)
	}
}

// clonePrefill copies a runner's result, so the runner may keep changing its
// own slices, and stamps the run id.
func clonePrefill(p transfer.MirrorPrefillResult, runID string) transfer.MirrorPrefillResult {
	p.RunID = runID
	p.Entries = append([]transfer.MirrorPrefillEntryResult{}, p.Entries...)
	arts := make([]transfer.MirrorArtifacts, len(p.Artifacts))
	for i, a := range p.Artifacts {
		a.Paths = append([]string{}, a.Paths...)
		arts[i] = a
	}
	p.Artifacts = arts
	return p
}
