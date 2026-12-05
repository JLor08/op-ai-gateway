// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"errors"
	"op-ai-gateway/internal/inference"
	"testing"
)

const probeModel = "claude/claude-opus-4-5"

// probeFixture is a group of two members (subA, keyB) under the prefix claude/, in
// mode, with a self-hosted mapping of the same model name on srv_self: one replicable
// instance with its one slot taken when atCap is set, free otherwise.
// The application keeps affinity pins, so a self-hosted resolve by the group token
// writes one. The resolver has an admission controller whose every wait times out
// and a demand sink, so a parked turn and a demand signal are both visible.
func probeFixture(t *testing.T, mode string, atCap bool) (*groupFixture, *fakeAdmission, *fakeDemandSink) {
	t.Helper()
	f := newGroupFixture(t)
	f.r = vendorResolver(f.store, f.now, true, mode)
	f.account(t, "subA", groupTestOwner, "sub/", "claude-opus-4-5")
	f.account(t, "keyB", groupTestOwner, "key/", "claude-opus-4-5")
	f.group(t, "vag_1", "claude/", "subA", "keyB")
	ctx := context.Background()
	must(t, f.store.CreateAIServer(ctx, AIServer{ID: "srv_self", Name: "srv_self", Domain: "srv_self.test", Status: ServerStatusActive, HealthStatus: HealthHealthy, CreatedAt: f.now, UpdatedAt: f.now}))
	must(t, f.store.CreateApplication(ctx, Application{ID: "app_self", ServerID: "srv_self", Type: ProviderServerAgent, Port: 8081, Scheme: "http", APIFlavors: []string{APIFlavorAnthropic}, Priority: 10, Weight: 50, TimeoutMS: 30000, AffinityTTLSeconds: 1800, AdmissionQueueTimeoutSeconds: 30, Status: ServerStatusActive, CreatedAt: f.now, UpdatedAt: f.now}))
	must(t, f.store.CreateMapping(ctx, ModelMapping{ID: "map_self", ApplicationID: "app_self", GatewayModelName: probeModel, AppModelName: "self-7b", Status: ServerStatusActive, CreatedAt: f.now, UpdatedAt: f.now}))
	must(t, f.store.UpsertTelemetry(ctx, ServerTelemetry{ServerID: "srv_self", ReportedAt: f.now, LatencyMS: 100, ProviderHealth: "{}", Capabilities: "{}", RawSummary: "{}", UpdatedAt: f.now}))
	if atCap {
		f.r.SetInstanceSource(&fakeInstanceSource{views: map[string]InstanceView{"map_self": {Replicable: true, Parallelism: 1}}})
		f.r.SetInstanceActivityChecker(&fakeInstanceActivity{byKey: map[string]int{"map_self#0": 1}})
	}
	adm := timeoutAdmission()
	sink := &fakeDemandSink{}
	f.r.SetAdmissionController(adm)
	f.r.SetDemandSink(sink)
	return f, adm, sink
}

// probeRequest is the group model's request with the given members excluded,
// probing when probe is set.
func probeRequest(probe bool, excluded ...string) inference.Request {
	req := groupRequest(probeModel)
	req.ExcludeVendorAccountIDs = excluded
	req.ProbeVendorAccounts = probe
	return req
}

// pinned reports whether the group token holds an affinity pin for the model.
func (f *groupFixture) pinned(t *testing.T) bool {
	t.Helper()
	_, ok, err := f.store.Affinity(context.Background(), AffinityKey{APITokenID: vendorTokenID, Model: probeModel, APIFlavor: APIFlavorAnthropic})
	must(t, err)
	return ok
}

// A probe answers the vendor target the request gets: the next member of the
// group, in either routing mode.
func TestResolveVendorProbeReturnsTheNextMember(t *testing.T) {
	for _, mode := range []string{vendorRoutingModeVendorFirst, vendorRoutingModeFallbackOnly} {
		t.Run(mode, func(t *testing.T) {
			f := newGroupFixture(t)
			f.r = vendorResolver(f.store, f.now, true, mode)
			f.account(t, "subA", groupTestOwner, "sub/", "claude-opus-4-5")
			f.account(t, "keyB", groupTestOwner, "key/", "claude-opus-4-5")
			f.group(t, "vag_1", "claude/", "subA", "keyB")

			target, err := f.r.Resolve(context.Background(), groupToken(), probeRequest(true, "subA"))
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if target.VendorAccountID != "keyB" || target.VendorGroupID != "vag_1" {
				t.Fatalf("target = account %q group %q, want keyB via vag_1", target.VendorAccountID, target.VendorGroupID)
			}
		})
	}
}

// A group out of members, with a self-hosted mapping of the same name that is free:
// the real re-resolve lands there and pins the token to it, a probe answers
// ErrNoModelRoute and pins nothing.
func TestResolveVendorProbeWritesNoAffinity(t *testing.T) {
	f, adm, sink := probeFixture(t, vendorRoutingModeVendorFirst, false)

	if _, err := f.r.Resolve(context.Background(), groupToken(), probeRequest(true, "subA", "keyB")); !errors.Is(err, ErrNoModelRoute) {
		t.Fatalf("probe err = %v, want ErrNoModelRoute", err)
	}
	if f.pinned(t) || adm.calls != 0 || len(sink.got) != 0 {
		t.Fatalf("probe pinned=%v waits=%d demands=%v, want no pin, no wait, no demand", f.pinned(t), adm.calls, sink.got)
	}

	// The control: the same re-resolve without the probe goes self-hosted and pins.
	target, err := f.r.Resolve(context.Background(), groupToken(), probeRequest(false, "subA", "keyB"))
	if err != nil || target.RouteID != "map_self" {
		t.Fatalf("real resolve = %q, %v; want the self-hosted map_self", target.RouteID, err)
	}
	if !f.pinned(t) {
		t.Fatal("control: the real resolve must pin the self-hosted target")
	}
}

// A group out of members, with a self-hosted mapping of the same name at its cap: the
// real re-resolve parks in its admission queue (and signals demand), which is the 503
// the callers used to answer; a probe answers ErrNoModelRoute at once.
func TestResolveVendorProbeNeverParks(t *testing.T) {
	f, adm, sink := probeFixture(t, vendorRoutingModeVendorFirst, true)

	if _, err := f.r.Resolve(context.Background(), groupToken(), probeRequest(true, "subA", "keyB")); !errors.Is(err, ErrNoModelRoute) {
		t.Fatalf("probe err = %v, want ErrNoModelRoute", err)
	}
	if adm.calls != 0 || len(sink.got) != 0 {
		t.Fatalf("probe waits=%d demands=%v, want neither", adm.calls, sink.got)
	}

	// The control: the real re-resolve parks, signals demand and times out.
	if _, err := f.r.Resolve(context.Background(), groupToken(), probeRequest(false, "subA", "keyB")); !errors.Is(err, ErrAdmissionQueueTimeout) {
		t.Fatalf("real resolve err = %v, want ErrAdmissionQueueTimeout", err)
	}
	if adm.calls != 1 || len(sink.got) == 0 {
		t.Fatalf("control: waits=%d demands=%v, want one wait with a demand signal", adm.calls, sink.got)
	}
}

// In fallback_only mode the self-hosted path comes first; a probe still never runs it.
// With a member left it answers that member; without one, ErrNoModelRoute.
func TestResolveVendorProbeFallbackOnlySkipsTheSelfHostedPath(t *testing.T) {
	f, adm, sink := probeFixture(t, vendorRoutingModeFallbackOnly, true)

	target, err := f.r.Resolve(context.Background(), groupToken(), probeRequest(true, "subA"))
	if err != nil || target.VendorAccountID != "keyB" {
		t.Fatalf("probe = %q, %v; want keyB", target.VendorAccountID, err)
	}
	if _, err := f.r.Resolve(context.Background(), groupToken(), probeRequest(true, "subA", "keyB")); !errors.Is(err, ErrNoModelRoute) {
		t.Fatalf("probe err = %v, want ErrNoModelRoute", err)
	}
	if adm.calls != 0 || len(sink.got) != 0 || f.pinned(t) {
		t.Fatalf("probe waits=%d demands=%v pinned=%v, want none", adm.calls, sink.got, f.pinned(t))
	}
}

// A probe that also skips vendor accounts, or names a server override, has no vendor
// target to find: ErrNoModelRoute, without running the self-hosted or override path.
func TestResolveVendorProbeWithoutAVendorSide(t *testing.T) {
	f, adm, sink := probeFixture(t, vendorRoutingModeVendorFirst, true)
	skip := probeRequest(true)
	skip.SkipVendorAccounts = true
	override := probeRequest(true)
	override.ServerOverrideID = "srv_self"
	for name, req := range map[string]inference.Request{"skip vendor accounts": skip, "server override": override} {
		if _, err := f.r.Resolve(context.Background(), groupToken(), req); !errors.Is(err, ErrNoModelRoute) {
			t.Errorf("%s: probe err = %v, want ErrNoModelRoute", name, err)
		}
	}
	if adm.calls != 0 || len(sink.got) != 0 || f.pinned(t) {
		t.Fatalf("probe waits=%d demands=%v pinned=%v, want none", adm.calls, sink.got, f.pinned(t))
	}
}
