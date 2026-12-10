// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"op-ai-gateway/internal/routing"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func meshServer(id, ip string, roles ...string) routing.AIServer {
	return routing.AIServer{ID: id, Status: routing.ServerStatusActive, Roles: roles, NetbirdEnabled: true, NetbirdGroupID: "g-" + id, NetbirdIP: ip}
}

func copyJobRow(id, src, dst, state string, finished *time.Time) routing.StorageJob {
	j := routing.StorageJob{ID: id, Kind: routing.StorageJobCopy, State: state, SourceServerID: src, TargetServerID: dst, FinishedAt: finished}
	if finished != nil {
		started := finished.Add(-time.Minute)
		j.StartedAt = &started
	}
	return j
}

func TestDesiredStorageRulesLinger(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) *time.Time { v := now.Add(-d); return &v }
	servers := map[string]routing.AIServer{
		"st": meshServer("st", "100.64.0.1"), "a": meshServer("a", "100.64.0.2"), "b": meshServer("b", "100.64.0.3"),
		"c": meshServer("c", "100.64.0.4"), "lan": {ID: "lan", Status: routing.ServerStatusActive},
	}
	ports := map[string]int{"st": 7443}
	cancelledQueued := copyJobRow("never-ran", "st", "b", routing.StorageJobCancelled, ago(time.Hour))
	cancelledQueued.StartedAt = nil
	jobs := []routing.StorageJob{
		copyJobRow("fresh", "st", "a", routing.StorageJobDone, ago(23*time.Hour)),
		copyJobRow("stale", "st", "b", routing.StorageJobDone, ago(25*time.Hour)),
		copyJobRow("running", "st", "c", routing.StorageJobRunning, nil),
		copyJobRow("queued-dup", "st", "c", routing.StorageJobQueued, nil),
		copyJobRow("lanpath", "st", "lan", routing.StorageJobRunning, nil),
		copyJobRow("failed-fresh", "st", "a", routing.StorageJobFailed, ago(time.Hour)),
		{ID: "upload", Kind: routing.StorageJobUpload, State: routing.StorageJobRunning, SourceServerID: "st", TargetServerID: "b"},
		copyJobRow("nofinish", "st", "b", routing.StorageJobDone, nil),
		cancelledQueued,
	}
	got := desiredStorageRules(jobs, servers, ports, now)
	want := []storageRule{{SourceGroupID: "g-a", DestGroupID: "g-st", Port: "7443"}, {SourceGroupID: "g-c", DestGroupID: "g-st", Port: "7443"}}
	if len(got) != 1 || !slices.Equal(got["st"], want) {
		t.Fatalf("rules = %+v, want %+v", got, want)
	}
	// A storage server without a reachable listener gets nothing.
	if got := desiredStorageRules(jobs, servers, map[string]int{}, now); len(got) != 0 {
		t.Fatalf("rules without a port = %+v", got)
	}
}

func TestStoragePolicyRequestShape(t *testing.T) {
	st := meshServer("st", "100.64.0.1", routing.ServerRoleStorage)
	rules := []storageRule{{SourceGroupID: "g-a", DestGroupID: "g-st", Port: "7443"}, {SourceGroupID: "g-b", DestGroupID: "g-st", Port: "7443"}}
	req := desiredStoragePolicyRequest(st, rules)
	desc := managedPolicyDescription(netbirdStoragePolicyPurpose)
	if req.Name != "op-gw-storage-st" || !req.Enabled || req.Description != desc || len(req.Rules) != 2 {
		t.Fatalf("request = %+v", req)
	}
	for i, r := range req.Rules {
		if r.Action != "accept" || r.Protocol != "tcp" || r.Bidirectional || !r.Enabled || r.Description != desc ||
			!slices.Equal(r.Ports, []string{"7443"}) || !slices.Equal(r.Sources, []string{rules[i].SourceGroupID}) || !slices.Equal(r.Destinations, []string{"g-st"}) {
			t.Fatalf("rule %d = %+v", i, r)
		}
	}
	if strings.HasPrefix(StoragePolicyPrefix, NetbirdManagedPolicyPrefix) || strings.HasPrefix(StoragePolicyPrefix, NetbirdRPCPolicyPrefix) {
		t.Fatalf("%q collides with another family", StoragePolicyPrefix)
	}
}

// storedPolicyRules is a copy of the rules the fake currently holds for
// policy id.
func (f *fakeNetbird) storedPolicyRules(id string) []any {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.policies {
		if p["id"] == id {
			rules, _ := p["rules"].([]any)
			return slices.Clone(rules)
		}
	}
	return nil
}

func seedStoragePolicy(f *fakeNetbird, id, serverID string, rules ...storageRule) {
	f.seedPolicy(id, StoragePolicyPrefix+serverID, true, nil, "", "")
	desc := managedPolicyDescription(netbirdStoragePolicyPurpose)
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

// storagePolicyEnv seeds storage server "st" (listening on 7443) and target
// servers on the mesh against a fake NetBird with policy management on.
type storagePolicyEnv struct {
	*rpcPolicyEnv
}

func newStoragePolicyEnv(t *testing.T, targets ...string) storagePolicyEnv {
	e := storagePolicyEnv{newRPCPolicyEnv(t, true)}
	for i, id := range append([]string{"st"}, targets...) {
		seedManagedNetbirdServer(t, e.routes, id, id, "g-"+id, "", rpcPolicyNow)
		srv, _ := e.routes.AIServerByID(e.ctx, id)
		if err := e.routes.UpdateServerNetbirdState(e.ctx, id, srv.Domain, "peer-"+id, "100.64.1."+strconv.Itoa(i+1), true); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.routes.UpdateServerRoles(e.ctx, "st", []string{routing.ServerRoleStorage}); err != nil {
		t.Fatal(err)
	}
	raw := `{"listening":true,"listen_port":7443,"binaries_dir":true}`
	if err := e.routes.UpsertTransferCapabilities(e.ctx, "st", &raw, nil, nil, nil, rpcPolicyNow); err != nil {
		t.Fatal(err)
	}
	e.svc.agentFeatures = fakeAgentFeatures{"st": {AgentFeatureStorageRole}}
	return e
}

func (e storagePolicyEnv) job(id, target, state string, finishedAgo time.Duration) {
	e.t.Helper()
	j := routing.StorageJob{ID: id, Kind: routing.StorageJobCopy, State: routing.StorageJobQueued, SourceServerID: "st", TargetServerID: target, PackageSnapshot: `{}`, CreatedAt: rpcPolicyNow.Add(-48 * time.Hour)}
	if err := e.routes.CreateStorageJob(e.ctx, j); err != nil {
		e.t.Fatal(err)
	}
	if state != routing.StorageJobQueued {
		started := rpcPolicyNow.Add(-47 * time.Hour)
		if err := e.routes.StartStorageJob(e.ctx, id, started, nil); err != nil {
			e.t.Fatal(err)
		}
	}
	if routing.IsTerminalStorageJobState(state) {
		if err := e.routes.FinishStorageJob(e.ctx, id, state, rpcPolicyNow.Add(-finishedAgo), "", "", ""); err != nil {
			e.t.Fatal(err)
		}
	}
}

func TestReconcileStoragePoliciesCreatesUpdatesDeletes(t *testing.T) {
	e := newStoragePolicyEnv(t, "a", "b")
	e.job("j1", "a", routing.StorageJobRunning, 0)
	e.reconcileStorage()
	if got := policyGrants(t, e.fake.createdPolicyByName("op-gw-storage-st")); !slices.Equal(got, []string{"g-a>g-st:7443"}) {
		t.Fatalf("created grants = %v", got)
	}

	// A matching policy is left alone; a second target updates it.
	e.job("j2", "b", routing.StorageJobQueued, 0)
	e.reconcileStorage()
	if e.fake.policyCreateCountByName("op-gw-storage-st") != 1 {
		t.Fatal("created twice")
	}
	e.fake.mu.Lock()
	e.fake.policies = nil
	e.fake.mu.Unlock()
	seedStoragePolicy(e.fake, "pol-st", "st", storageRule{"g-a", "g-st", "7443"})
	e.reconcileStorage()
	if got := policyGrants(t, e.fake.updatedPolicyByName("op-gw-storage-st")); !slices.Equal(got, []string{"g-a>g-st:7443", "g-b>g-st:7443"}) {
		t.Fatalf("updated grants = %v", got)
	}

	// Matching: no further write.
	updates := e.fake.policyUpdateCount()
	e.fake.mu.Lock()
	e.fake.policies = nil
	e.fake.mu.Unlock()
	seedStoragePolicy(e.fake, "pol-st", "st", storageRule{"g-a", "g-st", "7443"}, storageRule{"g-b", "g-st", "7443"})
	e.reconcileStorage()
	if e.fake.policyUpdateCount() != updates || e.fake.wasPolicyDeleted("pol-st") {
		t.Fatal("a matching policy was touched")
	}

	// Past the linger the rules go: the policy is deleted, as is an orphan.
	seedStoragePolicy(e.fake, "pol-ghost", "ghost", storageRule{"g-a", "g-ghost", "1"})
	e.svc.clock = func() time.Time { return rpcPolicyNow.Add(StorageCopyPolicyLinger + time.Hour) }
	for _, id := range []string{"j1", "j2"} {
		if err := e.routes.FinishStorageJob(e.ctx, id, routing.StorageJobDone, rpcPolicyNow, "", "", ""); err != nil {
			t.Fatal(err)
		}
	}
	e.reconcileStorage()
	if !e.fake.wasPolicyDeleted("pol-st") || !e.fake.wasPolicyDeleted("pol-ghost") {
		t.Fatal("expired policy or orphan not deleted")
	}
}

func (e storagePolicyEnv) reconcileStorage() { e.svc.reconcileStoragePolicies(e.ctx) }

func TestStorageAndRPCFamiliesDoNotDeleteEachOther(t *testing.T) {
	e := newStoragePolicyEnv(t, "a")
	seedRPCReadPolicy(e.fake, "pol-rpc", "st", rpcRule{"g-a", "g-st", 47001})
	seedStoragePolicy(e.fake, "pol-storage", "st", storageRule{"g-a", "g-st", "7443"})
	e.job("j1", "a", routing.StorageJobRunning, 0)

	e.reconcileStorage() // the storage pass: RPC policy stays, storage one matches
	if e.fake.wasPolicyDeleted("pol-rpc") || e.fake.wasPolicyDeleted("pol-storage") {
		t.Fatal("storage pass deleted a policy it should keep")
	}
	e.svc.reconcileRPCPolicies(e.ctx) // the RPC pass: no clusters -> RPC policy goes, storage stays
	if !e.fake.wasPolicyDeleted("pol-rpc") || e.fake.wasPolicyDeleted("pol-storage") {
		t.Fatalf("rpc deleted=%v storage deleted=%v", e.fake.wasPolicyDeleted("pol-rpc"), e.fake.wasPolicyDeleted("pol-storage"))
	}
}

func TestStoragePoliciesUntouchedWithoutManagePolicies(t *testing.T) {
	e := storagePolicyEnv{newRPCPolicyEnv(t, false)}
	e.job("j1", "a", routing.StorageJobRunning, 0)
	e.reconcileStorage()
	if e.fake.policyListCount() != 0 || e.fake.policyCreateCount() != 0 {
		t.Fatal("policies touched with manage-policies off")
	}
}

func TestStoragePolicyPassSkippedOnStoreError(t *testing.T) {
	for name, fail := range map[string]func(*failingStore){
		"active jobs":           func(f *failingStore) { f.active = true },
		"finished copies":       func(f *failingStore) { f.finished = true },
		"transfer capabilities": func(f *failingStore) { f.caps = true },
	} {
		t.Run(name, func(t *testing.T) {
			e := newStoragePolicyEnv(t, "a")
			e.job("j1", "a", routing.StorageJobRunning, 0)
			seedStoragePolicy(e.fake, "pol-storage", "st", storageRule{"g-a", "g-st", "7443"})
			seedStoragePolicy(e.fake, "pol-other", "gone", storageRule{"g-a", "g-gone", "1"})
			failing := &failingStore{Store: e.routes}
			fail(failing)
			e.svc.routes = failing
			e.reconcileStorage()
			if e.fake.deletedPolicyCount() != 0 || e.fake.policyCreateCount() != 0 || e.fake.policyUpdateCount() != 0 {
				t.Fatal("a failed read deleted, created or updated policies")
			}
		})
	}
}

type failingStore struct {
	routing.Store
	active, finished, caps bool
}

func (f *failingStore) ActiveStorageJobs(ctx context.Context) ([]routing.StorageJob, error) {
	if f.active {
		return nil, context.DeadlineExceeded
	}
	return f.Store.ActiveStorageJobs(ctx)
}

func (f *failingStore) StorageCopyJobsFinishedSince(ctx context.Context, since time.Time) ([]routing.StorageJob, error) {
	if f.finished {
		return nil, context.DeadlineExceeded
	}
	return f.Store.StorageCopyJobsFinishedSince(ctx, since)
}

func (f *failingStore) TransferCapabilities(ctx context.Context, id string) (routing.TransferCapabilities, bool, error) {
	if f.caps {
		return routing.TransferCapabilities{}, false, context.DeadlineExceeded
	}
	return f.Store.TransferCapabilities(ctx, id)
}

// A running copy older than any newest-first cap survives a flood of newer
// finished jobs of other kinds (I1).
func TestStoragePolicyKeepsOldRunningCopyUnderJobFlood(t *testing.T) {
	e := newStoragePolicyEnv(t, "a", "b")
	e.job("old", "a", routing.StorageJobRunning, 0)
	for i := range 2100 {
		j := routing.StorageJob{ID: "up" + strconv.Itoa(i), Kind: routing.StorageJobUpload, State: routing.StorageJobDone, SourceServerID: "st", TargetServerID: "b", PackageSnapshot: `{}`, CreatedAt: rpcPolicyNow.Add(-time.Duration(i) * time.Second)}
		if err := e.routes.CreateStorageJob(e.ctx, j); err != nil {
			t.Fatal(err)
		}
	}
	e.reconcileStorage()
	if got := policyGrants(t, e.fake.createdPolicyByName("op-gw-storage-st")); !slices.Equal(got, []string{"g-a>g-st:7443"}) {
		t.Fatalf("grants = %v", got)
	}
}

// A blip of the listener or of a mesh address does not delete the rule
// of a running copy within the grace; it does once the failure outlasts it.
func TestStoragePolicyKeepsRunningCopyRuleAcrossBlip(t *testing.T) {
	e := newStoragePolicyEnv(t, "a")
	e.job("j1", "a", routing.StorageJobRunning, 0)
	e.svc.storage.copyGood = map[string]copyGoodEntry{
		"j1": {path: copyPath{Host: "100.64.1.1", Port: 7443, Mesh: true, RequesterAddrs: []string{"100.64.1.2"}}},
	}
	down := `{"listening":false,"listen_port":7443,"binaries_dir":true}`
	if err := e.routes.UpsertTransferCapabilities(e.ctx, "st", &down, nil, nil, nil, rpcPolicyNow); err != nil {
		t.Fatal(err)
	}
	if err := e.routes.UpdateServerNetbirdState(e.ctx, "a", "", "peer-a", "", true); err != nil {
		t.Fatal(err)
	}
	seedStoragePolicy(e.fake, "pol-st", "st", storageRule{"g-a", "g-st", "7443"})
	e.svc.storage.copyFailSince = map[string]time.Time{"j1": rpcPolicyNow.Add(-CopyDerivationGrace + time.Minute)}
	rulesBefore := e.fake.storedPolicyRules("pol-st")
	updates, creates := e.fake.policyUpdateCount(), e.fake.policyCreateCount()
	e.reconcileStorage()
	if e.fake.wasPolicyDeleted("pol-st") {
		t.Fatal("the rule was deleted within the grace")
	}
	// Held means untouched: no update or create call, the same rules.
	if e.fake.policyUpdateCount() != updates || e.fake.policyCreateCount() != creates {
		t.Fatalf("the held policy was rewritten: updates %d -> %d, creates %d -> %d", updates, e.fake.policyUpdateCount(), creates, e.fake.policyCreateCount())
	}
	if after := e.fake.storedPolicyRules("pol-st"); !reflect.DeepEqual(after, rulesBefore) || len(after) != 1 {
		t.Fatalf("held rules = %v, want %v", after, rulesBefore)
	}
	e.svc.storage.copyFailSince["j1"] = rpcPolicyNow.Add(-CopyDerivationGrace)
	e.reconcileStorage()
	if !e.fake.wasPolicyDeleted("pol-st") {
		t.Fatal("the rule outlived the grace")
	}
}

// A changed storage capability report starts a policy pass of its own.
func TestStorageCapabilityChangeReconcilesStoragePolicy(t *testing.T) {
	e := newStoragePolicyEnv(t, "a")
	e.job("j1", "a", routing.StorageJobRunning, 0)
	doc := `{"listening":true,"listen_port":7555,"binaries_dir":true}`
	if err := e.svc.RecordTransferCapabilities(e.ctx, "st", &doc, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	e.svc.waitPolicySideEffects()
	if got := policyGrants(t, e.fake.createdPolicyByName("op-gw-storage-st")); !slices.Equal(got, []string{"g-a>g-st:7555"}) {
		t.Fatalf("grants = %v", got)
	}
}

// Only the storage family's own prefix is ever touched, by the storage pass
// and both fleet passes, also when there are no storage rules at all (M4).
func TestStoragePassTouchesOnlyItsOwnFamily(t *testing.T) {
	passes := map[string]func(*Service, context.Context){
		"storage":                    (*Service).reconcileStoragePolicies,
		"reconcileAllServerPolicies": (*Service).reconcileAllServerPolicies,
		"ReconcileAllServerNetbird":  (*Service).ReconcileAllServerNetbird,
	}
	for name, run := range passes {
		t.Run(name, func(t *testing.T) {
			e := newStoragePolicyEnv(t, "a") // no jobs: no storage rules
			e.fake.seedDefaultPolicy("pol-default", true)
			e.fake.seedPolicy("pol-manual", "my own policy", true, []string{"22"}, "g-x", "g-y")
			e.fake.seedPolicy("pol-nodash", "op-gw-storage", true, []string{"22"}, "g-x", "g-y")
			e.fake.seedPolicy("pol-access", NetbirdManagedPolicyPrefix+"a", true, []string{"22"}, "g-st", "g-a")
			seedStoragePolicy(e.fake, "pol-stale", "st", storageRule{"g-a", "g-st", "7443"})
			run(e.svc, e.ctx)
			if !e.fake.wasPolicyDeleted("pol-stale") {
				t.Fatal("the rule-less storage policy was not deleted")
			}
			for _, id := range []string{"pol-manual", "pol-nodash"} {
				if e.fake.wasPolicyDeleted(id) {
					t.Fatalf("%s was deleted", id)
				}
			}
			if name == "storage" && (e.fake.wasPolicyDeleted("pol-default") || e.fake.wasPolicyDeleted("pol-access")) {
				t.Fatal("the storage pass touched another family")
			}
		})
	}
}

func TestStoragePolicyRunsInBothFleetPasses(t *testing.T) {
	for name, run := range map[string]func(*Service, context.Context){
		"reconcileAllServerPolicies": (*Service).reconcileAllServerPolicies,
		"ReconcileAllServerNetbird":  (*Service).ReconcileAllServerNetbird,
	} {
		t.Run(name, func(t *testing.T) {
			e := newStoragePolicyEnv(t, "a")
			e.job("j1", "a", routing.StorageJobRunning, 0)
			run(e.svc, e.ctx)
			if got := policyGrants(t, e.fake.createdPolicyByName("op-gw-storage-st")); !slices.Equal(got, []string{"g-a>g-st:7443"}) {
				t.Fatalf("grants = %v", got)
			}
		})
	}
}

func TestCreateCopyJobsRunsPolicyPassFirst(t *testing.T) {
	f := newCopyFixture(t)
	f.meshBoth()
	fake := newFakeNetbird(t)
	enableNetbirdPolicies(t, f.e.svc, fake.srv.URL, "all", true, true)
	var atRelease []int
	f.e.svc.SetTransferDocumentChangedHook(func(string) {
		atRelease = append(atRelease, fake.policyCreateCountByName(StoragePolicyPrefix+f.st.ID))
	})
	res, err := f.e.svc.CreateCopyJobs(f.e.ctx, f.owner, f.st.ID, "spk_c", CreateCopyJobsRequest{TargetServerIDs: []string{f.ai.ID}})
	if err != nil || len(res) != 1 || res[0].Job == nil {
		t.Fatalf("CreateCopyJobs = %+v, %v", res, err)
	}
	if len(atRelease) == 0 {
		t.Fatal("the job was never released")
	}
	for _, n := range atRelease {
		if n != 1 {
			t.Fatalf("policy created %d times when the job was released, want 1 (pass first): %v", n, atRelease)
		}
	}
	got := policyGrants(t, fake.createdPolicyByName(StoragePolicyPrefix+f.st.ID))
	if !slices.Equal(got, []string{"grp_" + f.ai.ID + ">grp_" + f.st.ID + ":7443"}) {
		t.Fatalf("grants = %v", got)
	}
}
