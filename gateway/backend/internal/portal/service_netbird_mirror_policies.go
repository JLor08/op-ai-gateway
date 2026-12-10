// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"log/slog"
	"op-ai-gateway/internal/netbird"
	"op-ai-gateway/internal/routing"
	"slices"
	"strconv"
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
//   - each AI server whose profile (its ai identity) holds a source S serves
//     and that is not known to lack mirror_client (clientOK);
//   - each other storage server that serves any source (peer routing and
//     fills; it holds a storage identity).
//
// A server needs no rule to itself. A rule needs both ends mesh-ready and a
// port for S. Grants are deduplicated and sorted so the policy is stable.
func desiredMirrorRules(st mirrorState, servers map[string]routing.AIServer, serving map[string][]mirrorServing, ports map[string]int, clientOK func(serverID string) bool) map[string][]storageRule {
	plan := &mirrorRulePlan{
		st: st, servers: servers, served: servedMirrorSources(serving), clientOK: clientOK,
		out: map[string][]storageRule{},
	}
	for sid, sources := range plan.served {
		dst, ok := servers[sid]
		port := ports[sid]
		if !ok || port <= 0 || port > 65535 || !netbirdMeshReady(dst) {
			continue
		}
		plan.addInto(dst, port, sources)
	}
	for id := range plan.out {
		sortStorageRules(plan.out[id])
	}
	return plan.out
}

// mirrorRulePlan accumulates the rules of desiredMirrorRules.
type mirrorRulePlan struct {
	st       mirrorState
	servers  map[string]routing.AIServer
	served   map[string]map[string]bool // storage server id -> source ids
	clientOK func(serverID string) bool
	out      map[string][]storageRule // by destination server id
}

// addInto adds the rules into storage server dst (listening on port, serving
// sources) from every server that reaches it.
func (p *mirrorRulePlan) addInto(dst routing.AIServer, port int, sources map[string]bool) {
	for _, id := range p.st.identities {
		if id.ServerID == dst.ID {
			continue
		}
		src, ok := p.servers[id.ServerID]
		if !ok || !netbirdMeshReady(src) || !mirrorIdentityReaches(p.st, id, src, sources, p.served, p.clientOK) {
			continue
		}
		r := storageRule{SourceGroupID: src.NetbirdGroupID, DestGroupID: dst.NetbirdGroupID, Port: strconv.Itoa(port)}
		if !slices.Contains(p.out[dst.ID], r) {
			p.out[dst.ID] = append(p.out[dst.ID], r)
		}
	}
}

// servedMirrorSources maps each storage server id to the ids of the sources
// it serves.
func servedMirrorSources(serving map[string][]mirrorServing) map[string]map[string]bool {
	served := map[string]map[string]bool{}
	for sourceID, list := range serving {
		for _, sv := range list {
			if served[sv.srv.ID] == nil {
				served[sv.srv.ID] = map[string]bool{}
			}
			served[sv.srv.ID][sourceID] = true
		}
	}
	return served
}

// mirrorIdentityReaches reports whether the server src, holding identity id,
// reaches a storage server serving sources. It does when it is an ai server
// whose profile holds one of them and that may carry mirror_client, or
// another storage server that serves any source (served).
func mirrorIdentityReaches(st mirrorState, id routing.MirrorIdentity, src routing.AIServer, sources map[string]bool, served map[string]map[string]bool, clientOK func(serverID string) bool) bool {
	switch id.Kind {
	case routing.MirrorIdentityAI:
		prof, ok := st.profile(id.ProfileID)
		return ok && src.HasRole(routing.ServerRoleAI) && clientOK(src.ID) &&
			slices.ContainsFunc(prof.Sources, func(ps routing.MirrorProfileSource) bool { return sources[ps.SourceID] })
	case routing.MirrorIdentityStorage:
		return len(served[src.ID]) > 0
	}
	return false
}

// mirrorFamily is the "op-gw-mirror-<id>" policy family.
var mirrorFamily = storageRuleFamily{prefix: MirrorPolicyPrefix, purpose: netbirdMirrorPolicyPurpose, label: "mirror"}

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
// server mirror policies against an already-fetched server and policy list. It
// must run under policyMu. Policies with the prefix whose storage server has no
// rule anymore are removed. A store error skips the whole pass: nothing is
// created or deleted from state that could not be read. Best-effort, errors
// are Debug-logged.
func (s *Service) reconcileMirrorPoliciesWith(ctx context.Context, ncfg netbird.Config, servers []routing.AIServer, policies []netbird.Policy) {
	in, err := s.loadMirrorDocBaseFor(ctx, servers)
	if err != nil {
		slog.Debug("mirror policy reconcile: read mirror state", "error", err)
		return
	}
	ports, err := s.mirrorListenPorts(ctx, servers)
	if err != nil {
		slog.Debug("mirror policy reconcile: read listeners", "error", err)
		return
	}
	clientOK := func(id string) bool { return !s.agentLacks(id, AgentFeatureMirrorClient) }
	desired := desiredMirrorRules(in.st, in.servers, s.mirrorServers(in), ports, clientOK)
	mirrorFamily.sync(ctx, ncfg, in.servers, desired, policies)
}

// reconcileMirrorPoliciesAsync starts a background pass, tracked like the
// other policy side effects. Every change that moves the rule set (a mirror
// config write, a capability or declaration change, a server delete) calls it.
func (s *Service) reconcileMirrorPoliciesAsync() {
	s.reconcileFamilyAsync(s.reconcileMirrorPolicies)
}

// reconcileMirrorPolicies reconciles the mirror policy family on its own
// policy snapshot (gated on the module and on policy management).
func (s *Service) reconcileMirrorPolicies(ctx context.Context) {
	s.reconcileFamilyLocked(ctx, mirrorFamily.label, s.reconcileMirrorPoliciesWith)
}
