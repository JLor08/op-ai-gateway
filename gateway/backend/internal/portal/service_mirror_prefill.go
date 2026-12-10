// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"slices"
	"time"
)

// Prefill runs, their fan-out fills and cache deletes (Ruling 12 and 13).
//
// A run lives through queued (created, delivered to its resolver) →
// resolving (the resolver's first report) → filling (the resolver reported
// done; one fill per other server serving each source an artifact landed
// in) → done (every fill terminal). It fails when the resolver reports
// failed, when the resolver loses its eligibility (mirror.resolver_lost),
// when the profile goes (mirror.not_found), when a changed prefill list
// supersedes it (mirror.prefill_superseded), when the resolver stored more
// than maxMirrorPrefillPaths paths (mirror.prefill_too_large) or when it
// makes no progress for mirrorPrefillStallAfter while queued or resolving
// (mirror.prefill_stalled; a fill stalls alike, on its own). Entry and fill
// failures do not fail a run: it ends done and counts them. Progress is any
// report that changes a run or fill (its state, entry results or counts),
// recorded as its ProgressAt. A queued run,
// a fill and a cache delete start that clock when a document first carries
// them (stampMirrorDelivery): work the document budget holds back never
// ages, and work once delivered keeps its place in the document ahead of
// newer work (addMirrorWork).
//
// Every state change runs under mirrorRuntime.prefillMu and publishes the
// documents it changed. Eligibility is re-checked (reconcileMirrorPrefill) on
// every mirror config write, on every report carrying a mirror part, on a
// changed storage or mirror capability block and when a server's
// mirror_serve declaration flips or first becomes known, and on the storage
// sweeper's tick (SweepStorageJobs), so stalled work ends within a tick.

// States of a fill (routing.MirrorPrefillFill.State); done and failed are
// terminal.
const (
	mirrorFillQueued  = "queued"
	mirrorFillRunning = "running"
	mirrorFillDone    = "done"
	mirrorFillFailed  = "failed"
)

// States an agent reports for a prefill run, a fill or a cache delete, and
// the ok state of a prefill entry.
const (
	mirrorReportRunning = "running"
	mirrorReportDone    = "done"
	mirrorReportFailed  = "failed"
	mirrorEntryOK       = "ok"
)

// Failure codes the gateway gives runs and fills.
const (
	mirrorCodeResolverLost      = "mirror.resolver_lost"
	mirrorCodePrefillTooLarge   = "mirror.prefill_too_large"
	mirrorCodePrefillSuperseded = "mirror.prefill_superseded"
	// mirrorCodePrefillFailed is a failed run the resolver reported
	// without a code.
	mirrorCodePrefillFailed = "mirror.prefill_failed"
	// mirrorCodeSourceUnknown is a fill whose server no longer serves its
	// source (the agent's own code for a fill of a source it does not serve).
	mirrorCodeSourceUnknown = "mirror.source_unknown"
	// mirrorCodePrefillStalled is a run or fill without progress for
	// mirrorPrefillStallAfter.
	mirrorCodePrefillStalled = "mirror.prefill_stalled"
	// mirrorCodeDeleteStalled is a cache delete its agent has not reported
	// on for mirrorPrefillStallAfter after its document carried it.
	mirrorCodeDeleteStalled = "mirror.delete_stalled"
	// mirrorCodeCacheListUnsupported is an exact cache delete whose server
	// is known not to declare mirror_cache_list (it was downgraded after the
	// delete was queued): no document will carry it.
	mirrorCodeCacheListUnsupported = "mirror.cache_list_unsupported"
)

// mirrorPrefillStallAfter is how long an active run, open fill or cache
// delete may go without progress before it fails, so a server that went
// offline for good cannot block its profile.
const mirrorPrefillStallAfter = 6 * time.Hour

// mirrorDeleteProgressEvery throttles the progress a running cache-delete
// report records: one store write a minute per delete at most.
const mirrorDeleteProgressEvery = time.Minute

const (
	// maxMirrorPrefillPaths caps the artifact paths of one run (Ruling 12,
	// R-T6b).
	maxMirrorPrefillPaths = 20000
	// maxMirrorPrefillPathBytes caps the JSON-encoded size of one run's
	// artifacts: a fill carries a source's paths whole in its server's
	// transfer document, which must stay inside one agent frame (1 MiB).
	maxMirrorPrefillPathBytes = 512 << 10
	// maxMirrorPrefillRunsListed is how many runs MirrorPrefillRuns lists.
	maxMirrorPrefillRunsListed = 20
	// maxMirrorCachePrefixBytes bounds a cache delete's key prefix.
	maxMirrorCachePrefixBytes = mirrorCacheKeyMaxBytes
)

// isTerminalMirrorFill reports done or failed.
func isTerminalMirrorFill(state string) bool {
	return state == mirrorFillDone || state == mirrorFillFailed
}

// ---- resolver choice ----

// chooseMirrorResolver picks the storage server that resolves prof: among
// the eligible ones (mirrorResolverServes), the one serving the most of the
// profile's sources, then the lowest server id. ok is false when none is
// eligible.
func (s *Service) chooseMirrorResolver(ctx context.Context, in mirrorDocInputs, prof routing.MirrorProfile) (routing.AIServer, bool, error) {
	serving := s.mirrorServers(in)
	var best routing.AIServer
	bestServed := 0
	for _, id := range slices.Sorted(maps.Keys(in.servers)) {
		served, err := s.mirrorResolverServes(ctx, in, serving, in.servers[id], prof, prof.Prefill, true)
		if err != nil {
			return routing.AIServer{}, false, err
		}
		if served > bestServed {
			best, bestServed = in.servers[id], served
		}
	}
	return best, bestServed > 0, nil
}

// mirrorResolverServes reports how many of prof's sources srv serves when
// it may resolve prof, else 0. Eligible is a server that
//   - holds the storage role and declared mirror_serve (strict) or is not
//     known to lack it (!strict: a reconcile right after a gateway restart,
//     before the declaration is known, keeps the resolver);
//   - reports a mirror block that lists the type of every entry of entries
//     (the profile's list for a new run, the run's snapshot for an active
//     one) with its prefill tool usable;
//   - has effective internet: its settings' internet AND the block's;
//   - serves at least one of the profile's sources (only a serving server's
//     document carries prefill runs);
//   - reaches, for every profile source it does not serve, at least one
//     other server serving it (the copy network rule).
func (s *Service) mirrorResolverServes(ctx context.Context, in mirrorDocInputs, serving map[string][]mirrorServing, srv routing.AIServer, prof routing.MirrorProfile, entries []routing.MirrorPrefillEntry, strict bool) (int, error) {
	set, ok, err := s.mirrorResolverSettings(ctx, in, srv, entries, strict)
	if err != nil || !ok {
		return 0, err
	}
	served := 0
	for _, ps := range prof.Sources {
		_, servable := in.configs[ps.SourceID]
		if servable && slices.ContainsFunc(set.Sources, func(ss routing.StorageMirrorSource) bool { return ss.SourceID == ps.SourceID }) {
			served++
			continue
		}
		reached, err := s.mirrorReachesSource(ctx, serving[ps.SourceID], srv)
		if err != nil || !reached {
			return 0, err
		}
	}
	return served, nil
}

// mirrorResolverSettings returns srv's mirror settings when srv passes the
// resolver conditions that do not depend on the profile's sources: the
// storage role, the mirror_serve declaration, effective internet and a block
// that can resolve every entry. ok is false when it does not.
func (s *Service) mirrorResolverSettings(ctx context.Context, in mirrorDocInputs, srv routing.AIServer, entries []routing.MirrorPrefillEntry, strict bool) (set routing.StorageMirrorSettings, ok bool, err error) {
	if !srv.HasRole(routing.ServerRoleStorage) {
		return set, false, nil
	}
	if (strict && !s.agentHas(srv.ID, AgentFeatureMirrorServe)) || (!strict && s.agentLacks(srv.ID, AgentFeatureMirrorServe)) {
		return set, false, nil
	}
	set, ok = in.st.settingsOf(srv.ID)
	if !ok || !set.Internet {
		return set, false, nil
	}
	caps, _, err := s.mirrorCapsOf(ctx, srv.ID)
	if err != nil || caps == nil || !caps.Internet || !mirrorCapsResolve(*caps, entries) {
		return set, false, err
	}
	return set, true, nil
}

// mirrorReachesSource reports whether srv reaches at least one of the other
// servers in serving.
func (s *Service) mirrorReachesSource(ctx context.Context, serving []mirrorServing, srv routing.AIServer) (bool, error) {
	for _, sv := range serving {
		if sv.srv.ID == srv.ID {
			continue
		}
		ep, err := s.mirrorEndpoint(ctx, sv.srv, srv)
		if err != nil {
			return false, err
		}
		if ep != nil {
			return true, nil
		}
	}
	return false, nil
}

// mirrorCapsResolve reports whether a mirror block can resolve every entry:
// each entry's type is among its types, with that type's prefill tool (if
// it names one) reported usable.
func mirrorCapsResolve(caps MirrorCaps, entries []routing.MirrorPrefillEntry) bool {
	for _, e := range entries {
		i := slices.IndexFunc(caps.Types, func(t MirrorTypeDTO) bool { return t.Type == e.Type })
		if i < 0 {
			return false
		}
		if tool := caps.Types[i].Tool; tool != "" && !caps.Tools[tool] {
			return false
		}
	}
	return true
}

// ---- starting runs ----

// authorizeMirrorPrefill admits system scope and a manager of a storage
// server that serves at least one of prof's sources (spec 5.4 Rights,
// Ruling 13); anyone else is ErrPrincipalForbidden.
func (s *Service) authorizeMirrorPrefill(ctx context.Context, p auth.Token, st mirrorState, prof routing.MirrorProfile) error {
	if isSystem(p) {
		return nil
	}
	managed, err := s.storageManagedServers(ctx, p)
	if err != nil {
		return err
	}
	for _, srv := range managed {
		if !srv.HasRole(routing.ServerRoleStorage) {
			continue
		}
		set, ok := st.settingsOf(srv.ID)
		if ok && slices.ContainsFunc(set.Sources, func(ss routing.StorageMirrorSource) bool {
			return slices.ContainsFunc(prof.Sources, func(ps routing.MirrorProfileSource) bool { return ps.SourceID == ss.SourceID })
		}) {
			return nil
		}
	}
	return ErrPrincipalForbidden
}

// StartMirrorPrefill starts a manual prefill run of a profile on the chosen
// resolver (chooseMirrorResolver). System scope or a manager of a storage
// server serving one of the profile's sources. A profile without prefill
// entries is ErrMirrorConfigInvalid, one with an active run
// ErrMirrorPrefillRunning, one no server can resolve ErrMirrorNoResolver.
func (s *Service) StartMirrorPrefill(ctx context.Context, p auth.Token, profileID string) (MirrorPrefillRunDTO, error) {
	if err := s.authorizeMirrorRead(ctx, p); err != nil {
		return MirrorPrefillRunDTO{}, err
	}
	notify := map[string]bool{}
	s.mirror.prefillMu.Lock()
	run, names, err := s.startMirrorPrefillAuthorizedLocked(ctx, p, profileID, notify)
	s.mirror.prefillMu.Unlock()
	s.publishMirrorWork(notify)
	if err != nil {
		return MirrorPrefillRunDTO{}, err
	}
	view, err := s.mirrorServerViewOf(ctx, p, names)
	if err != nil {
		return MirrorPrefillRunDTO{}, err
	}
	return mirrorPrefillRunDTO(run, view), nil
}

// startMirrorPrefillAuthorizedLocked runs StartMirrorPrefill's start under
// prefillMu: it reconciles, finds the profile, authorizes p and records the
// run. It returns the run and the server names for the response. Called with
// prefillMu held.
func (s *Service) startMirrorPrefillAuthorizedLocked(ctx context.Context, p auth.Token, profileID string, notify map[string]bool) (routing.MirrorPrefillRun, map[string]string, error) {
	// A stalled or orphaned run ends first, so it does not hold the
	// profile against this start.
	if err := s.reconcileMirrorPrefillLocked(ctx, notify); err != nil {
		slog.Warn("mirror: reconciling the prefill runs before a start failed", "err", err)
	}
	in, err := s.loadMirrorDocInputs(ctx)
	if err != nil {
		return routing.MirrorPrefillRun{}, nil, err
	}
	prof, ok := in.st.profile(profileID)
	if !ok {
		return routing.MirrorPrefillRun{}, nil, ErrMirrorNotFound
	}
	if err := s.authorizeMirrorPrefill(ctx, p, in.st, prof); err != nil {
		return routing.MirrorPrefillRun{}, nil, err
	}
	active, err := s.routes.ActiveMirrorPrefillRuns(ctx)
	if err != nil {
		return routing.MirrorPrefillRun{}, nil, err
	}
	run, err := s.startMirrorPrefillLocked(ctx, in, prof, active, routing.MirrorPrefillTriggerManual, notify)
	if err == nil {
		// Records the new run's delivery (stampMirrorDelivery).
		if err := s.reconcileMirrorPrefillLocked(ctx, notify); err != nil {
			slog.Warn("mirror: reconciling the prefill runs after a start failed", "err", err)
		}
	}
	return run, serverNamesOf(in.servers), err
}

// startMirrorPrefillLocked records a run of prof on the chosen resolver and
// marks the resolver for publishing. A manual start without a resolver is
// ErrMirrorNoResolver; a run started by a profile change records a failed
// run (mirror.no_resolver) instead. Called with prefillMu held.
func (s *Service) startMirrorPrefillLocked(ctx context.Context, in mirrorDocInputs, prof routing.MirrorProfile, active []routing.MirrorPrefillRun, trigger string, notify map[string]bool) (routing.MirrorPrefillRun, error) {
	if len(prof.Prefill) == 0 {
		return routing.MirrorPrefillRun{}, fmt.Errorf("%w: profile %q has no prefill entries", ErrMirrorConfigInvalid, prof.Name)
	}
	if slices.ContainsFunc(active, func(r routing.MirrorPrefillRun) bool { return r.ProfileID == prof.ID }) {
		return routing.MirrorPrefillRun{}, ErrMirrorPrefillRunning
	}
	resolver, ok, err := s.chooseMirrorResolver(ctx, in, prof)
	if err != nil {
		return routing.MirrorPrefillRun{}, err
	}
	now := s.clock().UTC()
	run := routing.MirrorPrefillRun{
		ID: "mpfr_" + compactRandomHex(16), ProfileID: prof.ID, TriggerKind: trigger, CreatedAt: now,
		// The run's own copy of the list: its document and its results refer
		// to it by position, whatever the profile's list becomes.
		Entries: slices.Clone(prof.Prefill),
		Results: []routing.MirrorPrefillResult{}, Fills: []routing.MirrorPrefillFill{},
	}
	switch {
	case ok:
		run.ResolverServerID, run.State = resolver.ID, routing.MirrorPrefillQueued
	case trigger == routing.MirrorPrefillTriggerManual:
		return routing.MirrorPrefillRun{}, ErrMirrorNoResolver
	default:
		run.State, run.Code, run.FinishedAt = routing.MirrorPrefillFailed, ErrMirrorNoResolver.Error(), &now
	}
	if err := s.routes.CreateMirrorPrefillRun(ctx, run); err != nil {
		return routing.MirrorPrefillRun{}, err
	}
	if run.ResolverServerID != "" {
		notify[run.ResolverServerID] = true
	}
	return run, nil
}

// restartMirrorPrefill follows a change of what a stored profile prefills
// (its list, target or sources): its active run is superseded (failed,
// mirror.prefill_superseded) and, while the list holds entries, a run with
// the given trigger starts. It returns the servers whose documents changed,
// for the caller's publish (UpdateMirrorProfile runs it under writeMu).
func (s *Service) restartMirrorPrefill(ctx context.Context, profileID, trigger string) ([]string, error) {
	s.mirror.prefillMu.Lock()
	defer s.mirror.prefillMu.Unlock()
	notify := map[string]bool{}
	err := s.restartMirrorPrefillLocked(ctx, profileID, trigger, notify)
	return slices.Sorted(maps.Keys(notify)), err
}

// restartMirrorPrefillLocked supersedes the profile's active run and starts a
// new one while its list holds entries. Called with prefillMu held.
func (s *Service) restartMirrorPrefillLocked(ctx context.Context, profileID, trigger string, notify map[string]bool) error {
	in, err := s.loadMirrorDocInputs(ctx)
	if err != nil {
		return err
	}
	prof, ok := in.st.profile(profileID)
	if !ok {
		return ErrMirrorNotFound
	}
	active, err := s.routes.ActiveMirrorPrefillRuns(ctx)
	if err != nil {
		return err
	}
	rest := active[:0:0]
	for i := range active {
		if active[i].ProfileID != profileID {
			rest = append(rest, active[i])
			continue
		}
		if err := s.endMirrorPrefillRun(ctx, &active[i], routing.MirrorPrefillFailed, mirrorCodePrefillSuperseded, notify); err != nil {
			return err
		}
	}
	if len(prof.Prefill) == 0 {
		return nil
	}
	_, err = s.startMirrorPrefillLocked(ctx, in, prof, rest, trigger, notify)
	return err
}

// endMirrorPrefillRun gives a run a terminal state and code and marks the
// servers whose documents carried it: its resolver while it resolved, the
// servers of its open fills while it filled. Those fills fail with the
// run's code (a superseded, orphaned or stalled run takes them along).
func (s *Service) endMirrorPrefillRun(ctx context.Context, run *routing.MirrorPrefillRun, state, code string, notify map[string]bool) error {
	switch run.State {
	case routing.MirrorPrefillQueued, routing.MirrorPrefillResolving:
		notify[run.ResolverServerID] = true
	case routing.MirrorPrefillFilling:
		if err := s.failOpenFills(ctx, run, code, func(routing.MirrorPrefillFill) bool { return true }, notify); err != nil {
			return err
		}
	}
	now := s.clock().UTC()
	run.State, run.Code, run.FinishedAt, run.ProgressAt = state, code, &now, &now
	delete(s.mirror.prefillPaths, run.ID)
	return s.routes.UpdateMirrorPrefillRun(ctx, *run)
}

// publishMirrorWork publishes the marked servers' documents.
func (s *Service) publishMirrorWork(notify map[string]bool) {
	for _, id := range slices.Sorted(maps.Keys(notify)) {
		s.transferDocumentChanged(id)
	}
}

// ---- reading runs ----

// MirrorPrefillRuns lists a profile's latest runs, newest first, with their
// per-entry results and fill progress. System scope or a storage manager
// (authorizeMirrorRead).
func (s *Service) MirrorPrefillRuns(ctx context.Context, p auth.Token, profileID string) ([]MirrorPrefillRunDTO, error) {
	if err := s.authorizeMirrorRead(ctx, p); err != nil {
		return nil, err
	}
	profiles, err := s.routes.MirrorProfiles(ctx)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(profiles, func(prof routing.MirrorProfile) bool { return prof.ID == profileID }) {
		return nil, ErrMirrorNotFound
	}
	runs, err := s.routes.MirrorPrefillRuns(ctx, profileID, maxMirrorPrefillRunsListed)
	if err != nil {
		return nil, err
	}
	names, err := s.serverNames(ctx)
	if err != nil {
		return nil, err
	}
	view, err := s.mirrorServerViewOf(ctx, p, names)
	if err != nil {
		return nil, err
	}
	out := make([]MirrorPrefillRunDTO, 0, len(runs))
	for _, run := range runs {
		out = append(out, mirrorPrefillRunDTO(run, view))
	}
	return out, nil
}

func serverNamesOf(servers map[string]routing.AIServer) map[string]string {
	out := make(map[string]string, len(servers))
	for id, srv := range servers {
		out[id] = srv.Name
	}
	return out
}

// mirrorPrefillRunDTO blanks the id and name of every server view does not
// show (the resolver, a fill's server and its holder); the fill's progress
// stays.
func mirrorPrefillRunDTO(run routing.MirrorPrefillRun, view mirrorServerView) MirrorPrefillRunDTO {
	resolverID, resolverName := view.ref(run.ResolverServerID)
	dto := MirrorPrefillRunDTO{
		ID: run.ID, ProfileID: run.ProfileID, ResolverServerID: resolverID, ResolverName: resolverName,
		State: run.State, Code: run.Code, TriggerKind: run.TriggerKind,
		CreatedAt: run.CreatedAt, StartedAt: run.StartedAt, FinishedAt: run.FinishedAt,
		Results: make([]MirrorPrefillResultDTO, 0, len(run.Results)), Fills: make([]MirrorPrefillFillDTO, 0, len(run.Fills)),
	}
	for _, r := range run.Results {
		dto.Results = append(dto.Results, MirrorPrefillResultDTO(r))
		if r.State == mirrorReportFailed {
			dto.FailedEntries++
		}
	}
	for _, f := range run.Fills {
		serverID, name := view.ref(f.ServerID)
		holderID, _ := view.ref(f.HolderServerID)
		dto.Fills = append(dto.Fills, MirrorPrefillFillDTO{
			ServerID: serverID, Name: name, Source: f.SourceName, HolderServerID: holderID,
			Paths: len(f.Paths), State: f.State, Done: f.Done, Failed: f.Failed, Code: f.Code,
		})
	}
	return dto
}

// ---- report ingestion ----

// recordMirrorReport ingests the mirror part of serverID's transfer report:
// the progress and outcome of the prefill runs it resolves, of its fills and
// of its cache deletes. An entry naming nothing this server was handed, or a
// run, fill or delete no longer active, is dropped. A store error is
// returned (the agent repeats a terminal outcome while the entry stays in its
// document). The active runs are reconciled afterwards.
func (s *Service) recordMirrorReport(ctx context.Context, serverID string, rep *AgentMirrorReport) error {
	if rep == nil {
		return nil
	}
	// Cache listings live in memory only: no prefill lock, no store.
	s.recordMirrorCacheListResults(serverID, rep.CacheLists)
	if len(rep.Prefill) == 0 && len(rep.Fills) == 0 && len(rep.CacheDeletes) == 0 {
		return nil
	}
	notify := map[string]bool{}
	s.mirror.prefillMu.Lock()
	err := s.ingestMirrorReportLocked(ctx, serverID, rep, notify)
	s.mirror.prefillMu.Unlock()
	s.publishMirrorWork(notify)
	s.reconcileMirrorPrefill(ctx)
	return err
}

func (s *Service) ingestMirrorReportLocked(ctx context.Context, serverID string, rep *AgentMirrorReport, notify map[string]bool) error {
	var first mirrorFirstErr
	if len(rep.Prefill) > 0 || len(rep.Fills) > 0 {
		runs, err := s.routes.ActiveMirrorPrefillRuns(ctx)
		if err != nil {
			return err
		}
		byID := make(map[string]*routing.MirrorPrefillRun, len(runs))
		for i := range runs {
			byID[runs[i].ID] = &runs[i]
		}
		s.ingestResolverResults(ctx, serverID, rep.Prefill, byID, notify, &first)
		s.ingestFillResults(ctx, serverID, rep.Fills, byID, notify, &first)
	}
	first.keep(s.ingestCacheDeleteResults(ctx, serverID, rep.CacheDeletes, notify))
	return first.err
}

// mirrorFirstErr keeps the first error of a best-effort sequence, so every
// step still runs.
type mirrorFirstErr struct{ err error }

func (f *mirrorFirstErr) keep(err error) {
	if err != nil && f.err == nil {
		f.err = err
	}
}

// ingestResolverResults applies the results serverID reports for the runs it
// resolves; a result for a run it was not handed, or one no longer queued or
// resolving, is dropped.
func (s *Service) ingestResolverResults(ctx context.Context, serverID string, results []AgentMirrorPrefillResult, byID map[string]*routing.MirrorPrefillRun, notify map[string]bool, first *mirrorFirstErr) {
	var in *mirrorDocInputs // loaded for the first run the resolver finished
	for _, res := range results {
		run, ok := byID[res.RunID]
		if !ok || run.ResolverServerID != serverID || (run.State != routing.MirrorPrefillQueued && run.State != routing.MirrorPrefillResolving) {
			continue
		}
		if res.State == mirrorReportDone && in == nil {
			loaded, err := s.loadMirrorDocInputs(ctx)
			if err != nil {
				first.keep(err)
				continue
			}
			in = &loaded
		}
		first.keep(s.ingestPrefillResult(ctx, in, run, res, notify))
	}
}

// ingestFillResults applies the fill results serverID reports for filling
// runs, then completes the runs whose fills are all terminal.
func (s *Service) ingestFillResults(ctx context.Context, serverID string, results []AgentMirrorFillResult, byID map[string]*routing.MirrorPrefillRun, notify map[string]bool, first *mirrorFirstErr) {
	filled := map[string]bool{}
	for _, fr := range results {
		run, ok := byID[fr.RunID]
		if !ok || run.State != routing.MirrorPrefillFilling {
			continue
		}
		first.keep(s.ingestFillResult(ctx, run, serverID, fr, notify))
		filled[run.ID] = true
	}
	for _, id := range slices.Sorted(maps.Keys(filled)) {
		first.keep(s.completeFilledRun(ctx, byID[id]))
	}
}

// ingestPrefillResult applies the resolver's report of one of its runs: the
// first report makes it resolving, the entry results are stored as they
// change, and a terminal report fails it or fans it out (fanOutPrefill). in
// is set for a done report. Results are labelled from the run's own
// snapshot of the list (run.Entries), never from the profile's current list:
// a list change is stored before it supersedes the active run, and a failed
// supersede leaves the run active, so the two can differ.
func (s *Service) ingestPrefillResult(ctx context.Context, in *mirrorDocInputs, run *routing.MirrorPrefillRun, res AgentMirrorPrefillResult, notify map[string]bool) error {
	if res.State != mirrorReportRunning && res.State != mirrorReportDone && res.State != mirrorReportFailed {
		return nil
	}
	now := s.clock().UTC()
	progressed := false
	// A running report never shrinks the results: the agent defers a
	// result its report has no room for as a bare running one
	// (transfer.BoundPrefillReport).
	if results := mirrorPrefillResults(res.Entries, run.Entries); !slices.Equal(results, run.Results) &&
		(res.State != mirrorReportRunning || len(results) > len(run.Results)) {
		if err := s.routes.PutMirrorPrefillResults(ctx, run.ID, results); err != nil {
			return err
		}
		run.Results, progressed = results, true
	}
	if run.State == routing.MirrorPrefillQueued {
		run.State, run.StartedAt, progressed = routing.MirrorPrefillResolving, &now, true
	}
	if res.State == mirrorReportRunning {
		return s.ingestRunningPrefill(ctx, run, res.Artifacts, progressed, now)
	}
	switch res.State {
	case mirrorReportFailed:
		code := clampText(res.Code, maxStorageErrorCodeLen)
		if code == "" {
			code = mirrorCodePrefillFailed
		}
		return s.endMirrorPrefillRun(ctx, run, routing.MirrorPrefillFailed, code, notify)
	case mirrorReportDone:
		return s.fanOutPrefill(ctx, *in, run, res.Artifacts, notify)
	}
	return nil
}

// ingestRunningPrefill records a running report's progress: progressed (its
// results or state changed) or an artifact path count above the run's last
// seen one (a long Hugging Face entry reports files, not results, for
// hours). The count is remembered whenever it changes, a drop included (a
// resolver that restarted the run counts from scratch, and its next rise is
// progress); a rise only once its progress is stored. Called with prefillMu
// held.
func (s *Service) ingestRunningPrefill(ctx context.Context, run *routing.MirrorPrefillRun, artifacts []AgentMirrorArtifacts, progressed bool, now time.Time) error {
	paths := 0
	for _, a := range artifacts {
		paths += len(a.Paths)
	}
	last, seen := s.mirror.prefillPaths[run.ID]
	if grew := paths > last; progressed || grew {
		run.ProgressAt = &now
		if err := s.routes.UpdateMirrorPrefillRun(ctx, *run); err != nil {
			return err
		}
	}
	if !seen || paths != last {
		if s.mirror.prefillPaths == nil {
			s.mirror.prefillPaths = map[string]int{}
		}
		s.mirror.prefillPaths[run.ID] = paths
	}
	return nil
}

// mirrorPrefillResults converts reported entry results: positions within the
// list bound, each once, state ok or failed, code and message clamped; by
// position. Each result takes its entry's type and spec from list, the run's
// snapshot of the prefill list (both stay empty for a position past it).
func mirrorPrefillResults(entries []AgentMirrorPrefillEntryResult, list []routing.MirrorPrefillEntry) []routing.MirrorPrefillResult {
	out := make([]routing.MirrorPrefillResult, 0, len(entries))
	seen := map[int]bool{}
	for _, e := range entries {
		if e.Index < 0 || e.Index >= maxMirrorPrefillEntries || seen[e.Index] || (e.State != mirrorEntryOK && e.State != mirrorReportFailed) {
			continue
		}
		seen[e.Index] = true
		r := routing.MirrorPrefillResult{
			Position: e.Index, State: e.State,
			Code: clampText(e.Code, maxStorageErrorCodeLen), Message: clampText(e.Message, maxStorageErrorMessageLen),
		}
		if e.Index < len(list) {
			r.Type, r.Spec = list[e.Index].Type, list[e.Index].Spec
		}
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b routing.MirrorPrefillResult) int { return cmp.Compare(a.Position, b.Position) })
	return out
}

// mirrorArtifactGroup is the paths of one source one holder took.
type mirrorArtifactGroup struct {
	holder string
	paths  []string
}

// fanOutPrefill finishes the resolving phase of a run its resolver reported
// done: over maxMirrorPrefillPaths paths, or artifacts over
// maxMirrorPrefillPathBytes encoded, fail it (mirror.prefill_too_large);
// otherwise each other server serving a source gets one fill
// (planMirrorFills) and the run is filling, or done when nothing is to fill.
// The fills are written before the state, so a store error leaves the run
// resolving and the repeated report writes them again.
func (s *Service) fanOutPrefill(ctx context.Context, in mirrorDocInputs, run *routing.MirrorPrefillRun, artifacts []AgentMirrorArtifacts, notify map[string]bool) error {
	paths := 0
	for _, a := range artifacts {
		paths += len(a.Paths)
	}
	raw, err := json.Marshal(artifacts)
	if err != nil {
		return err
	}
	if paths > maxMirrorPrefillPaths || len(raw) > maxMirrorPrefillPathBytes {
		return s.endMirrorPrefillRun(ctx, run, routing.MirrorPrefillFailed, mirrorCodePrefillTooLarge, notify)
	}
	now := s.clock().UTC()
	// The run leaves resolving: its running path count is no longer read.
	delete(s.mirror.prefillPaths, run.ID)
	fills := s.planMirrorFills(in, run.ResolverServerID, artifacts)
	for i := range fills {
		// Undelivered: stampMirrorDelivery starts its clock.
		if err := s.routes.PutMirrorPrefillFill(ctx, run.ID, fills[i]); err != nil {
			return err
		}
	}
	notify[run.ResolverServerID] = true
	run.Fills, run.ProgressAt = fills, &now
	if len(fills) == 0 {
		run.State, run.FinishedAt = routing.MirrorPrefillDone, &now
		return s.routes.UpdateMirrorPrefillRun(ctx, *run)
	}
	for _, f := range fills {
		notify[f.ServerID] = true
	}
	run.State = routing.MirrorPrefillFilling
	return s.routes.UpdateMirrorPrefillRun(ctx, *run)
}

// planMirrorFills derives the fills of a finished resolve. The artifacts are
// grouped per source and holder (an empty holder is the resolver, Ruling
// R-P2; paths are the decoded store keys as reported, each once per source).
// Every server serving a source (mirrorServers) other than a holder of all
// of its paths gets one fill per source -- the agent and the store key a
// fill by (run, server, source) -- with the paths it does not hold itself;
// its holder is the group (of another holder) with the most of them, then
// the lowest holder id. A path that group lacks is taken by the agent from
// that holder's store or upstream all the same. A source the run's sources
// do not know by name is skipped. Fills come by server id, then source.
func (s *Service) planMirrorFills(in mirrorDocInputs, resolverID string, artifacts []AgentMirrorArtifacts) []routing.MirrorPrefillFill {
	groups := groupMirrorArtifacts(artifacts, resolverID)
	byName := make(map[string]routing.MirrorSource, len(in.st.sources))
	for _, src := range in.st.sources {
		byName[src.Name] = src
	}
	serving := s.mirrorServers(in)
	fills := []routing.MirrorPrefillFill{}
	for _, name := range slices.Sorted(maps.Keys(groups)) {
		src, ok := byName[name]
		if !ok {
			continue
		}
		for _, sv := range serving[src.ID] {
			if f, ok := mirrorFillFor(sv.srv.ID, name, groups[name]); ok {
				fills = append(fills, f)
			}
		}
	}
	routing.SortMirrorPrefillFills(fills)
	return fills
}

// groupMirrorArtifacts groups reported artifacts per source name and holder
// (an empty holder is the resolver), each path once per source.
func groupMirrorArtifacts(artifacts []AgentMirrorArtifacts, resolverID string) map[string][]mirrorArtifactGroup {
	groups := map[string][]mirrorArtifactGroup{} // by source name
	seen := map[string]bool{}                    // source \x00 path
	for _, a := range artifacts {
		holder := a.HolderServerID
		if holder == "" {
			holder = resolverID
		}
		list := groups[a.Source]
		gi := slices.IndexFunc(list, func(g mirrorArtifactGroup) bool { return g.holder == holder })
		if gi < 0 {
			list = append(list, mirrorArtifactGroup{holder: holder})
			gi = len(list) - 1
		}
		for _, p := range a.Paths {
			if p == "" || seen[a.Source+"\x00"+p] {
				continue
			}
			seen[a.Source+"\x00"+p] = true
			list[gi].paths = append(list[gi].paths, p)
		}
		groups[a.Source] = list
	}
	return groups
}

// mirrorFillFor is the fill of source name for server serverID: the paths of
// every group it does not hold itself, from the group (of another holder)
// with the most of them, then the lowest holder id. ok is false when it
// holds all of them.
func mirrorFillFor(serverID, name string, groups []mirrorArtifactGroup) (routing.MirrorPrefillFill, bool) {
	var paths []string
	holder, best := "", -1
	for _, g := range groups {
		if g.holder == serverID || len(g.paths) == 0 {
			continue
		}
		paths = append(paths, g.paths...)
		if len(g.paths) > best || (len(g.paths) == best && g.holder < holder) {
			holder, best = g.holder, len(g.paths)
		}
	}
	if len(paths) == 0 {
		return routing.MirrorPrefillFill{}, false
	}
	return routing.MirrorPrefillFill{
		ServerID: serverID, SourceName: name, HolderServerID: holder, Paths: paths, State: mirrorFillQueued,
	}, true
}

// ingestFillResult applies serverID's report of its fill of a filling run:
// progress, then the terminal outcome, which takes the fill out of its
// server's document.
func (s *Service) ingestFillResult(ctx context.Context, run *routing.MirrorPrefillRun, serverID string, fr AgentMirrorFillResult, notify map[string]bool) error {
	i := slices.IndexFunc(run.Fills, func(f routing.MirrorPrefillFill) bool { return f.ServerID == serverID && f.SourceName == fr.Source })
	if i < 0 || isTerminalMirrorFill(run.Fills[i].State) {
		return nil
	}
	var state string
	switch fr.State {
	case mirrorReportRunning:
		state = mirrorFillRunning
	case mirrorReportDone:
		state = mirrorFillDone
	case mirrorReportFailed:
		state = mirrorFillFailed
	default:
		return nil
	}
	cur := run.Fills[i]
	next := cur
	limit := len(cur.Paths)
	next.State, next.Code = state, clampText(fr.Code, maxStorageErrorCodeLen)
	next.Done, next.Failed = min(max(fr.Done, 0), limit), min(max(fr.Failed, 0), limit)
	if next.State == cur.State && next.Code == cur.Code && next.Done == cur.Done && next.Failed == cur.Failed {
		return nil
	}
	now := s.clock().UTC()
	next.ProgressAt = &now
	if err := s.routes.PutMirrorPrefillFill(ctx, run.ID, next); err != nil {
		return err
	}
	run.Fills[i] = next
	if isTerminalMirrorFill(state) {
		notify[serverID] = true
	}
	// A fill's progress is its run's.
	run.ProgressAt = &now
	return s.routes.UpdateMirrorPrefillRun(ctx, *run)
}

// completeFilledRun ends a filling run done once every fill is terminal.
func (s *Service) completeFilledRun(ctx context.Context, run *routing.MirrorPrefillRun) error {
	if run.State != routing.MirrorPrefillFilling || slices.ContainsFunc(run.Fills, func(f routing.MirrorPrefillFill) bool { return !isTerminalMirrorFill(f.State) }) {
		return nil
	}
	now := s.clock().UTC()
	run.State, run.FinishedAt, run.ProgressAt = routing.MirrorPrefillDone, &now, &now
	return s.routes.UpdateMirrorPrefillRun(ctx, *run)
}

// ingestCacheDeleteResults finishes serverID's active cache deletes it
// reports done or failed, with their counts; that takes them out of its
// document.
func (s *Service) ingestCacheDeleteResults(ctx context.Context, serverID string, results []AgentMirrorCacheDeleteResult, notify map[string]bool) error {
	if len(results) == 0 {
		return nil
	}
	active, err := s.routes.ActiveMirrorCacheDeletes(ctx)
	if err != nil {
		return err
	}
	var first mirrorFirstErr
	for _, r := range results {
		i := slices.IndexFunc(active, func(d routing.MirrorCacheDelete) bool { return d.ID == r.ID && d.ServerID == serverID })
		if i < 0 {
			continue
		}
		finished, err := s.ingestCacheDeleteResult(ctx, active[i], r)
		first.keep(err)
		if finished {
			active = slices.Delete(active, i, i+1)
			notify[serverID] = true
		}
	}
	return first.err
}

// ingestCacheDeleteResult applies one result to the active delete d. A
// running report is its progress (mirror.delete_stalled), recorded at most
// every mirrorDeleteProgressEvery; a done or failed one finishes it
// (finished); any other state says nothing.
func (s *Service) ingestCacheDeleteResult(ctx context.Context, d routing.MirrorCacheDelete, r AgentMirrorCacheDeleteResult) (finished bool, err error) {
	now := s.clock().UTC()
	switch r.State {
	case mirrorReportRunning:
		if p := d.ProgressAt; p == nil || now.Sub(*p) >= mirrorDeleteProgressEvery {
			return false, s.routes.MarkMirrorCacheDeleteProgress(ctx, r.ID, now)
		}
		return false, nil
	case routing.MirrorCacheDeleteDone, routing.MirrorCacheDeleteFailed:
		err := s.routes.FinishMirrorCacheDelete(ctx, r.ID, r.State, "", int64(max(r.Entries, 0)), max(r.Bytes, 0), now)
		return err == nil, err
	}
	return false, nil // an unknown or empty state says nothing
}

// ---- reconciliation ----

// reconcileMirrorPrefill re-checks the active runs and cache deletes:
//   - a run whose profile is gone fails (mirror.not_found);
//   - a queued or resolving run without progress for mirrorPrefillStallAfter
//     fails (mirror.prefill_stalled);
//   - a queued or resolving run whose resolver is no longer eligible fails
//     (mirror.resolver_lost);
//   - a filling run's open fill fails at once when its server is gone, lacks
//     mirror_serve or no longer serves the source (mirror.source_unknown),
//     and when it stalled (mirror.prefill_stalled), each on its own; a
//     filling run whose fills are all terminal is done, whatever ended
//     them (completeFilledRun);
//   - a cache delete fails at once when its server is known to lack
//     mirror_serve or lost the storage role (mirror.source_unknown, as a
//     fill there does), and without a report for mirrorPrefillStallAfter
//     (mirror.delete_stalled);
//   - the work the documents now carry for the first time starts its clock
//     (stampMirrorDelivery).
//
// Best effort: a store error is logged and the next hook retries.
func (s *Service) reconcileMirrorPrefill(ctx context.Context) {
	notify := map[string]bool{}
	s.mirror.prefillMu.Lock()
	err := s.reconcileMirrorPrefillLocked(ctx, notify)
	s.mirror.prefillMu.Unlock()
	if err != nil {
		slog.Warn("mirror: reconciling the prefill runs failed", "err", err)
	}
	s.publishMirrorWork(notify)
}

func (s *Service) reconcileMirrorPrefillLocked(ctx context.Context, notify map[string]bool) error {
	runs, err := s.routes.ActiveMirrorPrefillRuns(ctx)
	if err != nil {
		return err
	}
	deletes, err := s.routes.ActiveMirrorCacheDeletes(ctx)
	if err != nil || (len(runs) == 0 && len(deletes) == 0) {
		return err
	}
	in, err := s.loadMirrorDocBase(ctx)
	if err != nil {
		return err
	}
	in.runs, in.deletes = runs, deletes
	rc := &mirrorReconcile{
		in: in, serving: s.mirrorServers(in), now: s.clock().UTC(), notify: notify,
		byName: make(map[string]string, len(in.st.sources)), // source name → id
	}
	for _, src := range in.st.sources {
		rc.byName[src.Name] = src.ID
	}
	for i := range in.runs {
		s.reconcileRun(ctx, rc, &in.runs[i])
	}
	rc.in.deletes = s.reconcileDeletes(ctx, rc)
	rc.first.keep(s.stampMirrorDelivery(ctx, rc.in, rc.now))
	return rc.first.err
}

// mirrorReconcile is the state of one reconcile pass.
type mirrorReconcile struct {
	in      mirrorDocInputs
	serving map[string][]mirrorServing
	byName  map[string]string
	now     time.Time
	notify  map[string]bool
	first   mirrorFirstErr
}

// reconcileRun applies the reconcile rules to one active run.
func (s *Service) reconcileRun(ctx context.Context, rc *mirrorReconcile, run *routing.MirrorPrefillRun) {
	prof, ok := rc.in.st.profile(run.ProfileID)
	if !ok {
		rc.first.keep(s.endMirrorPrefillRun(ctx, run, routing.MirrorPrefillFailed, ErrMirrorNotFound.Error(), rc.notify))
		return
	}
	switch run.State {
	case routing.MirrorPrefillQueued, routing.MirrorPrefillResolving:
		s.reconcileResolving(ctx, rc, run, prof)
	case routing.MirrorPrefillFilling:
		s.reconcileFilling(ctx, rc, run)
	}
}

// reconcileResolving fails a queued or resolving run that stalled or lost
// its resolver.
func (s *Service) reconcileResolving(ctx context.Context, rc *mirrorReconcile, run *routing.MirrorPrefillRun, prof routing.MirrorProfile) {
	if mirrorStalled(rc.now, run.ProgressAt) {
		rc.first.keep(s.endMirrorPrefillRun(ctx, run, routing.MirrorPrefillFailed, mirrorCodePrefillStalled, rc.notify))
		return
	}
	served := 0
	if resolver, ok := rc.in.servers[run.ResolverServerID]; ok {
		var err error
		if served, err = s.mirrorResolverServes(ctx, rc.in, rc.serving, resolver, prof, run.Entries, false); err != nil {
			rc.first.keep(err)
			return
		}
	}
	if served == 0 {
		rc.first.keep(s.endMirrorPrefillRun(ctx, run, routing.MirrorPrefillFailed, mirrorCodeResolverLost, rc.notify))
	}
}

// reconcileFilling fails the open fills of a filling run whose server no
// longer serves the source or that stalled, then completes the run when all
// its fills are terminal.
func (s *Service) reconcileFilling(ctx context.Context, rc *mirrorReconcile, run *routing.MirrorPrefillRun) {
	// mirrorServers counts a server while it holds the storage
	// role, is not known to lack mirror_serve and serves the
	// source: a deleted server, one that lost mirror_serve or
	// one that stopped serving the source fails its fill at once.
	rc.first.keep(s.failOpenFills(ctx, run, mirrorCodeSourceUnknown, func(f routing.MirrorPrefillFill) bool {
		id, ok := rc.byName[f.SourceName]
		return !ok || !slices.ContainsFunc(rc.serving[id], func(sv mirrorServing) bool { return sv.srv.ID == f.ServerID })
	}, rc.notify))
	// A stalled fill fails on its own, like a fill its agent
	// reported failed; the completion rule then decides the run,
	// so the outcome does not depend on the order fills stall in.
	rc.first.keep(s.failOpenFills(ctx, run, mirrorCodePrefillStalled, func(f routing.MirrorPrefillFill) bool {
		return mirrorStalled(rc.now, f.ProgressAt)
	}, rc.notify))
	rc.first.keep(s.completeFilledRun(ctx, run))
}

// reconcileDeletes fails the active cache deletes whose server cannot carry
// them or that stalled, and returns the ones still live.
func (s *Service) reconcileDeletes(ctx context.Context, rc *mirrorReconcile) []routing.MirrorCacheDelete {
	live := rc.in.deletes[:0:0]
	for _, d := range rc.in.deletes {
		code := ""
		switch srv, ok := rc.in.servers[d.ServerID]; {
		case ok && !s.mirrorWorkAges(srv):
			// Known to lack mirror_serve (created while its declaration
			// was unknown) or without the storage role: no section will
			// carry it, so it fails at once, as such a fill does.
			code = mirrorCodeSourceUnknown
		case ok && d.Exact && s.agentLacks(srv.ID, AgentFeatureMirrorCacheList):
			// An exact delete travels only to a server declaring
			// mirror_cache_list (addDeletes); one known to lack it --
			// downgraded after the delete was queued -- never gets it.
			// An unknown declaration keeps it waiting (held back, so
			// its clock does not start).
			code = mirrorCodeCacheListUnsupported
		case mirrorStalled(rc.now, d.ProgressAt):
			code = mirrorCodeDeleteStalled
		}
		if code == "" {
			live = append(live, d)
			continue
		}
		if err := s.routes.FinishMirrorCacheDelete(ctx, d.ID, routing.MirrorCacheDeleteFailed, code, 0, 0, rc.now); err != nil {
			rc.first.keep(err)
			live = append(live, d)
			continue
		}
		rc.notify[d.ServerID] = true
	}
	return live
}

// mirrorStalled reports whether progress (nil: the work was never
// delivered, so its clock has not started) lies more than
// mirrorPrefillStallAfter before now.
func mirrorStalled(now time.Time, progress *time.Time) bool {
	return progress != nil && now.Sub(*progress) > mirrorPrefillStallAfter
}

// stampMirrorDelivery starts the clock (ProgressAt) of the queued runs,
// open fills and cache deletes that a document now carries for the first
// time: for every server with such undelivered work, its work arrays are
// derived as its document derives them (addMirrorWork), and what they hold
// is delivered. The selection depends only on the stored state, so it holds
// whether or not the agent fetches its document: an offline server's work
// is delivered (and later stalls), work the budget holds back is not, and
// neither is work for a server without the storage role or known to lack
// mirror_serve (mirrorWorkAges; an unknown declaration ages).
// in.runs and in.deletes must be the active work after this reconcile; the
// stamps are applied to them too. Called with prefillMu held.
func (s *Service) stampMirrorDelivery(ctx context.Context, in mirrorDocInputs, now time.Time) error {
	pending, runIndex := undeliveredMirrorServers(in)
	for _, id := range slices.Sorted(maps.Keys(pending)) {
		// Work ages once a storage.mirror section can carry it
		// (mirrorWorkAges: an unknown declaration counts as carried, a
		// known-lacking one or no storage role does not).
		srv, ok := in.servers[id]
		if !ok || !s.mirrorWorkAges(srv) {
			continue
		}
		sec := &AgentMirrorServeSectionDTO{Prefill: []AgentMirrorPrefillRunDTO{}, Fills: []AgentMirrorFillDTO{}, CacheDeletes: []AgentMirrorCacheDeleteDTO{}, CacheEntryDeletes: []AgentMirrorCacheEntryDeleteDTO{}}
		if err := s.addMirrorWork(ctx, sec, srv, in); err != nil {
			return err
		}
		if err := s.stampMirrorSection(ctx, in, runIndex, id, sec, now); err != nil {
			return err
		}
	}
	return nil
}

// undeliveredMirrorServers returns the servers with work no document carried
// yet (queued runs, open fills and cache deletes without ProgressAt), and
// the index of each active run by id.
func undeliveredMirrorServers(in mirrorDocInputs) (pending map[string]bool, runIndex map[string]int) {
	pending = map[string]bool{}
	runIndex = make(map[string]int, len(in.runs))
	for i, run := range in.runs {
		runIndex[run.ID] = i
		markUndeliveredRun(run, pending)
	}
	for _, d := range in.deletes {
		if d.ProgressAt == nil {
			pending[d.ServerID] = true
		}
	}
	return pending, runIndex
}

// markUndeliveredRun marks in pending the servers of run's work that no
// document carried yet: a queued run's resolver, a filling run's open fills'
// servers.
func markUndeliveredRun(run routing.MirrorPrefillRun, pending map[string]bool) {
	switch run.State {
	case routing.MirrorPrefillQueued:
		if run.ProgressAt == nil {
			pending[run.ResolverServerID] = true
		}
	case routing.MirrorPrefillFilling:
		for _, f := range run.Fills {
			if !isTerminalMirrorFill(f.State) && f.ProgressAt == nil {
				pending[f.ServerID] = true
			}
		}
	}
}

// stampMirrorSection starts the clock of the work sec carries for server id:
// its prefill runs, fills and cache deletes that had none.
func (s *Service) stampMirrorSection(ctx context.Context, in mirrorDocInputs, runIndex map[string]int, id string, sec *AgentMirrorServeSectionDTO, now time.Time) error {
	for _, item := range sec.Prefill {
		run := &in.runs[runIndex[item.RunID]]
		if run.ProgressAt != nil {
			continue
		}
		run.ProgressAt = &now
		if err := s.routes.UpdateMirrorPrefillRun(ctx, *run); err != nil {
			return err
		}
	}
	for _, item := range sec.Fills {
		if err := s.stampMirrorFill(ctx, &in.runs[runIndex[item.RunID]], id, item.Source, now); err != nil {
			return err
		}
	}
	ids := make([]string, 0, mirrorDeleteCount(sec))
	for _, item := range sec.CacheDeletes {
		ids = append(ids, item.ID)
	}
	for _, item := range sec.CacheEntryDeletes {
		ids = append(ids, item.ID)
	}
	for _, id := range ids {
		i := slices.IndexFunc(in.deletes, func(d routing.MirrorCacheDelete) bool { return d.ID == id })
		if i < 0 || in.deletes[i].ProgressAt != nil {
			continue
		}
		in.deletes[i].ProgressAt = &now
		if err := s.routes.MarkMirrorCacheDeleteProgress(ctx, id, now); err != nil {
			return err
		}
	}
	return nil
}

// stampMirrorFill starts the clock of server id's fill of source in run,
// unless it has one.
func (s *Service) stampMirrorFill(ctx context.Context, run *routing.MirrorPrefillRun, id, source string, now time.Time) error {
	i := slices.IndexFunc(run.Fills, func(f routing.MirrorPrefillFill) bool { return f.ServerID == id && f.SourceName == source })
	if i < 0 || run.Fills[i].ProgressAt != nil {
		return nil
	}
	run.Fills[i].ProgressAt = &now
	return s.routes.PutMirrorPrefillFill(ctx, run.ID, run.Fills[i])
}

// failOpenFills fails the open fills of run that match with code.
func (s *Service) failOpenFills(ctx context.Context, run *routing.MirrorPrefillRun, code string, match func(routing.MirrorPrefillFill) bool, notify map[string]bool) error {
	for i, f := range run.Fills {
		if isTerminalMirrorFill(f.State) || !match(f) {
			continue
		}
		now := s.clock().UTC()
		f.State, f.Code, f.ProgressAt = mirrorFillFailed, code, &now
		if err := s.routes.PutMirrorPrefillFill(ctx, run.ID, f); err != nil {
			return err
		}
		run.Fills[i] = f
		notify[f.ServerID] = true
	}
	return nil
}

// ---- cache deletes ----

// DeleteMirrorCache queues a delete of a source's cache entries below prefix
// ("" = all of the source) on a storage server, for its managers
// (authorizeStorageManage). The server must serve some source and its
// agent must not be known to lack mirror_serve (else
// ErrMirrorConfigInvalid); the source is named as the agent stores it, so
// the cache of a source the server no longer serves can go too. An exact
// delete (prefix names one key) needs an agent known to declare
// mirror_cache_list, else ErrMirrorCacheListUnsupported: an older agent
// ignores exact and would delete every key starting with prefix. It
// travels in the server's document until the agent reports it done or
// failed, or fails mirror.delete_stalled when the agent has not reported on
// it for mirrorPrefillStallAfter after its document carried it.
func (s *Service) DeleteMirrorCache(ctx context.Context, p auth.Token, serverID, source, prefix string, exact bool) (MirrorCacheDeleteDTO, error) {
	srv, err := s.authorizeStorageManage(ctx, p, serverID)
	if err != nil {
		return MirrorCacheDeleteDTO{}, err
	}
	if !validMirrorSourceName(source) {
		return MirrorCacheDeleteDTO{}, fmt.Errorf("%w: source %q", ErrMirrorConfigInvalid, source)
	}
	if !validMirrorCacheText(prefix) {
		return MirrorCacheDeleteDTO{}, fmt.Errorf("%w: prefix too long or not printable text", ErrMirrorConfigInvalid)
	}
	if exact && prefix == "" {
		return MirrorCacheDeleteDTO{}, fmt.Errorf("%w: an exact delete names one key", ErrMirrorConfigInvalid)
	}
	if err := s.checkMirrorCacheServer(ctx, srv); err != nil {
		return MirrorCacheDeleteDTO{}, err
	}
	if exact && !s.agentHas(srv.ID, AgentFeatureMirrorCacheList) {
		return MirrorCacheDeleteDTO{}, fmt.Errorf("%w: the agent of %s cannot delete one cache entry exactly", ErrMirrorCacheListUnsupported, srv.Name)
	}
	d := routing.MirrorCacheDelete{
		ID: "mcdl_" + compactRandomHex(16), ServerID: srv.ID, SourceName: source, Prefix: prefix, Exact: exact,
		State: routing.MirrorCacheDeleteQueued, CreatedAt: s.clock().UTC(),
	}
	if err := s.routes.CreateMirrorCacheDelete(ctx, d); err != nil {
		return MirrorCacheDeleteDTO{}, mirrorStoreErr(err)
	}
	s.transferDocumentChanged(srv.ID)
	// Records its delivery (stampMirrorDelivery).
	s.reconcileMirrorPrefill(ctx)
	return MirrorCacheDeleteDTO{
		ID: d.ID, ServerID: d.ServerID, Source: d.SourceName, Prefix: d.Prefix, Exact: d.Exact, State: d.State, CreatedAt: d.CreatedAt,
	}, nil
}
