// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"op-ai-gateway/internal/routing"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func allClients(string) bool { return true }

func mirrorRuleTestState() (mirrorState, map[string]routing.AIServer, map[string][]mirrorServing, map[string]int) {
	servers := map[string]routing.AIServer{
		"st":   meshServer("st", "100.64.0.1", routing.ServerRoleStorage),
		"st2":  meshServer("st2", "100.64.0.2", routing.ServerRoleStorage),
		"ai":   meshServer("ai", "100.64.0.3", routing.ServerRoleAI),
		"ai-x": meshServer("ai-x", "100.64.0.4", routing.ServerRoleAI),
		"both": meshServer("both", "100.64.0.5", routing.ServerRoleAI, routing.ServerRoleStorage),
	}
	st := mirrorState{
		profiles: []routing.MirrorProfile{
			{ID: "p-a", Sources: []routing.MirrorProfileSource{{SourceID: "src-a"}}},
			{ID: "p-b", Sources: []routing.MirrorProfileSource{{SourceID: "src-b"}}},
		},
		identities: []routing.MirrorIdentity{
			{ServerID: "ai", Kind: routing.MirrorIdentityAI, ProfileID: "p-a"},
			{ServerID: "ai-x", Kind: routing.MirrorIdentityAI, ProfileID: "p-b"},
			{ServerID: "st", Kind: routing.MirrorIdentityStorage},
			{ServerID: "st2", Kind: routing.MirrorIdentityStorage},
			{ServerID: "both", Kind: routing.MirrorIdentityAI, ProfileID: "p-a"},
			{ServerID: "both", Kind: routing.MirrorIdentityStorage},
		},
	}
	serving := map[string][]mirrorServing{
		"src-a": {{srv: servers["st"]}, {srv: servers["both"]}},
		"src-c": {{srv: servers["st2"]}},
	}
	ports := map[string]int{"st": 7443, "st2": 7444, "both": 7445}
	return st, servers, serving, ports
}

func TestDesiredMirrorRules(t *testing.T) {
	st, servers, serving, ports := mirrorRuleTestState()
	got := desiredMirrorRules(st, servers, serving, ports, allClients)
	want := map[string][]storageRule{
		// ai (profile has src-a) and the peers; ai-x's profile does not match;
		// "both" holds the ai identity too but needs no rule to itself.
		"st": {
			{SourceGroupID: "g-ai", DestGroupID: "g-st", Port: "7443"},
			{SourceGroupID: "g-both", DestGroupID: "g-st", Port: "7443"},
			{SourceGroupID: "g-st2", DestGroupID: "g-st", Port: "7443"},
		},
		"both": {
			{SourceGroupID: "g-ai", DestGroupID: "g-both", Port: "7445"},
			{SourceGroupID: "g-st", DestGroupID: "g-both", Port: "7445"},
			{SourceGroupID: "g-st2", DestGroupID: "g-both", Port: "7445"},
		},
		// st2 serves only src-c, which no profile holds: peers only.
		"st2": {
			{SourceGroupID: "g-both", DestGroupID: "g-st2", Port: "7444"},
			{SourceGroupID: "g-st", DestGroupID: "g-st2", Port: "7444"},
		},
	}
	if len(got) != len(want) {
		t.Fatalf("rules = %+v, want %+v", got, want)
	}
	for id, rules := range want {
		if !slices.Equal(got[id], rules) {
			t.Fatalf("rules of %s = %+v, want %+v", id, got[id], rules)
		}
	}

	t.Run("not mesh ready", func(t *testing.T) {
		st, servers, serving, ports := mirrorRuleTestState()
		ai := servers["ai"]
		ai.NetbirdIP = ""
		servers["ai"] = ai
		st2 := servers["st2"]
		st2.NetbirdGroupID = ""
		servers["st2"] = st2
		got := desiredMirrorRules(st, servers, serving, ports, allClients)
		for _, r := range got["st"] {
			if r.SourceGroupID == "g-ai" || r.SourceGroupID == "g-st2" {
				t.Fatalf("a server that is not mesh-ready got a rule: %+v", r)
			}
		}
		if len(got["st"]) != 1 || got["st"][0].SourceGroupID != "g-both" {
			t.Fatalf("rules of st = %+v, want only the mesh-ready peer", got["st"])
		}
		if len(got["st2"]) != 0 {
			t.Fatalf("a destination that is not mesh-ready got rules: %+v", got["st2"])
		}
	})

	t.Run("no listener port", func(t *testing.T) {
		st, servers, serving, ports := mirrorRuleTestState()
		delete(ports, "st")
		if got := desiredMirrorRules(st, servers, serving, ports, allClients); len(got["st"]) != 0 {
			t.Fatalf("rules without a port = %+v", got["st"])
		}
	})

	t.Run("nothing served", func(t *testing.T) {
		st, servers, _, ports := mirrorRuleTestState()
		if got := desiredMirrorRules(st, servers, nil, ports, allClients); len(got) != 0 {
			t.Fatalf("rules with nothing served = %+v", got)
		}
	})

	t.Run("no ai role", func(t *testing.T) {
		st, servers, serving, ports := mirrorRuleTestState()
		ai := servers["ai"]
		ai.Roles = []string{routing.ServerRoleStorage}
		servers["ai"] = ai
		got := desiredMirrorRules(st, servers, serving, ports, allClients)
		if slices.Contains(got["st"], storageRule{SourceGroupID: "g-ai", DestGroupID: "g-st", Port: "7443"}) {
			t.Fatal("a server without the ai role got a client rule")
		}
	})

	t.Run("server without an ai identity", func(t *testing.T) {
		st, servers, serving, ports := mirrorRuleTestState()
		servers["ai-no-id"] = meshServer("ai-no-id", "100.64.0.9", routing.ServerRoleAI)
		got := desiredMirrorRules(st, servers, serving, ports, allClients)
		for _, r := range got["st"] {
			if r.SourceGroupID == "g-ai-no-id" {
				t.Fatalf("a server without a profile got a rule: %+v", r)
			}
		}
	})

	t.Run("client known to lack mirror_client", func(t *testing.T) {
		st, servers, serving, ports := mirrorRuleTestState()
		got := desiredMirrorRules(st, servers, serving, ports, func(id string) bool { return id != "ai" })
		if slices.Contains(got["st"], storageRule{SourceGroupID: "g-ai", DestGroupID: "g-st", Port: "7443"}) {
			t.Fatal("a client without mirror_client got a rule")
		}
		if !slices.Contains(got["st"], storageRule{SourceGroupID: "g-both", DestGroupID: "g-st", Port: "7443"}) {
			t.Fatal("the other client lost its rule")
		}
	})
}

func TestMirrorPolicyPrefixDistinct(t *testing.T) {
	for _, other := range []string{NetbirdManagedPolicyPrefix, NetbirdRPCPolicyPrefix, StoragePolicyPrefix} {
		if strings.HasPrefix(MirrorPolicyPrefix, other) || strings.HasPrefix(other, MirrorPolicyPrefix) {
			t.Fatalf("%q collides with %q", MirrorPolicyPrefix, other)
		}
	}
}

func TestMirrorPolicyRequestShape(t *testing.T) {
	st := meshServer("st", "100.64.0.1", routing.ServerRoleStorage)
	rules := []storageRule{{SourceGroupID: "g-a", DestGroupID: "g-st", Port: "7443"}, {SourceGroupID: "g-b", DestGroupID: "g-st", Port: "7443"}}
	req := mirrorFamily.request(st, rules)
	desc := managedPolicyDescription(netbirdMirrorPolicyPurpose)
	if req.Name != "op-gw-mirror-st" || !req.Enabled || req.Description != desc || len(req.Rules) != 2 {
		t.Fatalf("request = %+v", req)
	}
	for i, r := range req.Rules {
		if r.Action != "accept" || r.Protocol != "tcp" || r.Bidirectional || !r.Enabled || r.Description != desc ||
			!slices.Equal(r.Ports, []string{"7443"}) || !slices.Equal(r.Sources, []string{rules[i].SourceGroupID}) || !slices.Equal(r.Destinations, []string{"g-st"}) {
			t.Fatalf("rule %d = %+v", i, r)
		}
	}
}

func seedMirrorPolicy(f *fakeNetbird, id, serverID string, rules ...storageRule) {
	f.seedPolicy(id, MirrorPolicyPrefix+serverID, true, nil, "", "")
	desc := managedPolicyDescription(netbirdMirrorPolicyPurpose)
	out := make([]any, 0, len(rules))
	for _, r := range rules {
		out = append(out, map[string]any{
			"enabled": true, "description": desc, "action": "accept", "bidirectional": false, "protocol": "tcp",
			"ports":        []any{r.Port},
			"sources":      []any{map[string]any{"id": r.SourceGroupID, "name": r.SourceGroupID}},
			"destinations": []any{map[string]any{"id": r.DestGroupID, "name": r.DestGroupID}},
		})
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	last := f.policies[len(f.policies)-1]
	last["description"], last["rules"] = desc, out
}

// mirrorPolicyEnv seeds mesh servers against a fake NetBird with policy
// management on: storage servers "st" (port 7443) and "st2", AI servers "a"
// and "b". Mirror state is written straight to the store.
type mirrorPolicyEnv struct {
	*rpcPolicyEnv
}

func newMirrorPolicyEnv(t *testing.T) mirrorPolicyEnv {
	t.Helper()
	e := mirrorPolicyEnv{newRPCPolicyEnv(t, true)}
	for i, id := range []string{"st", "st2", "a", "b"} {
		seedManagedNetbirdServer(t, e.routes, id, id, "g-"+id, "", rpcPolicyNow)
		srv, _ := e.routes.AIServerByID(e.ctx, id)
		if err := e.routes.UpdateServerNetbirdState(e.ctx, id, srv.Domain, "peer-"+id, "100.64.1."+strconv.Itoa(i+1), true); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"st", "st2"} {
		if err := e.routes.UpdateServerRoles(e.ctx, id, []string{routing.ServerRoleStorage}); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"a", "b"} {
		if err := e.routes.UpdateServerRoles(e.ctx, id, []string{routing.ServerRoleAI}); err != nil {
			t.Fatal(err)
		}
	}
	for id, port := range map[string]string{"st": "7443", "st2": "7444"} {
		raw := `{"listening":true,"listen_port":` + port + `,"binaries_dir":true}`
		if err := e.routes.UpsertTransferCapabilities(e.ctx, id, &raw, nil, nil, nil, rpcPolicyNow); err != nil {
			t.Fatal(err)
		}
	}
	e.svc.agentFeatures = fakeAgentFeatures{
		"st": {AgentFeatureStorageRole, AgentFeatureMirrorServe}, "st2": {AgentFeatureStorageRole, AgentFeatureMirrorServe},
		"a": {AgentFeatureMirrorClient}, "b": {AgentFeatureMirrorClient},
	}
	for _, src := range []string{"src-a", "src-b"} {
		if err := e.routes.CreateMirrorSource(e.ctx, routing.MirrorSource{ID: src, Name: src, Type: "pypi", ConfigJSON: `{}`, CreatedAt: rpcPolicyNow, UpdatedAt: rpcPolicyNow}); err != nil {
			t.Fatal(err)
		}
		prof := routing.MirrorProfile{ID: "p-" + src, Name: "p-" + src, Target: map[string]string{}, Sources: []routing.MirrorProfileSource{{SourceID: src, Primary: true}}, Prefill: []routing.MirrorPrefillEntry{}, CreatedAt: rpcPolicyNow, UpdatedAt: rpcPolicyNow}
		if err := e.routes.CreateMirrorProfile(e.ctx, prof); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

func (e mirrorPolicyEnv) serve(serverID string, sources ...string) {
	e.t.Helper()
	set := routing.StorageMirrorSettings{ServerID: serverID, Retention: routing.MirrorRetentionKeep, Sources: []routing.StorageMirrorSource{}, UpdatedAt: rpcPolicyNow}
	for i, s := range sources {
		set.Sources = append(set.Sources, routing.StorageMirrorSource{SourceID: s, Priority: i})
	}
	if err := e.routes.PutStorageMirrorSettings(e.ctx, set); err != nil {
		e.t.Fatal(err)
	}
}

func (e mirrorPolicyEnv) identity(serverID, kind, profile string) {
	e.t.Helper()
	if err := e.routes.PutMirrorIdentity(e.ctx, routing.MirrorIdentity{ServerID: serverID, Kind: kind, ProfileID: profile, KeySealed: "x", KeyCreatedAt: rpcPolicyNow, UpdatedAt: rpcPolicyNow}); err != nil {
		e.t.Fatal(err)
	}
}

func (e mirrorPolicyEnv) reconcile() { e.svc.reconcileMirrorPolicies(e.ctx) }

func TestReconcileMirrorPoliciesCreatesUpdatesDeletes(t *testing.T) {
	e := newMirrorPolicyEnv(t)
	e.serve("st", "src-a")
	e.identity("a", routing.MirrorIdentityAI, "p-src-a")
	e.identity("b", routing.MirrorIdentityAI, "p-src-b") // profile has no source st serves
	e.identity("st", routing.MirrorIdentityStorage, "")
	e.reconcile()
	if got := policyGrants(t, e.fake.createdPolicyByName("op-gw-mirror-st")); !slices.Equal(got, []string{"g-a>g-st:7443"}) {
		t.Fatalf("created grants = %v", got)
	}
	if e.fake.createdPolicyByName("op-gw-mirror-st2") != nil {
		t.Fatal("a server serving nothing got a policy")
	}

	// A matching policy is left alone.
	e.fake.mu.Lock()
	e.fake.policies = nil
	e.fake.mu.Unlock()
	seedMirrorPolicy(e.fake, "pol-st", "st", storageRule{"g-a", "g-st", "7443"})
	creates, updates := e.fake.policyCreateCount(), e.fake.policyUpdateCount()
	e.reconcile()
	if e.fake.policyCreateCount() != creates || e.fake.policyUpdateCount() != updates || e.fake.wasPolicyDeleted("pol-st") {
		t.Fatal("a matching policy was touched")
	}

	// A second storage server serving a source adds a peer rule each way.
	e.serve("st2", "src-b")
	e.identity("st2", routing.MirrorIdentityStorage, "")
	e.reconcile()
	if got := policyGrants(t, e.fake.updatedPolicyByName("op-gw-mirror-st")); !slices.Equal(got, []string{"g-a>g-st:7443", "g-st2>g-st:7443"}) {
		t.Fatalf("updated grants = %v", got)
	}
	if got := policyGrants(t, e.fake.createdPolicyByName("op-gw-mirror-st2")); !slices.Equal(got, []string{"g-b>g-st2:7444", "g-st>g-st2:7444"}) {
		t.Fatalf("st2 grants = %v", got)
	}

	// A duplicate and an orphan go.
	seedMirrorPolicy(e.fake, "pol-dup", "st", storageRule{"g-a", "g-st", "7443"})
	seedMirrorPolicy(e.fake, "pol-ghost", "ghost", storageRule{"g-a", "g-ghost", "1"})
	e.reconcile()
	if !e.fake.wasPolicyDeleted("pol-ghost") {
		t.Fatal("orphan not deleted")
	}
	if !e.fake.wasPolicyDeleted("pol-dup") && !e.fake.wasPolicyDeleted("pol-st") {
		t.Fatal("duplicate not deleted")
	}

	// Nothing served anymore: the families empty out.
	e.serve("st")
	e.serve("st2")
	seedMirrorPolicy(e.fake, "pol-last", "st", storageRule{"g-a", "g-st", "7443"})
	e.reconcile()
	if !e.fake.wasPolicyDeleted("pol-last") {
		t.Fatal("an empty family was not deleted")
	}
}

func TestMirrorFamilyIgnoresOtherFamilies(t *testing.T) {
	e := newMirrorPolicyEnv(t)
	e.serve("st", "src-a")
	e.identity("a", routing.MirrorIdentityAI, "p-src-a")
	seedRPCReadPolicy(e.fake, "pol-rpc", "st", rpcRule{"g-a", "g-st", 47001})
	seedStoragePolicy(e.fake, "pol-storage", "st", storageRule{"g-a", "g-st", "7443"})
	seedMirrorPolicy(e.fake, "pol-mirror", "st", storageRule{"g-a", "g-st", "7443"})

	e.reconcile() // the mirror pass keeps the other families, the matching mirror policy
	if e.fake.wasPolicyDeleted("pol-rpc") || e.fake.wasPolicyDeleted("pol-storage") || e.fake.wasPolicyDeleted("pol-mirror") {
		t.Fatal("mirror pass deleted a policy it should keep")
	}
	// The other passes leave the mirror policy alone.
	e.svc.reconcileStoragePolicies(e.ctx)
	e.svc.reconcileRPCPolicies(e.ctx)
	if e.fake.wasPolicyDeleted("pol-mirror") {
		t.Fatal("another family's pass deleted the mirror policy")
	}
	if !e.fake.wasPolicyDeleted("pol-rpc") || !e.fake.wasPolicyDeleted("pol-storage") {
		t.Fatal("the other passes did not run as expected")
	}
}

func TestMirrorPoliciesUntouchedWithoutManagePolicies(t *testing.T) {
	e := mirrorPolicyEnv{newRPCPolicyEnv(t, false)}
	e.reconcile()
	if e.fake.policyListCount() != 0 || e.fake.policyCreateCount() != 0 {
		t.Fatal("policies touched with manage-policies off")
	}
}

func TestMirrorPolicyPassSkippedOnStoreError(t *testing.T) {
	e := newMirrorPolicyEnv(t)
	e.serve("st", "src-a")
	e.identity("a", routing.MirrorIdentityAI, "p-src-a")
	seedMirrorPolicy(e.fake, "pol-other", "gone", storageRule{"g-a", "g-gone", "1"})
	failing := &failingStore{Store: e.routes, caps: true}
	e.svc.routes = failing
	e.reconcile()
	if e.fake.deletedPolicyCount() != 0 || e.fake.policyCreateCount() != 0 || e.fake.policyUpdateCount() != 0 {
		t.Fatal("a failed read deleted, created or updated policies")
	}
}

// A mirror config write reconciles the family on its own: the async hook runs
// and settle waits for it deterministically.
func TestMirrorWriteReconcilesPoliciesAsync(t *testing.T) {
	e := newMirrorPolicyEnv(t)
	e.serve("st", "src-a")
	e.identity("a", routing.MirrorIdentityAI, "p-src-a")
	if err := e.svc.mirrorWrite(e.ctx, func(mirrorState) ([]string, error) { return nil, nil }); err != nil {
		t.Fatal(err)
	}
	e.settle()
	if got := policyGrants(t, e.fake.createdPolicyByName("op-gw-mirror-st")); !slices.Equal(got, []string{"g-a>g-st:7443"}) {
		t.Fatalf("grants after a write = %v", got)
	}
	e.svc.reconcileMirrorPoliciesAsync()
	e.settle()
	if e.fake.policyCreateCountByName("op-gw-mirror-st") != 1 {
		t.Fatal("a second pass over a matching policy created it again")
	}
}

// A server known to lack mirror_client ("b": it reported an empty feature
// list) gets no rule; one with no entry in the feature registry ("c": its
// declaration is not known yet, as after a gateway restart) keeps its rule,
// as everywhere else.
func TestMirrorPoliciesFollowClientDeclaration(t *testing.T) {
	e := newMirrorPolicyEnv(t)
	seedManagedNetbirdServer(t, e.routes, "c", "c", "g-c", "", rpcPolicyNow)
	if err := e.routes.UpdateServerNetbirdState(e.ctx, "c", "", "peer-c", "100.64.1.9", true); err != nil {
		t.Fatal(err)
	}
	if err := e.routes.UpdateServerRoles(e.ctx, "c", []string{routing.ServerRoleAI}); err != nil {
		t.Fatal(err)
	}
	e.serve("st", "src-a")
	for _, id := range []string{"a", "b", "c"} {
		e.identity(id, routing.MirrorIdentityAI, "p-src-a")
	}
	e.svc.agentFeatures = fakeAgentFeatures{
		"st": {AgentFeatureStorageRole, AgentFeatureMirrorServe}, "a": {AgentFeatureMirrorClient}, "b": {},
	}
	e.reconcile()
	if got := policyGrants(t, e.fake.createdPolicyByName("op-gw-mirror-st")); !slices.Equal(got, []string{"g-a>g-st:7443", "g-c>g-st:7443"}) {
		t.Fatalf("grants = %v", got)
	}
}

// profileReadFailingStore fails the profile read the pass derives its rules from.
type profileReadFailingStore struct{ routing.Store }

func (*profileReadFailingStore) MirrorProfiles(context.Context) ([]routing.MirrorProfile, error) {
	return nil, context.DeadlineExceeded
}

func TestMirrorPolicyPassSkippedOnMirrorStateError(t *testing.T) {
	e := newMirrorPolicyEnv(t)
	e.serve("st", "src-a")
	e.identity("a", routing.MirrorIdentityAI, "p-src-a")
	seedMirrorPolicy(e.fake, "pol-other", "gone", storageRule{"g-a", "g-gone", "1"})
	e.svc.routes = &profileReadFailingStore{Store: e.routes}
	e.reconcile()
	if e.fake.deletedPolicyCount() != 0 || e.fake.policyCreateCount() != 0 || e.fake.policyUpdateCount() != 0 {
		t.Fatal("an unreadable mirror state deleted, created or updated policies")
	}
}

// Deleting an AI server reconciles the family: its rule goes.
func TestDeleteServerReconcilesMirrorPolicies(t *testing.T) {
	e := newMirrorPolicyEnv(t)
	e.serve("st", "src-a")
	e.identity("a", routing.MirrorIdentityAI, "p-src-a")
	seedMirrorPolicy(e.fake, "pol-st", "st", storageRule{"g-a", "g-st", "7443"})
	if _, err := e.svc.DeleteServer(e.ctx, systemToken(), "a", false); err != nil {
		t.Fatal(err)
	}
	e.settle()
	if !e.fake.wasPolicyDeleted("pol-st") {
		t.Fatal("the deleted server's rule was not removed")
	}
}

// A capability change notifies the dependents and reconciles the family.
func TestNotifyMirrorDependentsReconcilesMirrorPolicies(t *testing.T) {
	e := newMirrorPolicyEnv(t)
	e.serve("st", "src-a")
	e.identity("a", routing.MirrorIdentityAI, "p-src-a")
	e.svc.NotifyMirrorDependents(e.ctx, "st")
	e.settle()
	if got := policyGrants(t, e.fake.createdPolicyByName("op-gw-mirror-st")); !slices.Equal(got, []string{"g-a>g-st:7443"}) {
		t.Fatalf("grants = %v", got)
	}
}
