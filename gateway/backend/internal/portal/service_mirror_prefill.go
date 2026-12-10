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
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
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
// makes no progress for mirrorPrefillStallAfter (mirror.prefill_stalled; a
// fill stalls alike). Entry failures do not fail a run: it ends done and
// counts them. Progress is any report that changes a run or fill (its
// state, entry results or counts), recorded as its ProgressAt.
//
// Every state change runs under mirrorRuntime.prefillMu and publishes the
// documents it changed. Eligibility is re-checked (reconcileMirrorPrefill) on
// every mirror config write, on every report carrying a mirror part, on a
// changed storage or mirror capability block and when a server's
// mirror_serve declaration flips or first becomes known; there is no timer.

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
)

// mirrorPrefillStallAfter is how long an active run or open fill may go
// without progress before it fails, so a server that went offline for good
// cannot block its profile.
const mirrorPrefillStallAfter = 6 * time.Hour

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
	maxMirrorCachePrefixBytes = 1024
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
		served, err := s.mirrorResolverServes(ctx, in, serving, in.servers[id], prof, true)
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
//   - reports a mirror block that lists every prefill entry's type with its
//     prefill tool usable;
//   - has effective internet: its settings' internet AND the block's;
//   - serves at least one of the profile's sources (only a serving server's
//     document carries prefill runs);
//   - reaches, for every profile source it does not serve, at least one
//     other server serving it (the copy network rule).
func (s *Service) mirrorResolverServes(ctx context.Context, in mirrorDocInputs, serving map[string][]mirrorServing, srv routing.AIServer, prof routing.MirrorProfile, strict bool) (int, error) {
	if !srv.HasRole(routing.ServerRoleStorage) {
		return 0, nil
	}
	if (strict && !s.agentHas(srv.ID, AgentFeatureMirrorServe)) || (!strict && s.agentLacks(srv.ID, AgentFeatureMirrorServe)) {
		return 0, nil
	}
	set, ok := in.st.settingsOf(srv.ID)
	if !ok || !set.Internet {
		return 0, nil
	}
	caps, _, err := s.mirrorCapsOf(ctx, srv.ID)
	if err != nil || caps == nil || !caps.Internet || !mirrorCapsResolve(*caps, prof.Prefill) {
		return 0, err
	}
	served := 0
	for _, ps := range prof.Sources {
		_, servable := in.configs[ps.SourceID]
		if servable && slices.ContainsFunc(set.Sources, func(ss routing.StorageMirrorSource) bool { return ss.SourceID == ps.SourceID }) {
			served++
			continue
		}
		reached := false
		for _, sv := range serving[ps.SourceID] {
			if sv.srv.ID == srv.ID {
				continue
			}
			ep, err := s.mirrorEndpoint(ctx, sv.srv, srv)
			if err != nil {
				return 0, err
			}
			if ep != nil {
				reached = true
				break
			}
		}
		if !reached {
			return 0, nil
		}
	}
	return served, nil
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
	run, names, err := func() (routing.MirrorPrefillRun, map[string]string, error) {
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
		return run, serverNamesOf(in.servers), err
	}()
	s.mirror.prefillMu.Unlock()
	s.publishMirrorWork(notify)
	if err != nil {
		return MirrorPrefillRunDTO{}, err
	}
	return mirrorPrefillRunDTO(run, names), nil
}

// startMirrorPrefillLocked records a run of prof on the chosen resolver and
// marks the resolver for publishing. A manual start without a resolver is
// ErrMirrorNoResolver; a list_changed one records a failed run
// (mirror.no_resolver) instead. Called with prefillMu held.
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
		ID: "mpfr_" + compactRandomHex(16), ProfileID: prof.ID, TriggerKind: trigger, CreatedAt: now, ProgressAt: &now,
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

// restartMirrorPrefill follows a changed prefill list of a stored profile:
// its active run is superseded (failed, mirror.prefill_superseded) and, while
// the list holds entries, a list_changed run starts. It returns the servers
// whose documents changed, for the caller's publish (UpdateMirrorProfile runs
// it under writeMu).
func (s *Service) restartMirrorPrefill(ctx context.Context, profileID string) ([]string, error) {
	s.mirror.prefillMu.Lock()
	defer s.mirror.prefillMu.Unlock()
	notify := map[string]bool{}
	err := func() error {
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
		_, err = s.startMirrorPrefillLocked(ctx, in, prof, rest, routing.MirrorPrefillTriggerListChanged, notify)
		return err
	}()
	return slices.Sorted(maps.Keys(notify)), err
}

// endMirrorPrefillRun gives a run a terminal state and code and marks the
// servers whose documents carried it: its resolver while it resolved, the
// servers of its open fills while it filled.
func (s *Service) endMirrorPrefillRun(ctx context.Context, run *routing.MirrorPrefillRun, state, code string, notify map[string]bool) error {
	switch run.State {
	case routing.MirrorPrefillQueued, routing.MirrorPrefillResolving:
		notify[run.ResolverServerID] = true
	case routing.MirrorPrefillFilling:
		for _, f := range run.Fills {
			if !isTerminalMirrorFill(f.State) {
				notify[f.ServerID] = true
			}
		}
	}
	now := s.clock().UTC()
	run.State, run.Code, run.FinishedAt, run.ProgressAt = state, code, &now, &now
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
	out := make([]MirrorPrefillRunDTO, 0, len(runs))
	for _, run := range runs {
		out = append(out, mirrorPrefillRunDTO(run, names))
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

func mirrorPrefillRunDTO(run routing.MirrorPrefillRun, names map[string]string) MirrorPrefillRunDTO {
	dto := MirrorPrefillRunDTO{
		ID: run.ID, ProfileID: run.ProfileID, ResolverServerID: run.ResolverServerID, ResolverName: names[run.ResolverServerID],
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
		dto.Fills = append(dto.Fills, MirrorPrefillFillDTO{
			ServerID: f.ServerID, Name: names[f.ServerID], Source: f.SourceName, HolderServerID: f.HolderServerID,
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
	if rep == nil || (len(rep.Prefill) == 0 && len(rep.Fills) == 0 && len(rep.CacheDeletes) == 0) {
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
	var firstErr error
	keep := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if len(rep.Prefill) > 0 || len(rep.Fills) > 0 {
		runs, err := s.routes.ActiveMirrorPrefillRuns(ctx)
		if err != nil {
			return err
		}
		byID := make(map[string]*routing.MirrorPrefillRun, len(runs))
		for i := range runs {
			byID[runs[i].ID] = &runs[i]
		}
		var in *mirrorDocInputs // loaded for the first run the resolver finished
		for _, res := range rep.Prefill {
			run, ok := byID[res.RunID]
			if !ok || run.ResolverServerID != serverID || (run.State != routing.MirrorPrefillQueued && run.State != routing.MirrorPrefillResolving) {
				continue
			}
			if res.State == mirrorReportDone && in == nil {
				loaded, err := s.loadMirrorDocInputs(ctx)
				if err != nil {
					keep(err)
					continue
				}
				in = &loaded
			}
			keep(s.ingestPrefillResult(ctx, in, run, res, notify))
		}
		filled := map[string]bool{}
		for _, fr := range rep.Fills {
			run, ok := byID[fr.RunID]
			if !ok || run.State != routing.MirrorPrefillFilling {
				continue
			}
			keep(s.ingestFillResult(ctx, run, serverID, fr, notify))
			filled[run.ID] = true
		}
		for _, id := range slices.Sorted(maps.Keys(filled)) {
			keep(s.completeFilledRun(ctx, byID[id]))
		}
	}
	keep(s.ingestCacheDeleteResults(ctx, serverID, rep.CacheDeletes, notify))
	return firstErr
}

// ingestPrefillResult applies the resolver's report of one of its runs: the
// first report makes it resolving, the entry results are stored as they
// change, and a terminal report fails it or fans it out (fanOutPrefill). in
// is set for a done report.
func (s *Service) ingestPrefillResult(ctx context.Context, in *mirrorDocInputs, run *routing.MirrorPrefillRun, res AgentMirrorPrefillResult, notify map[string]bool) error {
	if res.State != mirrorReportRunning && res.State != mirrorReportDone && res.State != mirrorReportFailed {
		return nil
	}
	now := s.clock().UTC()
	progressed := false
	// A running report never shrinks the results: the agent defers a
	// result its report has no room for as a bare running one
	// (transfer.BoundPrefillReport).
	if results := mirrorPrefillResults(res.Entries); !slices.Equal(results, run.Results) &&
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
		if !progressed {
			return nil
		}
		run.ProgressAt = &now
		return s.routes.UpdateMirrorPrefillRun(ctx, *run)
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

// mirrorPrefillResults converts reported entry results: positions within the
// list bound, each once, state ok or failed, code and message clamped; by
// position.
func mirrorPrefillResults(entries []AgentMirrorPrefillEntryResult) []routing.MirrorPrefillResult {
	out := make([]routing.MirrorPrefillResult, 0, len(entries))
	seen := map[int]bool{}
	for _, e := range entries {
		if e.Index < 0 || e.Index >= maxMirrorPrefillEntries || seen[e.Index] || (e.State != mirrorEntryOK && e.State != mirrorReportFailed) {
			continue
		}
		seen[e.Index] = true
		out = append(out, routing.MirrorPrefillResult{
			Position: e.Index, State: e.State,
			Code: clampText(e.Code, maxStorageErrorCodeLen), Message: clampText(e.Message, maxStorageErrorMessageLen),
		})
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
	fills := s.planMirrorFills(in, run.ResolverServerID, artifacts)
	for i := range fills {
		fills[i].ProgressAt = &now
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
			var paths []string
			holder, best := "", -1
			for _, g := range groups[name] {
				if g.holder == sv.srv.ID || len(g.paths) == 0 {
					continue
				}
				paths = append(paths, g.paths...)
				if len(g.paths) > best || (len(g.paths) == best && g.holder < holder) {
					holder, best = g.holder, len(g.paths)
				}
			}
			if len(paths) == 0 {
				continue
			}
			fills = append(fills, routing.MirrorPrefillFill{
				ServerID: sv.srv.ID, SourceName: name, HolderServerID: holder, Paths: paths, State: mirrorFillQueued,
			})
		}
	}
	routing.SortMirrorPrefillFills(fills)
	return fills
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
	var firstErr error
	for _, r := range results {
		if r.State != routing.MirrorCacheDeleteDone && r.State != routing.MirrorCacheDeleteFailed {
			continue
		}
		i := slices.IndexFunc(active, func(d routing.MirrorCacheDelete) bool { return d.ID == r.ID && d.ServerID == serverID })
		if i < 0 {
			continue
		}
		if err := s.routes.FinishMirrorCacheDelete(ctx, r.ID, r.State, int64(max(r.Entries, 0)), max(r.Bytes, 0), s.clock().UTC()); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		active = slices.Delete(active, i, i+1)
		notify[serverID] = true
	}
	return firstErr
}

// ---- reconciliation ----

// reconcileMirrorPrefill re-checks the active runs:
//   - a run whose profile is gone fails (mirror.not_found);
//   - a run without progress for mirrorPrefillStallAfter fails
//     (mirror.prefill_stalled), with its open fills;
//   - a queued or resolving run whose resolver is no longer eligible fails
//     (mirror.resolver_lost);
//   - a filling run's open fill fails when it stalled (mirror.prefill_stalled)
//     or its server is gone, lacks mirror_serve or no longer serves the
//     source (mirror.source_unknown); a filling run whose fills are all
//     terminal is done.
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
	if err != nil || len(runs) == 0 {
		return err
	}
	in, err := s.loadMirrorDocInputs(ctx)
	if err != nil {
		return err
	}
	serving := s.mirrorServers(in)
	byName := make(map[string]string, len(in.st.sources)) // source name → id
	for _, src := range in.st.sources {
		byName[src.Name] = src.ID
	}
	var firstErr error
	keep := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	now := s.clock().UTC()
	for i := range runs {
		run := &runs[i]
		prof, ok := in.st.profile(run.ProfileID)
		if !ok {
			keep(s.endMirrorPrefillRun(ctx, run, routing.MirrorPrefillFailed, ErrMirrorNotFound.Error(), notify))
			continue
		}
		if mirrorStalled(now, run.ProgressAt, run.StartedAt, &run.CreatedAt) {
			keep(s.failOpenFills(ctx, run, mirrorCodePrefillStalled, func(routing.MirrorPrefillFill) bool { return true }, notify))
			keep(s.endMirrorPrefillRun(ctx, run, routing.MirrorPrefillFailed, mirrorCodePrefillStalled, notify))
			continue
		}
		switch run.State {
		case routing.MirrorPrefillQueued, routing.MirrorPrefillResolving:
			served := 0
			if resolver, ok := in.servers[run.ResolverServerID]; ok {
				if served, err = s.mirrorResolverServes(ctx, in, serving, resolver, prof, false); err != nil {
					keep(err)
					continue
				}
			}
			if served == 0 {
				keep(s.endMirrorPrefillRun(ctx, run, routing.MirrorPrefillFailed, mirrorCodeResolverLost, notify))
			}
		case routing.MirrorPrefillFilling:
			keep(s.failOpenFills(ctx, run, mirrorCodePrefillStalled, func(f routing.MirrorPrefillFill) bool {
				return mirrorStalled(now, f.ProgressAt, run.ProgressAt, &run.CreatedAt)
			}, notify))
			// mirrorServers counts a server while it holds the storage
			// role, is not known to lack mirror_serve and serves the
			// source: a deleted server, one that lost mirror_serve or
			// one that stopped serving the source fails its fill at once.
			keep(s.failOpenFills(ctx, run, mirrorCodeSourceUnknown, func(f routing.MirrorPrefillFill) bool {
				id, ok := byName[f.SourceName]
				return !ok || !slices.ContainsFunc(serving[id], func(sv mirrorServing) bool { return sv.srv.ID == f.ServerID })
			}, notify))
			keep(s.completeFilledRun(ctx, run))
		}
	}
	return firstErr
}

// mirrorStalled reports whether the latest known progress -- the first
// non-nil of the times given -- lies more than mirrorPrefillStallAfter
// before now.
func mirrorStalled(now time.Time, times ...*time.Time) bool {
	for _, t := range times {
		if t != nil {
			return now.Sub(*t) > mirrorPrefillStallAfter
		}
	}
	return false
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
// (authorizeStorageManage). The source is named as the store knows it, so
// the cache of a source the server no longer serves can go too. It travels
// in the server's document until the agent reports it done or failed.
func (s *Service) DeleteMirrorCache(ctx context.Context, p auth.Token, serverID, source, prefix string) (MirrorCacheDeleteDTO, error) {
	srv, err := s.authorizeStorageManage(ctx, p, serverID)
	if err != nil {
		return MirrorCacheDeleteDTO{}, err
	}
	if !validMirrorSourceName(source) {
		return MirrorCacheDeleteDTO{}, fmt.Errorf("%w: source %q", ErrMirrorConfigInvalid, source)
	}
	if len(prefix) > maxMirrorCachePrefixBytes || !utf8.ValidString(prefix) || strings.ContainsFunc(prefix, unicode.IsControl) {
		return MirrorCacheDeleteDTO{}, fmt.Errorf("%w: prefix too long or not printable text", ErrMirrorConfigInvalid)
	}
	d := routing.MirrorCacheDelete{
		ID: "mcdl_" + compactRandomHex(16), ServerID: srv.ID, SourceName: source, Prefix: prefix,
		State: routing.MirrorCacheDeleteQueued, CreatedAt: s.clock().UTC(),
	}
	s.mirror.prefillMu.Lock()
	err = s.routes.CreateMirrorCacheDelete(ctx, d)
	s.mirror.prefillMu.Unlock()
	if err != nil {
		return MirrorCacheDeleteDTO{}, mirrorStoreErr(err)
	}
	s.transferDocumentChanged(srv.ID)
	return MirrorCacheDeleteDTO{
		ID: d.ID, ServerID: d.ServerID, Source: d.SourceName, Prefix: d.Prefix, State: d.State, CreatedAt: d.CreatedAt,
	}, nil
}
