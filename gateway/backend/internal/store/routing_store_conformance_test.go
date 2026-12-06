// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"op-ai-gateway/internal/routing"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// This file is the MEMORY-vs-SQL routing.Store conformance suite (RT-2). The
// existing conformance suite above (forEachDialect) proves sqlite and postgres
// behave identically, but never exercises routing.MemoryStore — even though
// MemoryStore is the production Playwright/dev driver. A behavior that only
// the SQL store implements correctly (or vice versa) is invisible to
// forEachDialect and ships straight to the memory-mode e2e suite. Every
// subtest below runs against BOTH backends, through the routing.Store
// interface only, with identical inputs and identical hardcoded-expected
// assertions — so a divergence in either implementation fails its own
// t.Run() subtest.

// forEachRoutingStore runs run against both production routing.Store
// backends: routing.NewMemoryStore() and a freshly migrated sqlite
// *SQLStore. Use forEachRoutingStoreSeeded instead when the subtest needs to
// seed a row that routing.Store itself has no method for (e.g. an
// api_tokens/users row that route_affinity's FK requires on the SQL side but
// MemoryStore does not enforce at all).
func forEachRoutingStore(t *testing.T, run func(t *testing.T, s routing.Store)) {
	forEachRoutingStoreSeeded(t, nil, run)
}

// forEachRoutingStoreSeeded is forEachRoutingStore with an extra hook that
// runs against the concrete *SQLStore, BEFORE it is handed to run as a plain
// routing.Store, to satisfy an FK routing.Store has no method to populate.
// seedSQL is skipped for the memory backend: MemoryStore has no FK
// enforcement, so it needs no such seed to accept the same input data.
func forEachRoutingStoreSeeded(t *testing.T, seedSQL func(t *testing.T, s *SQLStore), run func(t *testing.T, s routing.Store)) {
	t.Run("memory", func(t *testing.T) {
		run(t, routing.NewMemoryStore())
	})
	t.Run("sqlite", func(t *testing.T) {
		sqlStore, err := OpenSQLite(filepath.Join(t.TempDir(), "rt2-routing-conformance.db"))
		if err != nil {
			t.Fatalf("open sqlite: %v", err)
		}
		defer sqlStore.Close()
		if err := sqlStore.Migrate(context.Background()); err != nil {
			t.Fatalf("migrate sqlite: %v", err)
		}
		if seedSQL != nil {
			seedSQL(t, sqlStore)
		}
		run(t, sqlStore)
	})
	// The postgres leg, added with the capability table (#49-2 follow-up).
	// Until then this harness ran memory + sqlite only, so every routing-store
	// conformance assertion in this file -- including the SQL that dialects
	// genuinely disagree about, `on conflict (...) do update`, `where ... in
	// (...)` with rebound placeholders, and narrow-vs-wide column types
	// (ADR-005) -- was unverified on the driver operators actually deploy.
	// forEachDialect (conformance_test.go) already had this leg; this one is
	// the same block, and adding it turned out to cost about five seconds and
	// to pass unchanged, which is the argument for having it.
	//
	// It SKIPS silently without the DSN, exactly like its sibling: that is the
	// documented convention (persistence.md), and AGENTS.md is the standing
	// instruction to set it -- "verify store changes with
	// OP_AI_GATEWAY_TEST_POSTGRES_DSN set". CI sets it.
	t.Run("postgres", func(t *testing.T) {
		dsn := testPostgresDSN(t)
		ctx := postgresSetupContext(t)
		pgStore, err := OpenPostgres(ctx, dsn)
		if err != nil {
			t.Fatalf("open postgres: %v", err)
		}
		defer pgStore.Close()
		// Clean slate so the suite is deterministic against a reused database
		// -- the same guard forEachDialect's postgres leg applies.
		if err := dropAllTables(ctx, pgStore); err != nil {
			t.Fatalf("drop tables: %v", err)
		}
		if err := pgStore.Migrate(ctx); err != nil {
			t.Fatalf("migrate postgres: %v", err)
		}
		if seedSQL != nil {
			seedSQL(t, pgStore)
		}
		run(t, pgStore)
	})
}

// --- ActiveMappingsForModel filtering + ordering ----------------------------

// TestRoutingStoreActiveMappingsForModel proves both backends apply the same
// three filters (mapping status, mapping gateway model name, application
// status + served API flavor) and the same tie-break ordering (ascending by
// mapping id), on identical seed data.
func TestRoutingStoreActiveMappingsForModel(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)

		if err := s.CreateAIServer(ctx, routing.AIServer{
			ID: "srv1", Name: "S1", Domain: "srv1.local", Provider: routing.ProviderOllama,
			Endpoint: "http://srv1.local:11434", Status: routing.ServerStatusActive,
			HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create server: %v", err)
		}

		newApp := func(id string, port int, flavor, status string) routing.Application {
			return routing.Application{
				ID: id, ServerID: "srv1", Type: "ollama", Port: port, Scheme: "http",
				APIFlavors: []string{flavor}, Priority: 1, Weight: 1,
				TimeoutMS: 30000, AffinityTTLSeconds: 300, Status: status,
				HealthCheckMode: routing.HealthCheckModeAlwaysReachable,
				CreatedAt:       now, UpdatedAt: now,
			}
		}
		apps := []routing.Application{
			newApp("app1", 11434, routing.APIFlavorOpenAI, routing.ServerStatusActive),    // matches
			newApp("app2", 11435, routing.APIFlavorAnthropic, routing.ServerStatusActive), // wrong flavor
			newApp("app3", 11436, routing.APIFlavorOpenAI, routing.ServerStatusDisabled),  // disabled app
		}
		for _, app := range apps {
			if err := s.CreateApplication(ctx, app); err != nil {
				t.Fatalf("create application %s: %v", app.ID, err)
			}
		}

		newMapping := func(id, appID, model, status string) routing.ModelMapping {
			return routing.ModelMapping{
				ID: id, ApplicationID: appID, GatewayModelName: model, AppModelName: "up-" + id,
				Status: status, CreatedAt: now, UpdatedAt: now,
			}
		}
		mappings := []routing.ModelMapping{
			newMapping("map_b", "app1", "gpt-4o-mini", routing.ServerStatusActive), // matches
			newMapping("map_a", "app1", "gpt-4o-mini", routing.ServerStatusActive), // matches, sorts before map_b
			newMapping("map_c1", "app1", "other-model", routing.ServerStatusActive),
			newMapping("map_c2", "app1", "gpt-4o-mini", routing.ServerStatusDisabled),
			newMapping("map_c3", "app2", "gpt-4o-mini", routing.ServerStatusActive),
			newMapping("map_c4", "app3", "gpt-4o-mini", routing.ServerStatusActive),
		}
		for _, mapping := range mappings {
			if err := s.CreateMapping(ctx, mapping); err != nil {
				t.Fatalf("create mapping %s: %v", mapping.ID, err)
			}
		}

		got, err := s.ActiveMappingsForModel(ctx, "gpt-4o-mini", routing.APIFlavorOpenAI)
		if err != nil {
			t.Fatalf("active mappings: %v", err)
		}
		var ids []string
		for _, c := range got {
			ids = append(ids, c.Mapping.ID)
			if c.Server.ID != "srv1" || c.Application.ID != "app1" {
				t.Fatalf("candidate %s joined the wrong server/application: %+v", c.Mapping.ID, c)
			}
		}
		want := []string{"map_a", "map_b"}
		if !reflect.DeepEqual(ids, want) {
			t.Fatalf("ActiveMappingsForModel ids = %v, want %v (filter+order mismatch)", ids, want)
		}

		// The SAME gateway model queried under the Anthropic flavor routes to the
		// OTHER application (app2, which serves Anthropic, not OpenAI): the flavor
		// filter must swap which mapping matches, not just narrow the OpenAI set.
		anthropic, err := s.ActiveMappingsForModel(ctx, "gpt-4o-mini", routing.APIFlavorAnthropic)
		if err != nil {
			t.Fatalf("active mappings (anthropic flavor): %v", err)
		}
		if len(anthropic) != 1 || anthropic[0].Mapping.ID != "map_c3" || anthropic[0].Application.ID != "app2" {
			t.Fatalf("active mappings (anthropic flavor) = %+v, want exactly map_c3/app2", anthropic)
		}

		// A gateway model name that matches no mapping at all yields no candidates.
		none, err := s.ActiveMappingsForModel(ctx, "no-such-model", routing.APIFlavorOpenAI)
		if err != nil {
			t.Fatalf("active mappings (unknown model): %v", err)
		}
		if len(none) != 0 {
			t.Fatalf("expected 0 candidates for an unknown model, got %d: %+v", len(none), none)
		}
	})
}

// TestRoutingStoreActiveMappingsForModelKeepsImagesAndTextApart pins the
// candidate query's flavor match on every backend, in both directions:
// openai_images is a coarse flavor of its own, matched exactly, so an
// images-only application ([openai_images]) is a candidate for openai_images
// and not for openai, and a text application ([openai]) is a candidate for
// openai and not for openai_images. On the SQL side the match is
// applicationServesFlavor; on MemoryStore it is applicationHasAPIFlavor.
func TestRoutingStoreActiveMappingsForModelKeepsImagesAndTextApart(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)
		if err := s.CreateAIServer(ctx, routing.AIServer{
			ID: "srv1", Name: "S1", Domain: "srv1.local", Provider: routing.ProviderVLLM,
			Endpoint: "http://srv1.local:8000", Status: routing.ServerStatusActive,
			HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create server: %v", err)
		}
		for i, app := range []struct {
			id, model string
			flavors   []string
		}{
			{"app_img", "img-model", []string{routing.APIFlavorOpenAIImages}},
			{"app_txt", "txt-model", []string{routing.APIFlavorOpenAI}},
		} {
			if err := s.CreateApplication(ctx, routing.Application{
				ID: app.id, ServerID: "srv1", Type: routing.ProviderVLLM, Port: 8000 + i, Scheme: "http",
				APIFlavors: app.flavors, Priority: 1, Weight: 1, TimeoutMS: 30000, Status: routing.ServerStatusActive,
				HealthCheckMode: routing.HealthCheckModeAlwaysReachable, CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				t.Fatalf("create application %s: %v", app.id, err)
			}
			if err := s.CreateMapping(ctx, routing.ModelMapping{
				ID: "map_" + app.id, ApplicationID: app.id, GatewayModelName: app.model, AppModelName: app.model,
				Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				t.Fatalf("create mapping for %s: %v", app.id, err)
			}
		}
		for _, tc := range []struct {
			model, flavor string
			want          int
		}{
			{"img-model", routing.APIFlavorOpenAIImages, 1},
			{"img-model", routing.APIFlavorOpenAI, 0},
			{"txt-model", routing.APIFlavorOpenAI, 1},
			{"txt-model", routing.APIFlavorOpenAIImages, 0},
		} {
			got, err := s.ActiveMappingsForModel(ctx, tc.model, tc.flavor)
			if err != nil {
				t.Fatalf("ActiveMappingsForModel(%s, %s): %v", tc.model, tc.flavor, err)
			}
			if len(got) != tc.want {
				t.Errorf("ActiveMappingsForModel(%s, %s) = %d candidates, want %d", tc.model, tc.flavor, len(got), tc.want)
			}
		}
	})
}

// TestRoutingStoreActiveMappingsForModelReadsCapabilityVerdicts (Task 4)
// proves ActiveMappingsForModel's filtered join (SQL) and MemoryStore's
// mirror apply the IDENTICAL three-state-to-string boundary conversion on
// every backend: LiveProgressSupport is "supported"/"unsupported"/"" for a
// "live_progress" yes/no/absent row. Because forEachRoutingStore runs the
// SAME assertions against MemoryStore, sqlite and postgres, a divergence in
// either driver's join/mirror or in the shared
// LiveProgressSupportFromVerdict conversion surfaces here, not in
// production.
//
// It pins a SECOND property that is easy to lose by accident: that the SQL
// join is FILTERED, not merely present. The map_yes fixture deliberately
// holds TWO capability rows so the cardinality assertion below
// (len(got) != 1) fails the moment `lp.capability = ?` is dropped -- see
// that fixture's own note for why the row must stay.
func TestRoutingStoreActiveMappingsForModelReadsCapabilityVerdicts(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC)

		if err := s.CreateAIServer(ctx, routing.AIServer{
			ID: "srv1", Name: "S1", Domain: "srv1.local", Provider: routing.ProviderOllama,
			Endpoint: "http://srv1.local:11434", Status: routing.ServerStatusActive,
			HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create server: %v", err)
		}
		if err := s.CreateApplication(ctx, routing.Application{
			ID: "app1", ServerID: "srv1", Type: "ollama", Port: 11434, Scheme: "http",
			APIFlavors: []string{routing.APIFlavorOpenAI}, Priority: 1, Weight: 1,
			TimeoutMS: 30000, AffinityTTLSeconds: 300, Status: routing.ServerStatusActive,
			HealthCheckMode: routing.HealthCheckModeAlwaysReachable,
			CreatedAt:       now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create application: %v", err)
		}

		newMapping := func(id string) routing.ModelMapping {
			return routing.ModelMapping{
				ID: id, ApplicationID: "app1", GatewayModelName: "model-" + id, AppModelName: "up-" + id,
				Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now,
			}
		}
		for _, id := range []string{"map_yes", "map_no", "map_absent"} {
			if err := s.CreateMapping(ctx, newMapping(id)); err != nil {
				t.Fatalf("create mapping %s: %v", id, err)
			}
		}

		// The "vision" row is LOAD-BEARING, and not for anything this test
		// asserts about it -- nothing here reads a vision verdict at all. It
		// is what makes the len(got) != 1 assertion below able to FAIL.
		// ActiveMappingsForModel's LEFT JOIN is filtered (`lp.capability =
		// ?`, sqlite_applications.go), so a mapping holding two capability
		// rows still yields exactly ONE candidate; remove the predicate and
		// the same mapping yields one candidate PER ROW. With at most one row
		// per mapping in the fixture, an unfiltered join is indistinguishable
		// from a filtered one and the assertion cannot bite -- so a fixture
		// narrowing that drops this row silently retires the only check in
		// the repository on the predicate that
		// sqlite_applications.go's cost comment and ADR-040's roughly
		// 6-microsecond saving both rest on. Verified by mutation, in both
		// directions:
		// with the predicate removed this test fails "got 2 candidates,
		// want 1", and with it in place it passes. DO NOT remove this row.
		if err := s.UpsertMappingCapabilities(ctx, "map_yes", []routing.CapabilityRow{
			{Capability: routing.CapabilityVision, Verdict: routing.CapabilityYes, Source: routing.CapabilitySourceLlamaCppProps, CheckedAt: now},
			{Capability: routing.CapabilityLiveProgress, Verdict: routing.CapabilityYes, Source: routing.CapabilitySourceLlamaCppProps, CheckedAt: now},
		}); err != nil {
			t.Fatalf("upsert map_yes capabilities: %v", err)
		}
		if err := s.UpsertMappingCapabilities(ctx, "map_no", []routing.CapabilityRow{
			{Capability: routing.CapabilityLiveProgress, Verdict: routing.CapabilityNo, Source: routing.CapabilitySourceLlamaCppProps, CheckedAt: now},
		}); err != nil {
			t.Fatalf("upsert map_no capabilities: %v", err)
		}
		// map_absent gets no capability rows at all -- "never determined".

		for _, tc := range []struct {
			model            string
			wantLiveProgress string
		}{
			{"model-map_yes", "supported"},
			{"model-map_no", "unsupported"},
			{"model-map_absent", ""},
		} {
			got, err := s.ActiveMappingsForModel(ctx, tc.model, routing.APIFlavorOpenAI)
			if err != nil {
				t.Fatalf("active mappings for %s: %v", tc.model, err)
			}
			if len(got) != 1 {
				t.Fatalf("active mappings for %s: got %d candidates, want 1: %+v", tc.model, len(got), got)
			}
			if got[0].LiveProgressSupport != tc.wantLiveProgress {
				t.Fatalf("model %s: LiveProgressSupport = %q, want %q", tc.model, got[0].LiveProgressSupport, tc.wantLiveProgress)
			}
		}
	})
}

// --- Affinity upsert/lookup/delete round-trip -------------------------------

// TestRoutingStoreAffinityRoundTrip proves UpsertAffinity/Affinity/DeleteAffinity
// agree on both backends: miss before upsert, insert, re-pin (update
// resolved_model in place), then delete.
func TestRoutingStoreAffinityRoundTrip(t *testing.T) {
	now := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	// route_affinity.api_token_id/user_id carry FKs the SQL store enforces but
	// routing.Store has no method to satisfy (api_tokens/users are auth
	// concepts, not routing ones). Seed them directly against the concrete
	// *SQLStore before it is downcast to routing.Store. MemoryStore does not
	// check these at all, so the same literal ids ("tok1"/"u1") work there
	// with no seed.
	seedSQL := func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		if err := s.CreateUser(ctx, newTestUser("u1", "rt2-affinity@example.test", now)); err != nil {
			t.Fatalf("seed user: %v", err)
		}
		if err := s.CreatePlainToken(ctx, TokenRecord{ID: "tok1", UserID: "u1", Name: "rt2", CreatedAt: now, UpdatedAt: now}, "rt2-affinity-secret"); err != nil {
			t.Fatalf("seed token: %v", err)
		}
	}

	forEachRoutingStoreSeeded(t, seedSQL, func(t *testing.T, s routing.Store) {
		ctx := context.Background()

		if err := s.CreateAIServer(ctx, routing.AIServer{
			ID: "srv1", Name: "S1", Domain: "srv1.local", Provider: routing.ProviderOllama,
			Endpoint: "http://srv1.local:11434", Status: routing.ServerStatusActive,
			HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create server: %v", err)
		}
		if err := s.CreateApplication(ctx, routing.Application{
			ID: "app1", ServerID: "srv1", Type: "ollama", Port: 11434, Scheme: "http",
			APIFlavors: []string{routing.APIFlavorOpenAI}, Priority: 1, Weight: 1,
			TimeoutMS: 30000, AffinityTTLSeconds: 300, Status: routing.ServerStatusActive,
			HealthCheckMode: routing.HealthCheckModeAlwaysReachable, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create application: %v", err)
		}

		key := routing.AffinityKey{APITokenID: "tok1", Model: "fast-coder", APIFlavor: routing.APIFlavorOpenAI, SessionID: "sess1"}

		if _, ok, err := s.Affinity(ctx, key); err != nil || ok {
			t.Fatalf("expected no affinity before upsert, ok=%v err=%v", ok, err)
		}

		aff := routing.RouteAffinity{
			ID: "aff1", APITokenID: "tok1", UserID: "u1",
			Model: "fast-coder", ResolvedModel: "model-b", APIFlavor: routing.APIFlavorOpenAI,
			SessionID: "sess1", ApplicationID: "app1", ServerID: "srv1",
			ExpiresAt: now.Add(time.Hour), LastUsedAt: now, CreatedAt: now, UpdatedAt: now,
		}
		if err := s.UpsertAffinity(ctx, aff); err != nil {
			t.Fatalf("upsert affinity: %v", err)
		}
		got, ok, err := s.Affinity(ctx, key)
		if err != nil || !ok {
			t.Fatalf("read affinity: ok=%v err=%v", ok, err)
		}
		if got.ResolvedModel != "model-b" || got.ApplicationID != "app1" || got.ServerID != "srv1" {
			t.Fatalf("affinity after insert = %+v, want ResolvedModel=model-b ApplicationID=app1 ServerID=srv1", got)
		}

		// Re-pin to a different resolved model; the upsert must update in place
		// (same unique key: api_token_id, model, api_flavor, session_id).
		aff.ResolvedModel = "model-a"
		aff.UpdatedAt = now.Add(time.Minute)
		if err := s.UpsertAffinity(ctx, aff); err != nil {
			t.Fatalf("re-upsert affinity: %v", err)
		}
		got2, ok, err := s.Affinity(ctx, key)
		if err != nil || !ok || got2.ResolvedModel != "model-a" {
			t.Fatalf("affinity after re-pin = %+v ok=%v err=%v, want ResolvedModel=model-a", got2, ok, err)
		}

		if err := s.DeleteAffinity(ctx, key); err != nil {
			t.Fatalf("delete affinity: %v", err)
		}
		if _, ok, err := s.Affinity(ctx, key); err != nil || ok {
			t.Fatalf("expected no affinity after delete, ok=%v err=%v", ok, err)
		}
	})
}

// TestRoutingStoreAffinityInstance proves memory, sqlite and postgres agree on
// route_affinity.instance (migration 102), which keeps a pinned client on the
// process it was pinned to: a pin stores the instance it was written with, a
// re-pin of the same key (the upsert's update path) moves it -- back to 0
// included, which is a real instance rather than "no value" -- and a pin of a
// non-replicable mapping, written with no instance, reads instance 0.
func TestRoutingStoreAffinityInstance(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	// The same FK seed TestRoutingStoreAffinityRoundTrip needs: route_affinity
	// references api_tokens/users, which routing.Store cannot create.
	seedSQL := func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		if err := s.CreateUser(ctx, newTestUser("u1", "rt-affinity-instance@example.test", now)); err != nil {
			t.Fatalf("seed user: %v", err)
		}
		if err := s.CreatePlainToken(ctx, TokenRecord{ID: "tok1", UserID: "u1", Name: "rt-inst", CreatedAt: now, UpdatedAt: now}, "rt-affinity-instance-secret"); err != nil {
			t.Fatalf("seed token: %v", err)
		}
	}

	forEachRoutingStoreSeeded(t, seedSQL, func(t *testing.T, s routing.Store) {
		ctx := context.Background()

		if err := s.CreateAIServer(ctx, routing.AIServer{
			ID: "srv1", Name: "S1", Domain: "srv1.local", Provider: routing.ProviderVLLM,
			Endpoint: "http://srv1.local:8000", Status: routing.ServerStatusActive,
			HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create server: %v", err)
		}
		if err := s.CreateApplication(ctx, routing.Application{
			ID: "app1", ServerID: "srv1", Type: routing.ProviderServerAgent, Port: 8000, Scheme: "http",
			APIFlavors: []string{routing.APIFlavorOpenAI}, Priority: 1, Weight: 1,
			TimeoutMS: 30000, AffinityTTLSeconds: 300, Status: routing.ServerStatusActive,
			HealthCheckMode: routing.HealthCheckModeAlwaysReachable, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create application: %v", err)
		}

		pin := func(t *testing.T, aff routing.RouteAffinity) {
			t.Helper()
			if err := s.UpsertAffinity(ctx, aff); err != nil {
				t.Fatalf("UpsertAffinity(%s, instance %d): %v", aff.Model, aff.Instance, err)
			}
		}
		instanceOf := func(t *testing.T, key routing.AffinityKey) int {
			t.Helper()
			got, ok, err := s.Affinity(ctx, key)
			if err != nil || !ok {
				t.Fatalf("Affinity(%s): ok=%v err=%v", key.Model, ok, err)
			}
			if got.ServerID != "srv1" || got.ApplicationID != "app1" {
				t.Fatalf("Affinity(%s) = %+v, want the pin on srv1/app1", key.Model, got)
			}
			return got.Instance
		}

		plainKey := routing.AffinityKey{APITokenID: "tok1", Model: "plain-model", APIFlavor: routing.APIFlavorOpenAI, SessionID: "sess1"}
		pin(t, routing.RouteAffinity{
			ID: "aff_plain", APITokenID: "tok1", UserID: "u1", Model: "plain-model", APIFlavor: routing.APIFlavorOpenAI,
			SessionID: "sess1", ApplicationID: "app1", ServerID: "srv1",
			ExpiresAt: now.Add(time.Hour), LastUsedAt: now, CreatedAt: now, UpdatedAt: now,
		})
		if got := instanceOf(t, plainKey); got != 0 {
			t.Fatalf("a pin written with no instance reads instance %d, want 0", got)
		}

		key := routing.AffinityKey{APITokenID: "tok1", Model: "replicable-model", APIFlavor: routing.APIFlavorOpenAI, SessionID: "sess1"}
		aff := routing.RouteAffinity{
			ID: "aff_repl", APITokenID: "tok1", UserID: "u1", Model: "replicable-model", APIFlavor: routing.APIFlavorOpenAI,
			SessionID: "sess1", ApplicationID: "app1", ServerID: "srv1", Instance: 2,
			ExpiresAt: now.Add(time.Hour), LastUsedAt: now, CreatedAt: now, UpdatedAt: now,
		}
		pin(t, aff)
		if got := instanceOf(t, key); got != 2 {
			t.Fatalf("pin after insert reads instance %d, want 2", got)
		}
		for i, want := range []int{5, 0} {
			aff.Instance = want
			aff.UpdatedAt = now.Add(time.Duration(i+1) * time.Minute)
			pin(t, aff)
			if got := instanceOf(t, key); got != want {
				t.Fatalf("re-pin to instance %d reads instance %d", want, got)
			}
		}
		if got := instanceOf(t, plainKey); got != 0 {
			t.Fatalf("re-pinning another key moved the plain pin to instance %d", got)
		}
	})
}

// --- Opportunistic-metrics EWMA: parity + locked/missing no-op -------------

// TestRoutingStoreOpportunisticMetricsEWMA is the guard that replaces the
// un-extractable EWMA duplication (MemoryStore's ewma() helper vs the 3-branch
// SQL CASE in UpdateMappingOpportunisticMetrics, deliberately left in place
// per RT-2 — the SQL CASE lives inside an atomic `metrics_locked = 0` guarded
// UPDATE, so a shared Go implementation would lose that atomicity). It runs
// the exact same sample sequence against both backends and asserts the exact
// same blended values, so a change to either ewma formula that breaks parity
// fails this test. It also proves both backends apply the same locked/missing
// no-op guard.
func TestRoutingStoreOpportunisticMetricsEWMA(t *testing.T) {
	const tol = 1e-9
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)

		if err := s.CreateAIServer(ctx, routing.AIServer{
			ID: "srv1", Name: "S1", Domain: "srv1.local", Provider: routing.ProviderOllama,
			Endpoint: "http://srv1.local:11434", Status: routing.ServerStatusActive,
			HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create server: %v", err)
		}
		if err := s.CreateApplication(ctx, routing.Application{
			ID: "app1", ServerID: "srv1", Type: "ollama", Port: 11434, Scheme: "http",
			APIFlavors: []string{routing.APIFlavorOpenAI}, Priority: 1, Weight: 1,
			TimeoutMS: 30000, AffinityTTLSeconds: 300, Status: routing.ServerStatusActive,
			HealthCheckMode: routing.HealthCheckModeAlwaysReachable, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create application: %v", err)
		}
		mapping := routing.ModelMapping{
			ID: "m1", ApplicationID: "app1", GatewayModelName: "gpt-4o-mini",
			AppModelName: "up", Status: routing.ServerStatusActive,
			MetricsLocked: false, CreatedAt: now, UpdatedAt: now,
		}
		if err := s.CreateMapping(ctx, mapping); err != nil {
			t.Fatalf("create mapping: %v", err)
		}

		// (a) First positive sample against a stored 0 seeds the value directly.
		at1 := now.Add(time.Hour)
		if err := s.UpdateMappingOpportunisticMetrics(ctx, "m1", 100, 0, 0.2, at1); err != nil {
			t.Fatalf("update opportunistic metrics (seed): %v", err)
		}
		got, err := s.MappingByID(ctx, "m1")
		if err != nil {
			t.Fatalf("mapping by id: %v", err)
		}
		if diff := got.GenTokensPerSecond - 100; diff < -tol || diff > tol {
			t.Fatalf("GenTokensPerSecond = %v, want 100 (seed on first positive)", got.GenTokensPerSecond)
		}
		if got.PromptTokensPerSecond != 0 {
			t.Fatalf("PromptTokensPerSecond = %v, want 0 (non-positive sample must not seed it)", got.PromptTokensPerSecond)
		}
		if got.MetricsSource != "opportunistic" {
			t.Fatalf("MetricsSource = %q, want opportunistic", got.MetricsSource)
		}
		if got.MetricsUpdatedAt == nil || !got.MetricsUpdatedAt.Equal(at1) {
			t.Fatalf("MetricsUpdatedAt = %v, want %v", got.MetricsUpdatedAt, at1)
		}

		// (b) A second positive sample blends: 0.2*200 + 0.8*100 = 120. This is
		// the EWMA-parity assertion: MemoryStore's ewma() and the SQL CASE must
		// compute the identical blended value.
		at2 := now.Add(2 * time.Hour)
		if err := s.UpdateMappingOpportunisticMetrics(ctx, "m1", 200, 0, 0.2, at2); err != nil {
			t.Fatalf("update opportunistic metrics (blend): %v", err)
		}
		got, err = s.MappingByID(ctx, "m1")
		if err != nil {
			t.Fatalf("mapping by id: %v", err)
		}
		if diff := got.GenTokensPerSecond - 120; diff < -tol || diff > tol {
			t.Fatalf("GenTokensPerSecond = %v, want 120 (EWMA blend)", got.GenTokensPerSecond)
		}

		// (c) A non-positive gen sample leaves gen unchanged; an independent
		// positive prompt sample seeds prompt in the same call.
		at3 := now.Add(3 * time.Hour)
		if err := s.UpdateMappingOpportunisticMetrics(ctx, "m1", 0, 300, 0.2, at3); err != nil {
			t.Fatalf("update opportunistic metrics (gen-skip): %v", err)
		}
		got, err = s.MappingByID(ctx, "m1")
		if err != nil {
			t.Fatalf("mapping by id: %v", err)
		}
		if diff := got.GenTokensPerSecond - 120; diff < -tol || diff > tol {
			t.Fatalf("GenTokensPerSecond = %v, want 120 (non-positive sample must not change it)", got.GenTokensPerSecond)
		}
		if diff := got.PromptTokensPerSecond - 300; diff < -tol || diff > tol {
			t.Fatalf("PromptTokensPerSecond = %v, want 300 (seed on first positive)", got.PromptTokensPerSecond)
		}

		// (d) Lock the mapping; a subsequent opportunistic write is a benign no-op.
		mapping.GenTokensPerSecond = got.GenTokensPerSecond
		mapping.PromptTokensPerSecond = got.PromptTokensPerSecond
		mapping.MetricsLocked = true
		mapping.MetricsSource = "manual"
		mapping.UpdatedAt = now.Add(4 * time.Hour)
		if err := s.UpdateMapping(ctx, mapping); err != nil {
			t.Fatalf("lock mapping: %v", err)
		}
		at4 := now.Add(5 * time.Hour)
		if err := s.UpdateMappingOpportunisticMetrics(ctx, "m1", 9999, 9999, 0.2, at4); err != nil {
			t.Fatalf("update opportunistic metrics (locked): %v", err)
		}
		locked, err := s.MappingByID(ctx, "m1")
		if err != nil {
			t.Fatalf("mapping by id (locked): %v", err)
		}
		if diff := locked.GenTokensPerSecond - 120; diff < -tol || diff > tol {
			t.Fatalf("locked GenTokensPerSecond = %v, want 120 (opportunistic write must not overwrite a lock)", locked.GenTokensPerSecond)
		}
		if locked.MetricsSource != "manual" {
			t.Fatalf("locked MetricsSource = %q, want manual (opportunistic write must not overwrite a lock)", locked.MetricsSource)
		}

		// (e) A write against a MISSING mapping id is a benign no-op (no error).
		if err := s.UpdateMappingOpportunisticMetrics(ctx, "does-not-exist", 42, 42, 0.2, at4); err != nil {
			t.Fatalf("update opportunistic metrics (missing) = %v, want nil (benign no-op)", err)
		}
	})
}

// --- Benchmark metrics: keep-last parity + locked/missing no-op -------------

// benchmarkMetricsStore is the part of a mapping store the keep-last cases
// use. *SQLStore and every routing.Store satisfy it, so the dialect suite and
// the memory-vs-SQL suite run the same cases.
type benchmarkMetricsStore interface {
	MappingByID(ctx context.Context, id string) (routing.ModelMapping, error)
	UpdateMappingBenchmarkMetrics(ctx context.Context, id string, genTPS, promptTPS float64, loadMS int, at time.Time) error
	UpdateMappingContextProbe(ctx context.Context, id string, contextSize int, at time.Time) error
}

// checkBenchmarkMetricsKeepLast runs the keep-last cases of
// UpdateMappingBenchmarkMetrics against mapping id, which must exist and be
// unlocked. It starts from 50 / 900 / 1234 (gen / prompt / load) and checks
// that a value of 0 or below keeps its stored column, and that a call with
// nothing above 0 leaves metrics_source and metrics_updated_at alone as well.
// A context probe stamps its own provenance ("probe") before the calls that
// measure nothing, so a write of "benchmark" there is visible.
func checkBenchmarkMetricsKeepLast(t *testing.T, s benchmarkMetricsStore, id string) {
	t.Helper()
	ctx := context.Background()
	at := func(minute int) time.Time { return time.Date(2026, 9, 30, 10, minute, 0, 0, time.UTC) }
	write := func(gen, prompt float64, load int, when time.Time) {
		t.Helper()
		if err := s.UpdateMappingBenchmarkMetrics(ctx, id, gen, prompt, load, when); err != nil {
			t.Fatalf("UpdateMappingBenchmarkMetrics(%v, %v, %d): %v", gen, prompt, load, err)
		}
	}
	want := func(step string, gen, prompt float64, load int, source string, when time.Time) {
		t.Helper()
		got, err := s.MappingByID(ctx, id)
		if err != nil {
			t.Fatalf("%s: MappingByID: %v", step, err)
		}
		if got.GenTokensPerSecond != gen || got.PromptTokensPerSecond != prompt || got.LoadTimeMS != load {
			t.Fatalf("%s: gen / prompt / load = %v / %v / %d, want %v / %v / %d",
				step, got.GenTokensPerSecond, got.PromptTokensPerSecond, got.LoadTimeMS, gen, prompt, load)
		}
		if got.MetricsSource != source {
			t.Fatalf("%s: MetricsSource = %q, want %q", step, got.MetricsSource, source)
		}
		if got.MetricsUpdatedAt == nil || !got.MetricsUpdatedAt.Equal(when) {
			t.Fatalf("%s: MetricsUpdatedAt = %v, want %v", step, got.MetricsUpdatedAt, when)
		}
	}

	write(50, 900, 1234, at(0))
	want("a write that measured everything", 50, 900, 1234, "benchmark", at(0))

	write(42, 0, 0, at(1))
	want("a write that measured only the generation rate", 42, 900, 1234, "benchmark", at(1))

	if err := s.UpdateMappingContextProbe(ctx, id, 8192, at(2)); err != nil {
		t.Fatalf("UpdateMappingContextProbe: %v", err)
	}
	want("a context probe", 42, 900, 1234, "probe", at(2))

	write(0, 0, 0, at(3))
	want("a write that measured nothing", 42, 900, 1234, "probe", at(2))

	write(-1, -1, -1, at(4))
	want("a write of only negative values", 42, 900, 1234, "probe", at(2))

	write(0, 0, 1500, at(5))
	want("a write that measured only the load time", 42, 900, 1500, "benchmark", at(5))

	write(-5, 950, -7, at(6))
	want("negative values beside a measured prompt rate", 42, 950, 1500, "benchmark", at(6))

	got, err := s.MappingByID(ctx, id)
	if err != nil {
		t.Fatalf("MappingByID: %v", err)
	}
	if got.ContextSize != 8192 {
		t.Fatalf("ContextSize = %d, want 8192 (a benchmark-metrics write never touches context_size)", got.ContextSize)
	}
}

// TestRoutingStoreUpdateMappingBenchmarkMetricsKeepsUnmeasured runs the
// keep-last cases through routing.Store on every backend, so MemoryStore's
// copy of the rule is held to the SQL one, and then the locked and missing
// no-ops.
func TestRoutingStoreUpdateMappingBenchmarkMetricsKeepsUnmeasured(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 9, 30, 9, 0, 0, 0, time.UTC)

		if err := s.CreateAIServer(ctx, routing.AIServer{
			ID: "srv1", Name: "S1", Domain: "srv1.example.test", Provider: routing.ProviderOllama,
			Endpoint: "http://srv1.example.test:11434", Status: routing.ServerStatusActive,
			HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create server: %v", err)
		}
		if err := s.CreateApplication(ctx, routing.Application{
			ID: "app1", ServerID: "srv1", Type: "ollama", Port: 11434, Scheme: "http",
			APIFlavors: []string{routing.APIFlavorOpenAI}, Priority: 1, Weight: 1,
			TimeoutMS: 30000, AffinityTTLSeconds: 300, Status: routing.ServerStatusActive,
			HealthCheckMode: routing.HealthCheckModeAlwaysReachable, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create application: %v", err)
		}
		mapping := routing.ModelMapping{
			ID: "m1", ApplicationID: "app1", GatewayModelName: "gpt-4o-mini",
			AppModelName: "up", Status: routing.ServerStatusActive,
			CreatedAt: now, UpdatedAt: now,
		}
		if err := s.CreateMapping(ctx, mapping); err != nil {
			t.Fatalf("create mapping: %v", err)
		}

		checkBenchmarkMetricsKeepLast(t, s, "m1")

		// A locked mapping keeps its pinned values and provenance.
		lockedAt := time.Date(2026, 9, 30, 11, 0, 0, 0, time.UTC)
		mapping.GenTokensPerSecond = 1
		mapping.PromptTokensPerSecond = 1
		mapping.LoadTimeMS = 1
		mapping.MetricsLocked = true
		mapping.MetricsSource = "manual"
		mapping.MetricsUpdatedAt = &lockedAt
		mapping.UpdatedAt = lockedAt
		if err := s.UpdateMapping(ctx, mapping); err != nil {
			t.Fatalf("lock mapping: %v", err)
		}
		if err := s.UpdateMappingBenchmarkMetrics(ctx, "m1", 999, 999, 999, lockedAt.Add(time.Hour)); err != nil {
			t.Fatalf("UpdateMappingBenchmarkMetrics (locked): %v", err)
		}
		locked, err := s.MappingByID(ctx, "m1")
		if err != nil {
			t.Fatalf("MappingByID (locked): %v", err)
		}
		if locked.GenTokensPerSecond != 1 || locked.PromptTokensPerSecond != 1 || locked.LoadTimeMS != 1 {
			t.Fatalf("locked gen / prompt / load = %v / %v / %d, want 1 / 1 / 1 (a benchmark must not overwrite a lock)",
				locked.GenTokensPerSecond, locked.PromptTokensPerSecond, locked.LoadTimeMS)
		}
		if locked.MetricsSource != "manual" {
			t.Fatalf("locked MetricsSource = %q, want manual (a benchmark must not overwrite a lock)", locked.MetricsSource)
		}

		// A missing mapping is a benign no-op.
		if err := s.UpdateMappingBenchmarkMetrics(ctx, "does-not-exist", 42, 42, 42, lockedAt); err != nil {
			t.Fatalf("UpdateMappingBenchmarkMetrics (missing) = %v, want nil (benign no-op)", err)
		}
	})
}

// --- Audio metrics: write-what-was-measured + locked/missing no-op ---------

// TestRoutingStoreMappingAudioMetrics proves memory, sqlite and postgres agree
// on UpdateMappingAudioMetrics (migration 101), the audio benchmark's writer
// and the audio analogue of UpdateMappingBenchmarkMetrics: it writes only what
// a run measured -- a zero rate, a zero or negative TTFA or load time is "not
// measured" and keeps the stored column, alone or beside a figure that was
// measured -- writes load_time_ms only from a positive LoadTimeMS, and writes
// the concurrency ramp's count and limit as the one result they are:
// together, a 0 included, whenever the run carries a ramp result (a stop
// reason with a level of 0 or more), and neither half otherwise. It stamps
// metrics_source with the caller's source and both metrics_updated_at and
// audio_metrics_updated_at with the caller's time, writes nothing at all
// (provenance included) for a call that measured nothing, refuses a limit
// that is not one of the three stop reasons, and a rate that is negative or
// not a finite number, without writing anything, never
// touches the text metrics, and leaves a mapping whose metrics are LOCKED
// exactly as it was. Routing and the scaler read the figures from the
// candidate, so the ActiveMappingsForModel join is held to MappingByID on
// every step.
func TestRoutingStoreMappingAudioMetrics(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 11, 3, 9, 0, 0, 0, time.UTC)
		at := func(minute int) time.Time { return time.Date(2026, 11, 3, 10, minute, 0, 0, time.UTC) }

		if err := s.CreateAIServer(ctx, routing.AIServer{
			ID: "srv_aud", Name: "Audio", Domain: "aud.example.test", Provider: routing.ProviderAudioCpp,
			Endpoint: "http://aud.example.test:8080", Status: routing.ServerStatusActive,
			HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create server: %v", err)
		}
		if err := s.CreateApplication(ctx, routing.Application{
			ID: "app_aud", ServerID: "srv_aud", Type: routing.ProviderAudioCpp, Port: 8080, Scheme: "http",
			APIFlavors: []string{routing.APIFlavorOpenAIAudio}, Priority: 1, Weight: 1,
			TimeoutMS: 30000, AffinityTTLSeconds: 300, Status: routing.ServerStatusActive,
			HealthCheckMode: routing.HealthCheckModeAlwaysReachable, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create application: %v", err)
		}
		if err := s.CreateMapping(ctx, routing.ModelMapping{
			ID: "m_aud", ApplicationID: "app_aud", GatewayModelName: "aud-tts", AppModelName: "up-tts",
			Status: routing.ServerStatusActive, GenTokensPerSecond: 50, PromptTokensPerSecond: 900,
			ContextSize: 8192, LoadTimeMS: 1234, MetricsSource: "benchmark", MetricsUpdatedAt: &now,
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create mapping: %v", err)
		}

		type audio struct {
			rate     float64
			ttfa     int64
			realtime int
			limit    string
			loadMS   int
		}
		audioOf := func(m routing.ModelMapping) audio {
			return audio{m.AudioRateX, m.AudioTTFAMS, m.AudioRealtimeConcurrency, m.AudioConcurrencyLimit, m.LoadTimeMS}
		}
		// read returns MappingByID's view and fails unless the routing join
		// carries the same figures and stamps, and the text metrics are intact.
		read := func(t *testing.T) routing.ModelMapping {
			t.Helper()
			got, err := s.MappingByID(ctx, "m_aud")
			if err != nil {
				t.Fatalf("MappingByID: %v", err)
			}
			cands, err := s.ActiveMappingsForModel(ctx, "aud-tts", routing.APIFlavorOpenAIAudio)
			if err != nil || len(cands) != 1 {
				t.Fatalf("ActiveMappingsForModel: %d candidates, err %v", len(cands), err)
			}
			cm := cands[0].Mapping
			if audioOf(cm) != audioOf(got) || !sameTimePtr(cm.AudioMetricsUpdatedAt, got.AudioMetricsUpdatedAt) {
				t.Fatalf("the routing join disagrees with MappingByID: candidate %+v (stamp %v), mapping %+v (stamp %v)",
					audioOf(cm), cm.AudioMetricsUpdatedAt, audioOf(got), got.AudioMetricsUpdatedAt)
			}
			if got.GenTokensPerSecond != 50 || got.PromptTokensPerSecond != 900 || got.ContextSize != 8192 {
				t.Fatalf("an audio-metrics write touched a text metric: gen / prompt / context = %v / %v / %d, want 50 / 900 / 8192",
					got.GenTokensPerSecond, got.PromptTokensPerSecond, got.ContextSize)
			}
			return got
		}
		write := func(t *testing.T, m routing.AudioMetrics, source string, when time.Time) {
			t.Helper()
			if err := s.UpdateMappingAudioMetrics(ctx, "m_aud", m, source, when); err != nil {
				t.Fatalf("UpdateMappingAudioMetrics(%+v, %q): %v", m, source, err)
			}
		}
		// check fails unless the mapping reads want, source and both stamps at
		// when: the caller's time, the moment the run measured, rather than
		// one the store would take for itself.
		check := func(t *testing.T, step string, want audio, source string, when time.Time) routing.ModelMapping {
			t.Helper()
			got := read(t)
			if audioOf(got) != want {
				t.Fatalf("%s: audio figures %+v, want %+v", step, audioOf(got), want)
			}
			if got.MetricsSource != source {
				t.Fatalf("%s: MetricsSource = %q, want %q", step, got.MetricsSource, source)
			}
			if got.MetricsUpdatedAt == nil || !got.MetricsUpdatedAt.Equal(when) {
				t.Fatalf("%s: MetricsUpdatedAt = %v, want the caller's %v", step, got.MetricsUpdatedAt, when)
			}
			if got.AudioMetricsUpdatedAt == nil || !got.AudioMetricsUpdatedAt.Equal(when) {
				t.Fatalf("%s: AudioMetricsUpdatedAt = %v, want the caller's %v", step, got.AudioMetricsUpdatedAt, when)
			}
			return got
		}
		// unchanged fails unless the mapping still reads exactly as want did:
		// the figures, the source and both stamps.
		unchanged := func(t *testing.T, step string, want routing.ModelMapping) {
			t.Helper()
			got := read(t)
			if audioOf(got) != audioOf(want) || got.MetricsSource != want.MetricsSource ||
				!sameTimePtr(got.MetricsUpdatedAt, want.MetricsUpdatedAt) || !sameTimePtr(got.AudioMetricsUpdatedAt, want.AudioMetricsUpdatedAt) {
				t.Fatalf("%s changed the mapping: %+v (source %q, stamps %v / %v), want %+v (source %q, stamps %v / %v)",
					step, audioOf(got), got.MetricsSource, got.MetricsUpdatedAt, got.AudioMetricsUpdatedAt,
					audioOf(want), want.MetricsSource, want.MetricsUpdatedAt, want.AudioMetricsUpdatedAt)
			}
		}

		write(t, routing.AudioMetrics{
			RateX: 3.25, TTFAMS: 420, RealtimeConcurrency: 2, ConcurrencyLimit: routing.AudioLimitPerformance, LoadTimeMS: 5100,
		}, "audio_benchmark", at(0))
		check(t, "a write that measured everything", audio{3.25, 420, 2, routing.AudioLimitPerformance, 5100}, "audio_benchmark", at(0))

		write(t, routing.AudioMetrics{RateX: 2.5, TTFAMS: 380}, "audio_speed", at(1))
		check(t, "a speed-only write", audio{2.5, 380, 2, routing.AudioLimitPerformance, 5100}, "audio_speed", at(1))

		write(t, routing.AudioMetrics{RealtimeConcurrency: 3, ConcurrencyLimit: routing.AudioLimitResources}, "audio_capacity", at(2))
		check(t, "a capacity-only write", audio{2.5, 380, 3, routing.AudioLimitResources, 5100}, "audio_capacity", at(2))

		// The ramp's count and limit are one result, written as a pair, and a
		// ramp that found no good level measured 0: the model is not real-time
		// even with one stream. That 0 replaces a stored count like any other
		// level. Kept, the old count would sit next to the new limit and stamp
		// and claim what the latest ramp contradicts: a "performance" ceiling of
		// 3, under which the scaler would keep starting instances of a model that
		// cannot serve one stream in real time, or a ">= 2" lower bound from a
		// ramp whose very first ensure was refused.
		write(t, routing.AudioMetrics{RealtimeConcurrency: 0, ConcurrencyLimit: routing.AudioLimitPerformance}, "audio_benchmark", at(3))
		check(t, "a ramp that measured 0 over a stored count", audio{2.5, 380, 0, routing.AudioLimitPerformance, 5100}, "audio_benchmark", at(3))

		write(t, routing.AudioMetrics{RealtimeConcurrency: 2, ConcurrencyLimit: routing.AudioLimitCap}, "audio_capacity", at(4))
		check(t, "a ramp that reached its cap", audio{2.5, 380, 2, routing.AudioLimitCap, 5100}, "audio_capacity", at(4))

		write(t, routing.AudioMetrics{RealtimeConcurrency: 0, ConcurrencyLimit: routing.AudioLimitResources}, "audio_benchmark", at(5))
		last := check(t, "a ramp refused at its first level, over a stored count", audio{2.5, 380, 0, routing.AudioLimitResources, 5100}, "audio_benchmark", at(5))

		// A call that measured nothing writes nothing, provenance included: all
		// zero; only negatives, together and one figure at a time, so every
		// per-field guard is held on its own; and either half of a ramp result
		// alone -- a count without the reason the ramp stopped, or a reason with
		// a negative level no ramp can end on -- since writing it would pair it
		// with the other half of an older ramp.
		for _, nothing := range []routing.AudioMetrics{
			{},
			{TTFAMS: -5, RealtimeConcurrency: -2, LoadTimeMS: -3},
			{TTFAMS: -5},
			{LoadTimeMS: -3},
			{RealtimeConcurrency: 4},
			{RealtimeConcurrency: -1, ConcurrencyLimit: routing.AudioLimitCap},
		} {
			write(t, nothing, "audio_nothing", at(6))
			unchanged(t, fmt.Sprintf("a write that measured nothing (%+v)", nothing), last)
		}

		// One measured figure alone writes that figure and the provenance and
		// keeps every other one, a stored 0 count included: each per-field
		// guard lets its own figure through without moving a neighbour.
		write(t, routing.AudioMetrics{LoadTimeMS: 4800}, "audio_speed", at(7))
		check(t, "a write that measured only the load time", audio{2.5, 380, 0, routing.AudioLimitResources, 4800}, "audio_speed", at(7))
		write(t, routing.AudioMetrics{RateX: 1.75}, "audio_speed", at(8))
		check(t, "a write that measured only the rate", audio{1.75, 380, 0, routing.AudioLimitResources, 4800}, "audio_speed", at(8))
		write(t, routing.AudioMetrics{TTFAMS: 250}, "audio_speed", at(9))
		check(t, "a write that measured only the TTFA", audio{1.75, 250, 0, routing.AudioLimitResources, 4800}, "audio_speed", at(9))

		// A figure that was not measured keeps its column even beside one that
		// was: the guards are per field, not per call.
		write(t, routing.AudioMetrics{RateX: 0, TTFAMS: 300}, "audio_speed", at(10))
		check(t, "a zero rate beside a measured TTFA", audio{1.75, 300, 0, routing.AudioLimitResources, 4800}, "audio_speed", at(10))
		write(t, routing.AudioMetrics{RateX: 2.25, TTFAMS: -5}, "audio_speed", at(11))
		check(t, "a negative TTFA beside a measured rate", audio{2.25, 300, 0, routing.AudioLimitResources, 4800}, "audio_speed", at(11))
		write(t, routing.AudioMetrics{RateX: 2, LoadTimeMS: -7}, "audio_speed", at(12))
		check(t, "a negative load time beside a measured rate", audio{2, 300, 0, routing.AudioLimitResources, 4800}, "audio_speed", at(12))
		write(t, routing.AudioMetrics{TTFAMS: 280, RealtimeConcurrency: -1, ConcurrencyLimit: routing.AudioLimitPerformance}, "audio_speed", at(13))
		check(t, "a negative ramp level beside a measured TTFA", audio{2, 280, 0, routing.AudioLimitResources, 4800}, "audio_speed", at(13))
		write(t, routing.AudioMetrics{RealtimeConcurrency: 5, LoadTimeMS: 4500}, "audio_speed", at(14))
		measured := check(t, "a ramp count without its reason beside a measured load time", audio{2, 280, 0, routing.AudioLimitResources, 4500}, "audio_speed", at(14))

		// A limit that is not one of the three stop reasons, and a rate that is
		// negative or not a finite number, are refused, and the call writes
		// nothing at all -- not the figures beside it, not the provenance --
		// whether or not its ramp half would otherwise count.
		for _, bad := range []routing.AudioMetrics{
			{RealtimeConcurrency: 3, ConcurrencyLimit: "throughput"},
			{RateX: 9, TTFAMS: 1, LoadTimeMS: 1, RealtimeConcurrency: 2, ConcurrencyLimit: "Performance"},
			{RealtimeConcurrency: -1, ConcurrencyLimit: " cap"},
			{RateX: -1, TTFAMS: 1},
			{RateX: math.NaN(), TTFAMS: 1},
			{RateX: math.Inf(1)},
		} {
			if err := s.UpdateMappingAudioMetrics(ctx, "m_aud", bad, "audio_refused", at(15)); err == nil {
				t.Fatalf("UpdateMappingAudioMetrics(%+v) = nil, want it refused", bad)
			}
			unchanged(t, fmt.Sprintf("a refused write (%+v)", bad), measured)
		}

		// A lock-only operator save keeps the audio figures, and a locked
		// mapping keeps its figures and provenance against the benchmark.
		mapping, err := s.MappingByID(ctx, "m_aud")
		if err != nil {
			t.Fatalf("MappingByID: %v", err)
		}
		mapping.MetricsLocked = true
		mapping.UpdatedAt = now.Add(time.Hour)
		if err := s.UpdateMappingEditable(ctx, mapping, routing.MappingMetricsMask{}); err != nil {
			t.Fatalf("lock mapping: %v", err)
		}
		unchanged(t, "a lock-only save", measured)
		write(t, routing.AudioMetrics{
			RateX: 9, TTFAMS: 1, RealtimeConcurrency: 8, ConcurrencyLimit: routing.AudioLimitCap, LoadTimeMS: 1,
		}, "audio_benchmark", at(16))
		unchanged(t, "an audio-metrics write over a LOCKED mapping", measured)

		// A missing mapping is a benign no-op, but an unknown limit is refused
		// there too: the store checks the run before it looks for the row.
		if err := s.UpdateMappingAudioMetrics(ctx, "does-not-exist", routing.AudioMetrics{RateX: 1}, "audio_benchmark", at(17)); err != nil {
			t.Fatalf("UpdateMappingAudioMetrics (missing) = %v, want nil (benign no-op)", err)
		}
		if err := s.UpdateMappingAudioMetrics(ctx, "does-not-exist", routing.AudioMetrics{ConcurrencyLimit: "bogus"}, "audio_benchmark", at(17)); err == nil {
			t.Fatal("UpdateMappingAudioMetrics (missing, unknown limit) = nil, want the limit refused")
		}
	})
}

// TestRoutingStoreClearMappingAudioConcurrency proves memory, sqlite and
// postgres agree on ClearMappingAudioConcurrency: it writes the ramp pair back
// to unknown (0, "") and touches nothing else -- not the rate, the TTFA, the
// load time or the provenance -- and leaves a LOCKED mapping, and a missing
// one, alone without an error.
func TestRoutingStoreClearMappingAudioConcurrency(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 11, 3, 9, 0, 0, 0, time.UTC)
		measuredAt := now.Add(time.Hour)
		if err := s.CreateAIServer(ctx, routing.AIServer{
			ID: "srv_clr", Name: "Clear", Domain: "clr.example.test", Provider: routing.ProviderAudioCpp,
			Endpoint: "http://clr.example.test:8080", Status: routing.ServerStatusActive,
			HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create server: %v", err)
		}
		if err := s.CreateApplication(ctx, routing.Application{
			ID: "app_clr", ServerID: "srv_clr", Type: routing.ProviderAudioCpp, Port: 8080, Scheme: "http",
			APIFlavors: []string{routing.APIFlavorOpenAIAudio}, Priority: 1, Weight: 1,
			TimeoutMS: 30000, AffinityTTLSeconds: 300, Status: routing.ServerStatusActive,
			HealthCheckMode: routing.HealthCheckModeAlwaysReachable, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create application: %v", err)
		}
		for _, id := range []string{"m_clr", "m_lck"} {
			if err := s.CreateMapping(ctx, routing.ModelMapping{
				ID: id, ApplicationID: "app_clr", GatewayModelName: "clr-" + id, AppModelName: "up-" + id,
				Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				t.Fatalf("create mapping %s: %v", id, err)
			}
			if err := s.UpdateMappingAudioMetrics(ctx, id, routing.AudioMetrics{
				RateX: 3, TTFAMS: 400, RealtimeConcurrency: 1, ConcurrencyLimit: routing.AudioLimitPerformance, LoadTimeMS: 2500,
			}, "audio_benchmark", measuredAt); err != nil {
				t.Fatalf("seed audio metrics %s: %v", id, err)
			}
		}
		locked, err := s.MappingByID(ctx, "m_lck")
		if err != nil {
			t.Fatalf("MappingByID m_lck: %v", err)
		}
		locked.MetricsLocked = true
		if err := s.UpdateMapping(ctx, locked); err != nil {
			t.Fatalf("lock m_lck: %v", err)
		}

		for _, id := range []string{"m_clr", "m_lck", "does-not-exist"} {
			if err := s.ClearMappingAudioConcurrency(ctx, id); err != nil {
				t.Fatalf("ClearMappingAudioConcurrency(%s) = %v, want nil", id, err)
			}
		}

		got, err := s.MappingByID(ctx, "m_clr")
		if err != nil {
			t.Fatalf("MappingByID m_clr: %v", err)
		}
		if got.AudioRealtimeConcurrency != 0 || got.AudioConcurrencyLimit != "" {
			t.Fatalf("cleared pair = %d / %q, want 0 / \"\"", got.AudioRealtimeConcurrency, got.AudioConcurrencyLimit)
		}
		if got.AudioRateX != 3 || got.AudioTTFAMS != 400 || got.LoadTimeMS != 2500 || got.MetricsSource != "audio_benchmark" ||
			!sameTimePtr(got.AudioMetricsUpdatedAt, &measuredAt) || !sameTimePtr(got.MetricsUpdatedAt, &measuredAt) {
			t.Fatalf("the clear touched another column: %+v", got)
		}
		gotLocked, err := s.MappingByID(ctx, "m_lck")
		if err != nil {
			t.Fatalf("MappingByID m_lck: %v", err)
		}
		if gotLocked.AudioRealtimeConcurrency != 1 || gotLocked.AudioConcurrencyLimit != routing.AudioLimitPerformance {
			t.Fatalf("locked pair = %d / %q, want 1 / performance kept", gotLocked.AudioRealtimeConcurrency, gotLocked.AudioConcurrencyLimit)
		}
	})
}

// TestRoutingStoreUpdateMappingEditableAudio proves memory, sqlite and postgres
// agree on the audio half of UpdateMappingEditable: a supplied audio column is
// written (a supplied 0 reads back as "not measured"), the count and limit only
// together, an unsupplied one keeps its value even from a stale struct, both
// stamps are taken when an audio column is supplied and audio_metrics_updated_at
// is left alone when none is, and a mapping ValidateMappingAudioMetrics refuses
// is refused without a write.
func TestRoutingStoreUpdateMappingEditableAudio(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 11, 4, 9, 0, 0, 0, time.UTC)
		if err := s.CreateAIServer(ctx, routing.AIServer{ID: "srv_ed", Name: "Ed", Domain: "ed.example.test", Provider: routing.ProviderAudioCpp, Endpoint: "http://ed.example.test:8080", Status: routing.ServerStatusActive, HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatalf("create server: %v", err)
		}
		if err := s.CreateApplication(ctx, routing.Application{ID: "app_ed", ServerID: "srv_ed", Type: routing.ProviderAudioCpp, Port: 8080, Scheme: "http", APIFlavors: []string{routing.APIFlavorOpenAIAudio}, Priority: 1, Weight: 1, TimeoutMS: 30000, Status: routing.ServerStatusActive, HealthCheckMode: routing.HealthCheckModeAlwaysReachable, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatalf("create application: %v", err)
		}
		base := routing.ModelMapping{ID: "m_ed", ApplicationID: "app_ed", GatewayModelName: "ed-tts", AppModelName: "up", Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}
		if err := s.CreateMapping(ctx, base); err != nil {
			t.Fatalf("create mapping: %v", err)
		}
		type audio struct {
			rate  float64
			ttfa  int64
			count int
			limit string
		}
		read := func(t *testing.T) (audio, routing.ModelMapping) {
			t.Helper()
			got, err := s.MappingByID(ctx, "m_ed")
			if err != nil {
				t.Fatalf("MappingByID: %v", err)
			}
			return audio{got.AudioRateX, got.AudioTTFAMS, got.AudioRealtimeConcurrency, got.AudioConcurrencyLimit}, got
		}
		at1 := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)
		m := base
		m.AudioRateX, m.AudioTTFAMS, m.AudioRealtimeConcurrency, m.AudioConcurrencyLimit = 2.5, 300, 3, routing.AudioLimitPerformance
		m.MetricsSource, m.MetricsUpdatedAt, m.AudioMetricsUpdatedAt = "manual", &at1, &at1
		if err := s.UpdateMappingEditable(ctx, m, routing.MappingMetricsMask{AudioRateX: true, AudioTTFAMS: true, AudioConcurrencyPair: true}); err != nil {
			t.Fatalf("UpdateMappingEditable (all audio): %v", err)
		}
		got, row := read(t)
		if want := (audio{2.5, 300, 3, routing.AudioLimitPerformance}); got != want {
			t.Fatalf("written = %+v, want %+v", got, want)
		}
		if row.MetricsSource != "manual" || !sameTimePtr(row.MetricsUpdatedAt, &at1) || !sameTimePtr(row.AudioMetricsUpdatedAt, &at1) {
			t.Fatalf("stamps = %q %v %v, want manual and %v twice", row.MetricsSource, row.MetricsUpdatedAt, row.AudioMetricsUpdatedAt, at1)
		}

		// A stale struct with only the rate supplied (as 0): the rate is cleared,
		// the rest kept.
		at2 := at1.Add(time.Hour)
		stale := base
		stale.MetricsSource, stale.MetricsUpdatedAt, stale.AudioMetricsUpdatedAt = "manual", &at2, &at2
		if err := s.UpdateMappingEditable(ctx, stale, routing.MappingMetricsMask{AudioRateX: true}); err != nil {
			t.Fatalf("UpdateMappingEditable (rate 0): %v", err)
		}
		if got, _ := read(t); got != (audio{0, 300, 3, routing.AudioLimitPerformance}) {
			t.Fatalf("after clearing the rate = %+v, want only the rate cleared", got)
		}

		// A config-only edit from a stale struct touches no audio column and no stamp.
		at3 := at2.Add(time.Hour)
		configOnly := base
		configOnly.GatewayModelName, configOnly.AudioMetricsUpdatedAt = "ed-tts-2", &at3
		if err := s.UpdateMappingEditable(ctx, configOnly, routing.MappingMetricsMask{}); err != nil {
			t.Fatalf("UpdateMappingEditable (config only): %v", err)
		}
		got, row = read(t)
		if got != (audio{0, 300, 3, routing.AudioLimitPerformance}) || !sameTimePtr(row.AudioMetricsUpdatedAt, &at2) {
			t.Fatalf("after a config-only edit = %+v @ %v, want the audio columns and their stamp kept", got, row.AudioMetricsUpdatedAt)
		}

		// A count without its limit is refused, writing nothing.
		bad := row
		bad.AudioConcurrencyLimit, bad.AudioRealtimeConcurrency = "", 4
		if err := s.UpdateMappingEditable(ctx, bad, routing.MappingMetricsMask{AudioConcurrencyPair: true}); !errors.Is(err, routing.ErrAudioMetricsInvalid) {
			t.Fatalf("UpdateMappingEditable (count without limit) = %v, want ErrAudioMetricsInvalid", err)
		}
		if got, _ := read(t); got != (audio{0, 300, 3, routing.AudioLimitPerformance}) {
			t.Fatalf("after a refused write = %+v, want it unchanged", got)
		}
	})
}

// sameTimePtr reports whether two optional stamps are both absent or the same
// instant (Equal, not ==: the drivers return different *time.Location values).
func sameTimePtr(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

// --- Capability rows and metrics_locked (#49-3) -----------------------------

// TestUpsertMappingCapabilitiesIgnoresMetricsLock is the load-bearing test for
// the deliberate deviation in UpsertMappingCapabilities: UNLIKE every targeted
// mapping METRIC writer (UpdateMappingContextProbe,
// UpdateMappingBenchmarkMetrics, UpdateMappingOpportunisticMetrics,
// UpdateMappingCapacityMetrics, UpdateMappingAudioMetrics,
// UpdateMappingEnergyEWMA -- six for six), this one must NOT be blocked by
// MetricsLocked, and must NOT restamp MetricsSource / MetricsUpdatedAt. It
// writes a capability row on a mapping that is LOCKED, with a known
// MetricsSource, a known MetricsUpdatedAt and a known GenTokensPerSecond, and
// asserts the row lands while all four metrics fields stay exactly as
// seeded. If a future change "fixes" this writer to look like its metric
// siblings (adds a MetricsLocked guard, or starts stamping the metrics
// provenance columns), this test must fail on both backends.
//
// It is this file's converted form of the same test that pinned the property
// for the pre-78 live_progress_support column: the argument
// (routing.MappingStore.UpsertMappingCapabilities) survived the columns'
// writers, so the test that pins it moved onto the table rather than being
// deleted with them.
func TestUpsertMappingCapabilitiesIgnoresMetricsLock(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 9, 8, 12, 0, 0, 0, time.UTC)

		if err := s.CreateAIServer(ctx, routing.AIServer{
			ID: "srv1", Name: "S1", Domain: "srv1.local", Provider: routing.ProviderOllama,
			Endpoint: "http://srv1.local:11434", Status: routing.ServerStatusActive,
			HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create server: %v", err)
		}
		if err := s.CreateApplication(ctx, routing.Application{
			ID: "app1", ServerID: "srv1", Type: "ollama", Port: 11434, Scheme: "http",
			APIFlavors: []string{routing.APIFlavorOpenAI}, Priority: 1, Weight: 1,
			TimeoutMS: 30000, AffinityTTLSeconds: 300, Status: routing.ServerStatusActive,
			HealthCheckMode: routing.HealthCheckModeAlwaysReachable, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create application: %v", err)
		}

		mapping := routing.ModelMapping{
			ID: "m1", ApplicationID: "app1", GatewayModelName: "gpt-4o-mini",
			AppModelName: "up", Status: routing.ServerStatusActive,
			CreatedAt: now, UpdatedAt: now,
		}
		if err := s.CreateMapping(ctx, mapping); err != nil {
			t.Fatalf("create mapping: %v", err)
		}

		// Lock the mapping with a known throughput + provenance, exactly as an
		// operator pinning numbers they answer for would (via UpdateMapping).
		metricsAt := now.Add(time.Hour)
		const seededThroughput = 42.5
		mapping.GenTokensPerSecond = seededThroughput
		mapping.MetricsLocked = true
		mapping.MetricsSource = "benchmark"
		mapping.MetricsUpdatedAt = &metricsAt
		mapping.UpdatedAt = now.Add(2 * time.Hour)
		if err := s.UpdateMapping(ctx, mapping); err != nil {
			t.Fatalf("lock mapping: %v", err)
		}

		// Write a capability row on the LOCKED mapping.
		verdictAt := now.Add(3 * time.Hour)
		if err := s.UpsertMappingCapabilities(ctx, "m1", []routing.CapabilityRow{{
			Capability: routing.CapabilityLiveProgress, Verdict: routing.CapabilityYes,
			Source: routing.CapabilitySourceLlamaCppProps, CheckedAt: verdictAt,
		}}); err != nil {
			t.Fatalf("upsert mapping capabilities: %v", err)
		}

		// The verdict landed -- the lock did NOT block it.
		caps, err := s.MappingCapabilities(ctx, "m1")
		if err != nil {
			t.Fatalf("mapping capabilities: %v", err)
		}
		if len(caps) != 1 {
			t.Fatalf("capability rows = %+v, want exactly 1 (MetricsLocked must not block this writer)", caps)
		}
		if caps[0].Capability != routing.CapabilityLiveProgress || caps[0].Verdict != routing.CapabilityYes {
			t.Fatalf("capability row = %+v, want live_progress/yes", caps[0])
		}
		if caps[0].Source != routing.CapabilitySourceLlamaCppProps {
			t.Fatalf("capability row Source = %q, want %q", caps[0].Source, routing.CapabilitySourceLlamaCppProps)
		}
		if !caps[0].CheckedAt.Equal(verdictAt) {
			t.Fatalf("capability row CheckedAt = %v, want %v", caps[0].CheckedAt, verdictAt)
		}

		got, err := s.MappingByID(ctx, "m1")
		if err != nil {
			t.Fatalf("mapping by id: %v", err)
		}

		// All four metrics fields are untouched.
		if got.MetricsSource != "benchmark" {
			t.Fatalf("MetricsSource = %q, want %q (must be untouched by a capability write)", got.MetricsSource, "benchmark")
		}
		if got.MetricsUpdatedAt == nil || !got.MetricsUpdatedAt.Equal(metricsAt) {
			t.Fatalf("MetricsUpdatedAt = %v, want %v (must be untouched by a capability write)", got.MetricsUpdatedAt, metricsAt)
		}
		if got.GenTokensPerSecond != seededThroughput {
			t.Fatalf("GenTokensPerSecond = %v, want %v (must be untouched by a capability write)", got.GenTokensPerSecond, seededThroughput)
		}
		if !got.MetricsLocked {
			t.Fatalf("MetricsLocked = %v, want true (must be untouched by a capability write)", got.MetricsLocked)
		}
	})
}

// TestUpsertMappingCapabilitiesUnknownMappingFails pins the ONE way
// UpsertMappingCapabilities is NOT "the benign no-op every other targeted
// mapping writer promises for a missing id" (see case (e) in
// TestUpdateMappingMetrics* above, and DeleteMappingCapability's own doc):
// model_mapping_capabilities.mapping_id carries a real FK
// (`references model_mappings(id) on delete cascade`, migration 78), so
// writing against a mapping id that does not exist fails on every driver
// instead of silently creating an orphan row.
//
// This is a fix, not a pre-existing property: MemoryStore originally had no
// existence check here at all (unlike its sibling mapping-child writers
// UpsertRuntimeSpec/InsertBenchmarkRun) and would fabricate a capabilities
// entry for a mapping that was never created -- invisible on the SQL drivers,
// which have always rejected it via the real FK, so the divergence would
// only ever have surfaced through a memory-mode-only bug report. This test
// is what makes it visible instead: both backends must not only ERROR, they
// must leave NO row behind.
func TestUpsertMappingCapabilitiesUnknownMappingFails(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC)

		err := s.UpsertMappingCapabilities(ctx, "does-not-exist", []routing.CapabilityRow{{
			Capability: routing.CapabilityVision, Verdict: routing.CapabilityYes,
			Source: routing.CapabilitySourceLlamaCppProps, CheckedAt: now,
		}})
		if err == nil {
			t.Fatalf("UpsertMappingCapabilities(missing mapping) = nil error, want a failure (FK violation on SQL, ErrNotFound on memory)")
		}

		caps, err := s.MappingCapabilities(ctx, "does-not-exist")
		if err != nil {
			t.Fatalf("MappingCapabilities: %v", err)
		}
		if len(caps) != 0 {
			t.Fatalf("capability rows = %+v, want none -- the rejected write must not leave an orphan row behind", caps)
		}
	})
}

// --- Capability rows (model_mapping_capabilities) ---------------------------

// TestMappingCapabilityRows proves the per-capability row API on both
// drivers: rows round-trip with their provenance, a second write for the same
// (mapping, capability) REPLACES rather than duplicating, a delete returns a
// capability to unknown, and "unknown" is expressed by the ABSENCE of a row
// rather than by an empty verdict -- including in the bulk reader, which must
// not invent a key for a mapping that has no rows.
func TestMappingCapabilityRows(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC)

		// server + app + mapping "m1" exactly as
		// TestUpsertMappingCapabilitiesIgnoresMetricsLock builds them.
		if err := s.CreateAIServer(ctx, routing.AIServer{
			ID: "srv1", Name: "S1", Domain: "srv1.local", Provider: routing.ProviderOllama,
			Endpoint: "http://srv1.local:11434", Status: routing.ServerStatusActive,
			HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create server: %v", err)
		}
		if err := s.CreateApplication(ctx, routing.Application{
			ID: "app1", ServerID: "srv1", Type: "ollama", Port: 11434, Scheme: "http",
			APIFlavors: []string{routing.APIFlavorOpenAI}, Priority: 1, Weight: 1,
			TimeoutMS: 30000, AffinityTTLSeconds: 300, Status: routing.ServerStatusActive,
			HealthCheckMode: routing.HealthCheckModeAlwaysReachable, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create application: %v", err)
		}
		if err := s.CreateMapping(ctx, routing.ModelMapping{
			ID: "m1", ApplicationID: "app1", GatewayModelName: "gpt-4o-mini",
			AppModelName: "up", Status: routing.ServerStatusActive,
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create mapping: %v", err)
		}

		rows := []routing.CapabilityRow{
			{Capability: routing.CapabilityVision, Verdict: routing.CapabilityYes, Source: routing.CapabilitySourceLlamaCppProps, CheckedAt: now},
			{Capability: routing.CapabilityTools, Verdict: routing.CapabilityNo, Source: routing.CapabilitySourceLlamaCppProps, CheckedAt: now},
		}
		if err := s.UpsertMappingCapabilities(ctx, "m1", rows); err != nil {
			t.Fatalf("upsert: %v", err)
		}
		got, err := s.MappingCapabilities(ctx, "m1")
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("got %d rows, want 2: %+v", len(got), got)
		}
		byName := map[string]routing.CapabilityRow{}
		for _, r := range got {
			byName[r.Capability] = r
		}
		if byName["vision"].Verdict != "yes" || byName["vision"].Source != "llama_cpp_props" {
			t.Fatalf("vision row = %+v", byName["vision"])
		}
		if byName["vision"].CheckedAt.IsZero() {
			t.Fatal("checked_at not stored")
		}
		if _, present := byName["audio"]; present {
			t.Fatal("an unwritten capability must be ABSENT, not a row -- absence is how unknown is expressed")
		}

		// Upsert replaces in place: same capability, new verdict, no duplicate row.
		later := now.Add(time.Hour)
		if err := s.UpsertMappingCapabilities(ctx, "m1", []routing.CapabilityRow{
			{Capability: routing.CapabilityVision, Verdict: routing.CapabilityNo, Source: routing.CapabilitySourceVisionBenchmark, CheckedAt: later},
		}); err != nil {
			t.Fatalf("re-upsert: %v", err)
		}
		got, err = s.MappingCapabilities(ctx, "m1")
		if err != nil {
			t.Fatalf("read after re-upsert: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("upsert duplicated a row: %d rows %+v", len(got), got)
		}
		for _, r := range got {
			if r.Capability == "vision" && (r.Verdict != "no" || r.Source != "vision_benchmark") {
				t.Fatalf("upsert did not replace: %+v", r)
			}
		}

		// Delete returns a capability to unknown -- the state the old bool
		// could not express.
		if err := s.DeleteMappingCapability(ctx, "m1", routing.CapabilityVision); err != nil {
			t.Fatalf("delete: %v", err)
		}
		got, err = s.MappingCapabilities(ctx, "m1")
		if err != nil {
			t.Fatalf("read after delete: %v", err)
		}
		for _, r := range got {
			if r.Capability == "vision" {
				t.Fatal("delete left the row behind")
			}
		}
		// Deleting an absent row is a benign no-op, not an error.
		if err := s.DeleteMappingCapability(ctx, "m1", routing.CapabilityVision); err != nil {
			t.Fatalf("delete of an absent row must be a no-op: %v", err)
		}
		// Every OTHER failing shape is a benign no-op too, on every driver: an
		// unknown mapping id, a capability name no code knows, and an empty
		// name. This is not a curiosity -- it is the reason the portal's reset
		// path (an empty verdict in portal.Service.UpdateMapping's
		// CapabilityVerdicts) has to carry BOTH its own authorisation
		// (authorizeMapping) and its own empty-name rejection. The store hands
		// that path NO existence signal to lean on: "refused", "the mapping does
		// not exist" and "deleted nothing" are indistinguishable here by design,
		// unlike UpsertMappingCapabilities, whose FK makes an unknown mapping an
		// error (see TestUpsertMappingCapabilitiesUnknownMappingFails).
		for _, absent := range []struct{ mappingID, capability string }{
			{"does-not-exist", routing.CapabilityVision},
			{"m1", "a_capability_no_code_knows"},
			{"m1", ""},
		} {
			if err := s.DeleteMappingCapability(ctx, absent.mappingID, absent.capability); err != nil {
				t.Fatalf("delete(%q, %q) must be a benign no-op, got: %v", absent.mappingID, absent.capability, err)
			}
		}
		// ...and none of those touched the row that IS there.
		if got, err = s.MappingCapabilities(ctx, "m1"); err != nil {
			t.Fatalf("read after the no-op deletes: %v", err)
		}
		if len(got) != 1 || got[0].Capability != routing.CapabilityTools {
			t.Fatalf("rows after the no-op deletes = %+v, want only the untouched %q row", got, routing.CapabilityTools)
		}

		// The batch reader returns exactly the requested parents, and an
		// unknown id contributes no key at all (not an empty slice).
		if err := s.CreateMapping(ctx, routing.ModelMapping{
			ID: "m2", ApplicationID: "app1", GatewayModelName: "gpt-4o",
			AppModelName: "up2", Status: routing.ServerStatusActive,
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create mapping m2: %v", err)
		}
		if err := s.UpsertMappingCapabilities(ctx, "m2", []routing.CapabilityRow{
			{Capability: routing.CapabilityMTP, Verdict: routing.CapabilityYes, Source: routing.CapabilitySourceLegacy, CheckedAt: now},
		}); err != nil {
			t.Fatalf("upsert m2: %v", err)
		}
		// m1 must carry at least TWO rows here, not one: a bulk reader whose
		// per-parent accumulation is unpinned (e.g. `out[id] = []Row{r}`
		// instead of `out[id] = append(out[id], r)`) keeps only the last row
		// scanned for a mapping and would still pass a single-row mapping. m1
		// currently has only "tools" left (vision was deleted above), so add a
		// second capability back before reading it through the batch API.
		if err := s.UpsertMappingCapabilities(ctx, "m1", []routing.CapabilityRow{
			{Capability: routing.CapabilityAudio, Verdict: routing.CapabilityYes, Source: routing.CapabilitySourceLlamaCppProps, CheckedAt: now},
		}); err != nil {
			t.Fatalf("upsert second capability on m1: %v", err)
		}
		batch, err := s.MappingCapabilitiesForMappings(ctx, []string{"m1", "m2", "nope"})
		if err != nil {
			t.Fatalf("batch: %v", err)
		}
		if len(batch["m2"]) != 1 || batch["m2"][0].Capability != "mtp" {
			t.Fatalf("batch m2 = %+v", batch["m2"])
		}
		if _, present := batch["nope"]; present {
			t.Fatal("batch reader invented a key for an unknown mapping")
		}
		single, err := s.MappingCapabilities(ctx, "m1")
		if err != nil {
			t.Fatalf("single read for the batch comparison: %v", err)
		}
		if len(single) < 2 {
			t.Fatalf("fixture bug: m1 must carry >=2 rows to exercise the batch reader's accumulation, got %+v", single)
		}
		// Compare element-wise, not just by length: both readers select
		// `order by capability`, so a lockstep comparison is deterministic and
		// catches a reader that drops or overwrites a row a plain length check
		// would miss (e.g. keeping only the mapping's LAST row).
		if len(batch["m1"]) != len(single) {
			t.Fatalf("batch and single reader disagree on count: batch=%+v single=%+v", batch["m1"], single)
		}
		for i := range single {
			if batch["m1"][i] != single[i] {
				t.Fatalf("batch and single reader disagree at row %d: batch=%+v single=%+v", i, batch["m1"], single)
			}
		}
		// An empty id list does no lookup and yields an empty map.
		if empty, err := s.MappingCapabilitiesForMappings(ctx, nil); err != nil || len(empty) != 0 {
			t.Fatalf("empty batch: err=%v map=%+v", err, empty)
		}
	})
}

// TestUpsertMappingCapabilitiesRejectsInvalidRows proves both drivers reject
// (via routing.ValidateCapabilityRow), rather than silently write, a row an
// operator's documented invariant says cannot exist: an empty Capability or
// Source, or a Verdict that is neither "yes" nor "no". A caller passing such
// a row has a bug, and every caller of UpsertMappingCapabilities is
// best-effort (it logs and carries on), so an error here costs nothing.
func TestUpsertMappingCapabilitiesRejectsInvalidRows(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC)

		if err := s.CreateAIServer(ctx, routing.AIServer{
			ID: "srv_capval", Name: "S1", Domain: "srv-capval.local", Provider: routing.ProviderOllama,
			Endpoint: "http://srv-capval.local:11434", Status: routing.ServerStatusActive,
			HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create server: %v", err)
		}
		if err := s.CreateApplication(ctx, routing.Application{
			ID: "app_capval", ServerID: "srv_capval", Type: "ollama", Port: 11434, Scheme: "http",
			APIFlavors: []string{routing.APIFlavorOpenAI}, Priority: 1, Weight: 1,
			TimeoutMS: 30000, AffinityTTLSeconds: 300, Status: routing.ServerStatusActive,
			HealthCheckMode: routing.HealthCheckModeAlwaysReachable, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create application: %v", err)
		}
		if err := s.CreateMapping(ctx, routing.ModelMapping{
			ID: "map_capval", ApplicationID: "app_capval", GatewayModelName: "gpt-4o-mini",
			AppModelName: "up", Status: routing.ServerStatusActive,
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create mapping: %v", err)
		}

		cases := []struct {
			name string
			row  routing.CapabilityRow
		}{
			{"empty verdict", routing.CapabilityRow{Capability: routing.CapabilityVision, Verdict: "", Source: routing.CapabilitySourceLlamaCppProps, CheckedAt: now}},
			{"verdict neither yes nor no", routing.CapabilityRow{Capability: routing.CapabilityVision, Verdict: "maybe", Source: routing.CapabilitySourceLlamaCppProps, CheckedAt: now}},
			{"empty capability", routing.CapabilityRow{Capability: "", Verdict: routing.CapabilityYes, Source: routing.CapabilitySourceLlamaCppProps, CheckedAt: now}},
			{"empty source", routing.CapabilityRow{Capability: routing.CapabilityVision, Verdict: routing.CapabilityYes, Source: "", CheckedAt: now}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if err := s.UpsertMappingCapabilities(ctx, "map_capval", []routing.CapabilityRow{tc.row}); err == nil {
					t.Fatalf("UpsertMappingCapabilities(%+v) = nil error, want a rejection", tc.row)
				}
				got, err := s.MappingCapabilities(ctx, "map_capval")
				if err != nil {
					t.Fatalf("read after rejected upsert: %v", err)
				}
				if len(got) != 0 {
					t.Fatalf("a rejected row must not be written: %+v", got)
				}
			})
		}

		// An invalid row anywhere in a batch rejects the WHOLE batch -- no
		// partial write of the valid rows alongside it.
		if err := s.UpsertMappingCapabilities(ctx, "map_capval", []routing.CapabilityRow{
			{Capability: routing.CapabilityVision, Verdict: routing.CapabilityYes, Source: routing.CapabilitySourceLlamaCppProps, CheckedAt: now},
			{Capability: routing.CapabilityTools, Verdict: "bogus", Source: routing.CapabilitySourceLlamaCppProps, CheckedAt: now},
		}); err == nil {
			t.Fatal("a batch with one invalid row must be rejected entirely")
		}
		if got, err := s.MappingCapabilities(ctx, "map_capval"); err != nil || len(got) != 0 {
			t.Fatalf("a rejected batch must leave no rows behind: err=%v got=%+v", err, got)
		}

		// A fully valid row still works after the rejections above.
		if err := s.UpsertMappingCapabilities(ctx, "map_capval", []routing.CapabilityRow{
			{Capability: routing.CapabilityVision, Verdict: routing.CapabilityYes, Source: routing.CapabilitySourceLlamaCppProps, CheckedAt: now},
		}); err != nil {
			t.Fatalf("a valid row must still be accepted: %v", err)
		}
	})
}

// --- Sample reduction: availability + telemetry -----------------------------

// TestRoutingStoreAvailabilitySampleReduction exercises
// routing.ReduceAvailabilitySamples (RT-2's extracted shared function) through
// both backends' real InsertServerAvailabilitySample/ServerAvailabilitySamples
// methods: a redundant contiguous heartbeat must drop, a state transition must
// be kept, and a >gap-floor boundary must be kept AND carry GapBefore=true.
func TestRoutingStoreAvailabilitySampleReduction(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		base := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
		if err := s.CreateAIServer(ctx, routing.AIServer{
			ID: "host1", Name: "Host 1", Provider: routing.ProviderMock, Endpoint: "mock://host1",
			Status: routing.ServerStatusActive, HealthStatus: routing.HealthUnknown, CreatedAt: base, UpdatedAt: base,
		}); err != nil {
			t.Fatalf("create server: %v", err)
		}

		insert := func(offset time.Duration, health string) {
			if err := s.InsertServerAvailabilitySample(ctx, routing.ServerAvailabilitySample{
				ServerID: "host1", ReportedAt: base.Add(offset), Health: health,
				ReachableCount: 1, ActiveCount: 1, AgentReporting: true,
			}); err != nil {
				t.Fatalf("insert availability sample @%v: %v", offset, err)
			}
		}
		insert(0, routing.HealthHealthy)
		insert(time.Minute, routing.HealthHealthy)      // redundant heartbeat -> dropped
		insert(2*time.Minute, routing.HealthHealthy)    // pre-transition endpoint -> kept
		insert(3*time.Minute, routing.HealthUnhealthy)  // transition -> kept
		insert(20*time.Minute, routing.HealthUnhealthy) // >10m gap boundary -> kept, GapBefore

		got, err := s.ServerAvailabilitySamples(ctx, "host1", base.Add(-time.Minute), base.Add(30*time.Minute), 0)
		if err != nil {
			t.Fatalf("server availability samples: %v", err)
		}
		var offsets []time.Duration
		for _, g := range got {
			offsets = append(offsets, g.ReportedAt.Sub(base))
		}
		want := []time.Duration{0, 2 * time.Minute, 3 * time.Minute, 20 * time.Minute}
		if !reflect.DeepEqual(offsets, want) {
			t.Fatalf("reduced offsets = %v, want %v", offsets, want)
		}
		if got[len(got)-1].GapBefore != true {
			t.Fatalf("expected GapBefore=true on the post-gap (@+20m) sample: %+v", got[len(got)-1])
		}
		for _, g := range got[:len(got)-1] {
			if g.GapBefore {
				t.Fatalf("only the post-gap sample may carry GapBefore=true: %+v", g)
			}
		}
	})
}

// TestRoutingStoreTelemetrySampleDecimation exercises
// routing.DecimateTelemetrySamples through both backends' real
// InsertTelemetrySample/TelemetrySamples methods: with 9 samples and limit=3,
// the even-index mapping i*(n-1)/(limit-1) must keep exactly the 1st, 5th and
// 9th samples on both backends.
func TestRoutingStoreTelemetrySampleDecimation(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		base := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
		if err := s.CreateAIServer(ctx, routing.AIServer{
			ID: "host1", Name: "Host 1", Provider: routing.ProviderMock, Endpoint: "mock://host1",
			Status: routing.ServerStatusActive, HealthStatus: routing.HealthUnknown, CreatedAt: base, UpdatedAt: base,
		}); err != nil {
			t.Fatalf("create server: %v", err)
		}

		for i := 0; i < 9; i++ {
			if err := s.InsertTelemetrySample(ctx, routing.TelemetrySample{
				ServerID: "host1", ReportedAt: base.Add(time.Duration(i) * time.Minute), CPUUtilPct: float64(i),
			}); err != nil {
				t.Fatalf("insert telemetry sample %d: %v", i, err)
			}
		}

		got, err := s.TelemetrySamples(ctx, "host1", base.Add(-time.Minute), base.Add(20*time.Minute), 3)
		if err != nil {
			t.Fatalf("telemetry samples: %v", err)
		}
		var offsets []time.Duration
		for _, g := range got {
			offsets = append(offsets, g.ReportedAt.Sub(base))
		}
		want := []time.Duration{0, 4 * time.Minute, 8 * time.Minute}
		if !reflect.DeepEqual(offsets, want) {
			t.Fatalf("decimated offsets = %v, want %v", offsets, want)
		}
	})
}

// --- Agent runtime manager: memory-vs-SQL parity (T1) -----------------------

// TestRoutingStoreRuntimeSpecs proves routing.MemoryStore and the SQL store
// agree on RuntimeStore semantics: absent read, upsert-by-mapping (CreatedAt
// preserved across an overwrite), listing by application, atomic GPU-row
// replace with ordered read, the measured-vs-estimate write isolation, the
// orphan-mapping FK error, and delete + GPU-row cascade.
//
// Unlike route_affinity's api_token_id/user_id (auth concepts routing.Store
// has no method for), agent_runtime_specs.mapping_id references a row
// (model_mappings) that IS fully expressible through routing.Store itself
// (CreateAIServer/CreateApplication/CreateMapping), so both backends seed
// identically through the interface inside run — no forEachRoutingStoreSeeded
// SQL-only seed hook is needed here. That also means MemoryStore's
// hand-rolled FK check (mirroring CreateApplication/CreateMapping) must
// reject an orphan mapping id the same way the SQL FK does, so the orphan
// assertion below runs unmodified on both backends.
func TestRoutingStoreRuntimeSpecs(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)

		if err := s.CreateAIServer(ctx, routing.AIServer{
			ID: "srv_rt2", Name: "RT2", Domain: "rt2.example.test", Provider: routing.ProviderMock,
			Endpoint: "mock://rt2", Status: routing.ServerStatusActive, HealthStatus: routing.HealthUnknown,
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create server: %v", err)
		}
		if err := s.CreateApplication(ctx, routing.Application{
			ID: "app_rt2", ServerID: "srv_rt2", Type: routing.ProviderServerAgent, Port: 8081, Scheme: "http",
			APIFlavors: []string{routing.APIFlavorOpenAI}, Status: routing.ServerStatusActive,
			HealthCheckMode: routing.HealthCheckModeAlwaysReachable, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create application: %v", err)
		}
		if err := s.CreateMapping(ctx, routing.ModelMapping{
			ID: "map_rt2", ApplicationID: "app_rt2", GatewayModelName: "map-rt2-model",
			AppModelName: "map-rt2-upstream", Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create mapping: %v", err)
		}

		if _, ok, err := s.RuntimeSpecByMapping(ctx, "map_rt2"); err != nil || ok {
			t.Fatalf("absent spec: ok=%v err=%v", ok, err)
		}

		// The empty case of the list read, asserted for NILNESS and not only
		// for length -- the assertion RuntimeSpecGPUs, CoResidencyRules and
		// GPUBudgets each already carry, and the one this method was missing.
		// The RuntimeStore contract says "Always non-nil, empty when none"
		// (store.go), and both backends reach it differently: the SQL store
		// via `make(..., 0)` before the row loop, MemoryStore via `make` plus
		// a filtering loop. Either is one edit from a bare `var out []T`,
		// which still passes every length-only assertion while marshalling as
		// JSON `null` instead of `[]` in the agent-facing config payload.
		// Both an application with no specs yet and an application id that
		// does not exist at all must answer the same way.
		if specs, err := s.RuntimeSpecsByApplication(ctx, "app_rt2"); err != nil || specs == nil || len(specs) != 0 {
			t.Fatalf("specs for an application with no specs yet must be non-nil and empty: err=%v specs=%#v", err, specs)
		}
		if specs, err := s.RuntimeSpecsByApplication(ctx, "app_rt2_missing"); err != nil || specs == nil || len(specs) != 0 {
			t.Fatalf("specs for an unknown application must be non-nil and empty: err=%v specs=%#v", err, specs)
		}

		spec := routing.RuntimeSpec{
			ID: "rspec_rt2", MappingID: "map_rt2", Enabled: true,
			Binary: "/usr/bin/llama-server", Args: `["--port","${PORT}"]`,
			Env: `{"HF_TOKEN":"${AGENT_ENV:HF_TOKEN}"}`, WorkDir: "/srv/models",
			// config_files is an opaque JSON array the store never parses
			// (the Args/Env contract). The seed is non-empty and carries a
			// `${...}` placeholder, quotes and a space, so a store that
			// trimmed, re-encoded or dropped the value shows as a mismatch --
			// and only a non-empty seed makes an UNWIRED column visible, since
			// it would otherwise read back the DDL default "".
			ConfigFiles: `[{"name":"server.json","content":"id ${MODEL}"}]`,
			// log_files (#430) follows the same opaque-JSON contract.
			LogFiles:   `[{"name":"engine","path":"${CONFIG_DIR}/engine.log"}]`,
			HealthPath: "/health", HealthTimeoutSeconds: 5, StartupTimeoutSeconds: 180,
			IdleTimeoutSeconds: 900, AdmissionWaitTimeoutSeconds: 30, Pinned: true,
			AdminState: "force_running", SetVisibleDevices: true,
			APIFlavors:    []string{routing.APIFlavorOpenAI, routing.APIFlavorAnthropic},
			ResponsesMode: routing.EndpointModeTranslate, MessagesMode: routing.EndpointModeDisabled,
			Type:                        string(routing.RuntimeSpecTypeOllama),
			ResponsesLiveTimingsEnabled: true,
			CreatedAt:                   now,
			UpdatedAt:                   now,
		}
		// The one spec in this package that seeds
		// responses_live_timings_enabled = true carries an INCAPABLE effective
		// kind, for the same reason the applications parity fixture does
		// (application_column_parity_test.go): the store is policy-free about
		// this flag -- issue #81 decision (e) puts the "an incapable kind may
		// not store true" refusal in the portal, as a 400 naming the type,
		// never in SQL -- so a store path that "helpfully" cleared it by kind
		// has to fail somewhere, and agent_runtime_specs has no parity fixture
		// of its own to fail in.
		//
		// It did not fail anywhere before this row changed: every spec seeding
		// a true in this package resolved to llama_cpp, so a by-kind clear
		// inside UpsertRuntimeSpec (sqlite_runtime.go) passed the whole suite.
		// The applications-side fixture cannot stand in for this one -- it
		// writes through CreateApplication (sqlite_applications.go), a
		// different statement in a different file, and neither path can see the
		// other.
		//
		// Reaching "incapable" is a deliberate choice rather than an omission,
		// because EffectiveRuntimeSpecType never answers "": with Type left
		// empty, this spec's /usr/bin/llama-server binary DETECTS as llama_cpp,
		// which is capable. Hence the explicit ollama Type -- which also
		// outranks detection, so it survives the binary overwrite further down
		// and every copy derived from this literal keeps the same effective
		// kind. (An explicit Type that disagrees with the binary is exactly
		// what the field is for, and the store must not second-guess it;
		// TestConformanceRuntimeSpecs pairs Type "vllm" with the same
		// llama-server binary for the same reason.)
		if kind := routing.EffectiveRuntimeSpecType(spec); !spec.ResponsesLiveTimingsEnabled || routing.LiveTimingsCapableKind(string(kind)) {
			t.Fatalf("this fixture must seed responses_live_timings_enabled=true on a spec whose EFFECTIVE kind is not live-timings-capable (seeded=%v, effective kind %q): otherwise a store path that clears the flag by kind passes this test unchanged",
				spec.ResponsesLiveTimingsEnabled, kind)
		}
		if err := s.UpsertRuntimeSpec(ctx, spec); err != nil {
			t.Fatalf("upsert: %v", err)
		}
		got, ok, err := s.RuntimeSpecByMapping(ctx, "map_rt2")
		if err != nil || !ok {
			t.Fatalf("read back: ok=%v err=%v", ok, err)
		}
		if got.ConfigFiles != spec.ConfigFiles {
			t.Fatalf("config_files round-trip mismatch: got %q, want %q", got.ConfigFiles, spec.ConfigFiles)
		}
		if got.LogFiles != spec.LogFiles {
			t.Fatalf("log_files round-trip mismatch: got %q, want %q", got.LogFiles, spec.LogFiles)
		}
		if got.Binary != spec.Binary || got.Args != spec.Args || got.Env != spec.Env ||
			!got.Enabled || !got.Pinned || !got.SetVisibleDevices ||
			got.AdminState != "force_running" || !got.CreatedAt.Equal(now) {
			t.Fatalf("round-trip mismatch: %+v", got)
		}
		if got.ResponsesMode != routing.EndpointModeTranslate || got.MessagesMode != routing.EndpointModeDisabled ||
			!got.ResponsesLiveTimingsEnabled ||
			!reflect.DeepEqual(got.APIFlavors, []string{routing.APIFlavorOpenAI, routing.APIFlavorAnthropic}) {
			t.Fatalf("flavor/mode/live-timings round-trip mismatch: %+v", got)
		}

		// RuntimeSpecByID: the same row, keyed by its own primary key rather
		// than its owning mapping -- proves MemoryStore and the SQL store
		// agree on both the found and absent cases (the telemetry VRAM
		// write-back path's point read).
		gotByID, ok, err := s.RuntimeSpecByID(ctx, "rspec_rt2")
		if err != nil || !ok {
			t.Fatalf("RuntimeSpecByID: ok=%v err=%v", ok, err)
		}
		if gotByID.Binary != spec.Binary || gotByID.MappingID != "map_rt2" {
			t.Fatalf("RuntimeSpecByID mismatch: %+v", gotByID)
		}
		if gotByID.ConfigFiles != spec.ConfigFiles {
			t.Fatalf("RuntimeSpecByID lost config_files: got %q, want %q", gotByID.ConfigFiles, spec.ConfigFiles)
		}
		if _, ok, err := s.RuntimeSpecByID(ctx, "rspec_rt2_missing"); err != nil || ok {
			t.Fatalf("RuntimeSpecByID absent: ok=%v err=%v", ok, err)
		}

		spec.Binary = "/usr/bin/vllm"
		// A different config_files value on the overwrite: the SQL upsert's
		// `do update set` list is hand-maintained apart from its insert
		// columns, so a config_files column named only in the insert would
		// persist on the first save and be silently ignored by this one.
		spec.ConfigFiles = `[{"name":"server.json","content":"id ${MODEL} v2"},{"name":"b.conf","content":"x"}]`
		spec.LogFiles = `[{"name":"engine","path":"/var/log/engine-v2.log"}]`
		spec.UpdatedAt = now.Add(time.Minute)
		if err := s.UpsertRuntimeSpec(ctx, spec); err != nil {
			t.Fatalf("upsert overwrite: %v", err)
		}
		got, _, _ = s.RuntimeSpecByMapping(ctx, "map_rt2")
		if got.Binary != "/usr/bin/vllm" || !got.CreatedAt.Equal(now) {
			t.Fatalf("overwrite must keep created_at, got %+v", got)
		}
		if got.LogFiles != spec.LogFiles {
			t.Fatalf("overwrite lost the new log_files (the do-update list omits the column): got %q, want %q", got.LogFiles, spec.LogFiles)
		}
		if got.ConfigFiles != spec.ConfigFiles {
			t.Fatalf("overwrite lost the new config_files (the do-update list omits the column): got %q, want %q", got.ConfigFiles, spec.ConfigFiles)
		}

		// The same spec saved again with responses_live_timings_enabled
		// CLEARED. Two independent hazards, one assertion.
		//
		// (1) The SQL upsert's `on conflict (mapping_id) do update set` list is
		// hand-maintained SEPARATELY from its insert column list. A column
		// named in the insert but missing from the do-update list is written
		// on a spec's FIRST save and then silently ignored by every later one
		// -- and every other round-trip assertion in this test writes the
		// same value twice, so none of them can see that.
		//
		// (2) agent_runtime_specs has NO applicationParityBools-style parity
		// fixture (application_column_parity_test.go); this round trip is the
		// whole guard for its four integer-boolean columns. Both column-order
		// consts have fixed arity, so an OMITTED column errors at Scan, but
		// two same-typed columns SWAPPED read each other's values in silence
		// -- and the fixture above seeds enabled, pinned, set_visible_devices
		// AND responses_live_timings_enabled all true, so while that holds a
		// swap among them is invisible. One row in which this column differs
		// from all three of its same-typed neighbours is what makes such a
		// reorder observable.
		flipped := spec
		flipped.ResponsesLiveTimingsEnabled = false
		flipped.UpdatedAt = now.Add(2 * time.Minute)
		if err := s.UpsertRuntimeSpec(ctx, flipped); err != nil {
			t.Fatalf("upsert live-timings off: %v", err)
		}
		got, _, _ = s.RuntimeSpecByMapping(ctx, "map_rt2")
		if got.ResponsesLiveTimingsEnabled {
			t.Fatalf("re-saving a spec with responses_live_timings_enabled cleared read back true: the upsert's do-update list writes the column on the first insert only: %+v", got)
		}
		if !got.Enabled || !got.Pinned || !got.SetVisibleDevices {
			t.Fatalf("clearing responses_live_timings_enabled disturbed another integer boolean, so two same-typed columns are transposed in a column list: %+v", got)
		}
		// Back on, so the list read below still describes a true row.
		if err := s.UpsertRuntimeSpec(ctx, spec); err != nil {
			t.Fatalf("upsert live-timings back on: %v", err)
		}

		// A spec id reused for a DIFFERENT mapping is the primary-key
		// collision the SQL insert raises: the upsert's conflict target is
		// mapping_id ALONE, so a colliding id is never absorbed by the
		// do-update branch. MemoryStore's hand-rolled guard must classify it
		// identically -- parity that had been claimed in a report but never
		// machine-checked. map_rt2_b deliberately has NO spec of its own yet,
		// so the id primary key is the only constraint the insert can
		// violate; targeting a mapping that already had a spec would make
		// WHICH constraint fires first ambiguous, and that ambiguity is not
		// what this asserts.
		if err := s.CreateMapping(ctx, routing.ModelMapping{
			ID: "map_rt2_b", ApplicationID: "app_rt2", GatewayModelName: "map-rt2b-model",
			AppModelName: "map-rt2b-upstream", Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create second mapping: %v", err)
		}
		reusedID := spec
		reusedID.MappingID = "map_rt2_b"
		if err := s.UpsertRuntimeSpec(ctx, reusedID); err != ErrConflict {
			t.Fatalf("spec id reused for another mapping: want ErrConflict, got %v", err)
		}
		if _, ok, err := s.RuntimeSpecByMapping(ctx, "map_rt2_b"); err != nil || ok {
			t.Fatalf("rejected id-reuse upsert must not have written anything: ok=%v err=%v", ok, err)
		}

		// RuntimeSpecsByApplication is documented as ordered by spec id
		// (`order by s.id` on the SQL side, an explicit sort in MemoryStore).
		// Asserting that needs at least TWO rows written in the WRONG order:
		// against a single row a broken ORDER BY or sort comparator still
		// passes. "rspec_aaa" sorts BEFORE the already-written "rspec_rt2"
		// and is written second.
		second := spec
		second.ID, second.MappingID = "rspec_aaa", "map_rt2_b"
		// ... and it deliberately disagrees with rspec_rt2 on
		// responses_live_timings_enabled while agreeing on every OTHER
		// integer boolean, for the list-read assertion below.
		second.ResponsesLiveTimingsEnabled = false
		// ... and with NO config files, so the list read below can tell a
		// column read from the DDL default: rspec_aaa must read back "" while
		// rspec_rt2 reads back its JSON.
		second.ConfigFiles = ""
		if err := s.UpsertRuntimeSpec(ctx, second); err != nil {
			t.Fatalf("upsert second spec: %v", err)
		}
		specs, err := s.RuntimeSpecsByApplication(ctx, "app_rt2")
		if err != nil || len(specs) != 2 {
			t.Fatalf("by application: err=%v n=%d, want 2", err, len(specs))
		}
		if specs[0].ID != "rspec_aaa" || specs[1].ID != "rspec_rt2" {
			t.Fatalf("specs must read ordered by id, got [%s %s]", specs[0].ID, specs[1].ID)
		}
		// runtimeSpecCols and runtimeSpecColsPrefixed (sqlite_runtime.go) are
		// two independent, hand-maintained copies of ONE column order, and the
		// `s.`-qualified one serves this list read ALONE -- so both a column
		// MISSING from it and a column at a DIFFERENT OFFSET in it are
		// invisible to the RuntimeSpecByMapping / RuntimeSpecByID assertions
		// above. An omission errors at Scan on the destination count; a SWAP
		// of two same-typed columns does not, which is why rspec_aaa was
		// written with this one integer boolean cleared and the other four
		// set. Reading identical values back for both rows would mean the
		// column is not being read at all.
		if specs[0].ResponsesLiveTimingsEnabled || !specs[1].ResponsesLiveTimingsEnabled {
			t.Fatalf("the s.-qualified column list (runtimeSpecColsPrefixed) disagrees with runtimeSpecCols: rspec_aaa stored responses_live_timings_enabled=false and rspec_rt2 stored true, the list read returned %v/%v",
				specs[0].ResponsesLiveTimingsEnabled, specs[1].ResponsesLiveTimingsEnabled)
		}
		if specs[0].ConfigFiles != "" || specs[1].ConfigFiles != spec.ConfigFiles {
			t.Fatalf("the list read (runtimeSpecColsPrefixed) lost or crossed config_files: rspec_aaa stored \"\" and rspec_rt2 stored %q, the list read returned %q/%q",
				spec.ConfigFiles, specs[0].ConfigFiles, specs[1].ConfigFiles)
		}
		if !specs[0].SetVisibleDevices || !specs[1].SetVisibleDevices {
			t.Fatalf("the list read lost set_visible_devices, which both rows stored as true: it is transposed with responses_live_timings_enabled in runtimeSpecColsPrefixed: %+v", specs)
		}
		// Leave only rspec_rt2 behind, so the GPU-row and delete assertions
		// below still describe a single-spec application.
		if err := s.DeleteRuntimeSpec(ctx, "rspec_aaa"); err != nil {
			t.Fatalf("delete second spec: %v", err)
		}

		// A spec that has never had SetRuntimeSpecGPUs called for it must read
		// back a non-nil, empty slice (the documented RuntimeStore contract:
		// "Always non-nil, empty when none" — store.go). A bare nil here would
		// marshal as JSON `null` instead of `[]` in the agent-facing config
		// payload (Task 7), a memory-vs-SQL divergence not caught by a
		// length-only assertion.
		if gpus, err := s.RuntimeSpecGPUs(ctx, "rspec_rt2"); err != nil || gpus == nil || len(gpus) != 0 {
			t.Fatalf("gpus for a spec with no rows yet must be non-nil and empty: err=%v gpus=%#v", err, gpus)
		}

		// GPU rows read back in POSITION order, which is independent of
		// gpu_index. Written with the higher gpu_index (1) at position 0, so a
		// store that still orders by gpu_index reads them in the wrong order.
		gpus := []routing.RuntimeSpecGPU{
			{SpecID: "rspec_rt2", GPUIndex: 1, VRAMEstimateMB: 21500, Position: 0},
			{SpecID: "rspec_rt2", GPUIndex: 0, VRAMEstimateMB: 22000, Position: 1},
		}
		if err := s.SetRuntimeSpecGPUs(ctx, "rspec_rt2", gpus); err != nil {
			t.Fatalf("set gpus: %v", err)
		}
		gotGPUs, err := s.RuntimeSpecGPUs(ctx, "rspec_rt2")
		if err != nil || len(gotGPUs) != 2 {
			t.Fatalf("set/read gpus: %v %+v", err, gotGPUs)
		}
		if gotGPUs[0].GPUIndex != 1 || gotGPUs[0].Position != 0 ||
			gotGPUs[1].GPUIndex != 0 || gotGPUs[1].Position != 1 {
			t.Fatalf("gpus must read ordered by position, not gpu_index: %+v", gotGPUs)
		}

		// The measured write targets gpu_index 0, which now sits at position 1
		// (read index 1) — proving the write path keys on gpu_index while the
		// read path keys on position.
		if err := s.UpdateRuntimeSpecGPUMeasured(ctx, "rspec_rt2", routing.GPUKey{Index: 0}, 21800); err != nil {
			t.Fatalf("measured: %v", err)
		}
		gotGPUs, _ = s.RuntimeSpecGPUs(ctx, "rspec_rt2")
		if gotGPUs[1].GPUIndex != 0 || gotGPUs[1].VRAMMeasuredMB != 21800 || gotGPUs[1].VRAMEstimateMB != 22000 {
			t.Fatalf("measured must not clobber estimate: %+v", gotGPUs[1])
		}
		if err := s.UpdateRuntimeSpecGPUMeasured(ctx, "rspec_rt2", routing.GPUKey{Index: 7}, 1); err != ErrNotFound {
			t.Fatalf("measured on absent gpu row: want ErrNotFound, got %v", err)
		}

		// Explicitly clearing the GPU rows (an empty, non-nil slice in) must
		// still read back non-nil, empty (not a bare nil) — the same contract
		// as the never-set case above, exercised via the other code path
		// (SetRuntimeSpecGPUs's delete-then-insert-nothing) that could
		// plausibly diverge from it.
		if err := s.SetRuntimeSpecGPUs(ctx, "rspec_rt2", []routing.RuntimeSpecGPU{}); err != nil {
			t.Fatalf("clear gpus: %v", err)
		}
		if gpus, err := s.RuntimeSpecGPUs(ctx, "rspec_rt2"); err != nil || gpus == nil || len(gpus) != 0 {
			t.Fatalf("gpus after clearing via empty slice must be non-nil and empty: err=%v gpus=%#v", err, gpus)
		}

		// Duplicate GPUIndex within one set hits the composite primary key
		// (spec_id, gpu_index) on the SQL side -> ErrConflict; MemoryStore
		// must reject it the same way (an untested memory-vs-SQL divergence
		// otherwise, the same bug class as the nil-vs-empty slice check
		// above). The rejected set must not partially apply either.
		dupGPUs := []routing.RuntimeSpecGPU{
			{SpecID: "rspec_rt2", GPUIndex: 0, VRAMEstimateMB: 1000},
			{SpecID: "rspec_rt2", GPUIndex: 0, VRAMEstimateMB: 2000},
		}
		if err := s.SetRuntimeSpecGPUs(ctx, "rspec_rt2", dupGPUs); err != ErrConflict {
			t.Fatalf("duplicate gpu_index: want ErrConflict, got %v", err)
		}
		if gpus, err := s.RuntimeSpecGPUs(ctx, "rspec_rt2"); err != nil || len(gpus) != 0 {
			t.Fatalf("failed duplicate-index set must not partially apply: err=%v gpus=%#v", err, gpus)
		}

		orphan := spec
		orphan.ID, orphan.MappingID = "rspec_rt2_orphan", "map_missing"
		if err := s.UpsertRuntimeSpec(ctx, orphan); err != ErrNotFound {
			t.Fatalf("orphan spec: want ErrNotFound, got %v", err)
		}

		if err := s.DeleteRuntimeSpec(ctx, "rspec_rt2"); err != nil {
			t.Fatalf("delete: %v", err)
		}
		if err := s.DeleteRuntimeSpec(ctx, "rspec_rt2"); err != ErrNotFound {
			t.Fatalf("double delete: want ErrNotFound, got %v", err)
		}
		if gotGPUs, err = s.RuntimeSpecGPUs(ctx, "rspec_rt2"); err != nil || len(gotGPUs) != 0 {
			t.Fatalf("gpu rows must cascade: %v %d", err, len(gotGPUs))
		}
		if _, ok, err := s.RuntimeSpecByID(ctx, "rspec_rt2"); err != nil || ok {
			t.Fatalf("RuntimeSpecByID after delete: ok=%v err=%v", ok, err)
		}
	})
}

// TestRoutingStoreRuntimeSpecRAM proves memory, sqlite and postgres agree on
// the per-spec RAM pair (migration 96): RAMEstimateMB is operator-owned and
// written by UpsertRuntimeSpec, RAMMeasuredMB is agent-owned and written ONLY by
// UpdateRuntimeSpecRAMMeasured -- the two never clobber each other, which is the
// RuntimeSpecGPU contract carried over to a spec-level, host-scoped column.
//
// The case that earns its keep is the re-upsert. The portal's runtime-spec write
// is a full-document upsert that builds the RuntimeSpec from the request alone,
// so it always arrives with RAMMeasuredMB == 0; if the upsert wrote that zero
// through, every operator save would erase the agent's measurement.
func TestRoutingStoreRuntimeSpecRAM(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)

		if err := s.CreateAIServer(ctx, routing.AIServer{
			ID: "srv_ram", Name: "RAM", Domain: "ram.example.test", Provider: routing.ProviderMock,
			Endpoint: "mock://ram", Status: routing.ServerStatusActive, HealthStatus: routing.HealthUnknown,
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create server: %v", err)
		}
		if err := s.CreateApplication(ctx, routing.Application{
			ID: "app_ram", ServerID: "srv_ram", Type: routing.ProviderServerAgent, Port: 8081, Scheme: "http",
			APIFlavors: []string{routing.APIFlavorOpenAI}, Status: routing.ServerStatusActive,
			HealthCheckMode: routing.HealthCheckModeAlwaysReachable, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create application: %v", err)
		}
		if err := s.CreateMapping(ctx, routing.ModelMapping{
			ID: "map_ram", ApplicationID: "app_ram", GatewayModelName: "map-ram-model",
			AppModelName: "map-ram-upstream", Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create mapping: %v", err)
		}

		read := func(t *testing.T) (byMapping, byID routing.RuntimeSpec) {
			t.Helper()
			byMapping, ok, err := s.RuntimeSpecByMapping(ctx, "map_ram")
			if err != nil || !ok {
				t.Fatalf("RuntimeSpecByMapping: ok=%v err=%v", ok, err)
			}
			byID, ok, err = s.RuntimeSpecByID(ctx, "rspec_ram")
			if err != nil || !ok {
				t.Fatalf("RuntimeSpecByID: ok=%v err=%v", ok, err)
			}
			return byMapping, byID
		}

		// An unknown spec id is ErrNotFound -- the write never invents a row.
		if err := s.UpdateRuntimeSpecRAMMeasured(ctx, "rspec_ram_missing", 5000); err != ErrNotFound {
			t.Fatalf("measured RAM on an absent spec: want ErrNotFound, got %v", err)
		}

		spec := routing.RuntimeSpec{
			ID: "rspec_ram", MappingID: "map_ram", Enabled: true,
			Binary: "/usr/bin/llama-server", RAMEstimateMB: 4096,
			CreatedAt: now, UpdatedAt: now,
		}
		if err := s.UpsertRuntimeSpec(ctx, spec); err != nil {
			t.Fatalf("upsert: %v", err)
		}
		byMapping, byID := read(t)
		for name, got := range map[string]routing.RuntimeSpec{"RuntimeSpecByMapping": byMapping, "RuntimeSpecByID": byID} {
			if got.RAMEstimateMB != 4096 || got.RAMMeasuredMB != 0 {
				t.Fatalf("%s after the first upsert: estimate %d measured %d, want 4096 and 0 (nothing measured yet)", name, got.RAMEstimateMB, got.RAMMeasuredMB)
			}
		}

		// The agent's measurement lands on the spec and leaves the estimate alone.
		if err := s.UpdateRuntimeSpecRAMMeasured(ctx, "rspec_ram", 5000); err != nil {
			t.Fatalf("UpdateRuntimeSpecRAMMeasured: %v", err)
		}
		byMapping, byID = read(t)
		for name, got := range map[string]routing.RuntimeSpec{"RuntimeSpecByMapping": byMapping, "RuntimeSpecByID": byID} {
			if got.RAMMeasuredMB != 5000 || got.RAMEstimateMB != 4096 {
				t.Fatalf("%s after the measurement: estimate %d measured %d, want 4096 and 5000 (the measurement must not clobber the estimate)", name, got.RAMEstimateMB, got.RAMMeasuredMB)
			}
		}
		byApp, err := s.RuntimeSpecsByApplication(ctx, "app_ram")
		if err != nil || len(byApp) != 1 || byApp[0].RAMEstimateMB != 4096 || byApp[0].RAMMeasuredMB != 5000 {
			t.Fatalf("RuntimeSpecsByApplication: err=%v specs=%+v, want one spec with 4096/5000", err, byApp)
		}

		// The operator saves again: a full-document upsert with a new estimate
		// and, as the portal always sends it, RAMMeasuredMB == 0. The estimate
		// moves; the measurement survives.
		spec.RAMEstimateMB = 8192
		spec.UpdatedAt = now.Add(time.Minute)
		if err := s.UpsertRuntimeSpec(ctx, spec); err != nil {
			t.Fatalf("re-upsert: %v", err)
		}
		byMapping, byID = read(t)
		for name, got := range map[string]routing.RuntimeSpec{"RuntimeSpecByMapping": byMapping, "RuntimeSpecByID": byID} {
			if got.RAMEstimateMB != 8192 || got.RAMMeasuredMB != 5000 {
				t.Fatalf("%s after the operator re-saved: estimate %d measured %d, want 8192 and 5000 (an operator save must not erase the agent's measurement)", name, got.RAMEstimateMB, got.RAMMeasuredMB)
			}
		}

		// And the other direction: a later measurement keeps the new estimate.
		if err := s.UpdateRuntimeSpecRAMMeasured(ctx, "rspec_ram", 5200); err != nil {
			t.Fatalf("UpdateRuntimeSpecRAMMeasured (second): %v", err)
		}
		if got, _ := read(t); got.RAMMeasuredMB != 5200 || got.RAMEstimateMB != 8192 {
			t.Fatalf("second measurement: estimate %d measured %d, want 8192 and 5200", got.RAMEstimateMB, got.RAMMeasuredMB)
		}
	})
}

// TestRoutingStoreRuntimeSpecInstances proves memory, sqlite and postgres agree
// on the five instance columns of a spec (migration 100, #340). The four
// settings -- Replicable, MinInstances, MaxInstances, InstanceParallelism -- are
// operator-owned: UpsertRuntimeSpec writes them on the insert AND on every
// re-save, and all three readers return them. StartupMeasuredMS is agent-owned,
// the RAMMeasuredMB contract carried over: written only by
// UpdateRuntimeSpecStartupMeasured, stored by a fresh insert, and preserved by
// every later upsert. The portal's runtime-spec write is a full-document upsert
// built from the request alone, so it arrives with 0 -- or, echoed from a stale
// read, an old figure -- and would otherwise erase the agent's measurement on
// every operator save.
func TestRoutingStoreRuntimeSpecInstances(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)

		if err := s.CreateAIServer(ctx, routing.AIServer{
			ID: "srv_inst", Name: "Instances", Domain: "inst.example.test", Provider: routing.ProviderMock,
			Endpoint: "mock://inst", Status: routing.ServerStatusActive, HealthStatus: routing.HealthUnknown,
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create server: %v", err)
		}
		if err := s.CreateApplication(ctx, routing.Application{
			ID: "app_inst", ServerID: "srv_inst", Type: routing.ProviderServerAgent, Port: 8081, Scheme: "http",
			APIFlavors: []string{routing.APIFlavorOpenAI}, Status: routing.ServerStatusActive,
			HealthCheckMode: routing.HealthCheckModeAlwaysReachable, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create application: %v", err)
		}
		for _, id := range []string{"map_inst", "map_inst2"} {
			if err := s.CreateMapping(ctx, routing.ModelMapping{
				ID: id, ApplicationID: "app_inst", GatewayModelName: id + "-model",
				AppModelName: id + "-upstream", Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				t.Fatalf("create mapping %s: %v", id, err)
			}
		}

		// read returns the spec as RuntimeSpecByMapping sees it and fails unless
		// RuntimeSpecByID and RuntimeSpecsByApplication agree on every instance
		// field -- three readers, two column lists.
		read := func(t *testing.T, mappingID, specID string) routing.RuntimeSpec {
			t.Helper()
			byMapping, ok, err := s.RuntimeSpecByMapping(ctx, mappingID)
			if err != nil || !ok {
				t.Fatalf("RuntimeSpecByMapping(%s): ok=%v err=%v", mappingID, ok, err)
			}
			byID, ok, err := s.RuntimeSpecByID(ctx, specID)
			if err != nil || !ok {
				t.Fatalf("RuntimeSpecByID(%s): ok=%v err=%v", specID, ok, err)
			}
			byApp, err := s.RuntimeSpecsByApplication(ctx, "app_inst")
			if err != nil {
				t.Fatalf("RuntimeSpecsByApplication: %v", err)
			}
			fromApp, found := findRuntimeSpecByID(byApp, specID)
			if !found {
				t.Fatalf("RuntimeSpecsByApplication did not return %s", specID)
			}
			for name, got := range map[string]routing.RuntimeSpec{"RuntimeSpecByID": byID, "RuntimeSpecsByApplication": fromApp} {
				if got.Replicable != byMapping.Replicable || got.MinInstances != byMapping.MinInstances ||
					got.MaxInstances != byMapping.MaxInstances || got.InstanceParallelism != byMapping.InstanceParallelism ||
					got.StartupMeasuredMS != byMapping.StartupMeasuredMS {
					t.Fatalf("%s disagrees with RuntimeSpecByMapping on %s:\n got  %+v\n want %+v", name, specID, got, byMapping)
				}
			}
			return byMapping
		}
		want := func(t *testing.T, step string, got routing.RuntimeSpec, replicable bool, minInstances, maxInstances, parallelism int, startupMS int64) {
			t.Helper()
			if got.Replicable != replicable || got.MinInstances != minInstances || got.MaxInstances != maxInstances ||
				got.InstanceParallelism != parallelism || got.StartupMeasuredMS != startupMS {
				t.Fatalf("%s: replicable=%v min=%d max=%d parallelism=%d startup=%d, want %v/%d/%d/%d/%d", step,
					got.Replicable, got.MinInstances, got.MaxInstances, got.InstanceParallelism, got.StartupMeasuredMS,
					replicable, minInstances, maxInstances, parallelism, startupMS)
			}
		}

		// An unknown spec id is ErrNotFound -- the write never invents a row.
		if err := s.UpdateRuntimeSpecStartupMeasured(ctx, "rspec_inst_missing", 45000); err != ErrNotFound {
			t.Fatalf("measured startup on an absent spec: want ErrNotFound, got %v", err)
		}

		spec := routing.RuntimeSpec{
			ID: "rspec_inst", MappingID: "map_inst", Enabled: true, Binary: "/usr/bin/audio-server",
			Replicable: true, MinInstances: 1, MaxInstances: 4, InstanceParallelism: 2,
			CreatedAt: now, UpdatedAt: now,
		}
		if err := s.UpsertRuntimeSpec(ctx, spec); err != nil {
			t.Fatalf("upsert: %v", err)
		}
		want(t, "after the first upsert", read(t, "map_inst", "rspec_inst"), true, 1, 4, 2, 0)

		// The agent's measurement lands on the spec and leaves the settings alone.
		if err := s.UpdateRuntimeSpecStartupMeasured(ctx, "rspec_inst", 45000); err != nil {
			t.Fatalf("UpdateRuntimeSpecStartupMeasured: %v", err)
		}
		want(t, "after the measurement", read(t, "map_inst", "rspec_inst"), true, 1, 4, 2, 45000)

		// The operator re-saves: every setting moves -- replicable included, back
		// off -- while the measurement survives a save that carries 0, as the
		// portal sends it, and one that carries a stale non-zero figure.
		spec.Replicable, spec.MinInstances, spec.MaxInstances, spec.InstanceParallelism = false, 0, 6, 3
		spec.UpdatedAt = now.Add(time.Minute)
		if err := s.UpsertRuntimeSpec(ctx, spec); err != nil {
			t.Fatalf("re-upsert: %v", err)
		}
		want(t, "after the operator re-saved", read(t, "map_inst", "rspec_inst"), false, 0, 6, 3, 45000)
		spec.Replicable = true
		spec.StartupMeasuredMS = 1
		spec.UpdatedAt = now.Add(2 * time.Minute)
		if err := s.UpsertRuntimeSpec(ctx, spec); err != nil {
			t.Fatalf("re-upsert with a stale measurement: %v", err)
		}
		want(t, "after a re-save carrying a stale measurement", read(t, "map_inst", "rspec_inst"), true, 0, 6, 3, 45000)

		// A later measurement replaces the figure and keeps the settings.
		if err := s.UpdateRuntimeSpecStartupMeasured(ctx, "rspec_inst", 52000); err != nil {
			t.Fatalf("UpdateRuntimeSpecStartupMeasured (second): %v", err)
		}
		want(t, "after the second measurement", read(t, "map_inst", "rspec_inst"), true, 0, 6, 3, 52000)

		// A fresh insert stores the figure it is given, exactly as it stores
		// RAMMeasuredMB, and a spec that never opted in reads the zero settings.
		if err := s.UpsertRuntimeSpec(ctx, routing.RuntimeSpec{
			ID: "rspec_inst2", MappingID: "map_inst2", Binary: "/usr/bin/audio-server",
			StartupMeasuredMS: 30000, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("upsert second spec: %v", err)
		}
		want(t, "a fresh insert", read(t, "map_inst2", "rspec_inst2"), false, 0, 0, 0, 30000)
		want(t, "the first spec beside it", read(t, "map_inst", "rspec_inst"), true, 0, 6, 3, 52000)
	})
}

// TestRoutingStoreApplicationEndpointModes proves all three drivers round-trip
// ResponsesMode / MessagesMode on an application.
func TestRoutingStoreApplicationEndpointModes(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
		if err := s.CreateAIServer(ctx, routing.AIServer{
			ID: "srv_em", Name: "EM", Domain: "em.local", Provider: routing.ProviderVLLM,
			Endpoint: "http://em:8000", Status: routing.ServerStatusActive,
			HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create server: %v", err)
		}
		if err := s.CreateApplication(ctx, routing.Application{
			ID: "app_em", ServerID: "srv_em", Type: routing.ProviderVLLM, Port: 8100, Scheme: "http",
			APIFlavors:    []string{routing.APIFlavorOpenAI, routing.APIFlavorAnthropic},
			ResponsesMode: routing.EndpointModeDisabled, MessagesMode: routing.EndpointModePassthrough,
			Status: routing.ServerStatusActive, HealthCheckMode: routing.HealthCheckModeAlwaysReachable,
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create application: %v", err)
		}
		got, err := s.ApplicationByID(ctx, "app_em")
		if err != nil {
			t.Fatalf("by id: %v", err)
		}
		if got.ResponsesMode != routing.EndpointModeDisabled || got.MessagesMode != routing.EndpointModePassthrough {
			t.Fatalf("modes: got responses=%q messages=%q, want disabled/passthrough", got.ResponsesMode, got.MessagesMode)
		}
	})
}

// --- Agent runtime manager: co-residency matrix memory-vs-SQL parity (Task 2) ---

// TestRoutingStoreCoResidencyRules proves routing.MemoryStore and the SQL
// store agree on the co-residency matrix semantics: empty by default, atomic
// full replace (set + ordered read, then clear via an empty/nil set),
// unknown-application ErrNotFound, and the FK error when a rule names a
// mapping id that does not exist — MemoryStore hand-checks application and
// mapping existence to mirror the SQL FKs, so the same assertions run
// unmodified on both backends (mirrors TestRoutingStoreRuntimeSpecs above).
func TestRoutingStoreCoResidencyRules(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)

		if err := s.CreateAIServer(ctx, routing.AIServer{
			ID: "srv_cr", Name: "CR", Domain: "cr.example.test", Provider: routing.ProviderMock,
			Endpoint: "mock://cr", Status: routing.ServerStatusActive, HealthStatus: routing.HealthUnknown,
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create server: %v", err)
		}
		if err := s.CreateApplication(ctx, routing.Application{
			ID: "app_cr", ServerID: "srv_cr", Type: routing.ProviderServerAgent, Port: 8081, Scheme: "http",
			APIFlavors: []string{routing.APIFlavorOpenAI}, Status: routing.ServerStatusActive,
			HealthCheckMode: routing.HealthCheckModeAlwaysReachable, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create application: %v", err)
		}
		for _, mid := range []string{"map_cr", "map_cr2", "map_cr3"} {
			if err := s.CreateMapping(ctx, routing.ModelMapping{
				ID: mid, ApplicationID: "app_cr", GatewayModelName: mid + "-model",
				AppModelName: mid + "-upstream", Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				t.Fatalf("create mapping %s: %v", mid, err)
			}
		}

		// Empty by default
		rules, err := s.CoResidencyRulesByApplication(ctx, "app_cr")
		if err != nil || rules == nil || len(rules) != 0 {
			t.Fatalf("default must be non-nil empty: err=%v rules=%#v", err, rules)
		}

		// Set + ordered read. THREE pairs, submitted in fully reversed order,
		// so both halves of the documented `order by mapping_a_id,
		// mapping_b_id` are actually exercised: the two (map_cr, *) pairs pin
		// the mapping_b_id tie-break, and (map_cr2, map_cr3) pins the primary
		// key. A single-pair assertion here could not fail against a broken
		// ORDER BY or sort comparator at all.
		want := []routing.CoResidencyRule{
			{ApplicationID: "app_cr", MappingAID: "map_cr2", MappingBID: "map_cr3", CreatedAt: now},
			{ApplicationID: "app_cr", MappingAID: "map_cr", MappingBID: "map_cr3", CreatedAt: now},
			{ApplicationID: "app_cr", MappingAID: "map_cr", MappingBID: "map_cr2", CreatedAt: now},
		}
		if err := s.SetCoResidencyRules(ctx, "app_cr", want); err != nil {
			t.Fatalf("set: %v", err)
		}
		rules, err = s.CoResidencyRulesByApplication(ctx, "app_cr")
		if err != nil || len(rules) != 3 {
			t.Fatalf("read back: err=%v rules=%+v, want 3", err, rules)
		}
		wantOrder := [][2]string{{"map_cr", "map_cr2"}, {"map_cr", "map_cr3"}, {"map_cr2", "map_cr3"}}
		for i, w := range wantOrder {
			if rules[i].MappingAID != w[0] || rules[i].MappingBID != w[1] {
				t.Fatalf("position %d = (%s, %s), want (%s, %s); full read: %+v",
					i, rules[i].MappingAID, rules[i].MappingBID, w[0], w[1], rules)
			}
		}

		// An EXACT duplicate pair within one set hits the composite primary
		// key (application_id, mapping_a_id, mapping_b_id) on the SQL side ->
		// ErrConflict; MemoryStore must reject it the same way (it did not
		// until this was added -- a real memory-vs-SQL divergence that only
		// the portal's own pair validation was hiding). The rejected set must
		// not partially apply either: the previous three pairs stay.
		dupPairs := []routing.CoResidencyRule{
			{ApplicationID: "app_cr", MappingAID: "map_cr", MappingBID: "map_cr2", CreatedAt: now},
			{ApplicationID: "app_cr", MappingAID: "map_cr", MappingBID: "map_cr2", CreatedAt: now},
		}
		if err := s.SetCoResidencyRules(ctx, "app_cr", dupPairs); err != ErrConflict {
			t.Fatalf("exact duplicate pair: want ErrConflict, got %v", err)
		}
		if rules, err = s.CoResidencyRulesByApplication(ctx, "app_cr"); err != nil || len(rules) != 3 {
			t.Fatalf("failed duplicate-pair set must not partially apply: err=%v rules=%+v", err, rules)
		}
		// The reversed pair (b, a) is NOT a duplicate at the store layer --
		// canonical ordering is portal-level validation, and the composite PK
		// treats the two as distinct rows. Pinning this keeps the new
		// duplicate check from being tightened into store-level canonicalization
		// by accident.
		reversedOK := []routing.CoResidencyRule{
			{ApplicationID: "app_cr", MappingAID: "map_cr", MappingBID: "map_cr2", CreatedAt: now},
			{ApplicationID: "app_cr", MappingAID: "map_cr2", MappingBID: "map_cr", CreatedAt: now},
		}
		if err := s.SetCoResidencyRules(ctx, "app_cr", reversedOK); err != nil {
			t.Fatalf("reversed pair must not be treated as a duplicate by the store: %v", err)
		}
		if rules, err = s.CoResidencyRulesByApplication(ctx, "app_cr"); err != nil || len(rules) != 2 {
			t.Fatalf("reversed pair set: err=%v rules=%+v, want 2", err, rules)
		}

		// Full replace with empty clears, still non-nil
		if err := s.SetCoResidencyRules(ctx, "app_cr", nil); err != nil {
			t.Fatalf("clear: %v", err)
		}
		if rules, err = s.CoResidencyRulesByApplication(ctx, "app_cr"); err != nil || rules == nil || len(rules) != 0 {
			t.Fatalf("clear must leave non-nil empty: err=%v rules=%#v", err, rules)
		}

		// Unknown application -> ErrNotFound
		if err := s.SetCoResidencyRules(ctx, "app_missing", nil); err != ErrNotFound {
			t.Fatalf("unknown app: want ErrNotFound, got %v", err)
		}

		// FK: rule naming a missing mapping -> ErrNotFound
		bad := []routing.CoResidencyRule{{ApplicationID: "app_cr", MappingAID: "map_missing", MappingBID: "map_cr", CreatedAt: now}}
		if err := s.SetCoResidencyRules(ctx, "app_cr", bad); err != ErrNotFound {
			t.Fatalf("missing mapping: want ErrNotFound, got %v", err)
		}
	})
}

// --- Agent runtime manager: per-GPU VRAM budgets memory-vs-SQL parity (Task 3) ---

// TestRoutingStoreServerGPUBudgets proves routing.MemoryStore and the SQL
// store agree on the per-GPU VRAM budget semantics: empty-and-non-nil by
// default, atomic full replace (two out-of-order rows, ordered read, then a
// replace with a different set), clear via a nil set, and unknown-server
// ErrNotFound (MemoryStore hand-checks server existence to mirror the SQL FK
// on ai_servers, mirroring TestRoutingStoreCoResidencyRules above).
func TestRoutingStoreServerGPUBudgets(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)

		if err := s.CreateAIServer(ctx, routing.AIServer{
			ID: "srv_gb", Name: "GB", Domain: "gb.example.test", Provider: routing.ProviderMock,
			Endpoint: "mock://gb", Status: routing.ServerStatusActive, HealthStatus: routing.HealthUnknown,
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create server: %v", err)
		}

		// Empty by default, and non-nil.
		budgets, err := s.ServerGPUBudgets(ctx, "srv_gb")
		if err != nil || budgets == nil || len(budgets) != 0 {
			t.Fatalf("default must be non-nil empty: err=%v budgets=%#v", err, budgets)
		}

		// Set two budgets, indexes 1 then 0 (deliberately out of order) ->
		// ordered read by GPUIndex.
		want := []routing.ServerGPUBudget{
			{ServerID: "srv_gb", GPUIndex: 1, BudgetMB: 12000, ExpectedUUID: "GPU-1", ExpectedName: "RTX 4090", CreatedAt: now, UpdatedAt: now},
			{ServerID: "srv_gb", GPUIndex: 0, BudgetMB: 24000, ExpectedUUID: "GPU-0", ExpectedName: "RTX 4090", CreatedAt: now, UpdatedAt: now},
		}
		if err := s.SetServerGPUBudgets(ctx, "srv_gb", want); err != nil {
			t.Fatalf("set: %v", err)
		}
		budgets, err = s.ServerGPUBudgets(ctx, "srv_gb")
		if err != nil || len(budgets) != 2 {
			t.Fatalf("read back: %v %+v", err, budgets)
		}
		if budgets[0].GPUIndex != 0 || budgets[0].BudgetMB != 24000 {
			t.Fatalf("position 0 must be gpu_index 0: %+v", budgets[0])
		}
		if budgets[1].GPUIndex != 1 || budgets[1].BudgetMB != 12000 {
			t.Fatalf("position 1 must be gpu_index 1: %+v", budgets[1])
		}

		// Full replace with a different set overwrites the previous one.
		replacement := []routing.ServerGPUBudget{
			{ServerID: "srv_gb", GPUIndex: 0, BudgetMB: 8000, ExpectedUUID: "GPU-0b", ExpectedName: "A100", CreatedAt: now, UpdatedAt: now},
		}
		if err := s.SetServerGPUBudgets(ctx, "srv_gb", replacement); err != nil {
			t.Fatalf("replace: %v", err)
		}
		budgets, err = s.ServerGPUBudgets(ctx, "srv_gb")
		if err != nil || len(budgets) != 1 || budgets[0].BudgetMB != 8000 {
			t.Fatalf("replace must overwrite the previous set: %v %+v", err, budgets)
		}

		// Full replace with a nil set clears, still non-nil on read.
		if err := s.SetServerGPUBudgets(ctx, "srv_gb", nil); err != nil {
			t.Fatalf("clear: %v", err)
		}
		if budgets, err = s.ServerGPUBudgets(ctx, "srv_gb"); err != nil || budgets == nil || len(budgets) != 0 {
			t.Fatalf("clear must leave non-nil empty: err=%v budgets=%#v", err, budgets)
		}

		// Duplicate GPUIndex within one set hits the composite primary key
		// (server_id, gpu_index) on the SQL side -> ErrConflict; MemoryStore
		// must reject it the same way (an untested memory-vs-SQL divergence
		// otherwise). The rejected set must not partially apply either.
		dup := []routing.ServerGPUBudget{
			{ServerID: "srv_gb", GPUIndex: 0, BudgetMB: 1000, CreatedAt: now, UpdatedAt: now},
			{ServerID: "srv_gb", GPUIndex: 0, BudgetMB: 2000, CreatedAt: now, UpdatedAt: now},
		}
		if err := s.SetServerGPUBudgets(ctx, "srv_gb", dup); err != ErrConflict {
			t.Fatalf("duplicate gpu_index: want ErrConflict, got %v", err)
		}
		if budgets, err := s.ServerGPUBudgets(ctx, "srv_gb"); err != nil || len(budgets) != 0 {
			t.Fatalf("failed duplicate-index set must not partially apply: %v %+v", err, budgets)
		}

		// Unknown server -> ErrNotFound.
		if err := s.SetServerGPUBudgets(ctx, "srv_missing", nil); err != ErrNotFound {
			t.Fatalf("unknown server: want ErrNotFound, got %v", err)
		}
	})
}

// --- Agent runtime manager: file-mode runtime reports memory-vs-SQL parity (Task 4) ---

// TestRoutingStoreServerRuntimeReports proves routing.MemoryStore and the SQL
// store agree on ServerRuntimeReport semantics: absent read, insert,
// round-trip, upsert-overwrite, and the orphan-server FK error — mirroring
// TestRoutingStoreServerGPUBudgets above, but for the 1:1 upsert-overwrite
// shape server_runtime_reports shares with server_hardware.
func TestRoutingStoreServerRuntimeReports(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)

		if err := s.CreateAIServer(ctx, routing.AIServer{
			ID: "srv_rr", Name: "RR", Domain: "rr.example.test", Provider: routing.ProviderMock,
			Endpoint: "mock://rr", Status: routing.ServerStatusActive, HealthStatus: routing.HealthUnknown,
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create server: %v", err)
		}

		// Absent -> (zero, false, nil).
		if _, ok, err := s.ServerRuntimeReportByServer(ctx, "srv_rr"); err != nil || ok {
			t.Fatalf("absent report: ok=%v err=%v", ok, err)
		}

		// Insert, then round-trip.
		first := routing.ServerRuntimeReport{
			ServerID: "srv_rr", CollectedAt: now, ReportJSON: `{"mode":"file","binary":"/usr/bin/llama-server"}`, UpdatedAt: now,
		}
		if err := s.UpsertServerRuntimeReport(ctx, first); err != nil {
			t.Fatalf("upsert: %v", err)
		}
		got, ok, err := s.ServerRuntimeReportByServer(ctx, "srv_rr")
		if err != nil || !ok || got.ReportJSON != first.ReportJSON || !got.CollectedAt.Equal(now) || !got.UpdatedAt.Equal(now) {
			t.Fatalf("read back: ok=%v err=%v got=%#v", ok, err, got)
		}

		// Upsert overwrites the same server row.
		second := routing.ServerRuntimeReport{
			ServerID: "srv_rr", CollectedAt: now.Add(time.Minute), ReportJSON: `{"mode":"file","binary":"/usr/bin/vllm"}`, UpdatedAt: now.Add(time.Minute),
		}
		if err := s.UpsertServerRuntimeReport(ctx, second); err != nil {
			t.Fatalf("overwrite: %v", err)
		}
		got, ok, err = s.ServerRuntimeReportByServer(ctx, "srv_rr")
		if err != nil || !ok || got.ReportJSON != second.ReportJSON || !got.CollectedAt.Equal(now.Add(time.Minute)) {
			t.Fatalf("after overwrite: ok=%v err=%v got=%#v", ok, err, got)
		}

		// Delete removes the row; the next read is absent again (issue #260: the
		// gateway clears a stale file-mode report once the agent runs in gateway
		// mode). Delete is idempotent -- the now-absent row and an unknown
		// server's row both delete without error (no FK on delete).
		if err := s.DeleteServerRuntimeReport(ctx, "srv_rr"); err != nil {
			t.Fatalf("delete: %v", err)
		}
		if _, ok, err := s.ServerRuntimeReportByServer(ctx, "srv_rr"); err != nil || ok {
			t.Fatalf("after delete: ok=%v err=%v, want ok=false", ok, err)
		}
		if err := s.DeleteServerRuntimeReport(ctx, "srv_rr"); err != nil {
			t.Fatalf("delete idempotent: %v", err)
		}
		if err := s.DeleteServerRuntimeReport(ctx, "srv_missing"); err != nil {
			t.Fatalf("delete unknown server: %v", err)
		}

		// Unknown server -> ErrNotFound.
		orphan := routing.ServerRuntimeReport{ServerID: "srv_missing", CollectedAt: now, ReportJSON: "{}", UpdatedAt: now}
		if err := s.UpsertServerRuntimeReport(ctx, orphan); err != ErrNotFound {
			t.Fatalf("unknown server: want ErrNotFound, got %v", err)
		}
	})
}

// TestRoutingStoreSingleServerAgentApplication is the memory/SQL parity case
// for the "at most one server_agent application per AI server" invariant.
//
// Migration 68 gives the SQL side a partial unique index on
// applications(server_id) where type = 'server_agent'; before this case
// existed, routing.MemoryStore guarded only duplicate id, missing server and
// applicationPortTakenLocked, so it accepted a second server_agent
// application (and a retype into one) with a nil error where every SQL
// dialect returned ErrConflict. Memory is the dev/Playwright driver, so that
// divergence let the e2e suite reach a state the product cannot hold.
//
// Both write paths are covered because retyping an existing application is
// the easy way past a create-only guard, and both the create and the retype
// use a FREE port, so a passing ErrConflict cannot be the port gate firing by
// accident. The negative half (a second NON-server_agent application, and a
// no-op retype of the server's own server_agent application) is asserted too:
// a guard that rejects those would be strictly stronger than the SQL index
// and would make ordinary edits impossible.
func TestRoutingStoreSingleServerAgentApplication(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)

		if err := s.CreateAIServer(ctx, routing.AIServer{
			ID: "srv_sa", Name: "SA", Domain: "sa.example.test", Provider: routing.ProviderMock,
			Endpoint: "mock://sa", Status: routing.ServerStatusActive, HealthStatus: routing.HealthHealthy,
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create server: %v", err)
		}
		app := func(id, appType string, port int) routing.Application {
			return routing.Application{
				ID: id, ServerID: "srv_sa", Type: appType, Port: port, Scheme: "http",
				APIFlavors: []string{routing.APIFlavorOpenAI}, Priority: 1, Weight: 1,
				TimeoutMS: 30000, AffinityTTLSeconds: 300, Status: routing.ServerStatusActive,
				HealthCheckMode: routing.HealthCheckModeAlwaysReachable, CreatedAt: now, UpdatedAt: now,
			}
		}

		if err := s.CreateApplication(ctx, app("app_sa_first", routing.ProviderServerAgent, 8081)); err != nil {
			t.Fatalf("first server_agent application: %v", err)
		}

		// A SECOND server_agent application on the same server, on a free
		// port -> ErrConflict on both backends.
		if err := s.CreateApplication(ctx, app("app_sa_second", routing.ProviderServerAgent, 8082)); err != ErrConflict {
			t.Fatalf("second server_agent create: want ErrConflict, got %v", err)
		}

		// A non-server_agent application on the same server is unaffected --
		// the index's WHERE clause excludes it.
		plain := app("app_sa_plain", routing.ProviderVLLM, 8083)
		if err := s.CreateApplication(ctx, plain); err != nil {
			t.Fatalf("plain application on the same server: %v", err)
		}

		// RETYPING that one to server_agent is the second mapped path and must
		// be refused identically.
		retyped := plain
		retyped.Type = routing.ProviderServerAgent
		if err := s.UpdateApplication(ctx, retyped); err != ErrConflict {
			t.Fatalf("retype to server_agent: want ErrConflict, got %v", err)
		}

		// An in-place edit of the server's OWN server_agent application is not
		// a self-collision (the row already satisfies the index).
		edited := app("app_sa_first", routing.ProviderServerAgent, 8091)
		if err := s.UpdateApplication(ctx, edited); err != nil {
			t.Fatalf("edit the server's own server_agent application: %v", err)
		}

		// End state on both backends: exactly one server_agent application.
		apps, err := s.ApplicationsByServer(ctx, "srv_sa")
		if err != nil {
			t.Fatalf("ApplicationsByServer: %v", err)
		}
		agents := 0
		for _, got := range apps {
			if got.Type == routing.ProviderServerAgent {
				agents++
			}
		}
		if len(apps) != 2 || agents != 1 {
			t.Fatalf("end state: %d applications (%d server_agent), want 2 (1 server_agent): %+v", len(apps), agents, apps)
		}

		// A second server_agent application on a DIFFERENT server is legal:
		// the constraint is per-server, not global.
		if err := s.CreateAIServer(ctx, routing.AIServer{
			ID: "srv_sa2", Name: "SA2", Domain: "sa2.example.test", Provider: routing.ProviderMock,
			Endpoint: "mock://sa2", Status: routing.ServerStatusActive, HealthStatus: routing.HealthHealthy,
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create second server: %v", err)
		}
		other := app("app_sa_other", routing.ProviderServerAgent, 8081)
		other.ServerID = "srv_sa2"
		if err := s.CreateApplication(ctx, other); err != nil {
			t.Fatalf("server_agent application on a second server: %v", err)
		}
	})
}

// --- Benchmark history: the kind-specific payload columns -------------------

// TestRoutingStoreBenchmarkRunVRAMJSON is the MEMORY-vs-SQL half of the
// migration-v71 vram_json contract (the sqlite-vs-postgres half is
// TestConformanceBenchmarkRunsVRAMJSON): a kind=="vram" row round-trips its
// opaque per-GPU payload through routing.Store on both production backends,
// and a run of any other kind reads back with the payload empty. The memory
// driver stores routing.BenchmarkRun by value, so a new field reaches it for
// free while the SQL driver needs the column in BOTH its insert and its
// select list -- exactly the asymmetry a memory-only suite cannot see.
func TestRoutingStoreBenchmarkRunVRAMJSON(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)

		if err := s.CreateAIServer(ctx, routing.AIServer{
			ID: "srv_vram", Name: "VRAM", Domain: "vram.example.test", Provider: routing.ProviderMock,
			Endpoint: "mock://vram", Status: routing.ServerStatusActive, HealthStatus: routing.HealthUnknown,
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create server: %v", err)
		}
		if err := s.CreateApplication(ctx, routing.Application{
			ID: "app_vram", ServerID: "srv_vram", Type: routing.ProviderServerAgent, Port: 8081, Scheme: "http",
			APIFlavors: []string{routing.APIFlavorOpenAI}, Status: routing.ServerStatusActive,
			HealthCheckMode: routing.HealthCheckModeAlwaysReachable, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create application: %v", err)
		}
		if err := s.CreateMapping(ctx, routing.ModelMapping{
			ID: "map_vram", ApplicationID: "app_vram", GatewayModelName: "vram-model",
			AppModelName: "vram-upstream", Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create mapping: %v", err)
		}

		const payload = `{"isolated":true,"gpus":[{"index":1,"delta_mb":22000,"attributable":true}]}`
		if err := s.InsertBenchmarkRun(ctx, routing.BenchmarkRun{
			MappingID: "map_vram", ServerID: "srv_vram", CreatedAt: now.Add(time.Minute),
			Kind: "vram", VRAMJSON: payload,
		}); err != nil {
			t.Fatalf("insert vram run: %v", err)
		}
		if err := s.InsertBenchmarkRun(ctx, routing.BenchmarkRun{
			MappingID: "map_vram", ServerID: "srv_vram", CreatedAt: now, GenTokensPerSecond: 12,
		}); err != nil {
			t.Fatalf("insert speed run: %v", err)
		}

		runs, err := s.BenchmarkRunsByMapping(ctx, "map_vram", 50)
		if err != nil {
			t.Fatalf("BenchmarkRunsByMapping: %v", err)
		}
		if len(runs) != 2 {
			t.Fatalf("expected 2 runs, got %d (%+v)", len(runs), runs)
		}
		// Newest-first: the +1m VRAM row leads the speed row.
		if runs[0].Kind != "vram" {
			t.Fatalf("newest run kind = %q, want vram", runs[0].Kind)
		}
		if runs[0].VRAMJSON != payload {
			t.Errorf("vram payload round-trip mismatch:\n got %q\nwant %q", runs[0].VRAMJSON, payload)
		}
		if runs[1].Kind != "speed" || runs[1].VRAMJSON != "" {
			t.Errorf("speed run = %+v, want kind=speed with an empty VRAM payload", runs[1])
		}
	})
}

// TestRoutingStoreBenchmarkRunSpeechMetrics is the MEMORY-vs-SQL half of the
// migration-v95 audio perf-metric contract (#263): a kind=="speech" row
// round-trips its time to first byte, wall time and real-time factor through
// routing.Store on every backend, and a run that measured none reads back with
// all three zero ("not measured"). The SQL driver stores a zero as NULL, so the
// pair also pins that a NULL column scans as zero rather than failing the read.
func TestRoutingStoreBenchmarkRunSpeechMetrics(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)

		if err := s.CreateAIServer(ctx, routing.AIServer{
			ID: "srv_sp", Name: "Speech", Domain: "speech.example.test", Provider: routing.ProviderAudioCpp,
			Endpoint: "http://speech.example.test:8080", Status: routing.ServerStatusActive, HealthStatus: routing.HealthUnknown,
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create server: %v", err)
		}
		if err := s.CreateApplication(ctx, routing.Application{
			ID: "app_sp", ServerID: "srv_sp", Type: routing.ProviderAudioCpp, Port: 8080, Scheme: "http",
			APIFlavors: []string{routing.APIFlavorOpenAIAudio}, Status: routing.ServerStatusActive,
			HealthCheckMode: routing.HealthCheckModeAlwaysReachable, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create application: %v", err)
		}
		if err := s.CreateMapping(ctx, routing.ModelMapping{
			ID: "map_sp", ApplicationID: "app_sp", GatewayModelName: "sp-tts",
			AppModelName: "sp-upstream", Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create mapping: %v", err)
		}

		if err := s.InsertBenchmarkRun(ctx, routing.BenchmarkRun{
			MappingID: "map_sp", ServerID: "srv_sp", CreatedAt: now.Add(2 * time.Minute),
			Kind: "speech", TTFTMS: 910, WallMS: 1500, RTF: 0.375,
		}); err != nil {
			t.Fatalf("insert speech run: %v", err)
		}
		if err := s.InsertBenchmarkRun(ctx, routing.BenchmarkRun{
			MappingID: "map_sp", ServerID: "srv_sp", CreatedAt: now.Add(time.Minute),
			Kind: "speech", Error: "upstream answered HTTP 500",
		}); err != nil {
			t.Fatalf("insert failed speech run: %v", err)
		}
		if err := s.InsertBenchmarkRun(ctx, routing.BenchmarkRun{
			MappingID: "map_sp", ServerID: "srv_sp", CreatedAt: now, GenTokensPerSecond: 12,
		}); err != nil {
			t.Fatalf("insert speed run: %v", err)
		}

		runs, err := s.BenchmarkRunsByMapping(ctx, "map_sp", 50)
		if err != nil {
			t.Fatalf("BenchmarkRunsByMapping: %v", err)
		}
		if len(runs) != 3 {
			t.Fatalf("expected 3 runs, got %d (%+v)", len(runs), runs)
		}
		if r := runs[0]; r.Kind != "speech" || r.TTFTMS != 910 || r.WallMS != 1500 || r.RTF != 0.375 {
			t.Errorf("measured speech run = %+v, want ttft 910, wall 1500, rtf 0.375", r)
		}
		if r := runs[1]; r.Kind != "speech" || r.Error == "" || r.TTFTMS != 0 || r.WallMS != 0 || r.RTF != 0 {
			t.Errorf("failed speech run = %+v, want its error and zero metrics", r)
		}
		if r := runs[2]; r.Kind != "speed" || r.TTFTMS != 0 || r.WallMS != 0 || r.RTF != 0 {
			t.Errorf("speed run = %+v, want kind=speed with zero audio metrics", r)
		}
	})
}

// upsertPrecedenceFixture creates a server/app/mapping and returns the mapping id.
func upsertPrecedenceFixture(t *testing.T, ctx context.Context, s routing.Store, now time.Time) string {
	t.Helper()
	if err := s.CreateAIServer(ctx, routing.AIServer{
		ID: "srv1", Name: "S1", Domain: "srv1.local", Provider: routing.ProviderOllama,
		Endpoint: "http://srv1.local:11434", Status: routing.ServerStatusActive,
		HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("create server: %v", err)
	}
	if err := s.CreateApplication(ctx, routing.Application{
		ID: "app1", ServerID: "srv1", Type: "ollama", Port: 11434, Scheme: "http",
		APIFlavors: []string{routing.APIFlavorOpenAI}, Priority: 1, Weight: 1,
		TimeoutMS: 30000, AffinityTTLSeconds: 300, Status: routing.ServerStatusActive,
		HealthCheckMode: routing.HealthCheckModeAlwaysReachable, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("create application: %v", err)
	}
	if err := s.CreateMapping(ctx, routing.ModelMapping{
		ID: "m1", ApplicationID: "app1", GatewayModelName: "gpt-4o-mini",
		AppModelName: "up", Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("create mapping: %v", err)
	}
	return "m1"
}

// TestUpsertMappingCapabilitiesRespectsSourcePrecedence pins issue #79: the
// upsert itself refuses to let a lower-rank source overwrite a higher-rank one,
// closing the check-then-act window in which a rank-3 manual verdict, written
// between a probe's read and its write, was silently overwritten by the probe.
// Runs on MemoryStore, sqlite and postgres. It fails with the SQL WHERE guard
// (and the MemoryStore rank check) removed.
func TestUpsertMappingCapabilitiesRespectsSourcePrecedence(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 9, 8, 12, 0, 0, 0, time.UTC)
		mID := upsertPrecedenceFixture(t, ctx, s, now)

		upsert := func(verdict, source string, at time.Time) {
			t.Helper()
			if err := s.UpsertMappingCapabilities(ctx, mID, []routing.CapabilityRow{{
				Capability: routing.CapabilityVision, Verdict: verdict, Source: source, CheckedAt: at,
			}}); err != nil {
				t.Fatalf("upsert %s/%s: %v", source, verdict, err)
			}
		}
		vision := func() routing.CapabilityRow {
			t.Helper()
			caps, err := s.MappingCapabilities(ctx, mID)
			if err != nil {
				t.Fatalf("mapping capabilities: %v", err)
			}
			return routing.CapabilityRowsByName(caps)[routing.CapabilityVision]
		}

		// An operator's rank-3 manual verdict, then a concurrent rank-1 probe that
		// read "no row" and now writes the OPPOSITE verdict. The manual must stand.
		manualAt := now.Add(time.Hour)
		upsert(routing.CapabilityYes, routing.CapabilitySourceManual, manualAt)
		upsert(routing.CapabilityNo, routing.CapabilitySourceLlamaCppProps, now.Add(2*time.Hour))
		if got := vision(); got.Verdict != routing.CapabilityYes || got.Source != routing.CapabilitySourceManual || !got.CheckedAt.Equal(manualAt) {
			t.Fatalf("rank-1 probe overwrote a rank-3 manual verdict: %+v, want yes/manual@%v (issue #79)", got, manualAt)
		}
		// A rank-2 vision benchmark is also outranked by the standing manual.
		upsert(routing.CapabilityNo, routing.CapabilitySourceVisionBenchmark, now.Add(3*time.Hour))
		if got := vision(); got.Source != routing.CapabilitySourceManual {
			t.Fatalf("rank-2 benchmark overwrote a rank-3 manual: %+v", got)
		}

		// The reverse holds: a manual (rank 3) DOES overwrite a lower-rank row.
		manual2At := now.Add(4 * time.Hour)
		upsert(routing.CapabilityNo, routing.CapabilitySourceManual, manual2At)
		if got := vision(); got.Verdict != routing.CapabilityNo || got.Source != routing.CapabilitySourceManual || !got.CheckedAt.Equal(manual2At) {
			t.Fatalf("a manual verdict failed to update its own row: %+v", got)
		}

		// EQUAL rank still writes: a newer probe replaces an older probe. Reset to
		// a probe row first (manual -> probe is allowed only from a probe; use a
		// fresh capability to avoid the standing manual).
		upsert2 := func(cap, verdict, source string, at time.Time) {
			t.Helper()
			if err := s.UpsertMappingCapabilities(ctx, mID, []routing.CapabilityRow{{
				Capability: cap, Verdict: verdict, Source: source, CheckedAt: at,
			}}); err != nil {
				t.Fatalf("upsert %s: %v", cap, err)
			}
		}
		upsert2(routing.CapabilityMTP, routing.CapabilityYes, routing.CapabilitySourceLlamaCppProps, now.Add(5*time.Hour))
		newProbeAt := now.Add(6 * time.Hour)
		upsert2(routing.CapabilityMTP, routing.CapabilityNo, routing.CapabilitySourceLlamaCppTimings, newProbeAt)
		caps, err := s.MappingCapabilities(ctx, mID)
		if err != nil {
			t.Fatalf("mapping capabilities: %v", err)
		}
		mtp := routing.CapabilityRowsByName(caps)[routing.CapabilityMTP]
		if mtp.Verdict != routing.CapabilityNo || !mtp.CheckedAt.Equal(newProbeAt) {
			t.Fatalf("equal-rank probe did not replace the older probe: %+v, want no@%v", mtp, newProbeAt)
		}
	})
}

// TestCapabilityRankCaseMatchesGoRank pins the SQL precedence CASE against the
// Go ordering it mirrors: for every source constant (and the empty and an
// unknown source), the SQL rank must equal routing.CapabilitySourceRank, or the
// upsert guard and WritableCapabilityRows would enforce different orderings.
func TestCapabilityRankCaseMatchesGoRank(t *testing.T) {
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		for _, src := range []string{
			routing.CapabilitySourceManual,
			routing.CapabilitySourceVisionBenchmark,
			routing.CapabilitySourceLlamaCppProps,
			routing.CapabilitySourceLegacy,
			routing.CapabilitySourceOllamaAPIShow,
			routing.CapabilitySourceLlamaCppTimings,
			routing.CapabilitySourceSdcppCapabilities,
			"",
			"some-future-unknown-source",
		} {
			var rank int
			if err := s.db.QueryRowContext(ctx, s.dl.rebind(`select `+capabilityRankCase("?")), src).Scan(&rank); err != nil {
				t.Fatalf("query SQL rank for %q: %v", src, err)
			}
			if want := routing.CapabilitySourceRank(src); rank != want {
				t.Fatalf("SQL capabilityRankCase(%q) = %d, want %d (routing.CapabilitySourceRank) -- the SQL guard and the Go ordering have drifted", src, rank, want)
			}
		}
	})
}

// --- Model mapping cache rows (model_mapping_cache, #251) -------------------

// seedModelCacheMappings creates one server, one application and one mapping
// per id (AppModelName "<id>-upstream"), the FK parents every
// model_mapping_cache row needs. It goes through routing.Store only, so the
// same fixture serves the memory, sqlite and postgres legs.
func seedModelCacheMappings(t *testing.T, s routing.Store, now time.Time, ids ...string) {
	t.Helper()
	ctx := context.Background()
	if err := s.CreateAIServer(ctx, routing.AIServer{
		ID: "srv_mc", Name: "MC", Domain: "srv-mc.local", Provider: routing.ProviderOllama,
		Endpoint: "http://srv-mc.local:11434", Status: routing.ServerStatusActive,
		HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("create server: %v", err)
	}
	if err := s.CreateApplication(ctx, routing.Application{
		ID: "app_mc", ServerID: "srv_mc", Type: "ollama", Port: 11434, Scheme: "http",
		APIFlavors: []string{routing.APIFlavorOpenAI}, Priority: 1, Weight: 1,
		TimeoutMS: 30000, AffinityTTLSeconds: 300, Status: routing.ServerStatusActive,
		HealthCheckMode: routing.HealthCheckModeAlwaysReachable, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("create application: %v", err)
	}
	for _, id := range ids {
		if err := s.CreateMapping(ctx, routing.ModelMapping{
			ID: id, ApplicationID: "app_mc", GatewayModelName: id + "-model",
			AppModelName: id + "-upstream", Status: routing.ServerStatusActive,
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create mapping %s: %v", id, err)
		}
	}
}

// sameModelMappingCacheRow compares two cache rows field by field, comparing
// the timestamp with Equal (a driver may hand back a different Location).
func sameModelMappingCacheRow(a, b routing.ModelMappingCacheRow) bool {
	return a.MappingID == b.MappingID && a.CacheType == b.CacheType &&
		a.ScopeKey == b.ScopeKey && a.Payload == b.Payload && a.UpdatedAt.Equal(b.UpdatedAt)
}

// TestModelMappingCacheRows proves the general per-mapping cache on every
// driver: rows round-trip with their payload and timestamp, two rows of one
// mapping are told apart by (cache_type, scope_key), a read is filtered by
// cache_type, a second write for the same key REPLACES rather than
// duplicating, the bulk reader returns exactly the requested parents (and
// invents no key for a mapping without rows), delete-by-mapping clears every
// cache type of that mapping and nothing else, and deleting the MAPPING takes
// its rows with it (the FK cascade on the SQL drivers, hand-rolled on memory).
func TestModelMappingCacheRows(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)
		seedModelCacheMappings(t, s, now, "m1", "m2", "m3")

		m1Default := routing.ModelMappingCacheRow{MappingID: "m1", CacheType: "voices", ScopeKey: "", Payload: `{"voices":["alloy","echo"]}`, UpdatedAt: now}
		m1Scoped := routing.ModelMappingCacheRow{MappingID: "m1", CacheType: "voices", ScopeKey: "de", Payload: `{"voices":["hans"]}`, UpdatedAt: now}
		m1Other := routing.ModelMappingCacheRow{MappingID: "m1", CacheType: "other", ScopeKey: "", Payload: `{"x":1}`, UpdatedAt: now}
		m2Default := routing.ModelMappingCacheRow{MappingID: "m2", CacheType: "voices", ScopeKey: "", Payload: `{"voices":["nova"]}`, UpdatedAt: now}
		for _, row := range []routing.ModelMappingCacheRow{m1Default, m1Scoped, m1Other, m2Default} {
			if err := s.UpsertModelMappingCache(ctx, row); err != nil {
				t.Fatalf("upsert %+v: %v", row, err)
			}
		}

		// Single read: filtered by cache_type, ordered by scope_key.
		got, err := s.ModelMappingCache(ctx, "m1", "voices")
		if err != nil {
			t.Fatalf("read m1 voices: %v", err)
		}
		want := []routing.ModelMappingCacheRow{m1Default, m1Scoped}
		if len(got) != len(want) {
			t.Fatalf("m1 voices = %+v, want %+v", got, want)
		}
		for i := range want {
			if !sameModelMappingCacheRow(got[i], want[i]) {
				t.Fatalf("m1 voices row %d = %+v, want %+v", i, got[i], want[i])
			}
		}
		if other, err := s.ModelMappingCache(ctx, "m1", "other"); err != nil || len(other) != 1 || other[0].Payload != `{"x":1}` {
			t.Fatalf("m1 other = %+v err=%v, want the one other-typed row", other, err)
		}
		// No rows is an empty, non-nil slice -- never an error.
		if none, err := s.ModelMappingCache(ctx, "m3", "voices"); err != nil || none == nil || len(none) != 0 {
			t.Fatalf("m3 voices = %#v err=%v, want an empty non-nil slice", none, err)
		}
		if none, err := s.ModelMappingCache(ctx, "does-not-exist", "voices"); err != nil || len(none) != 0 {
			t.Fatalf("unknown mapping read = %#v err=%v, want empty", none, err)
		}

		// Bulk read: m1 carries TWO voices rows so a reader that keeps only the
		// last row scanned per mapping cannot pass; m3 and the unknown id must
		// contribute no key at all.
		batch, err := s.ModelMappingCacheForMappings(ctx, []string{"m1", "m2", "m3", "nope"}, "voices")
		if err != nil {
			t.Fatalf("bulk read: %v", err)
		}
		if len(batch) != 2 {
			t.Fatalf("bulk keys = %v, want exactly m1 and m2", batch)
		}
		if _, present := batch["m3"]; present {
			t.Fatal("bulk reader invented a key for a mapping without rows")
		}
		if _, present := batch["nope"]; present {
			t.Fatal("bulk reader invented a key for an unknown mapping")
		}
		if len(batch["m1"]) != len(got) {
			t.Fatalf("bulk m1 = %+v, single = %+v", batch["m1"], got)
		}
		for i := range got {
			if !sameModelMappingCacheRow(batch["m1"][i], got[i]) {
				t.Fatalf("bulk and single reader disagree at row %d: bulk=%+v single=%+v", i, batch["m1"], got)
			}
		}
		if len(batch["m2"]) != 1 || batch["m2"][0].Payload != m2Default.Payload {
			t.Fatalf("bulk m2 = %+v", batch["m2"])
		}
		// A repeated id must not duplicate rows (two drivers, one answer).
		dup, err := s.ModelMappingCacheForMappings(ctx, []string{"m1", "m1"}, "voices")
		if err != nil || len(dup["m1"]) != 2 {
			t.Fatalf("bulk with a repeated id = %+v err=%v, want m1's 2 rows once", dup, err)
		}
		if empty, err := s.ModelMappingCacheForMappings(ctx, nil, "voices"); err != nil || len(empty) != 0 {
			t.Fatalf("empty bulk: err=%v map=%+v", err, empty)
		}

		// Upsert replaces in place: same key, new payload + timestamp, no
		// duplicate row, and the sibling rows are untouched.
		later := now.Add(time.Hour)
		if err := s.UpsertModelMappingCache(ctx, routing.ModelMappingCacheRow{
			MappingID: "m1", CacheType: "voices", ScopeKey: "", Payload: `{"voices":["alloy"]}`, UpdatedAt: later,
		}); err != nil {
			t.Fatalf("overwrite: %v", err)
		}
		got, err = s.ModelMappingCache(ctx, "m1", "voices")
		if err != nil {
			t.Fatalf("read after overwrite: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("overwrite duplicated or dropped a row: %+v", got)
		}
		if got[0].ScopeKey != "" || got[0].Payload != `{"voices":["alloy"]}` || !got[0].UpdatedAt.Equal(later) {
			t.Fatalf("overwrite did not replace the default-scope row: %+v", got[0])
		}
		if got[1].Payload != m1Scoped.Payload || !got[1].UpdatedAt.Equal(now) {
			t.Fatalf("overwrite disturbed the sibling scoped row: %+v", got[1])
		}

		// An empty payload is a legitimate value ("fetched, nothing to offer").
		if err := s.UpsertModelMappingCache(ctx, routing.ModelMappingCacheRow{
			MappingID: "m3", CacheType: "voices", Payload: "", UpdatedAt: now,
		}); err != nil {
			t.Fatalf("upsert empty payload: %v", err)
		}
		if got, err := s.ModelMappingCache(ctx, "m3", "voices"); err != nil || len(got) != 1 || got[0].Payload != "" {
			t.Fatalf("empty payload read back = %+v err=%v", got, err)
		}
		if err := s.DeleteModelMappingCache(ctx, "m3"); err != nil {
			t.Fatalf("delete m3: %v", err)
		}

		// Delete-by-mapping clears every cache type of that mapping and only
		// that mapping; deleting where nothing exists is a benign no-op.
		if err := s.DeleteModelMappingCache(ctx, "m1"); err != nil {
			t.Fatalf("delete m1: %v", err)
		}
		for _, cacheType := range []string{"voices", "other"} {
			if left, err := s.ModelMappingCache(ctx, "m1", cacheType); err != nil || len(left) != 0 {
				t.Fatalf("m1 %s after delete = %+v err=%v, want none", cacheType, left, err)
			}
		}
		if kept, err := s.ModelMappingCache(ctx, "m2", "voices"); err != nil || len(kept) != 1 {
			t.Fatalf("m2 voices after deleting m1 = %+v err=%v, want untouched", kept, err)
		}
		for _, absent := range []string{"m1", "m3", "does-not-exist"} {
			if err := s.DeleteModelMappingCache(ctx, absent); err != nil {
				t.Fatalf("delete(%q) of an absent set must be a no-op: %v", absent, err)
			}
		}

		// FK cascade: deleting the MAPPING takes its cache rows with it.
		if err := s.DeleteMapping(ctx, "m2"); err != nil {
			t.Fatalf("delete mapping m2: %v", err)
		}
		if left, err := s.ModelMappingCache(ctx, "m2", "voices"); err != nil || len(left) != 0 {
			t.Fatalf("m2 cache after the mapping was deleted = %+v err=%v, want none (cascade)", left, err)
		}
		if left, err := s.ModelMappingCacheForMappings(ctx, []string{"m2"}, "voices"); err != nil || len(left) != 0 {
			t.Fatalf("bulk m2 after the mapping was deleted = %+v err=%v, want none (cascade)", left, err)
		}
	})
}

// TestModelMappingCacheRejectsBadWrites pins the two write refusals every
// driver shares: a row whose mapping does not exist fails (a real FK on the
// SQL drivers, a hand-rolled ErrNotFound on memory -- the same convention
// UpsertMappingCapabilities documents) and leaves no orphan behind, and a
// row without a cache type is rejected before anything is written.
func TestModelMappingCacheRejectsBadWrites(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)
		seedModelCacheMappings(t, s, now, "m1")

		if err := s.UpsertModelMappingCache(ctx, routing.ModelMappingCacheRow{
			MappingID: "does-not-exist", CacheType: "voices", Payload: "{}", UpdatedAt: now,
		}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("upsert for a missing mapping = %v, want ErrNotFound on every driver (FK violation reclassified on SQL, existence check on memory)", err)
		}
		if left, err := s.ModelMappingCache(ctx, "does-not-exist", "voices"); err != nil || len(left) != 0 {
			t.Fatalf("rows for the missing mapping = %+v err=%v, want none (no orphan)", left, err)
		}

		if err := s.UpsertModelMappingCache(ctx, routing.ModelMappingCacheRow{
			MappingID: "m1", CacheType: "", Payload: "{}", UpdatedAt: now,
		}); err == nil {
			t.Fatal("upsert with an empty cache type succeeded, want a validation failure")
		}
		if left, err := s.ModelMappingCache(ctx, "m1", ""); err != nil || len(left) != 0 {
			t.Fatalf("rows for the empty cache type = %+v err=%v, want none", left, err)
		}
	})
}

// TestModelMappingCacheInvalidatedWhenAppModelNameChanges pins the
// invalidation hook: a cached payload is about the model the mapping pointed
// at when it was written (a voice list belongs to one model), so persisting a
// mapping whose AppModelName CHANGED must drop that mapping's cache rows --
// through BOTH writers that persist app_model_name (UpdateMapping and
// UpdateMappingEditable) -- while a same-name update (a status flip, a metric
// edit) and every other mapping's rows stay. The rename is atomic with the
// cache delete: a rename the store refuses leaves the rows alone.
func TestModelMappingCacheInvalidatedWhenAppModelNameChanges(t *testing.T) {
	type writer struct {
		name  string
		write func(ctx context.Context, s routing.Store, mapping routing.ModelMapping) error
	}
	writers := []writer{
		{"UpdateMapping", func(ctx context.Context, s routing.Store, mapping routing.ModelMapping) error {
			return s.UpdateMapping(ctx, mapping)
		}},
		{"UpdateMappingEditable", func(ctx context.Context, s routing.Store, mapping routing.ModelMapping) error {
			return s.UpdateMappingEditable(ctx, mapping, routing.MappingMetricsMask{})
		}},
	}
	for _, w := range writers {
		t.Run(w.name, func(t *testing.T) {
			forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
				ctx := context.Background()
				now := time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)
				seedModelCacheMappings(t, s, now, "m1", "m2")
				for _, id := range []string{"m1", "m2"} {
					if err := s.UpsertModelMappingCache(ctx, routing.ModelMappingCacheRow{
						MappingID: id, CacheType: "voices", Payload: `{"voices":["` + id + `"]}`, UpdatedAt: now,
					}); err != nil {
						t.Fatalf("seed cache %s: %v", id, err)
					}
				}
				rowsOf := func(id string) int {
					t.Helper()
					rows, err := s.ModelMappingCache(ctx, id, "voices")
					if err != nil {
						t.Fatalf("read cache %s: %v", id, err)
					}
					return len(rows)
				}
				m1, err := s.MappingByID(ctx, "m1")
				if err != nil {
					t.Fatalf("load m1: %v", err)
				}

				// Same AppModelName (a status flip): the cache stays.
				same := m1
				same.Status = routing.ServerStatusDisabled
				same.UpdatedAt = now.Add(time.Minute)
				if err := w.write(ctx, s, same); err != nil {
					t.Fatalf("same-name update: %v", err)
				}
				if n := rowsOf("m1"); n != 1 {
					t.Fatalf("a same-AppModelName update left %d cache rows for m1, want 1 (must not invalidate)", n)
				}

				// A rename the store refuses (unknown application -> FK
				// violation / ErrNotFound) is not a rename: the cache stays.
				refused := m1
				refused.AppModelName = "renamed-but-refused"
				refused.ApplicationID = "app_that_does_not_exist"
				if err := w.write(ctx, s, refused); err == nil {
					t.Fatal("a rename onto an unknown application succeeded, want a failure")
				}
				if n := rowsOf("m1"); n != 1 {
					t.Fatalf("a REFUSED rename left %d cache rows for m1, want 1 (delete must be atomic with the update)", n)
				}

				// A real rename: m1's rows go, m2's stay.
				renamed := m1
				renamed.AppModelName = "m1-renamed-upstream"
				renamed.UpdatedAt = now.Add(2 * time.Minute)
				if err := w.write(ctx, s, renamed); err != nil {
					t.Fatalf("rename update: %v", err)
				}
				if n := rowsOf("m1"); n != 0 {
					t.Fatalf("a changed AppModelName left %d cache rows for m1, want 0 (stale voices of the old model)", n)
				}
				if n := rowsOf("m2"); n != 1 {
					t.Fatalf("m1's rename touched m2's cache: %d rows, want 1", n)
				}

				// Rows written after the rename belong to the new model and
				// survive the next same-name update.
				if err := s.UpsertModelMappingCache(ctx, routing.ModelMappingCacheRow{
					MappingID: "m1", CacheType: "voices", Payload: `{"voices":["fresh"]}`, UpdatedAt: now.Add(3 * time.Minute),
				}); err != nil {
					t.Fatalf("write after rename: %v", err)
				}
				renamed.UpdatedAt = now.Add(4 * time.Minute)
				if err := w.write(ctx, s, renamed); err != nil {
					t.Fatalf("second same-name update: %v", err)
				}
				if n := rowsOf("m1"); n != 1 {
					t.Fatalf("a same-name update after the rename left %d cache rows for m1, want 1", n)
				}
			})
		})
	}
}

// TestRoutingStoreMappingFullRowAudioValidation proves memory, sqlite and
// postgres agree that the full-row mapping writers hold the audio columns to
// what UpdateMappingAudioMetrics could have written
// (routing.ValidateMappingAudioMetrics): CreateMapping and UpdateMapping
// refuse a row with an unknown concurrency limit, a ramp count without its
// limit, a negative ramp level, a rate that is negative or not a finite
// number, or a negative TTFA or load time, with an error that wraps
// routing.ErrAudioMetricsInvalid, and store nothing -- a refused create
// leaves no row, a refused update leaves the stored one as it was. Every
// shape the audio writer stores itself goes through both.
func TestRoutingStoreMappingFullRowAudioValidation(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 11, 4, 9, 0, 0, 0, time.UTC)
		if err := s.CreateAIServer(ctx, routing.AIServer{
			ID: "srv_row", Name: "Row", Domain: "row.example.test", Provider: routing.ProviderAudioCpp,
			Endpoint: "http://row.example.test:8080", Status: routing.ServerStatusActive,
			HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create server: %v", err)
		}
		if err := s.CreateApplication(ctx, routing.Application{
			ID: "app_row", ServerID: "srv_row", Type: routing.ProviderAudioCpp, Port: 8080, Scheme: "http",
			APIFlavors: []string{routing.APIFlavorOpenAIAudio}, Priority: 1, Weight: 1,
			TimeoutMS: 30000, AffinityTTLSeconds: 300, Status: routing.ServerStatusActive,
			HealthCheckMode: routing.HealthCheckModeAlwaysReachable, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create application: %v", err)
		}
		row := func(id string) routing.ModelMapping {
			return routing.ModelMapping{
				ID: id, ApplicationID: "app_row", GatewayModelName: "row-" + id, AppModelName: "up-" + id,
				Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now,
			}
		}
		good := row("m_good")
		good.AudioRateX, good.AudioTTFAMS = 2.5, 380
		good.AudioRealtimeConcurrency, good.AudioConcurrencyLimit = 3, routing.AudioLimitResources
		if err := s.CreateMapping(ctx, good); err != nil {
			t.Fatalf("CreateMapping (a valid audio row): %v", err)
		}
		zero := row("m_zero")
		zero.AudioConcurrencyLimit = routing.AudioLimitPerformance
		if err := s.CreateMapping(ctx, zero); err != nil {
			t.Fatalf("CreateMapping (a ramp that measured 0): %v", err)
		}

		bad := []struct {
			name   string
			mutate func(*routing.ModelMapping)
		}{
			{"an unknown limit", func(m *routing.ModelMapping) { m.AudioConcurrencyLimit = "throughput" }},
			{"a count without its limit", func(m *routing.ModelMapping) {
				m.AudioRealtimeConcurrency, m.AudioConcurrencyLimit = 2, ""
			}},
			{"a negative level", func(m *routing.ModelMapping) { m.AudioRealtimeConcurrency = -1 }},
			{"a negative rate", func(m *routing.ModelMapping) { m.AudioRateX = -1 }},
			{"a rate that is not a number", func(m *routing.ModelMapping) { m.AudioRateX = math.NaN() }},
			{"an infinite rate", func(m *routing.ModelMapping) { m.AudioRateX = math.Inf(1) }},
			{"a negative time to first audio", func(m *routing.ModelMapping) { m.AudioTTFAMS = -380 }},
			{"a negative load time", func(m *routing.ModelMapping) { m.LoadTimeMS = -1 }},
		}
		for i, tc := range bad {
			created := row(fmt.Sprintf("m_bad_%d", i))
			tc.mutate(&created)
			if err := s.CreateMapping(ctx, created); !errors.Is(err, routing.ErrAudioMetricsInvalid) {
				t.Fatalf("CreateMapping (%s) = %v, want it refused with routing.ErrAudioMetricsInvalid", tc.name, err)
			}
			if _, err := s.MappingByID(ctx, created.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("CreateMapping (%s): MappingByID err = %v, want ErrNotFound (nothing stored)", tc.name, err)
			}
			updated := good
			updated.UpdatedAt = now.Add(time.Minute)
			tc.mutate(&updated)
			if err := s.UpdateMapping(ctx, updated); !errors.Is(err, routing.ErrAudioMetricsInvalid) {
				t.Fatalf("UpdateMapping (%s) = %v, want it refused with routing.ErrAudioMetricsInvalid", tc.name, err)
			}
			stored, err := s.MappingByID(ctx, good.ID)
			if err != nil {
				t.Fatalf("MappingByID: %v", err)
			}
			if stored.AudioRateX != 2.5 || stored.AudioTTFAMS != 380 || stored.AudioRealtimeConcurrency != 3 ||
				stored.AudioConcurrencyLimit != routing.AudioLimitResources || !stored.UpdatedAt.Equal(now) {
				t.Fatalf("UpdateMapping (%s) changed the stored row: %+v", tc.name, stored)
			}
		}
	})
}

// --- Reasoning rows (model_mapping_reasoning, migration 125) ----------------

// seedReasoningMappings creates server + application + the named mappings
// through the routing.Store API, which both backends accept.
func seedReasoningMappings(t *testing.T, s routing.Store, now time.Time, ids ...string) {
	t.Helper()
	ctx := context.Background()
	if err := s.CreateAIServer(ctx, routing.AIServer{
		ID: "srv_r", Name: "R", Domain: "srv-r.local", Provider: routing.ProviderLlamaCPP,
		Endpoint: "http://srv-r.local:8080", Status: routing.ServerStatusActive,
		HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("create server: %v", err)
	}
	if err := s.CreateApplication(ctx, routing.Application{
		ID: "app_r", ServerID: "srv_r", Type: "llama_cpp", Port: 8080, Scheme: "http",
		APIFlavors: []string{routing.APIFlavorOpenAI}, Priority: 1, Weight: 1,
		TimeoutMS: 30000, AffinityTTLSeconds: 300, Status: routing.ServerStatusActive,
		HealthCheckMode: routing.HealthCheckModeAlwaysReachable, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("create application: %v", err)
	}
	for _, id := range ids {
		if err := s.CreateMapping(ctx, routing.ModelMapping{
			ID: id, ApplicationID: "app_r", GatewayModelName: id + "-model",
			AppModelName: id + "-up", Status: routing.ServerStatusActive,
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create mapping %s: %v", id, err)
		}
	}
}

func reasoningSetting(source string, at time.Time, def string, levels ...string) routing.ReasoningSetting {
	return routing.ReasoningSetting{Levels: levels, Default: def, Source: source, CheckedAt: at}
}

func mustReasoning(t *testing.T, s routing.Store, id string) (routing.ReasoningSetting, bool) {
	t.Helper()
	rs, ok, err := s.MappingReasoning(context.Background(), id)
	if err != nil {
		t.Fatalf("MappingReasoning(%s): %v", id, err)
	}
	return rs, ok
}

func TestReasoningUpsertAndRead(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
		seedReasoningMappings(t, s, now, "m1")

		if _, ok := mustReasoning(t, s, "m1"); ok {
			t.Fatal("a mapping without a row must report ok=false")
		}
		in := reasoningSetting(routing.CapabilitySourceLlamaCppProps, now, "low", "off", "low", "high")
		if err := s.UpsertMappingReasoning(ctx, "m1", in); err != nil {
			t.Fatalf("upsert: %v", err)
		}
		got, ok := mustReasoning(t, s, "m1")
		if !ok || !reflect.DeepEqual(got.Levels, in.Levels) || got.Default != "low" ||
			got.Source != in.Source || !got.CheckedAt.Equal(now) {
			t.Fatalf("read = %+v ok=%v, want %+v", got, ok, in)
		}
		// Same rank replaces in place.
		in2 := reasoningSetting(routing.CapabilitySourceLlamaCppProps, now.Add(time.Hour), "high", "low", "high")
		if err := s.UpsertMappingReasoning(ctx, "m1", in2); err != nil {
			t.Fatalf("re-upsert: %v", err)
		}
		got, _ = mustReasoning(t, s, "m1")
		if !reflect.DeepEqual(got.Levels, in2.Levels) || got.Default != "high" {
			t.Fatalf("re-upsert read = %+v", got)
		}
		// Explicit "no reasoning": a manual row with empty levels is a row.
		none := reasoningSetting(routing.CapabilitySourceManual, now, "")
		if err := s.UpsertMappingReasoning(ctx, "m1", none); err != nil {
			t.Fatalf("manual none: %v", err)
		}
		got, ok = mustReasoning(t, s, "m1")
		if !ok || got.Levels == nil || len(got.Levels) != 0 || got.Source != routing.CapabilitySourceManual {
			t.Fatalf("no-reasoning row = %+v ok=%v, want empty non-nil levels", got, ok)
		}
		// Levels without a default are a valid row: the default is optional.
		noDefault := reasoningSetting(routing.CapabilitySourceManual, now, "", "low", "high")
		if err := s.UpsertMappingReasoning(ctx, "m1", noDefault); err != nil {
			t.Fatalf("levels without a default: %v", err)
		}
		got, ok = mustReasoning(t, s, "m1")
		if !ok || !reflect.DeepEqual(got.Levels, noDefault.Levels) || got.Default != "" {
			t.Fatalf("levels without a default read = %+v ok=%v, want low/high and no default", got, ok)
		}
		// A source outside manual and llama_cpp_props is refused and writes nothing.
		bogus := reasoningSetting("vendor_probe", now, "", "low")
		if err := s.UpsertMappingReasoning(ctx, "m1", bogus); !errors.Is(err, routing.ErrReasoningSourceInvalid) {
			t.Fatalf("unknown source err = %v, want ErrReasoningSourceInvalid", err)
		}
		if got, _ = mustReasoning(t, s, "m1"); !reflect.DeepEqual(got.Levels, noDefault.Levels) {
			t.Fatalf("a refused source changed the row to %+v", got)
		}
		// An unknown mapping fails and leaves nothing behind.
		if err := s.UpsertMappingReasoning(ctx, "nope", in); err == nil {
			t.Fatal("upsert for an unknown mapping must fail")
		}
		if _, ok := mustReasoning(t, s, "nope"); ok {
			t.Fatal("a rejected write must not leave a row")
		}
	})
}

func TestReasoningProbeDoesNotOverwriteManual(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
		seedReasoningMappings(t, s, now, "m1")
		manual := reasoningSetting(routing.CapabilitySourceManual, now, "high", "low", "high")
		if err := s.UpsertMappingReasoning(ctx, "m1", manual); err != nil {
			t.Fatalf("manual: %v", err)
		}
		probe := reasoningSetting(routing.CapabilitySourceLlamaCppProps, now.Add(time.Hour), "medium", "off", "medium")
		if err := s.UpsertMappingReasoning(ctx, "m1", probe); err != nil {
			t.Fatalf("probe write must be a silent no-op, got %v", err)
		}
		got, _ := mustReasoning(t, s, "m1")
		if !reflect.DeepEqual(got.Levels, manual.Levels) || got.Source != routing.CapabilitySourceManual || got.Default != "high" {
			t.Fatalf("probe overwrote manual: %+v", got)
		}
	})
}

func TestReasoningManualOverwritesProbe(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
		seedReasoningMappings(t, s, now, "m1")
		if err := s.UpsertMappingReasoning(ctx, "m1", reasoningSetting(routing.CapabilitySourceLlamaCppProps, now, "medium", "off", "medium")); err != nil {
			t.Fatalf("probe: %v", err)
		}
		manual := reasoningSetting(routing.CapabilitySourceManual, now.Add(time.Hour), "low", "low", "high")
		if err := s.UpsertMappingReasoning(ctx, "m1", manual); err != nil {
			t.Fatalf("manual: %v", err)
		}
		got, _ := mustReasoning(t, s, "m1")
		if !reflect.DeepEqual(got.Levels, manual.Levels) || got.Source != routing.CapabilitySourceManual {
			t.Fatalf("manual did not overwrite probe: %+v", got)
		}
	})
}

func TestReasoningDeleteRestoresAuto(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
		seedReasoningMappings(t, s, now, "m1")
		if err := s.UpsertMappingReasoning(ctx, "m1", reasoningSetting(routing.CapabilitySourceManual, now, "low", "low", "high")); err != nil {
			t.Fatalf("manual: %v", err)
		}
		if err := s.DeleteMappingReasoning(ctx, "m1"); err != nil {
			t.Fatalf("delete: %v", err)
		}
		if _, ok := mustReasoning(t, s, "m1"); ok {
			t.Fatal("delete left the row behind")
		}
		// With the manual row gone a probe may write again.
		probe := reasoningSetting(routing.CapabilitySourceLlamaCppProps, now, "medium", "off", "medium")
		if err := s.UpsertMappingReasoning(ctx, "m1", probe); err != nil {
			t.Fatalf("probe after delete: %v", err)
		}
		if got, ok := mustReasoning(t, s, "m1"); !ok || got.Source != routing.CapabilitySourceLlamaCppProps {
			t.Fatalf("probe after delete = %+v ok=%v", got, ok)
		}
		// Deleting an absent row (or an unknown mapping) is a no-op.
		if err := s.DeleteMappingReasoning(ctx, "m1"); err != nil {
			t.Fatalf("delete present: %v", err)
		}
		if err := s.DeleteMappingReasoning(ctx, "m1"); err != nil {
			t.Fatalf("delete absent must be a no-op: %v", err)
		}
		if err := s.DeleteMappingReasoning(ctx, "nope"); err != nil {
			t.Fatalf("delete unknown must be a no-op: %v", err)
		}
	})
}

func TestReasoningCascadesOnMappingDelete(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
		seedReasoningMappings(t, s, now, "m1", "m2")
		for _, id := range []string{"m1", "m2"} {
			if err := s.UpsertMappingReasoning(ctx, id, reasoningSetting(routing.CapabilitySourceManual, now, "low", "low", "high")); err != nil {
				t.Fatalf("upsert %s: %v", id, err)
			}
		}
		if err := s.DeleteMapping(ctx, "m1"); err != nil {
			t.Fatalf("delete mapping: %v", err)
		}
		if _, ok := mustReasoning(t, s, "m1"); ok {
			t.Fatal("deleting a mapping must cascade its reasoning row")
		}
		if _, ok := mustReasoning(t, s, "m2"); !ok {
			t.Fatal("the cascade must not touch another mapping's row")
		}
	})
}

func TestReasoningBatchRead(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
		// More ids than one chunk (1000) so the chunk loop runs more than once.
		const n = 1100
		ids := make([]string, n)
		for i := range ids {
			ids[i] = fmt.Sprintf("bm%04d", i)
		}
		seedReasoningMappings(t, s, now, ids...)
		for _, i := range []int{0, 5, 999, 1000, 1099} {
			if err := s.UpsertMappingReasoning(ctx, ids[i], reasoningSetting(routing.CapabilitySourceManual, now, "high", "low", "high")); err != nil {
				t.Fatalf("upsert %s: %v", ids[i], err)
			}
		}
		// A repeated id must not change the result.
		query := append(append([]string{}, ids...), ids[0], "unknown-id")
		got, err := s.MappingReasoningForMappings(ctx, query)
		if err != nil {
			t.Fatalf("batch read: %v", err)
		}
		if len(got) != 5 {
			t.Fatalf("batch returned %d rows, want 5: keys %v", len(got), got)
		}
		for _, i := range []int{0, 5, 999, 1000, 1099} {
			rs, ok := got[ids[i]]
			if !ok || !reflect.DeepEqual(rs.Levels, []string{"low", "high"}) {
				t.Fatalf("%s = %+v ok=%v", ids[i], rs, ok)
			}
		}
		if _, ok := got[ids[1]]; ok {
			t.Fatal("a mapping without a row must contribute no key")
		}
	})
}

func TestReasoningRejectsInvalidSetting(t *testing.T) {
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
		seedReasoningMappings(t, s, now, "m1")
		src := routing.CapabilitySourceManual
		for name, bad := range map[string]routing.ReasoningSetting{
			"unknown level":      reasoningSetting(src, now, "low", "low", "bogus"),
			"out of order":       reasoningSetting(src, now, "low", "high", "low"),
			"duplicate":          reasoningSetting(src, now, "low", "low", "low"),
			"default missing":    reasoningSetting(src, now, "high", "low", "medium"),
			"off only":           reasoningSetting(src, now, "off", "off"),
			"empty with default": reasoningSetting(src, now, "low"),
		} {
			if err := s.UpsertMappingReasoning(ctx, "m1", bad); err == nil {
				t.Errorf("%s: upsert accepted %+v", name, bad)
			}
		}
		if _, ok := mustReasoning(t, s, "m1"); ok {
			t.Fatal("a rejected setting must not leave a row")
		}
	})
}
