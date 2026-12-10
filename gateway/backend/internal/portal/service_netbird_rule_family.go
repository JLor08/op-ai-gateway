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

// storageRuleFamily is a per-storage-server policy family built from
// storageRule grants: the policy "<prefix><storage server id>" holds one
// accept/tcp/unidirectional rule per grant, each opening one port. The storage
// copy family and the mirror family differ only in prefix, description purpose
// and log label.
type storageRuleFamily struct {
	prefix, purpose, label string
}

// request builds the family's policy of storage. Rules are named by position,
// which the sorted grants keep stable.
func (f storageRuleFamily) request(storage routing.AIServer, rules []storageRule) netbird.PolicyRequest {
	name := f.prefix + storage.ID
	desc := managedPolicyDescription(f.purpose)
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

// matches reports whether p grants exactly the given rules and nothing else
// (same strictness as rpcPolicyMatches).
func (f storageRuleFamily) matches(p netbird.Policy, rules []storageRule) bool {
	desc := managedPolicyDescription(f.purpose)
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

// existing indexes the family's policies by storage server id; of a
// duplicated name only the first is kept, the rest are extras.
func (f storageRuleFamily) existing(policies []netbird.Policy) (existing map[string]netbird.Policy, extras []netbird.Policy) {
	existing = map[string]netbird.Policy{}
	for _, p := range policies {
		if !strings.HasPrefix(p.Name, f.prefix) {
			continue
		}
		id := strings.TrimPrefix(p.Name, f.prefix)
		if _, dup := existing[id]; dup {
			extras = append(extras, p)
			continue
		}
		existing[id] = p
	}
	return existing, extras
}

// apply creates storage's policy when there is none and rewrites cur when it
// does not grant exactly rules. Best-effort.
func (f storageRuleFamily) apply(ctx context.Context, ncfg netbird.Config, storage routing.AIServer, rules []storageRule, cur netbird.Policy, exists bool) {
	req := f.request(storage, rules)
	switch {
	case !exists:
		if _, err := netbird.CreatePolicy(ctx, ncfg, netbirdCallTimeout, req); err != nil {
			slog.Debug(f.label+" policy reconcile: create", "server_id", storage.ID, "error", err)
		}
	case !f.matches(cur, rules):
		if _, err := netbird.UpdatePolicy(ctx, ncfg, netbirdCallTimeout, cur.ID, req); err != nil {
			slog.Debug(f.label+" policy reconcile: update", "server_id", storage.ID, "error", err)
		}
	}
}

// sync brings the family in line with desired (grants by storage server id):
// duplicates are deleted, missing policies created, drifted ones rewritten,
// and policies of servers with no grant anymore deleted. Best-effort.
func (f storageRuleFamily) sync(ctx context.Context, ncfg netbird.Config, byID map[string]routing.AIServer, desired map[string][]storageRule, policies []netbird.Policy) {
	existing, extras := f.existing(policies)
	for _, p := range extras {
		if err := netbird.DeletePolicy(ctx, ncfg, netbirdCallTimeout, p.ID); err != nil {
			slog.Debug(f.label+" policy reconcile: delete duplicate", "policy_id", p.ID, "error", err)
		}
	}
	ids := make([]string, 0, len(desired))
	for id := range desired {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		cur, ok := existing[id]
		f.apply(ctx, ncfg, byID[id], desired[id], cur, ok)
	}
	for id, p := range existing {
		if _, ok := desired[id]; ok {
			continue
		}
		if err := netbird.DeletePolicy(ctx, ncfg, netbirdCallTimeout, p.ID); err != nil {
			slog.Debug(f.label+" policy reconcile: delete", "server_id", id, "error", err)
		}
	}
}

// reconcileFamilyLocked runs pass on its own policy snapshot under policyMu.
// Gated on the module and on policy management; best-effort and never fails
// the request.
func (s *Service) reconcileFamilyLocked(ctx context.Context, label string, pass func(ctx context.Context, ncfg netbird.Config, servers []routing.AIServer, policies []netbird.Policy)) {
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
		slog.Debug(label+" policy reconcile: list policies", "error", err)
		return
	}
	servers, err := s.routes.AIServers(ctx)
	if err != nil {
		slog.Debug(label+" policy reconcile: list servers", "error", err)
		return
	}
	pass(ctx, ncfg, servers, policies)
}

// reconcileFamilyDetached runs one pass on a context detached from the
// caller's, bounded by storagePolicyPassTimeout.
func (s *Service) reconcileFamilyDetached(ctx context.Context, run func(ctx context.Context)) {
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storagePolicyPassTimeout)
	defer cancel()
	run(dctx)
}

// reconcileFamilyAsync starts a background pass, tracked like the other
// policy side effects.
func (s *Service) reconcileFamilyAsync(run func(ctx context.Context)) {
	s.netbird.policySideEffectWG.Add(1)
	go func() {
		defer s.netbird.policySideEffectWG.Done()
		s.reconcileFamilyDetached(context.Background(), run)
	}()
}
