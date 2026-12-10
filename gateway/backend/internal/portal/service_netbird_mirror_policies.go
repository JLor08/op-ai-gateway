// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"log/slog"
	"op-ai-gateway/internal/netbird"
	"op-ai-gateway/internal/routing"
	"slices"
	"sort"
	"strconv"
	"strings"
)

const (
	// MirrorPolicyPrefix is the name prefix of the managed policy that lets AI
	// servers and peer storage servers reach one storage server's mirror
	// listener on the mesh: "op-gw-mirror-<storage server id>". It starts
	// with neither NetbirdManagedPolicyPrefix ("op-gw-access-"),
	// NetbirdRPCPolicyPrefix nor StoragePolicyPrefix, so the families never
	// count or delete each other's policies.
	MirrorPolicyPrefix = "op-gw-mirror-"
	// netbirdMirrorPolicyPurpose is the managedPolicyDescription purpose of
	// the per-storage-server "op-gw-mirror-<id>" policy.
	netbirdMirrorPolicyPurpose = "mirror client → storage mirror listener (listen port)"
)

// desiredMirrorRules derives the grants every mirror route needs, by the id of
// the storage server that is reached. serving lists the servers serving each
// source (mirrorServers); ports holds the listen port of each storage server
// whose listener is reachable. A storage server S that serves at least one
// source is reached from:
//   - each AI server whose profile (its ai identity) holds a source S serves;
//   - each other storage server that serves any source (peer routing and
//     fills; it holds a storage identity).
//
// A server needs no rule to itself. A rule needs both ends mesh-ready and a
// port for S. Grants are deduplicated and sorted so the policy is stable.
func desiredMirrorRules(st mirrorState, servers map[string]routing.AIServer, serving map[string][]mirrorServing, ports map[string]int) map[string][]storageRule {
	served := map[string]map[string]bool{} // storage server id -> source ids
	for sourceID, list := range serving {
		for _, sv := range list {
			if served[sv.srv.ID] == nil {
				served[sv.srv.ID] = map[string]bool{}
			}
			served[sv.srv.ID][sourceID] = true
		}
	}
	out := map[string][]storageRule{}
	add := func(dst, src routing.AIServer, port int) {
		r := storageRule{SourceGroupID: src.NetbirdGroupID, DestGroupID: dst.NetbirdGroupID, Port: strconv.Itoa(port)}
		if !slices.Contains(out[dst.ID], r) {
			out[dst.ID] = append(out[dst.ID], r)
		}
	}
	for sid, sources := range served {
		dst, ok := servers[sid]
		port := ports[sid]
		if !ok || port <= 0 || port > 65535 || !netbirdMeshReady(dst) {
			continue
		}
		for _, id := range st.identities {
			if id.ServerID == sid {
				continue
			}
			src, ok := servers[id.ServerID]
			if !ok || !netbirdMeshReady(src) {
				continue
			}
			switch id.Kind {
			case routing.MirrorIdentityAI:
				prof, ok := st.profile(id.ProfileID)
				if ok && src.HasRole(routing.ServerRoleAI) && slices.ContainsFunc(prof.Sources, func(ps routing.MirrorProfileSource) bool { return sources[ps.SourceID] }) {
					add(dst, src, port)
				}
			case routing.MirrorIdentityStorage:
				if len(served[src.ID]) > 0 {
					add(dst, src, port)
				}
			}
		}
	}
	for id := range out {
		sortStorageRules(out[id])
	}
	return out
}

// desiredMirrorPolicyRequest builds the "op-gw-mirror-<storage server id>"
// policy: one accept/tcp/unidirectional rule per client group, each opening
// the listen port only.
func desiredMirrorPolicyRequest(storage routing.AIServer, rules []storageRule) netbird.PolicyRequest {
	name := MirrorPolicyPrefix + storage.ID
	desc := managedPolicyDescription(netbirdMirrorPolicyPurpose)
	out := make([]netbird.PolicyRuleRequest, 0, len(rules))
	for i, r := range rules {
		out = append(out, netbird.PolicyRuleRequest{
			Name:          name + "-" + strconv.Itoa(i+1),
			Description:   desc,
			Enabled:       true,
			Action:        "accept",
			Bidirectional: false,
			Protocol:      "tcp",
			Ports:         []string{r.Port},
			Sources:       []string{r.SourceGroupID},
			Destinations:  []string{r.DestGroupID},
		})
	}
	return netbird.PolicyRequest{Name: name, Description: desc, Enabled: true, Rules: out}
}

// mirrorPolicyMatches reports whether p grants exactly the given rules and
// nothing else (same strictness as storagePolicyMatches).
func mirrorPolicyMatches(p netbird.Policy, rules []storageRule) bool {
	desc := managedPolicyDescription(netbirdMirrorPolicyPurpose)
	if !p.Enabled || p.Description != desc || len(p.Rules) != len(rules) {
		return false
	}
	got := make([]storageRule, 0, len(p.Rules))
	for _, r := range p.Rules {
		if !r.Enabled || r.Action != "accept" || r.Bidirectional || r.Protocol != "tcp" || r.Description != desc ||
			len(r.PortRanges) != 0 || len(r.Ports) != 1 || len(r.Sources) != 1 || len(r.Destinations) != 1 {
			return false
		}
		got = append(got, storageRule{SourceGroupID: r.Sources[0].ID, DestGroupID: r.Destinations[0].ID, Port: r.Ports[0]})
	}
	want := slices.Clone(rules)
	sortStorageRules(got)
	sortStorageRules(want)
	return slices.Equal(got, want)
}

// existingMirrorPolicies indexes the op-gw-mirror policies by storage server
// id; of a duplicated name only the first is kept, the rest are extras.
func existingMirrorPolicies(policies []netbird.Policy) (existing map[string]netbird.Policy, extras []netbird.Policy) {
	existing = map[string]netbird.Policy{}
	for _, p := range policies {
		if !strings.HasPrefix(p.Name, MirrorPolicyPrefix) {
			continue
		}
		id := strings.TrimPrefix(p.Name, MirrorPolicyPrefix)
		if _, dup := existing[id]; dup {
			extras = append(extras, p)
			continue
		}
		existing[id] = p
	}
	return existing, extras
}

// applyMirrorPolicy creates storage's policy when there is none and rewrites
// cur when it does not grant exactly rules. Best-effort.
func applyMirrorPolicy(ctx context.Context, ncfg netbird.Config, storage routing.AIServer, rules []storageRule, cur netbird.Policy, exists bool) {
	req := desiredMirrorPolicyRequest(storage, rules)
	switch {
	case !exists:
		if _, err := netbird.CreatePolicy(ctx, ncfg, netbirdCallTimeout, req); err != nil {
			slog.Debug("mirror policy reconcile: create", "server_id", storage.ID, "error", err)
		}
	case !mirrorPolicyMatches(cur, rules):
		if _, err := netbird.UpdatePolicy(ctx, ncfg, netbirdCallTimeout, cur.ID, req); err != nil {
			slog.Debug("mirror policy reconcile: update", "server_id", storage.ID, "error", err)
		}
	}
}

// mirrorListenPorts reads the listen port of each storage server whose
// listener is reachable. Any store error is returned whole, so a caller never
// acts on a partial list.
func (s *Service) mirrorListenPorts(ctx context.Context, servers []routing.AIServer) (map[string]int, error) {
	ports := map[string]int{}
	for _, srv := range servers {
		if !srv.HasRole(routing.ServerRoleStorage) {
			continue
		}
		st, err := s.storageStatusErr(ctx, srv)
		if err != nil {
			return nil, err
		}
		if storageListenerReachable(st) == nil {
			ports[srv.ID] = st.ListenPort
		}
	}
	return ports, nil
}

// reconcileMirrorPoliciesWith creates, updates and deletes the per-storage
// server mirror policies against an already-fetched policy list. It must run
// under policyMu. Policies with the prefix whose storage server has no rule
// anymore are removed. A store error skips the whole pass: nothing is created
// or deleted from state that could not be read. Best-effort, errors are
// Debug-logged.
func (s *Service) reconcileMirrorPoliciesWith(ctx context.Context, ncfg netbird.Config, servers []routing.AIServer, policies []netbird.Policy) {
	in, err := s.loadMirrorDocBase(ctx)
	if err != nil {
		slog.Debug("mirror policy reconcile: read mirror state", "error", err)
		return
	}
	byID := make(map[string]routing.AIServer, len(servers))
	for _, srv := range servers {
		byID[srv.ID] = srv
	}
	in.servers = byID
	ports, err := s.mirrorListenPorts(ctx, servers)
	if err != nil {
		slog.Debug("mirror policy reconcile: read listeners", "error", err)
		return
	}
	desired := desiredMirrorRules(in.st, byID, s.mirrorServers(in), ports)
	existing, extras := existingMirrorPolicies(policies)
	for _, p := range extras {
		if err := netbird.DeletePolicy(ctx, ncfg, netbirdCallTimeout, p.ID); err != nil {
			slog.Debug("mirror policy reconcile: delete duplicate", "policy_id", p.ID, "error", err)
		}
	}
	ids := make([]string, 0, len(desired))
	for id := range desired {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		cur, ok := existing[id]
		applyMirrorPolicy(ctx, ncfg, byID[id], desired[id], cur, ok)
	}
	for id, p := range existing {
		if _, ok := desired[id]; ok {
			continue
		}
		if err := netbird.DeletePolicy(ctx, ncfg, netbirdCallTimeout, p.ID); err != nil {
			slog.Debug("mirror policy reconcile: delete", "server_id", id, "error", err)
		}
	}
}

// reconcileMirrorPoliciesAsync starts a background pass, tracked like the
// other policy side effects. Every change that moves the rule set (a mirror
// config write, a capability or declaration change, a server delete) calls it.
func (s *Service) reconcileMirrorPoliciesAsync() {
	s.netbird.policySideEffectWG.Add(1)
	go func() {
		defer s.netbird.policySideEffectWG.Done()
		s.reconcileMirrorPoliciesDetached(context.Background())
	}()
}

// reconcileMirrorPoliciesDetached runs one pass on a context detached from the
// caller's, bounded by storagePolicyPassTimeout.
func (s *Service) reconcileMirrorPoliciesDetached(ctx context.Context) {
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storagePolicyPassTimeout)
	defer cancel()
	s.reconcileMirrorPolicies(dctx)
}

// reconcileMirrorPolicies reconciles the mirror policy family on its own
// policy snapshot. Gated on the module and on policy management;
// best-effort and never fails the request.
func (s *Service) reconcileMirrorPolicies(ctx context.Context) {
	s.netbird.policyMu.Lock()
	defer s.netbird.policyMu.Unlock()
	cfg, ok, err := s.NetbirdConfig(ctx)
	if err != nil || !ok {
		return
	}
	if !s.NetbirdPolicySettings(ctx, 0).ManagePolicies {
		return
	}
	ncfg := netbird.Config{URL: cfg.URL, Token: cfg.Token}
	policies, err := netbird.ListPolicies(ctx, ncfg, netbirdCallTimeout)
	if err != nil {
		slog.Debug("mirror policy reconcile: list policies", "error", err)
		return
	}
	servers, err := s.routes.AIServers(ctx)
	if err != nil {
		slog.Debug("mirror policy reconcile: list servers", "error", err)
		return
	}
	s.reconcileMirrorPoliciesWith(ctx, ncfg, servers, policies)
}
