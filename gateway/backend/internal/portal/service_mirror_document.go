// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
)

// The mirror sections of the transfer document: storage.mirror for a storage
// server that serves sources, and the top-level mirror for an AI server's
// forwarder. Both are derived from the persisted desired state on every
// derivation, so the document's ETag covers them like every other section.

// mirrorLoopbackHost is the dial host of an AI server's own plaintext storage
// listener when no LAN or mesh path to it can be derived (mirrorEndpointPath).
const mirrorLoopbackHost = "127.0.0.1"

// mirrorDocInputs is what one derivation of the mirror sections reads: the
// mirror's desired state, every server by id, and the decoded config of each
// servable source. A source whose stored config cannot be decoded is not
// servable: no storage section serves it and no client routes it to a
// server (that server would answer mirror.source_unknown, which a forwarder
// does not fail over on), so its routes keep an empty endpoint list.
type mirrorDocInputs struct {
	st      mirrorState
	servers map[string]routing.AIServer
	configs map[string]map[string]string // by source id
	// runs are the active prefill runs and deletes the unfinished cache
	// deletes, both oldest first.
	runs    []routing.MirrorPrefillRun
	deletes []routing.MirrorCacheDelete
}

// agentHas reports whether the agent of serverID declared feature (false
// while its declaration is not known).
func (s *Service) agentHas(serverID, feature string) bool {
	return s.agentFeatures != nil && s.agentFeatures.Has(serverID, feature)
}

// agentLacks reports whether the agent of serverID is known NOT to declare
// feature. A server whose declaration is not known yet (a gateway restart,
// before its first sample) does not lack it, so a restart does not drop it
// from other servers' documents until it reports.
func (s *Service) agentLacks(serverID, feature string) bool {
	return s.agentFeatures != nil && s.agentFeatures.Known(serverID) && !s.agentFeatures.Has(serverID, feature)
}

// addMirrorSections derives doc's mirror sections for srv (found: the server
// row exists). storage.mirror needs the storage section (the storage role),
// a mirror_serve declaration and at least one served source; the client
// mirror section needs the ai role, a mirror_client declaration and an
// assigned profile. Nothing is read when neither can apply. A store error or
// a key that cannot be opened is returned: a document derived without them
// would drop keys or routes the agent is serving with.
func (s *Service) addMirrorSections(ctx context.Context, doc *AgentTransferDocumentDTO, srv routing.AIServer, found bool) error {
	if !found {
		return nil
	}
	serve := doc.Storage != nil && s.mirrorServeCarried(srv)
	client := srv.HasRole(routing.ServerRoleAI) && s.agentHas(srv.ID, AgentFeatureMirrorClient)
	if !serve && !client {
		return nil
	}
	in, err := s.loadMirrorDocInputs(ctx)
	if err != nil {
		return err
	}
	if serve {
		if doc.Storage.Mirror, err = s.mirrorServeSection(ctx, srv, in); err != nil {
			return err
		}
	}
	if client {
		if doc.Mirror, err = s.mirrorClientSection(ctx, srv, in); err != nil {
			return err
		}
	}
	return nil
}

// mirrorServeCarried reports whether srv's document carries a
// storage.mirror section: the storage role and a declared mirror_serve
// (false while the declaration is not known, so an unknown agent is never
// handed one). This is the document's own gate only; the aging of work
// uses mirrorWorkAges.
func (s *Service) mirrorServeCarried(srv routing.AIServer) bool {
	return srv.HasRole(routing.ServerRoleStorage) && s.agentHas(srv.ID, AgentFeatureMirrorServe)
}

// mirrorWorkAges reports whether srv's mirror work counts as delivered for
// aging (stampMirrorDelivery): the storage role and mirror_serve not known
// to be lacking -- the rule fill targets (mirrorServers) and the
// cache-delete refusal use (ruling R-T13g). Unlike mirrorServeCarried, an
// unknown declaration counts as carried here: the feature registry is in
// memory only, so after a gateway restart an offline agent's declaration
// stays unknown, and its work must still age out instead of blocking its
// profile for good.
func (s *Service) mirrorWorkAges(srv routing.AIServer) bool {
	return srv.HasRole(routing.ServerRoleStorage) && !s.agentLacks(srv.ID, AgentFeatureMirrorServe)
}

func (s *Service) loadMirrorDocInputs(ctx context.Context) (mirrorDocInputs, error) {
	in, err := s.loadMirrorDocBase(ctx)
	if err != nil {
		return mirrorDocInputs{}, err
	}
	if in.runs, err = s.routes.ActiveMirrorPrefillRuns(ctx); err != nil {
		return mirrorDocInputs{}, err
	}
	if in.deletes, err = s.routes.ActiveMirrorCacheDeletes(ctx); err != nil {
		return mirrorDocInputs{}, err
	}
	return in, nil
}

// loadMirrorDocBase reads the inputs without the active work (runs and
// deletes), for a caller that has read that itself.
func (s *Service) loadMirrorDocBase(ctx context.Context) (mirrorDocInputs, error) {
	list, err := s.routes.AIServers(ctx)
	if err != nil {
		return mirrorDocInputs{}, err
	}
	return s.loadMirrorDocBaseFor(ctx, list)
}

// loadMirrorDocBaseFor is loadMirrorDocBase over a server list the caller
// already read.
func (s *Service) loadMirrorDocBaseFor(ctx context.Context, list []routing.AIServer) (mirrorDocInputs, error) {
	st, err := s.loadMirrorState(ctx)
	if err != nil {
		return mirrorDocInputs{}, err
	}
	servers := make(map[string]routing.AIServer, len(list))
	for _, srv := range list {
		servers[srv.ID] = srv
	}
	configs := make(map[string]map[string]string, len(st.sources))
	unreadable := map[string]error{}
	for _, src := range st.sources {
		cfg, err := decodeMirrorSourceConfig(src)
		if err != nil {
			// The service writes only validated config: an unreadable row
			// is left out rather than served with a config it never had.
			unreadable[src.ID] = err
			continue
		}
		configs[src.ID] = cfg
	}
	s.logUnreadableMirrorConfigs(st.sources, unreadable)
	return mirrorDocInputs{st: st, servers: servers, configs: configs}, nil
}

// logUnreadableMirrorConfigs logs each source whose stored config cannot be
// decoded once, and again only after that config changed: the inputs are
// loaded on every derivation and push, so a corrupt row would otherwise
// repeat on every agent poll. A source that decodes again, or is gone, is
// forgotten, so a later corruption is logged anew.
func (s *Service) logUnreadableMirrorConfigs(sources []routing.MirrorSource, unreadable map[string]error) {
	s.mirror.mu.Lock()
	defer s.mirror.mu.Unlock()
	if len(unreadable) == 0 && len(s.mirror.badConfig) == 0 {
		return
	}
	next := make(map[string][sha256.Size]byte, len(unreadable))
	for _, src := range sources {
		err, bad := unreadable[src.ID]
		if !bad {
			continue
		}
		sum := sha256.Sum256([]byte(src.ConfigJSON))
		if prev, seen := s.mirror.badConfig[src.ID]; !seen || prev != sum {
			slog.Error("mirror: source config unreadable; source left out of the documents", "source_id", src.ID, "err", err)
		}
		next[src.ID] = sum
	}
	s.mirror.badConfig = next
}

// mirrorServeSection derives a storage server's storage.mirror section: nil
// while it serves no source and has no prefill run, fill or cache delete to
// perform (a delete can outlive the last served source). Sources come in
// priority order. Keys holds one grant per identity whose scope meets the
// served sources (ruling R-T5c): an
// ai identity (its server holds the ai role and has a profile) opens its
// profile's sources that this server serves, and every OTHER server's storage
// identity opens all of them. Only a key's SHA-256 travels, recomputed here
// from the opened key; the server's own storage key is its peer key. The
// work arrays come from addMirrorWork.
func (s *Service) mirrorServeSection(ctx context.Context, srv routing.AIServer, in mirrorDocInputs) (*AgentMirrorServeSectionDTO, error) {
	serverID := srv.ID
	sec := &AgentMirrorServeSectionDTO{
		Retention: AgentMirrorRetentionDTO{Mode: routing.MirrorRetentionKeep},
		Sources:   []AgentMirrorSourceSpecDTO{}, Keys: []AgentMirrorKeyGrantDTO{},
		Prefill: []AgentMirrorPrefillRunDTO{}, Fills: []AgentMirrorFillDTO{}, CacheDeletes: []AgentMirrorCacheDeleteDTO{},
		CacheEntryDeletes: []AgentMirrorCacheEntryDeleteDTO{},
		CacheLists:        s.pendingMirrorCacheLists(serverID),
	}
	set, ok := in.st.settingsOf(serverID)
	if ok {
		sec.Internet, sec.Retention = set.Internet, AgentMirrorRetentionDTO{Mode: set.Retention, MaxBytes: set.MaxBytes}
	}
	served, specs := mirrorServedSources(in, set)
	sec.Sources = append(sec.Sources, specs...)
	if err := s.addMirrorWork(ctx, sec, srv, in); err != nil {
		return nil, err
	}
	if len(served) == 0 && len(sec.Prefill) == 0 && len(sec.Fills) == 0 && mirrorDeleteCount(sec) == 0 && len(sec.CacheLists) == 0 {
		return nil, nil
	}
	for _, id := range in.st.identities {
		if err := s.addMirrorKey(sec, in, id, serverID, served); err != nil {
			return nil, err
		}
	}
	return sec, nil
}

// mirrorServedSources returns the sources a server serves (those of its
// settings that exist and have a readable config) and their specs, in
// priority order.
func mirrorServedSources(in mirrorDocInputs, set routing.StorageMirrorSettings) ([]routing.MirrorSource, []AgentMirrorSourceSpecDTO) {
	served := make([]routing.MirrorSource, 0, len(set.Sources))
	specs := make([]AgentMirrorSourceSpecDTO, 0, len(set.Sources))
	for _, ss := range set.Sources {
		src, ok := in.st.byID[ss.SourceID]
		cfg, servable := in.configs[ss.SourceID]
		if !ok || !servable {
			continue
		}
		served = append(served, src)
		specs = append(specs, AgentMirrorSourceSpecDTO{
			Name: src.Name, Type: src.Type, Config: cfg,
			RedirectHosts: append([]string{}, src.RedirectHosts...), CredentialEnv: ss.CredentialEnv,
		})
	}
	return served, specs
}

// addMirrorKey adds the grant of identity id to sec: the server's own storage
// identity is its peer key; any other identity whose scope meets the served
// sources gets a key grant.
func (s *Service) addMirrorKey(sec *AgentMirrorServeSectionDTO, in mirrorDocInputs, id routing.MirrorIdentity, serverID string, served []routing.MirrorSource) error {
	if id.ServerID == serverID && id.Kind == routing.MirrorIdentityStorage {
		key, err := s.openMirrorKey(id)
		if err != nil {
			return err
		}
		sec.PeerKey = key
		return nil
	}
	scope := in.keyScope(id, serverID, served)
	if len(scope) == 0 {
		return nil
	}
	key, err := s.openMirrorKey(id)
	if err != nil || key == "" {
		return err
	}
	sum := sha256.Sum256([]byte(key))
	sec.Keys = append(sec.Keys, AgentMirrorKeyGrantDTO{
		KeySHA256: hex.EncodeToString(sum[:]), Kind: id.Kind, ServerID: id.ServerID, Sources: scope,
	})
	return nil
}

// Bounds of the work arrays of one storage.mirror section. The counts are
// the agent report's bounds (the gateway drops an over-bound mirror part
// whole, so a document must never hand out more than a report may carry).
// The encoded work of one document must also leave the document inside one
// agent frame (1 MiB): mirrorDocWorkBytes is shared by the three arrays.
const (
	maxMirrorDocPrefill = 64
	maxMirrorDocFills   = 256
	maxMirrorDocDeletes = 64
	mirrorDocWorkBytes  = 640 << 10
)

// mirrorWorkBudget counts the encoded bytes left for a section's work. The
// first item always fits, so an oversized one cannot stall the queue (the
// prefill list and run path bounds keep every item well below the budget).
type mirrorWorkBudget struct {
	left  int
	taken bool
}

func (b *mirrorWorkBudget) fits(v any) bool {
	raw, err := json.Marshal(v)
	if err != nil || (b.taken && len(raw) > b.left) {
		return false
	}
	b.left -= len(raw)
	b.taken = true
	return true
}

// addMirrorWork fills a section's prefill runs (the queued and resolving
// runs srv resolves), fills (srv's open fills of filling runs) and cache
// deletes (srv's unfinished ones). Each array is taken up to its count bound
// and while the shared byte budget lasts, in two passes: first the work a
// document already carried (its ProgressAt is set: a resolving run, a
// stamped queued run, fill or delete -- stampMirrorDelivery), then the rest,
// each oldest first. Delivered work thus never loses its place to newer work
// (the agent would cancel it). The first item that does not fit ends that
// array, and the rest waits for a later document (each terminal report
// frees room and publishes the document again).
func (s *Service) addMirrorWork(ctx context.Context, sec *AgentMirrorServeSectionDTO, srv routing.AIServer, in mirrorDocInputs) error {
	w := &mirrorWorkBuilder{
		s: s, ctx: ctx, sec: sec, srv: srv, in: in,
		budget: mirrorWorkBudget{left: mirrorDocWorkBytes},
		eps:    map[string]*AgentMirrorEndpointDTO{},
	}
	for _, delivered := range []bool{true, false} {
		if err := w.addPrefill(delivered); err != nil {
			return err
		}
		if err := w.addFills(delivered); err != nil {
			return err
		}
		w.addDeletes(delivered)
	}
	return nil
}

// mirrorWorkBuilder carries addMirrorWork's state across its passes: the
// shared byte budget, the endpoints resolved so far (by "from\x00to") and
// which arrays ended because an item did not fit.
type mirrorWorkBuilder struct {
	s       *Service
	ctx     context.Context
	sec     *AgentMirrorServeSectionDTO
	srv     routing.AIServer
	in      mirrorDocInputs
	budget  mirrorWorkBudget
	serving map[string][]mirrorServing // built on the first prefill run
	eps     map[string]*AgentMirrorEndpointDTO

	prefillFull, fillsFull, deletesFull bool
}

// endpoint is the (memoized) descriptor of how to reach to from from.
func (w *mirrorWorkBuilder) endpoint(from, to routing.AIServer) (*AgentMirrorEndpointDTO, error) {
	k := from.ID + "\x00" + to.ID
	if ep, ok := w.eps[k]; ok {
		return ep, nil
	}
	ep, err := w.s.mirrorEndpoint(w.ctx, from, to)
	if err != nil {
		return nil, err
	}
	w.eps[k] = ep
	return ep, nil
}

// prefillDue reports whether run is a queued or resolving run of the
// section's server in the given delivery pass.
func (w *mirrorWorkBuilder) prefillDue(run routing.MirrorPrefillRun, delivered bool) bool {
	return run.ResolverServerID == w.srv.ID &&
		(run.State == routing.MirrorPrefillQueued || run.State == routing.MirrorPrefillResolving) &&
		(run.ProgressAt != nil) == delivered
}

// addPrefill appends the prefill runs of one delivery pass.
func (w *mirrorWorkBuilder) addPrefill(delivered bool) error {
	for _, run := range w.in.runs {
		if w.prefillFull || len(w.sec.Prefill) >= maxMirrorDocPrefill {
			return nil
		}
		if !w.prefillDue(run, delivered) {
			continue
		}
		prof, ok := w.in.st.profile(run.ProfileID)
		if !ok {
			continue
		}
		if w.serving == nil {
			w.serving = w.s.mirrorServers(w.in)
		}
		item, err := w.s.mirrorPrefillRunDoc(run, prof, w.srv, w.in, w.serving, w.endpoint)
		if err != nil {
			return err
		}
		if !w.budget.fits(item) {
			w.prefillFull = true
			return nil
		}
		w.sec.Prefill = append(w.sec.Prefill, item)
	}
	return nil
}

// addFills appends the open fills of the filling runs of one delivery pass.
func (w *mirrorWorkBuilder) addFills(delivered bool) error {
	for _, run := range w.in.runs {
		if run.State != routing.MirrorPrefillFilling {
			continue
		}
		if done, err := w.addRunFills(run, delivered); done || err != nil {
			return err
		}
	}
	return nil
}

// addRunFills appends the open fills of run for one delivery pass. done
// reports that the array is full, which ends the pass.
func (w *mirrorWorkBuilder) addRunFills(run routing.MirrorPrefillRun, delivered bool) (done bool, err error) {
	for _, f := range run.Fills {
		if w.fillsFull || len(w.sec.Fills) >= maxMirrorDocFills {
			return true, nil
		}
		if f.ServerID != w.srv.ID || isTerminalMirrorFill(f.State) || (f.ProgressAt != nil) != delivered {
			continue
		}
		item, err := w.fillItem(run, f)
		if err != nil {
			return false, err
		}
		if !w.budget.fits(item) {
			w.fillsFull = true
			return true, nil
		}
		w.sec.Fills = append(w.sec.Fills, item)
	}
	return false, nil
}

// fillItem is fill f of run as the section carries it, with how to reach its
// holder when the holder is a known server.
func (w *mirrorWorkBuilder) fillItem(run routing.MirrorPrefillRun, f routing.MirrorPrefillFill) (AgentMirrorFillDTO, error) {
	item := AgentMirrorFillDTO{RunID: run.ID, Source: f.SourceName, Paths: append([]string{}, f.Paths...), Holder: AgentMirrorEndpointDTO{ServerID: f.HolderServerID}}
	holder, ok := w.in.servers[f.HolderServerID]
	if !ok {
		return item, nil
	}
	ep, err := w.endpoint(holder, w.srv)
	if err != nil {
		return AgentMirrorFillDTO{}, err
	}
	if ep != nil {
		item.Holder = *ep
	}
	return item, nil
}

// mirrorDeleteCount is the number of cache deletes sec carries, prefix and
// exact together (their results share the report's cache_deletes).
func mirrorDeleteCount(sec *AgentMirrorServeSectionDTO) int {
	return len(sec.CacheDeletes) + len(sec.CacheEntryDeletes)
}

// addDeletes appends the unfinished cache deletes of one delivery pass: a
// prefix delete to cache_deletes, an exact one to cache_entry_deletes. Both
// arrays share the count bound (maxMirrorDocDeletes) and the byte budget.
// An exact delete goes only to a server that declares mirror_cache_list
// (never into cache_deletes, which an older agent reads as a prefix
// delete); without the declaration it is held back -- not carried, so not
// stamped -- until the declaration arrives or reconcileDeletes fails it.
func (w *mirrorWorkBuilder) addDeletes(delivered bool) {
	exactOK := w.s.agentHas(w.srv.ID, AgentFeatureMirrorCacheList)
	for _, d := range w.in.deletes {
		if w.deletesFull || mirrorDeleteCount(w.sec) >= maxMirrorDocDeletes {
			return
		}
		if d.ServerID != w.srv.ID || (d.ProgressAt != nil) != delivered || (d.Exact && !exactOK) {
			continue
		}
		if d.Exact {
			item := AgentMirrorCacheEntryDeleteDTO{ID: d.ID, Source: d.SourceName, Key: d.Prefix}
			if w.deletesFull = !w.budget.fits(item); !w.deletesFull {
				w.sec.CacheEntryDeletes = append(w.sec.CacheEntryDeletes, item)
			}
			continue
		}
		item := AgentMirrorCacheDeleteDTO{ID: d.ID, Source: d.SourceName, Prefix: d.Prefix}
		if w.deletesFull = !w.budget.fits(item); !w.deletesFull {
			w.sec.CacheDeletes = append(w.sec.CacheDeletes, item)
		}
	}
}

// mirrorPrefillRunDoc is a run as its resolver performs it: the profile's
// target and prefill entries (by position), and every profile source with
// its config and the OTHER servers serving it that the resolver reaches, in
// failover order (the internal endpoint serves the resolver's own sources
// locally and proxies the rest to these endpoints). The config lets the
// resolver match a files URL or an image reference to a source it does not
// serve itself. A run carries the full config; a client section carries at
// most the client subset (addMirrorClientExtras).
func (s *Service) mirrorPrefillRunDoc(run routing.MirrorPrefillRun, prof routing.MirrorProfile, resolver routing.AIServer, in mirrorDocInputs, serving map[string][]mirrorServing, endpoint func(from, to routing.AIServer) (*AgentMirrorEndpointDTO, error)) (AgentMirrorPrefillRunDTO, error) {
	item := AgentMirrorPrefillRunDTO{
		RunID: run.ID, Target: maps.Clone(prof.Target),
		Sources: []AgentMirrorRouteSourceDTO{}, Entries: make([]AgentMirrorPrefillEntryDTO, 0, len(run.Entries)),
	}
	if item.Target == nil {
		item.Target = map[string]string{}
	}
	for _, ps := range prof.Sources {
		src, ok := in.st.byID[ps.SourceID]
		if !ok {
			continue
		}
		route, err := mirrorRouteSource(src, ps.Primary, resolver, serving[src.ID], endpoint)
		if err != nil {
			return AgentMirrorPrefillRunDTO{}, err
		}
		// A source whose config is unreadable has no endpoints either
		// (mirrorServers); it travels without a config.
		route.Config = maps.Clone(in.configs[src.ID])
		item.Sources = append(item.Sources, route)
	}
	// The run's snapshot, not the profile's current list: the results the
	// resolver reports by index are labelled from the same snapshot.
	for i, e := range run.Entries {
		item.Entries = append(item.Entries, AgentMirrorPrefillEntryDTO{Index: i, Type: e.Type, Spec: e.Spec})
	}
	return item, nil
}

// mirrorRouteSource is one profile source of a prefill run: the endpoints of
// the other servers serving it (serving), as resolver reaches them.
func mirrorRouteSource(src routing.MirrorSource, primary bool, resolver routing.AIServer, serving []mirrorServing, endpoint func(from, to routing.AIServer) (*AgentMirrorEndpointDTO, error)) (AgentMirrorRouteSourceDTO, error) {
	route := AgentMirrorRouteSourceDTO{Name: src.Name, Type: src.Type, Primary: primary, Endpoints: []AgentMirrorEndpointDTO{}}
	for _, sv := range serving {
		if sv.srv.ID == resolver.ID {
			continue
		}
		ep, err := endpoint(sv.srv, resolver)
		if err != nil {
			return AgentMirrorRouteSourceDTO{}, err
		}
		if ep != nil {
			route.Endpoints = append(route.Endpoints, *ep)
		}
	}
	return route, nil
}

// keyScope is the names of the served sources (in their order) identity id
// opens on the storage server servingID; empty when it opens none.
func (in mirrorDocInputs) keyScope(id routing.MirrorIdentity, servingID string, served []routing.MirrorSource) []string {
	holder, ok := in.servers[id.ServerID]
	if !ok {
		return nil
	}
	var open func(routing.MirrorSource) bool
	switch id.Kind {
	case routing.MirrorIdentityAI:
		prof, ok := in.st.profile(id.ProfileID)
		if !ok || id.ProfileID == "" || !holder.HasRole(routing.ServerRoleAI) {
			return nil
		}
		open = func(src routing.MirrorSource) bool {
			return slices.ContainsFunc(prof.Sources, func(ps routing.MirrorProfileSource) bool { return ps.SourceID == src.ID })
		}
	case routing.MirrorIdentityStorage:
		if id.ServerID == servingID || !holder.HasRole(routing.ServerRoleStorage) {
			return nil
		}
		open = func(routing.MirrorSource) bool { return true }
	default:
		return nil
	}
	var scope []string
	for _, src := range served {
		if open(src) {
			scope = append(scope, src.Name)
		}
	}
	return scope
}

// openMirrorKey opens an identity's sealed key; a failure names the identity,
// never the key.
func (s *Service) openMirrorKey(id routing.MirrorIdentity) (string, error) {
	key, err := s.openSecret(id.KeySealed)
	if err != nil {
		return "", fmt.Errorf("open mirror %s key of server %s: %w", id.Kind, id.ServerID, err)
	}
	return key, nil
}

// decodeMirrorSourceConfig decodes a source's stored config values ({} when
// none), with the error (mirrorSourceConfig, for the portal DTOs, hides it).
func decodeMirrorSourceConfig(src routing.MirrorSource) (map[string]string, error) {
	cfg := map[string]string{}
	if strings.TrimSpace(src.ConfigJSON) == "" {
		return cfg, nil
	}
	if err := json.Unmarshal([]byte(src.ConfigJSON), &cfg); err != nil {
		return nil, err
	}
	if cfg == nil {
		cfg = map[string]string{}
	}
	return cfg, nil
}

// mirrorServing is one server serving a source, with its priority.
type mirrorServing struct {
	srv      routing.AIServer
	priority int
}

// mirrorServers are the servers serving each source id, in failover order
// (priority, then server id), for the servable sources only (the ones
// mirrorServeSection serves). A server counts while it holds the storage role
// and is not known to lack mirror_serve (agentLacks).
func (s *Service) mirrorServers(in mirrorDocInputs) map[string][]mirrorServing {
	out := map[string][]mirrorServing{}
	for _, set := range in.st.settings {
		srv, ok := in.servers[set.ServerID]
		if !ok || !srv.HasRole(routing.ServerRoleStorage) || s.agentLacks(srv.ID, AgentFeatureMirrorServe) {
			continue
		}
		for _, ss := range set.Sources {
			if _, servable := in.configs[ss.SourceID]; !servable {
				continue
			}
			out[ss.SourceID] = append(out[ss.SourceID], mirrorServing{srv: srv, priority: ss.Priority})
		}
	}
	for id := range out {
		slices.SortFunc(out[id], func(a, b mirrorServing) int {
			if c := cmp.Compare(a.priority, b.priority); c != 0 {
				return c
			}
			return strings.Compare(a.srv.ID, b.srv.ID)
		})
	}
	return out
}

// mirrorClientSection derives an AI server's mirror section: nil without an
// ai identity carrying a profile that exists. Sources come in profile order,
// each with every server serving it as an endpoint, in failover order
// (ruling R-T8b: the list is always explicit and includes the AI server's own
// listener when it serves the source itself). An endpoint without a network
// path is left out; a source left without any keeps an empty list.
func (s *Service) mirrorClientSection(ctx context.Context, srv routing.AIServer, in mirrorDocInputs) (*AgentMirrorClientSectionDTO, error) {
	id, ok := in.st.identity(srv.ID, routing.MirrorIdentityAI)
	if !ok || id.ProfileID == "" {
		return nil, nil
	}
	prof, ok := in.st.profile(id.ProfileID)
	if !ok {
		return nil, nil
	}
	key, err := s.openMirrorKey(id)
	if err != nil {
		return nil, err
	}
	if key == "" {
		return nil, nil
	}
	routes, err := s.mirrorClientRoutes(ctx, srv, prof, in)
	if err != nil {
		return nil, err
	}
	return &AgentMirrorClientSectionDTO{ReadKey: key, ContainerAccess: id.ContainerAccess, Sources: routes}, nil
}

// mirrorClientRoutes are prof's sources as srv routes them, in profile order,
// each with every server serving it as an endpoint in failover order. An
// endpoint without a network path is left out; a source left without any
// keeps an empty list (the portal shows it as mirror.no_network_path). For
// an agent declaring mirror_oci_ports a route also carries its port offset
// and client config (addMirrorClientExtras); an older agent gets neither.
func (s *Service) mirrorClientRoutes(ctx context.Context, srv routing.AIServer, prof routing.MirrorProfile, in mirrorDocInputs) ([]AgentMirrorRouteSourceDTO, error) {
	out := []AgentMirrorRouteSourceDTO{}
	serving := s.mirrorServers(in)
	ociPorts := s.agentHas(srv.ID, AgentFeatureMirrorOCIPorts)
	paths := map[string]*AgentMirrorEndpointDTO{} // per serving server; nil: no path
	for _, ps := range prof.Sources {
		src, ok := in.st.byID[ps.SourceID]
		if !ok {
			continue
		}
		route := newMirrorClientRoute(src, ps, in.configs[src.ID], ociPorts)
		for _, sv := range serving[src.ID] {
			ep, seen := paths[sv.srv.ID]
			if !seen {
				var err error
				if ep, err = s.mirrorEndpoint(ctx, sv.srv, srv); err != nil {
					return nil, err
				}
				paths[sv.srv.ID] = ep
			}
			if ep != nil {
				route.Endpoints = append(route.Endpoints, *ep)
			}
		}
		out = append(out, route)
	}
	return out, nil
}

// newMirrorClientRoute is the client route of profile source ps (src, its
// decoded config cfg; nil when unreadable) without endpoints, with the
// extras (addMirrorClientExtras) for an agent declaring mirror_oci_ports.
// The setup commands read the same routes (mirrorSetupSources), so what
// they print matches what the agent's setup status compares.
func newMirrorClientRoute(src routing.MirrorSource, ps routing.MirrorProfileSource, cfg map[string]string, extras bool) AgentMirrorRouteSourceDTO {
	route := AgentMirrorRouteSourceDTO{Name: src.Name, Type: src.Type, Primary: ps.Primary, Endpoints: []AgentMirrorEndpointDTO{}}
	if extras {
		addMirrorClientExtras(&route, ps, cfg)
	}
	return route
}

// mirrorClientConfigKeys are, per type, the config values a client route
// source carries (the subset of the source's config the client's setup
// reads): an apt source's base_url (mirror-setup's --apt NAME=URL, which the
// setup status compares as is) and an oci source's library_prefix (the
// Docker Hub source, --docker NAME). A type without an entry carries none.
var mirrorClientConfigKeys = map[string][]string{
	mirrorAptType: {mirrorBaseURLField},
	mirrorOCIType: {mirrorOCILibraryPrefixField},
}

// mirrorClientConfigTrueOnly are the client config keys that travel only
// with the value "true" (the agent tests == "true"; any other value means
// the same as none).
var mirrorClientConfigTrueOnly = map[string]bool{mirrorOCILibraryPrefixField: true}

// addMirrorClientExtras adds what an agent declaring mirror_oci_ports reads
// on a client route source: the port offset of a source that has one (only
// own-port sources do, assignMirrorPortOffsets) and the client config subset
// of mirrorClientConfigKeys from the source's decoded config (nil: an
// unreadable config travels without any). A route left without a value
// carries no config.
func addMirrorClientExtras(route *AgentMirrorRouteSourceDTO, ps routing.MirrorProfileSource, cfg map[string]string) {
	if ps.PortOffset >= 0 {
		offset := ps.PortOffset
		route.PortOffset = &offset
	}
	for _, k := range mirrorClientConfigKeys[route.Type] {
		v := cfg[k]
		if v == "" || (mirrorClientConfigTrueOnly[k] && v != "true") {
			continue
		}
		if route.Config == nil {
			route.Config = map[string]string{}
		}
		route.Config[k] = v
	}
}

// mirrorEndpoint is the storage listener of storage as client reaches it
// (mirrorEndpointPath); nil when there is no path.
func (s *Service) mirrorEndpoint(ctx context.Context, storage, client routing.AIServer) (*AgentMirrorEndpointDTO, error) {
	p, err := s.mirrorEndpointPath(ctx, storage, client)
	if errors.Is(err, errCopyNoNetworkPath) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &AgentMirrorEndpointDTO{ServerID: storage.ID, Host: p.Host, Port: p.Port, TLS: p.TLS, ServerName: p.ServerName}, nil
}

// mirrorEndpointPath is how client reaches storage's listener: the copy rule
// (copyNetworkPath: mesh, else LAN with TLS or between loopback addresses).
// For the AI server's own listener (storage == client) the same rule applies
// first, so the dial address is the one the listener binds for its peers;
// when it yields no path and the listener speaks plaintext, the listener is
// dialled on loopback, which its transport rule admits without TLS (a
// listener bound to a single other address refuses it, and the forwarder
// fails over). A TLS listener without a path stays without one: its name
// cannot be verified on an address the gateway does not know it binds.
func (s *Service) mirrorEndpointPath(ctx context.Context, storage, client routing.AIServer) (copyPath, error) {
	p, err := s.copyNetworkPath(ctx, storage, client)
	if storage.ID != client.ID || !errors.Is(err, errCopyNoNetworkPath) {
		return p, err
	}
	st, err := s.storageStatusErr(ctx, storage)
	if err != nil {
		return copyPath{}, err
	}
	if storageListenerReachable(st) != nil || st.TLS {
		return copyPath{}, errCopyNoNetworkPath
	}
	return copyPath{Host: mirrorLoopbackHost, Port: st.ListenPort}, nil
}

// NotifyMirrorDependents publishes the documents of the servers that route
// to serverID's mirror (mirrorDependents). Their endpoints move with its
// listener (a capabilities change) and with its mirror_serve declaration
// (the gateway calls this when it flips or first becomes known). Both moves
// can also cost a prefill run its resolver or a fill its server, so the
// active runs are reconciled first. Best effort: a failed read is left to
// the agents' poll.
func (s *Service) NotifyMirrorDependents(ctx context.Context, serverID string) {
	s.reconcileMirrorPrefill(ctx)
	// A listener or declaration change moves the rules to its port.
	s.reconcileMirrorPoliciesAsync()
	for _, id := range s.mirrorDependents(ctx, serverID) {
		s.transferDocumentChanged(id)
	}
}

// mirrorDeleteDependents lists the servers to republish when serverID is
// deleted: its mirrorDependents and, when it holds a mirror identity or
// serves a source, every server the mirror shapes, since their key grants
// name its keys. Best effort: a failed read lists the dependents only.
func (s *Service) mirrorDeleteDependents(ctx context.Context, serverID string) []string {
	out := map[string]bool{}
	for _, id := range s.mirrorDependents(ctx, serverID) {
		out[id] = true
	}
	if st, err := s.loadMirrorState(ctx); err == nil {
		if ids := st.serverIDs(); ids[serverID] {
			maps.Copy(out, ids)
		}
	}
	delete(out, serverID)
	return slices.Sorted(maps.Keys(out))
}

// mirrorDependents lists the servers whose documents route to serverID's
// mirror: the AI servers whose profile holds a source serverID serves, and
// the servers with an open fill serverID holds (its endpoint travels as the
// fill's holder). Best effort: a failed read lists none.
func (s *Service) mirrorDependents(ctx context.Context, serverID string) []string {
	out := map[string]bool{}
	st, err := s.loadMirrorState(ctx)
	if err != nil {
		slog.Debug("mirror: reading the state to notify dependents failed", "server_id", serverID, "err", err)
		return nil
	}
	addProfileDependents(out, st, serverID)
	runs, err := s.routes.ActiveMirrorPrefillRuns(ctx)
	if err != nil {
		slog.Debug("mirror: reading the prefill runs to notify dependents failed", "server_id", serverID, "err", err)
	}
	addFillDependents(out, runs, serverID)
	return slices.Sorted(maps.Keys(out))
}

// addProfileDependents adds to out the AI servers whose profile holds a
// source serverID serves.
func addProfileDependents(out map[string]bool, st mirrorState, serverID string) {
	set, ok := st.settingsOf(serverID)
	if !ok || len(set.Sources) == 0 {
		return
	}
	for _, id := range st.identities {
		if id.Kind != routing.MirrorIdentityAI || id.ServerID == serverID {
			continue
		}
		prof, ok := st.profile(id.ProfileID)
		if !ok {
			continue
		}
		if slices.ContainsFunc(set.Sources, func(ss routing.StorageMirrorSource) bool {
			return slices.ContainsFunc(prof.Sources, func(ps routing.MirrorProfileSource) bool { return ps.SourceID == ss.SourceID })
		}) {
			out[id.ServerID] = true
		}
	}
}

// addFillDependents adds to out the servers with an open fill that serverID
// holds.
func addFillDependents(out map[string]bool, runs []routing.MirrorPrefillRun, serverID string) {
	for _, run := range runs {
		if run.State != routing.MirrorPrefillFilling {
			continue
		}
		for _, f := range run.Fills {
			if f.HolderServerID == serverID && f.ServerID != serverID && !isTerminalMirrorFill(f.State) {
				out[f.ServerID] = true
			}
		}
	}
}
