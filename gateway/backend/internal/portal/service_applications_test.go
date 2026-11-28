// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func createTestServer(t *testing.T, svc *Service, name, domain string) ServerDTO {
	t.Helper()
	dto, err := svc.CreateServer(context.Background(), adminToken(), CreateServerRequest{
		Name: name, Domain: domain, OwnerIDs: []string{"usr_owner"},
		AdminGroupIDs: []string{testAdminGroupID},
	})
	if err != nil {
		t.Fatalf("CreateServer: %v", err)
	}
	return dto
}

func TestCreateApplicationAdminOrOwnerHappyPath(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")

	dto, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type:                         routing.ProviderVLLM,
		Port:                         8000,
		Scheme:                       "https",
		AdmissionQueueTimeoutSeconds: 45,
	})
	if err != nil {
		t.Fatalf("CreateApplication (owner): %v", err)
	}
	if dto.ID == "" || dto.ServerID != server.ID || dto.Type != routing.ProviderVLLM {
		t.Fatalf("dto = %#v", dto)
	}
	if dto.Port != 8000 || dto.Scheme != "https" {
		t.Fatalf("port/scheme = %d/%s", dto.Port, dto.Scheme)
	}
	if dto.Endpoint != "https://s.example.test:8000" {
		t.Fatalf("endpoint = %q, want derived endpoint", dto.Endpoint)
	}
	if len(dto.APIFlavors) != 2 {
		t.Fatalf("api flavors default = %#v, want openai + anthropic", dto.APIFlavors)
	}
	if dto.Status != routing.ServerStatusActive {
		t.Fatalf("status default = %q", dto.Status)
	}
	if dto.TimeoutMS != 30000 || dto.AffinityTTLSeconds != 1800 {
		t.Fatalf("tuning defaults = timeout=%d affinity=%d", dto.TimeoutMS, dto.AffinityTTLSeconds)
	}
	if dto.AdmissionQueueTimeoutSeconds != 45 {
		t.Fatalf("admission_queue_timeout_seconds = %d, want 45", dto.AdmissionQueueTimeoutSeconds)
	}
	if dto.Priority != 0 || dto.Weight != 0 {
		t.Fatalf("priority/weight defaults = %d/%d", dto.Priority, dto.Weight)
	}
	if dto.CreatedAt.IsZero() {
		t.Fatalf("created_at not set")
	}

	// admin can also create under someone else's server
	if _, err := svc.CreateApplication(context.Background(), systemAdminToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderOllama, Port: 8001, Scheme: "http",
	}); err != nil {
		t.Fatalf("CreateApplication (admin): %v", err)
	}
}

func TestCreateApplicationHealthFieldsDefaultsAndPersist(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")

	// Defaults: no health fields provided → always_reachable false, path "/v1/health".
	dflt, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 8000, Scheme: "https",
	})
	if err != nil {
		t.Fatalf("CreateApplication (defaults): %v", err)
	}
	if dflt.AlwaysReachable {
		t.Fatalf("always_reachable default = true, want false")
	}
	if dflt.HealthCheckPath != "/v1/health" {
		t.Fatalf("health_check_path default = %q, want /v1/health", dflt.HealthCheckPath)
	}

	// Explicit values persist through the DTO and a reload.
	dto, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 8001, Scheme: "https",
		AlwaysReachable: true, HealthCheckPath: "/healthz",
	})
	if err != nil {
		t.Fatalf("CreateApplication (explicit): %v", err)
	}
	if !dto.AlwaysReachable || dto.HealthCheckPath != "/healthz" {
		t.Fatalf("health fields not persisted: %#v", dto)
	}
	got, err := svc.GetApplication(context.Background(), ownerToken(), dto.ID)
	if err != nil {
		t.Fatalf("GetApplication: %v", err)
	}
	if !got.AlwaysReachable || got.HealthCheckPath != "/healthz" {
		t.Fatalf("reloaded health fields = %#v", got)
	}
}

func TestCreateApplicationRejectsInvalidHealthPath(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")
	if _, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 8000, Scheme: "https", HealthCheckPath: "healthz",
	}); !errors.Is(err, ErrApplicationHealthPathInvalid) {
		t.Fatalf("err = %v, want ErrApplicationHealthPathInvalid", err)
	}
}

func TestUpdateApplicationHealthFields(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")
	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 8000, Scheme: "https",
	})
	if err != nil {
		t.Fatalf("create app: %v", err)
	}

	always := true
	path := "/ready"
	updated, err := svc.UpdateApplication(context.Background(), ownerToken(), app.ID, UpdateApplicationRequest{
		AlwaysReachable: &always, HealthCheckPath: &path,
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if !updated.AlwaysReachable || updated.HealthCheckPath != "/ready" {
		t.Fatalf("updated health fields = %#v", updated)
	}

	// An empty health path on update normalizes back to the default.
	empty := ""
	renorm, err := svc.UpdateApplication(context.Background(), ownerToken(), app.ID, UpdateApplicationRequest{
		HealthCheckPath: &empty,
	})
	if err != nil {
		t.Fatalf("update empty path: %v", err)
	}
	if renorm.HealthCheckPath != "/v1/health" {
		t.Fatalf("empty path did not normalize to default: %q", renorm.HealthCheckPath)
	}
	if !renorm.AlwaysReachable {
		t.Fatalf("always_reachable should be preserved across partial update: %#v", renorm)
	}

	// An invalid path on update is rejected and mutates nothing.
	bad := "nope"
	if _, err := svc.UpdateApplication(context.Background(), ownerToken(), app.ID, UpdateApplicationRequest{
		HealthCheckPath: &bad,
	}); !errors.Is(err, ErrApplicationHealthPathInvalid) {
		t.Fatalf("bad path update err = %v, want ErrApplicationHealthPathInvalid", err)
	}
	after, err := svc.GetApplication(context.Background(), ownerToken(), app.ID)
	if err != nil {
		t.Fatalf("GetApplication after rejected update: %v", err)
	}
	if after.HealthCheckPath != "/v1/health" {
		t.Fatalf("rejected update mutated health path: %q", after.HealthCheckPath)
	}
}

func TestApplicationHealthCheckModeCreateUpdateAndValidation(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")

	// No mode + no always_reachable defaults to health_path on the wire.
	dflt, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 8000, Scheme: "https",
	})
	if err != nil {
		t.Fatalf("create default: %v", err)
	}
	if dflt.HealthCheckMode != routing.HealthCheckModeHealthPath {
		t.Fatalf("default health_check_mode = %q, want health_path", dflt.HealthCheckMode)
	}

	// Explicit model_sync persists and does NOT set always_reachable.
	ms, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 8001, Scheme: "https", HealthCheckMode: routing.HealthCheckModeModelSync,
	})
	if err != nil {
		t.Fatalf("create model_sync: %v", err)
	}
	if ms.HealthCheckMode != routing.HealthCheckModeModelSync || ms.AlwaysReachable {
		t.Fatalf("model_sync dto = %#v, want mode=model_sync always_reachable=false", ms)
	}
	got, err := svc.GetApplication(context.Background(), ownerToken(), ms.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got.HealthCheckMode != routing.HealthCheckModeModelSync {
		t.Fatalf("reloaded mode = %q, want model_sync", got.HealthCheckMode)
	}

	// An invalid mode on create is rejected.
	if _, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 8002, Scheme: "https", HealthCheckMode: "bogus",
	}); !errors.Is(err, ErrApplicationHealthModeInvalid) {
		t.Fatalf("create invalid mode err = %v, want ErrApplicationHealthModeInvalid", err)
	}

	// Switching an app to always_reachable via the mode keeps always_reachable
	// coherent; a subsequent invalid mode update changes nothing.
	always := routing.HealthCheckModeAlwaysReachable
	upd, err := svc.UpdateApplication(context.Background(), ownerToken(), ms.ID, UpdateApplicationRequest{
		HealthCheckMode: &always,
	})
	if err != nil {
		t.Fatalf("update to always: %v", err)
	}
	if upd.HealthCheckMode != routing.HealthCheckModeAlwaysReachable || !upd.AlwaysReachable {
		t.Fatalf("updated dto = %#v, want mode=always_reachable always_reachable=true", upd)
	}
	bogus := "nope"
	if _, err := svc.UpdateApplication(context.Background(), ownerToken(), ms.ID, UpdateApplicationRequest{
		HealthCheckMode: &bogus,
	}); !errors.Is(err, ErrApplicationHealthModeInvalid) {
		t.Fatalf("update invalid mode err = %v, want ErrApplicationHealthModeInvalid", err)
	}
	after, err := svc.GetApplication(context.Background(), ownerToken(), ms.ID)
	if err != nil {
		t.Fatalf("reload after rejected: %v", err)
	}
	if after.HealthCheckMode != routing.HealthCheckModeAlwaysReachable {
		t.Fatalf("rejected update mutated mode: %q", after.HealthCheckMode)
	}
}

func TestApplicationHealthCheckIntervalCreateUpdateAndValidation(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")

	// Omitting the interval defaults to 0 (Default: follow the system-wide setting).
	dflt, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 8000, Scheme: "https",
	})
	if err != nil {
		t.Fatalf("create default: %v", err)
	}
	if dflt.HealthCheckIntervalSeconds != 0 {
		t.Fatalf("default health_check_interval_seconds = %d, want 0", dflt.HealthCheckIntervalSeconds)
	}

	// A custom value in range persists through the DTO and a reload.
	custom, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 8001, Scheme: "https", HealthCheckIntervalSeconds: 45,
	})
	if err != nil {
		t.Fatalf("create custom: %v", err)
	}
	if custom.HealthCheckIntervalSeconds != 45 {
		t.Fatalf("custom health_check_interval_seconds = %d, want 45", custom.HealthCheckIntervalSeconds)
	}
	got, err := svc.GetApplication(context.Background(), ownerToken(), custom.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got.HealthCheckIntervalSeconds != 45 {
		t.Fatalf("reloaded health_check_interval_seconds = %d, want 45", got.HealthCheckIntervalSeconds)
	}

	// Boundary values (min and max) are accepted on create.
	port := 8100
	for _, seconds := range []int{MinHealthCheckIntervalSeconds, MaxHealthCheckIntervalSeconds} {
		port++
		dto, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
			Type: routing.ProviderVLLM, Port: port, Scheme: "https", HealthCheckIntervalSeconds: seconds,
		})
		if err != nil {
			t.Fatalf("create boundary %d: %v", seconds, err)
		}
		if dto.HealthCheckIntervalSeconds != seconds {
			t.Fatalf("boundary %d persisted = %d", seconds, dto.HealthCheckIntervalSeconds)
		}
	}

	// Out-of-range values are rejected on create.
	for _, seconds := range []int{MinHealthCheckIntervalSeconds - 1, MaxHealthCheckIntervalSeconds + 1, -1} {
		if _, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
			Type: routing.ProviderVLLM, Port: 8200, Scheme: "https", HealthCheckIntervalSeconds: seconds,
		}); !errors.Is(err, ErrApplicationHealthIntervalInvalid) {
			t.Fatalf("create interval=%d err = %v, want ErrApplicationHealthIntervalInvalid", seconds, err)
		}
	}

	// Update accepts 0 and in-range values.
	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 8300, Scheme: "https", HealthCheckIntervalSeconds: 45,
	})
	if err != nil {
		t.Fatalf("create for update: %v", err)
	}
	for _, seconds := range []int{0, MinHealthCheckIntervalSeconds, MaxHealthCheckIntervalSeconds, 60} {
		s := seconds
		upd, err := svc.UpdateApplication(context.Background(), ownerToken(), app.ID, UpdateApplicationRequest{
			HealthCheckIntervalSeconds: &s,
		})
		if err != nil {
			t.Fatalf("update interval=%d: %v", seconds, err)
		}
		if upd.HealthCheckIntervalSeconds != seconds {
			t.Fatalf("updated interval = %d, want %d", upd.HealthCheckIntervalSeconds, seconds)
		}
	}

	// Update rejects out-of-range values and mutates nothing.
	set60 := 60
	if _, err := svc.UpdateApplication(context.Background(), ownerToken(), app.ID, UpdateApplicationRequest{HealthCheckIntervalSeconds: &set60}); err != nil {
		t.Fatalf("set known interval: %v", err)
	}
	for _, seconds := range []int{MinHealthCheckIntervalSeconds - 1, MaxHealthCheckIntervalSeconds + 1, -1} {
		s := seconds
		if _, err := svc.UpdateApplication(context.Background(), ownerToken(), app.ID, UpdateApplicationRequest{HealthCheckIntervalSeconds: &s}); !errors.Is(err, ErrApplicationHealthIntervalInvalid) {
			t.Fatalf("update interval=%d err = %v, want ErrApplicationHealthIntervalInvalid", seconds, err)
		}
	}
	after, err := svc.GetApplication(context.Background(), ownerToken(), app.ID)
	if err != nil {
		t.Fatalf("reload after rejected update: %v", err)
	}
	if after.HealthCheckIntervalSeconds != 60 {
		t.Fatalf("rejected update mutated interval: %d, want 60", after.HealthCheckIntervalSeconds)
	}
}

func TestApplicationBenchmarkModesCreatePatchAndValidation(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")

	// Omitting the fields defaults to the zero "feature off" values.
	dflt, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 8000, Scheme: "https",
	})
	if err != nil {
		t.Fatalf("create default: %v", err)
	}
	if dflt.BenchmarkScheduleEnabled || dflt.BenchmarkScheduleIntervalSeconds != 0 || dflt.OpportunisticMetricsEnabled {
		t.Fatalf("default benchmark modes = %v/%d/%v, want false/0/false",
			dflt.BenchmarkScheduleEnabled, dflt.BenchmarkScheduleIntervalSeconds, dflt.OpportunisticMetricsEnabled)
	}

	// Explicit values persist through the DTO and a reload.
	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 8001, Scheme: "https",
		BenchmarkScheduleEnabled: true, BenchmarkScheduleIntervalSeconds: 3600, OpportunisticMetricsEnabled: true,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if !app.BenchmarkScheduleEnabled || app.BenchmarkScheduleIntervalSeconds != 3600 || !app.OpportunisticMetricsEnabled {
		t.Fatalf("created benchmark modes = %v/%d/%v, want true/3600/true",
			app.BenchmarkScheduleEnabled, app.BenchmarkScheduleIntervalSeconds, app.OpportunisticMetricsEnabled)
	}
	got, err := svc.GetApplication(context.Background(), ownerToken(), app.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if !got.BenchmarkScheduleEnabled || got.BenchmarkScheduleIntervalSeconds != 3600 || !got.OpportunisticMetricsEnabled {
		t.Fatalf("reloaded benchmark modes = %v/%d/%v", got.BenchmarkScheduleEnabled, got.BenchmarkScheduleIntervalSeconds, got.OpportunisticMetricsEnabled)
	}

	// A partial PATCH updating only the benchmark fields flips them and leaves
	// the rest untouched.
	enabled := false
	interval := 900
	opp := false
	upd, err := svc.UpdateApplication(context.Background(), ownerToken(), app.ID, UpdateApplicationRequest{
		BenchmarkScheduleEnabled:         &enabled,
		BenchmarkScheduleIntervalSeconds: &interval,
		OpportunisticMetricsEnabled:      &opp,
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if upd.BenchmarkScheduleEnabled || upd.BenchmarkScheduleIntervalSeconds != 900 || upd.OpportunisticMetricsEnabled {
		t.Fatalf("updated benchmark modes = %v/%d/%v, want false/900/false",
			upd.BenchmarkScheduleEnabled, upd.BenchmarkScheduleIntervalSeconds, upd.OpportunisticMetricsEnabled)
	}
	if upd.Port != 8001 {
		t.Fatalf("partial PATCH mutated port: %d, want 8001", upd.Port)
	}

	// A negative interval is rejected on create and on update, mutating nothing.
	if _, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 8002, Scheme: "https", BenchmarkScheduleIntervalSeconds: -1,
	}); !errors.Is(err, ErrApplicationBenchmarkIntervalInvalid) {
		t.Fatalf("create interval=-1 err = %v, want ErrApplicationBenchmarkIntervalInvalid", err)
	}
	neg := -1
	if _, err := svc.UpdateApplication(context.Background(), ownerToken(), app.ID, UpdateApplicationRequest{
		BenchmarkScheduleIntervalSeconds: &neg,
	}); !errors.Is(err, ErrApplicationBenchmarkIntervalInvalid) {
		t.Fatalf("update interval=-1 err = %v, want ErrApplicationBenchmarkIntervalInvalid", err)
	}
	after, err := svc.GetApplication(context.Background(), ownerToken(), app.ID)
	if err != nil {
		t.Fatalf("reload after rejected update: %v", err)
	}
	if after.BenchmarkScheduleIntervalSeconds != 900 {
		t.Fatalf("rejected update mutated interval: %d, want 900", after.BenchmarkScheduleIntervalSeconds)
	}
}

func TestCreateApplicationNonOwnerNonAdminForbidden(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")

	if _, err := svc.CreateApplication(context.Background(), otherToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 8000, Scheme: "https",
	}); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("non-owner create err = %v, want ErrServerNotFound", err)
	}
}

func TestCreateApplicationValidation(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)

	base := func() CreateApplicationRequest {
		return CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"}
	}

	cases := []struct {
		name    string
		mutate  func(req CreateApplicationRequest) CreateApplicationRequest
		wantErr error
	}{
		{
			name:    "bad type",
			mutate:  func(req CreateApplicationRequest) CreateApplicationRequest { req.Type = "bogus"; return req },
			wantErr: ErrApplicationTypeInvalid,
		},
		{
			name:    "bad scheme",
			mutate:  func(req CreateApplicationRequest) CreateApplicationRequest { req.Scheme = "ftp"; return req },
			wantErr: ErrApplicationSchemeInvalid,
		},
		{
			name:    "port zero",
			mutate:  func(req CreateApplicationRequest) CreateApplicationRequest { req.Port = 0; return req },
			wantErr: ErrApplicationPortInvalid,
		},
		{
			name:    "port too large",
			mutate:  func(req CreateApplicationRequest) CreateApplicationRequest { req.Port = 65536; return req },
			wantErr: ErrApplicationPortInvalid,
		},
		{
			name: "bad flavor",
			mutate: func(req CreateApplicationRequest) CreateApplicationRequest {
				req.APIFlavors = []string{"openai", "bogus"}
				return req
			},
			wantErr: ErrApplicationFlavorInvalid,
		},
		{
			name:    "bad status",
			mutate:  func(req CreateApplicationRequest) CreateApplicationRequest { req.Status = "bogus"; return req },
			wantErr: ErrApplicationStatusInvalid,
		},
		{
			name: "bad responses_mode",
			mutate: func(req CreateApplicationRequest) CreateApplicationRequest {
				req.ResponsesMode = "bogus"
				return req
			},
			wantErr: ErrApplicationEndpointModeInvalid,
		},
		{
			name: "bad messages_mode",
			mutate: func(req CreateApplicationRequest) CreateApplicationRequest {
				req.MessagesMode = "sideways"
				return req
			},
			wantErr: ErrApplicationEndpointModeInvalid,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, _ := newServerTestService(t, now)
			server := createTestServer(t, svc, "S", "s.example.test")
			if _, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, tc.mutate(base())); !errors.Is(err, tc.wantErr) {
				t.Fatalf("CreateApplication error = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

// TestApplicationDTOCarriesEndpointModes pins that ApplicationDTO emits the
// per-endpoint responses_mode/messages_mode strings (replacing the retired
// native_responses/native_messages bools).
func TestApplicationDTOCarriesEndpointModes(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")

	dto, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 8000, Scheme: "https",
		ResponsesMode: string(routing.EndpointModeTranslate),
		MessagesMode:  string(routing.EndpointModeDisabled),
	})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}
	if dto.ResponsesMode != string(routing.EndpointModeTranslate) {
		t.Fatalf("responses_mode = %q, want translate", dto.ResponsesMode)
	}
	if dto.MessagesMode != string(routing.EndpointModeDisabled) {
		t.Fatalf("messages_mode = %q, want disabled", dto.MessagesMode)
	}
}

// TestCreateApplicationEndpointModeDefaultsToPassthrough pins the create-path
// default (spec §6): every supported upstream now serves both native
// endpoints, so an absent responses_mode/messages_mode defaults to
// passthrough rather than Go's bool zero value.
func TestCreateApplicationEndpointModeDefaultsToPassthrough(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")
	dto, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 8000, Scheme: "https",
		// ResponsesMode / MessagesMode absent
	})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}
	if dto.ResponsesMode != string(routing.EndpointModePassthrough) ||
		dto.MessagesMode != string(routing.EndpointModePassthrough) {
		t.Fatalf("defaults = %q/%q, want passthrough/passthrough", dto.ResponsesMode, dto.MessagesMode)
	}
}

// TestUpdateApplicationEndpointModes pins the update-path keep-if-nil /
// validate-before-mutate discipline for responses_mode/messages_mode: nil
// leaves the stored value untouched, a valid pointer sets it, and a non-nil
// unknown value (including explicit "") is rejected without mutating anything.
func TestUpdateApplicationEndpointModes(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	ctx := context.Background()
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")
	app, err := svc.CreateApplication(ctx, ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 8000, Scheme: "https",
	}) // both default passthrough
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}

	// keep-if-nil: update an unrelated field, modes untouched.
	got, err := svc.UpdateApplication(ctx, ownerToken(), app.ID, UpdateApplicationRequest{
		Weight: intPtr(3),
	})
	if err != nil {
		t.Fatalf("UpdateApplication(weight): %v", err)
	}
	if got.ResponsesMode != string(routing.EndpointModePassthrough) {
		t.Fatalf("keep-if-nil failed: responses_mode = %q", got.ResponsesMode)
	}

	// explicit set.
	disabled := string(routing.EndpointModeDisabled)
	got, err = svc.UpdateApplication(ctx, ownerToken(), app.ID, UpdateApplicationRequest{
		ResponsesMode: &disabled,
	})
	if err != nil {
		t.Fatalf("UpdateApplication(responses_mode): %v", err)
	}
	if got.ResponsesMode != disabled || got.MessagesMode != string(routing.EndpointModePassthrough) {
		t.Fatalf("set failed: %q / %q", got.ResponsesMode, got.MessagesMode)
	}

	// non-nil unknown (incl. explicit "") rejected.
	bad := "bogus"
	if _, err := svc.UpdateApplication(ctx, ownerToken(), app.ID, UpdateApplicationRequest{
		MessagesMode: &bad,
	}); !errors.Is(err, ErrApplicationEndpointModeInvalid) {
		t.Fatalf("bad update err = %v, want ErrApplicationEndpointModeInvalid", err)
	}
}

func TestCreateApplicationAllowsLlamaSwapTypeAndAcceptsAllValidTypes(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")

	port := 9000
	for _, typ := range []string{routing.ProviderOllama, routing.ProviderVLLM, routing.ProviderLlamaCPP, routing.ProviderLlamaSwap, routing.ProviderLiteLLM, routing.ProviderServerAgent, routing.ProviderStableDiffusionCpp, routing.ProviderAudioCpp, routing.ProviderVllmSR, routing.ProviderStrata} {
		port++
		if _, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
			Type: typ, Port: port, Scheme: "http",
		}); err != nil {
			t.Fatalf("CreateApplication type=%s: %v", typ, err)
		}
	}
}

// TestCreateApplicationStrataKeepsStockDefaults pins the strata application
// type: it is creatable, and like llama_cpp it keeps the stock 30 s timeout and
// passthrough on both coding-agent endpoints.
func TestCreateApplicationStrataKeepsStockDefaults(t *testing.T) {
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")

	dto, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: " strata ", Port: 8080, Scheme: "http",
	})
	if err != nil {
		t.Fatalf("CreateApplication strata: %v", err)
	}
	if dto.Type != routing.ProviderStrata {
		t.Fatalf("Type = %q, want %q", dto.Type, routing.ProviderStrata)
	}
	if dto.TimeoutMS != 30000 {
		t.Fatalf("TimeoutMS = %d, want 30000", dto.TimeoutMS)
	}
	if dto.ResponsesMode != string(routing.EndpointModePassthrough) || dto.MessagesMode != string(routing.EndpointModePassthrough) {
		t.Fatalf("modes = %q/%q, want passthrough/passthrough", dto.ResponsesMode, dto.MessagesMode)
	}
}

func TestNormalizeApplicationTypeLiteLLM(t *testing.T) {
	got, err := normalizeApplicationType("litellm")
	if err != nil {
		t.Fatalf("normalizeApplicationType(litellm) err: %v", err)
	}
	if got != routing.ProviderLiteLLM {
		t.Fatalf("normalizeApplicationType(litellm) = %q, want %q", got, routing.ProviderLiteLLM)
	}
}

// TestNormalizeApplicationTypeServerAgent pins that "server_agent" is a
// creatable application type (Task 10 -- the agent-runtime-manager feature
// is built entirely around applications of this type, so the portal's own
// create/update path must accept it like any other provider type).
func TestNormalizeApplicationTypeServerAgent(t *testing.T) {
	got, err := normalizeApplicationType("server_agent")
	if err != nil {
		t.Fatalf("normalizeApplicationType(server_agent) err: %v", err)
	}
	if got != routing.ProviderServerAgent {
		t.Fatalf("normalizeApplicationType(server_agent) = %q, want %q", got, routing.ProviderServerAgent)
	}
}

// TestCreateApplicationServerAgentDefaultTimeoutIsColdStartAware pins the
// cold-load-aware default: an agent-managed runtime's very first request for
// a cold model waits for that model process to start and load, which for a
// large model can take minutes, so a server_agent application defaults to a
// 600000ms (10 minute) TimeoutMS instead of the stock 30000ms -- otherwise
// every cold start would reproducibly fail with 502 provider.timeout.
func TestCreateApplicationServerAgentDefaultTimeoutIsColdStartAware(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")

	dto, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderServerAgent, Port: 9000, Scheme: "http",
	})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}
	if dto.TimeoutMS != 600000 {
		t.Fatalf("TimeoutMS = %d, want 600000", dto.TimeoutMS)
	}

	// An explicit non-zero TimeoutMS is never overridden, for server_agent or
	// any other type. This second server_agent application needs its OWN
	// server: at most one server_agent application per AI server is allowed
	// (ErrServerAgentApplicationExists), and that invariant is not what this
	// test is about.
	second := createTestServer(t, svc, "S2", "s2.example.test")
	explicit, err := svc.CreateApplication(context.Background(), ownerToken(), second.ID, CreateApplicationRequest{
		Type: routing.ProviderServerAgent, Port: 9001, Scheme: "http", TimeoutMS: 12345,
	})
	if err != nil {
		t.Fatalf("CreateApplication (explicit timeout): %v", err)
	}
	if explicit.TimeoutMS != 12345 {
		t.Fatalf("TimeoutMS = %d, want 12345 (explicit value preserved)", explicit.TimeoutMS)
	}

	// Other types are unaffected by the server_agent default -- still 30000.
	other, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 9002, Scheme: "http",
	})
	if err != nil {
		t.Fatalf("CreateApplication (vllm): %v", err)
	}
	if other.TimeoutMS != 30000 {
		t.Fatalf("TimeoutMS = %d, want 30000 for a non-server_agent type", other.TimeoutMS)
	}
}

// TestUpdateApplicationServerAgentTimeoutZeroReappliesServerAgentDefault pins
// the second call site normalizeApplicationTimeoutMS has: PATCHing
// timeout_ms back to 0 on an existing server_agent application must
// re-apply 600000, not the generic 30000 default -- a regression here would
// silently shrink a cold-start-tolerant timeout back to one that fails
// every cold load.
func TestUpdateApplicationServerAgentTimeoutZeroReappliesServerAgentDefault(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")

	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderServerAgent, Port: 9000, Scheme: "http", TimeoutMS: 45000,
	})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}
	if app.TimeoutMS != 45000 {
		t.Fatalf("precondition: TimeoutMS = %d, want 45000", app.TimeoutMS)
	}

	zero := 0
	updated, err := svc.UpdateApplication(context.Background(), ownerToken(), app.ID, UpdateApplicationRequest{TimeoutMS: &zero})
	if err != nil {
		t.Fatalf("UpdateApplication: %v", err)
	}
	if updated.TimeoutMS != 600000 {
		t.Fatalf("TimeoutMS after timeout_ms:0 update = %d, want 600000", updated.TimeoutMS)
	}
}

// TestUpdateApplicationTimeoutZeroUsesTheApplicationsOwnTypeAfterATypeChange
// pins that when a single PATCH both retypes an application to
// server_agent AND resets timeout_ms to 0, the default applied is the NEW
// type's default (600000), not the type the application had before the
// update -- the update call site must pass the application's OWN
// (post-mutation) type, not a stale one.
func TestUpdateApplicationTimeoutZeroUsesTheApplicationsOwnTypeAfterATypeChange(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")

	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 9000, Scheme: "https",
	})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}
	if app.TimeoutMS != 30000 {
		t.Fatalf("precondition: TimeoutMS = %d, want 30000", app.TimeoutMS)
	}

	newType := routing.ProviderServerAgent
	zero := 0
	updated, err := svc.UpdateApplication(context.Background(), ownerToken(), app.ID, UpdateApplicationRequest{Type: &newType, TimeoutMS: &zero})
	if err != nil {
		t.Fatalf("UpdateApplication: %v", err)
	}
	if updated.Type != routing.ProviderServerAgent {
		t.Fatalf("Type = %q, want server_agent", updated.Type)
	}
	if updated.TimeoutMS != 600000 {
		t.Fatalf("TimeoutMS after retype+timeout_ms:0 = %d, want 600000 (the new type's default)", updated.TimeoutMS)
	}
}

func TestNormalizeLoadedModelsFormatLiteLLM(t *testing.T) {
	if got := normalizeLoadedModelsFormat("litellm"); got != "litellm" {
		t.Fatalf("normalizeLoadedModelsFormat(litellm) = %q, want litellm", got)
	}
	// existing formats unchanged; an unknown one still degrades to auto.
	for in, want := range map[string]string{"openai": "openai", "llama_swap": "llama_swap", "llama_cpp": "llama_cpp", "auto": "auto", "": "", "bogus": "auto"} {
		if got := normalizeLoadedModelsFormat(in); got != want {
			t.Fatalf("normalizeLoadedModelsFormat(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCreateApplicationDuplicatePortConflicts(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")

	if _, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 8000, Scheme: "https",
	}); err != nil {
		t.Fatalf("first create: %v", err)
	}
	if _, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderOllama, Port: 8000, Scheme: "http",
	}); !errors.Is(err, ErrApplicationConflict) {
		t.Fatalf("duplicate port err = %v, want ErrApplicationConflict", err)
	}
}

// TestApplicationProxyListenPortRoundTrip covers the P4 gateway-assigned TLS
// proxy-listen port end to end: 0 (auto) is the default and is allowed;
// create/update persist + round-trip an explicit value through the DTO;
// updating leaves it unchanged when the request omits it; validation rejects
// an out-of-range value and a duplicate within the same server (0 never
// conflicts with itself across multiple applications).
func TestApplicationProxyListenPortRoundTrip(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")

	// Default (omitted) is 0 = auto, and multiple apps may share it.
	appA, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 8000, Scheme: "https",
	})
	if err != nil {
		t.Fatalf("create appA: %v", err)
	}
	if appA.ProxyListenPort != 0 {
		t.Fatalf("appA.ProxyListenPort = %d, want 0 (default/auto)", appA.ProxyListenPort)
	}
	appB, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderOllama, Port: 8001, Scheme: "http",
	})
	if err != nil {
		t.Fatalf("create appB (second 0/auto app on the same server): %v", err)
	}
	if appB.ProxyListenPort != 0 {
		t.Fatalf("appB.ProxyListenPort = %d, want 0", appB.ProxyListenPort)
	}

	// Create with an explicit ProxyListenPort persists + round-trips via the DTO.
	appC, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 8002, Scheme: "https", ProxyListenPort: 8600,
	})
	if err != nil {
		t.Fatalf("create appC with explicit ProxyListenPort: %v", err)
	}
	if appC.ProxyListenPort != 8600 {
		t.Fatalf("appC.ProxyListenPort = %d, want 8600", appC.ProxyListenPort)
	}
	reloaded, err := svc.GetApplication(context.Background(), ownerToken(), appC.ID)
	if err != nil {
		t.Fatalf("GetApplication appC: %v", err)
	}
	if reloaded.ProxyListenPort != 8600 {
		t.Fatalf("reloaded appC.ProxyListenPort = %d, want 8600 (persisted)", reloaded.ProxyListenPort)
	}

	// A duplicate ProxyListenPort within the same server is rejected on create.
	if _, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderOllama, Port: 8003, Scheme: "http", ProxyListenPort: 8600,
	}); !errors.Is(err, ErrApplicationProxyListenPortConflict) {
		t.Fatalf("duplicate ProxyListenPort create err = %v, want ErrApplicationProxyListenPortConflict", err)
	}

	// Out-of-range values are rejected (0 stays valid/auto).
	for _, bad := range []int{-1, 65536} {
		req := CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8004, Scheme: "https", ProxyListenPort: bad}
		if _, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, req); !errors.Is(err, ErrApplicationProxyListenPortInvalid) {
			t.Fatalf("ProxyListenPort=%d create err = %v, want ErrApplicationProxyListenPortInvalid", bad, err)
		}
	}

	// Update: omitting the field leaves it unchanged.
	if _, err := svc.UpdateApplication(context.Background(), ownerToken(), appC.ID, UpdateApplicationRequest{
		Priority: intPtr(1),
	}); err != nil {
		t.Fatalf("update appC (unrelated field): %v", err)
	}
	unchanged, err := svc.GetApplication(context.Background(), ownerToken(), appC.ID)
	if err != nil {
		t.Fatalf("GetApplication appC after unrelated update: %v", err)
	}
	if unchanged.ProxyListenPort != 8600 {
		t.Fatalf("appC.ProxyListenPort after unrelated update = %d, want unchanged 8600", unchanged.ProxyListenPort)
	}

	// Update can change it to a new valid, non-conflicting value, and round-trips.
	newPort := 8601
	updated, err := svc.UpdateApplication(context.Background(), ownerToken(), appC.ID, UpdateApplicationRequest{ProxyListenPort: &newPort})
	if err != nil {
		t.Fatalf("update appC ProxyListenPort: %v", err)
	}
	if updated.ProxyListenPort != 8601 {
		t.Fatalf("updated appC.ProxyListenPort = %d, want 8601", updated.ProxyListenPort)
	}

	// Re-applying an application's OWN current ProxyListenPort on update is not
	// a self-conflict (the exclude-self behavior mirrors the real Port check).
	ownPort := 8601
	if _, err := svc.UpdateApplication(context.Background(), ownerToken(), appC.ID, UpdateApplicationRequest{ProxyListenPort: &ownPort}); err != nil {
		t.Fatalf("update appC to its own current port must be a no-op, not a conflict: %v", err)
	}

	// Update rejects a duplicate against ANOTHER application's ProxyListenPort
	// on the same server.
	if _, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderOllama, Port: 8005, Scheme: "http", ProxyListenPort: 8700,
	}); err != nil {
		t.Fatalf("create appD: %v", err)
	}
	otherAppsPort := 8700
	if _, err := svc.UpdateApplication(context.Background(), ownerToken(), appC.ID, UpdateApplicationRequest{ProxyListenPort: &otherAppsPort}); !errors.Is(err, ErrApplicationProxyListenPortConflict) {
		t.Fatalf("update to appD's ProxyListenPort err = %v, want ErrApplicationProxyListenPortConflict", err)
	}

	// Update rejects an out-of-range value too.
	badPort := 70000
	if _, err := svc.UpdateApplication(context.Background(), ownerToken(), appC.ID, UpdateApplicationRequest{ProxyListenPort: &badPort}); !errors.Is(err, ErrApplicationProxyListenPortInvalid) {
		t.Fatalf("update out-of-range ProxyListenPort err = %v, want ErrApplicationProxyListenPortInvalid", err)
	}

	// Update can reset back to 0 (auto).
	zero := 0
	resetDTO, err := svc.UpdateApplication(context.Background(), ownerToken(), appC.ID, UpdateApplicationRequest{ProxyListenPort: &zero})
	if err != nil {
		t.Fatalf("update appC reset to 0: %v", err)
	}
	if resetDTO.ProxyListenPort != 0 {
		t.Fatalf("appC.ProxyListenPort after reset = %d, want 0", resetDTO.ProxyListenPort)
	}
}

func TestListApplicationsScopedToServer(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server1 := createTestServer(t, svc, "S1", "s1.example.test")
	server2 := createTestServer(t, svc, "S2", "s2.example.test")

	if _, err := svc.CreateApplication(context.Background(), ownerToken(), server1.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"}); err != nil {
		t.Fatalf("create app1: %v", err)
	}
	if _, err := svc.CreateApplication(context.Background(), ownerToken(), server1.ID, CreateApplicationRequest{Type: routing.ProviderOllama, Port: 8001, Scheme: "http"}); err != nil {
		t.Fatalf("create app2: %v", err)
	}
	if _, err := svc.CreateApplication(context.Background(), ownerToken(), server2.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"}); err != nil {
		t.Fatalf("create app3: %v", err)
	}

	list, err := svc.ListApplications(context.Background(), ownerToken(), server1.ID)
	if err != nil {
		t.Fatalf("ListApplications: %v", err)
	}
	if len(list.Data) != 2 {
		t.Fatalf("list = %#v, want 2 apps scoped to server1", list.Data)
	}

	if _, err := svc.ListApplications(context.Background(), otherToken(), server1.ID); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("non-owner list err = %v, want ErrServerNotFound", err)
	}
}

func TestGetUpdateDeleteApplicationRBACNoExistenceLeak(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")
	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"})
	if err != nil {
		t.Fatalf("create app: %v", err)
	}

	// non-owner non-admin: not found (no leak of server.not_found)
	if _, err := svc.GetApplication(context.Background(), otherToken(), app.ID); !errors.Is(err, ErrApplicationNotFound) {
		t.Fatalf("other get err = %v, want ErrApplicationNotFound", err)
	}
	newPort := 8100
	if _, err := svc.UpdateApplication(context.Background(), otherToken(), app.ID, UpdateApplicationRequest{Port: &newPort}); !errors.Is(err, ErrApplicationNotFound) {
		t.Fatalf("other update err = %v, want ErrApplicationNotFound", err)
	}
	if err := svc.DeleteApplication(context.Background(), otherToken(), app.ID); !errors.Is(err, ErrApplicationNotFound) {
		t.Fatalf("other delete err = %v, want ErrApplicationNotFound", err)
	}

	// unknown application id: not found
	if _, err := svc.GetApplication(context.Background(), ownerToken(), "app_ghost"); !errors.Is(err, ErrApplicationNotFound) {
		t.Fatalf("ghost get err = %v, want ErrApplicationNotFound", err)
	}

	// owner may get/update
	got, err := svc.GetApplication(context.Background(), ownerToken(), app.ID)
	if err != nil {
		t.Fatalf("owner get: %v", err)
	}
	if got.ID != app.ID {
		t.Fatalf("got = %#v", got)
	}
	updated, err := svc.UpdateApplication(context.Background(), ownerToken(), app.ID, UpdateApplicationRequest{Port: &newPort})
	if err != nil {
		t.Fatalf("owner update: %v", err)
	}
	if updated.Port != newPort {
		t.Fatalf("updated port = %d, want %d", updated.Port, newPort)
	}
	if updated.Endpoint != "https://s.example.test:8100" {
		t.Fatalf("updated endpoint = %q", updated.Endpoint)
	}

	// admin may delete
	if err := svc.DeleteApplication(context.Background(), systemAdminToken(), app.ID); err != nil {
		t.Fatalf("admin delete: %v", err)
	}
	if _, err := svc.GetApplication(context.Background(), systemAdminToken(), app.ID); !errors.Is(err, ErrApplicationNotFound) {
		t.Fatalf("get after delete err = %v, want ErrApplicationNotFound", err)
	}
}

func TestUpdateApplicationValidatesFields(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")
	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"})
	if err != nil {
		t.Fatalf("create app: %v", err)
	}

	badType := "bogus"
	if _, err := svc.UpdateApplication(context.Background(), ownerToken(), app.ID, UpdateApplicationRequest{Type: &badType}); !errors.Is(err, ErrApplicationTypeInvalid) {
		t.Fatalf("bad type err = %v", err)
	}
	badScheme := "ftp"
	if _, err := svc.UpdateApplication(context.Background(), ownerToken(), app.ID, UpdateApplicationRequest{Scheme: &badScheme}); !errors.Is(err, ErrApplicationSchemeInvalid) {
		t.Fatalf("bad scheme err = %v", err)
	}
	badPort := 0
	if _, err := svc.UpdateApplication(context.Background(), ownerToken(), app.ID, UpdateApplicationRequest{Port: &badPort}); !errors.Is(err, ErrApplicationPortInvalid) {
		t.Fatalf("bad port err = %v", err)
	}
	badFlavors := []string{"bogus"}
	if _, err := svc.UpdateApplication(context.Background(), ownerToken(), app.ID, UpdateApplicationRequest{APIFlavors: &badFlavors}); !errors.Is(err, ErrApplicationFlavorInvalid) {
		t.Fatalf("bad flavor err = %v", err)
	}
	badStatus := "bogus"
	if _, err := svc.UpdateApplication(context.Background(), ownerToken(), app.ID, UpdateApplicationRequest{Status: &badStatus}); !errors.Is(err, ErrApplicationStatusInvalid) {
		t.Fatalf("bad status err = %v", err)
	}

	// unchanged after all the failed validations
	got, err := svc.GetApplication(context.Background(), ownerToken(), app.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Type != routing.ProviderVLLM || got.Scheme != "https" || got.Port != 8000 || got.Status != routing.ServerStatusActive {
		t.Fatalf("app mutated despite failed validation: %#v", got)
	}
}

func TestUpdateApplicationChangingPortToTakenConflicts(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")
	app1, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"})
	if err != nil {
		t.Fatalf("create app1: %v", err)
	}
	app2, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderOllama, Port: 8001, Scheme: "http"})
	if err != nil {
		t.Fatalf("create app2: %v", err)
	}

	takenPort := app1.Port
	if _, err := svc.UpdateApplication(context.Background(), ownerToken(), app2.ID, UpdateApplicationRequest{Port: &takenPort}); !errors.Is(err, ErrApplicationConflict) {
		t.Fatalf("update to taken port err = %v, want ErrApplicationConflict", err)
	}

	// updating an app to keep its own current port is not a self-conflict
	ownPort := app1.Port
	if _, err := svc.UpdateApplication(context.Background(), ownerToken(), app1.ID, UpdateApplicationRequest{Port: &ownPort}); err != nil {
		t.Fatalf("update to same own port should not conflict: %v", err)
	}
}

func TestUpdateApplicationPartialUpdatePreservesOtherFields(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")
	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 8000, Scheme: "https", Priority: 5, Weight: 7,
	})
	if err != nil {
		t.Fatalf("create app: %v", err)
	}

	disabled := routing.ServerStatusDisabled
	updated, err := svc.UpdateApplication(context.Background(), ownerToken(), app.ID, UpdateApplicationRequest{Status: &disabled})
	if err != nil {
		t.Fatalf("update status: %v", err)
	}
	if updated.Status != routing.ServerStatusDisabled {
		t.Fatalf("status = %q", updated.Status)
	}
	if updated.Port != 8000 || updated.Scheme != "https" || updated.Priority != 5 || updated.Weight != 7 {
		t.Fatalf("other fields mutated: %#v", updated)
	}
}

func TestCreateApplicationRejectsNegativeTuning(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")
	_, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 8000, Scheme: "https", Priority: -1,
	})
	if !errors.Is(err, ErrApplicationTuningInvalid) {
		t.Fatalf("err = %v, want ErrApplicationTuningInvalid", err)
	}
}

func TestUpdateApplicationRejectsNegativeTuning(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")
	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 8000, Scheme: "https",
	})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}

	negative := -5
	cases := []struct {
		name string
		req  UpdateApplicationRequest
	}{
		{name: "priority", req: UpdateApplicationRequest{Priority: &negative}},
		{name: "weight", req: UpdateApplicationRequest{Weight: &negative}},
		{name: "timeout_ms", req: UpdateApplicationRequest{TimeoutMS: &negative}},
		{name: "affinity_ttl_seconds", req: UpdateApplicationRequest{AffinityTTLSeconds: &negative}},
		{name: "admission_queue_timeout_seconds", req: UpdateApplicationRequest{AdmissionQueueTimeoutSeconds: &negative}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// A rejected update mutates nothing, so reusing one app is safe.
			if _, err := svc.UpdateApplication(context.Background(), ownerToken(), app.ID, tc.req); !errors.Is(err, ErrApplicationTuningInvalid) {
				t.Fatalf("err = %v, want ErrApplicationTuningInvalid", err)
			}
		})
	}
}

func TestDeleteApplicationCascadesMappings(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, routeStore := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")
	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"})
	if err != nil {
		t.Fatalf("create app: %v", err)
	}
	if err := routeStore.CreateMapping(context.Background(), routing.ModelMapping{
		ID: "map_1", ApplicationID: app.ID, GatewayModelName: "qwen", AppModelName: "qwen2.5",
		Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed mapping: %v", err)
	}

	if err := svc.DeleteApplication(context.Background(), ownerToken(), app.ID); err != nil {
		t.Fatalf("delete app: %v", err)
	}
	mappings, err := routeStore.MappingsByApplication(context.Background(), app.ID)
	if err != nil {
		t.Fatalf("MappingsByApplication: %v", err)
	}
	if len(mappings) != 0 {
		t.Fatalf("mappings should cascade-delete, got %#v", mappings)
	}
}

// ---- T5: application CRUD reconciles the server's NetBird access policy -------
//
// These tests use the NetBird-aware harness from netbird_server_test.go /
// service_netbird_policy_test.go (newNetbirdServerTestService, newFakeNetbird,
// enableNetbird[Policies], seedManagedNetbirdServer, seedApp) since
// newServerTestService does not wire a SystemSettings store or cipher.

// TestCreateApplicationReconcilesPolicy: creating a new active application on a
// managed, policy-managed server issues a CreatePolicy reflecting the new port.
func TestCreateApplicationReconcilesPolicy(t *testing.T) {
	now := time.Date(2026, 7, 29, 12, 0, 0, 0, time.UTC)
	svc, routeStore := newNetbirdServerTestService(t, now)
	fake := newFakeNetbird(t)
	fake.seedGroup("gw-portal", "op-gw-portal")
	enableNetbirdPolicies(t, svc, fake.srv.URL, "all", false, false)
	seedManagedNetbirdServer(t, routeStore, "srv-capp", "S", "track-capp", "", now)

	dto, err := svc.CreateApplication(context.Background(), systemAdminToken(), "srv-capp", CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 8080, Scheme: "http",
	})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}
	if dto.Port != 8080 {
		t.Fatalf("dto.Port = %d, want 8080", dto.Port)
	}
	if fake.policyCreateCount() != 1 {
		t.Fatalf("policy creates = %d, want 1", fake.policyCreateCount())
	}
	body := fake.lastCreatedPolicy()
	if ports := policyRuleField(t, body, "ports"); len(ports) != 1 || ports[0] != "8080" {
		t.Fatalf("policy ports = %v, want [8080]", ports)
	}
}

// TestDeleteApplicationReconcilesPolicy: deleting the LAST active application on a
// server drops its only port from the active set, so the reconcile deletes the
// now-unneeded access policy. The server is captured BEFORE the row delete inside
// DeleteApplication, and reconcileServerPolicy re-derives the (now empty) active
// port set from the store afterward.
func TestDeleteApplicationReconcilesPolicy(t *testing.T) {
	now := time.Date(2026, 7, 29, 12, 0, 0, 0, time.UTC)
	svc, routeStore := newNetbirdServerTestService(t, now)
	fake := newFakeNetbird(t)
	fake.seedGroup("gw-portal", "op-gw-portal")
	enableNetbirdPolicies(t, svc, fake.srv.URL, "all", false, false)
	seedManagedNetbirdServer(t, routeStore, "srv-dapp", "S", "track-dapp", "", now)
	seedApp(t, routeStore, "app-dapp", "srv-dapp", 8080, routing.ServerStatusActive, now)
	fake.seedPolicy("pol-dapp", "op-gw-access-srv-dapp", true, []string{"8080"}, "gw-portal", "track-dapp")

	if err := svc.DeleteApplication(context.Background(), systemAdminToken(), "app-dapp"); err != nil {
		t.Fatalf("DeleteApplication: %v", err)
	}
	if _, err := routeStore.ApplicationByID(context.Background(), "app-dapp"); err == nil {
		t.Fatalf("application still present after delete")
	}
	if !fake.wasPolicyDeleted("pol-dapp") {
		t.Fatalf("policy pol-dapp was not deleted after removing the last active app")
	}
}

// TestUpdateApplicationReconcilesPolicy: changing an application's port from P to Q
// updates the server's access policy to reflect the new port set.
func TestUpdateApplicationReconcilesPolicy(t *testing.T) {
	now := time.Date(2026, 7, 29, 12, 0, 0, 0, time.UTC)
	svc, routeStore := newNetbirdServerTestService(t, now)
	fake := newFakeNetbird(t)
	fake.seedGroup("gw-portal", "op-gw-portal")
	enableNetbirdPolicies(t, svc, fake.srv.URL, "all", false, false)
	seedManagedNetbirdServer(t, routeStore, "srv-uapp", "S", "track-uapp", "", now)
	seedApp(t, routeStore, "app-uapp", "srv-uapp", 8080, routing.ServerStatusActive, now)
	fake.seedPolicy("pol-uapp", "op-gw-access-srv-uapp", true, []string{"8080"}, "gw-portal", "track-uapp")

	newPort := 9090
	dto, err := svc.UpdateApplication(context.Background(), systemAdminToken(), "app-uapp", UpdateApplicationRequest{Port: &newPort})
	if err != nil {
		t.Fatalf("UpdateApplication: %v", err)
	}
	if dto.Port != 9090 {
		t.Fatalf("dto.Port = %d, want 9090", dto.Port)
	}
	if fake.policyUpdateCount() != 1 {
		t.Fatalf("policy updates = %d, want 1", fake.policyUpdateCount())
	}
	body := fake.lastUpdatedPolicy()
	if ports := policyRuleField(t, body, "ports"); len(ports) != 1 || ports[0] != "9090" {
		t.Fatalf("updated policy ports = %v, want [9090]", ports)
	}
}

// TestApplicationCrudReconcileBestEffort: a NetBird 500 (ListPolicies failing, the
// first call any reconcile makes) never fails the CRUD operation itself — the
// application row change is still persisted and the service call returns nil error.
func TestApplicationCrudReconcileBestEffort(t *testing.T) {
	now := time.Date(2026, 7, 29, 12, 0, 0, 0, time.UTC)
	svc, routeStore := newNetbirdServerTestService(t, now)
	fake := newFakeNetbird(t)
	fake.failListPolicies = true
	enableNetbirdPolicies(t, svc, fake.srv.URL, "all", false, false)
	seedManagedNetbirdServer(t, routeStore, "srv-best", "S", "track-best", "", now)

	t.Run("create", func(t *testing.T) {
		dto, err := svc.CreateApplication(context.Background(), systemAdminToken(), "srv-best", CreateApplicationRequest{
			Type: routing.ProviderVLLM, Port: 8080, Scheme: "http",
		})
		if err != nil {
			t.Fatalf("CreateApplication should succeed despite a NetBird 500: %v", err)
		}
		stored, gerr := routeStore.ApplicationByID(context.Background(), dto.ID)
		if gerr != nil || stored.Port != 8080 {
			t.Fatalf("application not persisted: err=%v stored=%+v", gerr, stored)
		}
	})

	t.Run("delete", func(t *testing.T) {
		app, cerr := svc.CreateApplication(context.Background(), systemAdminToken(), "srv-best", CreateApplicationRequest{
			Type: routing.ProviderVLLM, Port: 8081, Scheme: "http",
		})
		if cerr != nil {
			t.Fatalf("seed application for delete: %v", cerr)
		}
		if err := svc.DeleteApplication(context.Background(), systemAdminToken(), app.ID); err != nil {
			t.Fatalf("DeleteApplication should succeed despite a NetBird 500: %v", err)
		}
		if _, gerr := routeStore.ApplicationByID(context.Background(), app.ID); gerr == nil {
			t.Fatalf("application still present after delete")
		}
	})
}

// TestApplicationCrudNoReconcileWhenManageOff: with the NetBird module enabled but
// policy management OFF (the default), create/update/delete issue ZERO NetBird
// requests — reconcileServerPolicy returns at the manage-off gate.
func TestApplicationCrudNoReconcileWhenManageOff(t *testing.T) {
	now := time.Date(2026, 7, 29, 12, 0, 0, 0, time.UTC)
	svc, routeStore := newNetbirdServerTestService(t, now)
	fake := newFakeNetbird(t)
	enableNetbird(t, svc, fake.srv.URL, true) // module ON, manage-policies OFF (default)
	seedManagedNetbirdServer(t, routeStore, "srv-off", "S", "track-off", "", now)

	dto, err := svc.CreateApplication(context.Background(), systemAdminToken(), "srv-off", CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 8080, Scheme: "http",
	})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}
	if fake.count() != 0 {
		t.Fatalf("netbird requests after create = %d, want 0 (policy management off)", fake.count())
	}

	newPort := 9090
	if _, err := svc.UpdateApplication(context.Background(), systemAdminToken(), dto.ID, UpdateApplicationRequest{Port: &newPort}); err != nil {
		t.Fatalf("UpdateApplication: %v", err)
	}
	if fake.count() != 0 {
		t.Fatalf("netbird requests after update = %d, want 0 (policy management off)", fake.count())
	}

	if err := svc.DeleteApplication(context.Background(), systemAdminToken(), dto.ID); err != nil {
		t.Fatalf("DeleteApplication: %v", err)
	}
	if fake.count() != 0 {
		t.Fatalf("netbird requests after delete = %d, want 0 (policy management off)", fake.count())
	}
	if _, gerr := routeStore.ApplicationByID(context.Background(), dto.ID); gerr == nil {
		t.Fatalf("application still present after delete")
	}
}

func TestCreateListUpdateDeleteMappingAdminOrOwner(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")
	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"})
	if err != nil {
		t.Fatalf("create app: %v", err)
	}

	dto, err := svc.CreateMapping(context.Background(), ownerToken(), app.ID, CreateMappingRequest{
		GatewayModelName: "qwen",
		AppModelName:     "qwen2.5",
	})
	if err != nil {
		t.Fatalf("CreateMapping (owner): %v", err)
	}
	if dto.ID == "" || dto.ApplicationID != app.ID || dto.GatewayModelName != "qwen" || dto.AppModelName != "qwen2.5" {
		t.Fatalf("dto = %#v", dto)
	}
	if dto.Status != routing.ServerStatusActive {
		t.Fatalf("status default = %q", dto.Status)
	}
	if dto.CreatedAt.IsZero() {
		t.Fatalf("created_at not set")
	}

	list, err := svc.ListMappings(context.Background(), ownerToken(), app.ID)
	if err != nil {
		t.Fatalf("ListMappings: %v", err)
	}
	if len(list.Data) != 1 || list.Data[0].ID != dto.ID {
		t.Fatalf("list = %#v", list.Data)
	}

	newAppName := "qwen2.5-new"
	updated, err := svc.UpdateMapping(context.Background(), systemAdminToken(), dto.ID, UpdateMappingRequest{AppModelName: &newAppName})
	if err != nil {
		t.Fatalf("UpdateMapping (admin): %v", err)
	}
	if updated.AppModelName != newAppName {
		t.Fatalf("updated = %#v", updated)
	}

	if err := svc.DeleteMapping(context.Background(), ownerToken(), dto.ID); err != nil {
		t.Fatalf("DeleteMapping: %v", err)
	}
	list2, err := svc.ListMappings(context.Background(), ownerToken(), app.ID)
	if err != nil {
		t.Fatalf("ListMappings after delete: %v", err)
	}
	if len(list2.Data) != 0 {
		t.Fatalf("mapping not deleted: %#v", list2.Data)
	}
}

func TestMappingNonOwnerNonAdminNotFound(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")
	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"})
	if err != nil {
		t.Fatalf("create app: %v", err)
	}
	dto, err := svc.CreateMapping(context.Background(), ownerToken(), app.ID, CreateMappingRequest{GatewayModelName: "qwen", AppModelName: "qwen2.5"})
	if err != nil {
		t.Fatalf("create mapping: %v", err)
	}

	if _, err := svc.ListMappings(context.Background(), otherToken(), app.ID); !errors.Is(err, ErrApplicationNotFound) {
		t.Fatalf("non-owner list err = %v, want ErrApplicationNotFound", err)
	}
	if _, err := svc.CreateMapping(context.Background(), otherToken(), app.ID, CreateMappingRequest{GatewayModelName: "g", AppModelName: "a"}); !errors.Is(err, ErrApplicationNotFound) {
		t.Fatalf("non-owner create err = %v, want ErrApplicationNotFound", err)
	}
	newAppName := "x"
	if _, err := svc.UpdateMapping(context.Background(), otherToken(), dto.ID, UpdateMappingRequest{AppModelName: &newAppName}); !errors.Is(err, ErrMappingNotFound) {
		t.Fatalf("non-owner update err = %v, want ErrMappingNotFound", err)
	}
	if err := svc.DeleteMapping(context.Background(), otherToken(), dto.ID); !errors.Is(err, ErrMappingNotFound) {
		t.Fatalf("non-owner delete err = %v, want ErrMappingNotFound", err)
	}
	if _, err := svc.UpdateMapping(context.Background(), ownerToken(), "map_ghost", UpdateMappingRequest{AppModelName: &newAppName}); !errors.Is(err, ErrMappingNotFound) {
		t.Fatalf("ghost update err = %v, want ErrMappingNotFound", err)
	}
	if err := svc.DeleteMapping(context.Background(), ownerToken(), "map_ghost"); !errors.Is(err, ErrMappingNotFound) {
		t.Fatalf("ghost delete err = %v, want ErrMappingNotFound", err)
	}
}

func TestCreateMappingValidation(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")
	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"})
	if err != nil {
		t.Fatalf("create app: %v", err)
	}

	if _, err := svc.CreateMapping(context.Background(), ownerToken(), app.ID, CreateMappingRequest{GatewayModelName: "  ", AppModelName: "a"}); !errors.Is(err, ErrMappingGatewayNameRequired) {
		t.Fatalf("blank gateway name err = %v, want ErrMappingGatewayNameRequired", err)
	}
	if _, err := svc.CreateMapping(context.Background(), ownerToken(), app.ID, CreateMappingRequest{GatewayModelName: "g", AppModelName: "  "}); !errors.Is(err, ErrMappingAppNameRequired) {
		t.Fatalf("blank app name err = %v, want ErrMappingAppNameRequired", err)
	}
	if _, err := svc.CreateMapping(context.Background(), ownerToken(), app.ID, CreateMappingRequest{GatewayModelName: "g", AppModelName: "a", Status: "bogus"}); !errors.Is(err, ErrMappingStatusInvalid) {
		t.Fatalf("bad status err = %v, want ErrMappingStatusInvalid", err)
	}

	dto, err := svc.CreateMapping(context.Background(), ownerToken(), app.ID, CreateMappingRequest{GatewayModelName: "g", AppModelName: "a"})
	if err != nil {
		t.Fatalf("create valid mapping: %v", err)
	}
	blank := "   "
	if _, err := svc.UpdateMapping(context.Background(), ownerToken(), dto.ID, UpdateMappingRequest{GatewayModelName: &blank}); !errors.Is(err, ErrMappingGatewayNameRequired) {
		t.Fatalf("update blank gateway name err = %v, want ErrMappingGatewayNameRequired", err)
	}
	if _, err := svc.UpdateMapping(context.Background(), ownerToken(), dto.ID, UpdateMappingRequest{AppModelName: &blank}); !errors.Is(err, ErrMappingAppNameRequired) {
		t.Fatalf("update blank app name err = %v, want ErrMappingAppNameRequired", err)
	}
	badStatus := "bogus"
	if _, err := svc.UpdateMapping(context.Background(), ownerToken(), dto.ID, UpdateMappingRequest{Status: &badStatus}); !errors.Is(err, ErrMappingStatusInvalid) {
		t.Fatalf("update bad status err = %v, want ErrMappingStatusInvalid", err)
	}
}

func TestMappingGatewayNameUniquePerServerAcrossApps(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")
	app1, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"})
	if err != nil {
		t.Fatalf("create app1: %v", err)
	}
	app2, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderOllama, Port: 8001, Scheme: "http"})
	if err != nil {
		t.Fatalf("create app2: %v", err)
	}

	if _, err := svc.CreateMapping(context.Background(), ownerToken(), app1.ID, CreateMappingRequest{GatewayModelName: "Qwen", AppModelName: "qwen2.5"}); err != nil {
		t.Fatalf("create mapping app1: %v", err)
	}
	// case-insensitive clash on a DIFFERENT app of the same server
	if _, err := svc.CreateMapping(context.Background(), ownerToken(), app2.ID, CreateMappingRequest{GatewayModelName: "qwEN", AppModelName: "qwen-app2"}); !errors.Is(err, ErrMappingGatewayNameConflict) {
		t.Fatalf("clash create err = %v, want ErrMappingGatewayNameConflict", err)
	}

	mapping2, err := svc.CreateMapping(context.Background(), ownerToken(), app2.ID, CreateMappingRequest{GatewayModelName: "llama", AppModelName: "llama-app2"})
	if err != nil {
		t.Fatalf("create mapping2: %v", err)
	}
	clash := "qwen"
	if _, err := svc.UpdateMapping(context.Background(), ownerToken(), mapping2.ID, UpdateMappingRequest{GatewayModelName: &clash}); !errors.Is(err, ErrMappingGatewayNameConflict) {
		t.Fatalf("clash update err = %v, want ErrMappingGatewayNameConflict", err)
	}
	// updating a mapping to keep its own current gateway name is not a self-conflict
	own := mapping2.GatewayModelName
	if _, err := svc.UpdateMapping(context.Background(), ownerToken(), mapping2.ID, UpdateMappingRequest{GatewayModelName: &own}); err != nil {
		t.Fatalf("update to same own gateway name should not conflict: %v", err)
	}
}

func TestCreateMappingStoresMetricsAndProvenance(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")
	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"})
	if err != nil {
		t.Fatalf("create app: %v", err)
	}

	dto, err := svc.CreateMapping(context.Background(), ownerToken(), app.ID, CreateMappingRequest{
		GatewayModelName:   "qwen",
		AppModelName:       "qwen2.5",
		ContextSize:        131072,
		GenTokensPerSecond: 40,
		IsMTP:              true,
		MetricsLocked:      true,
	})
	if err != nil {
		t.Fatalf("CreateMapping: %v", err)
	}
	if dto.ContextSize != 131072 {
		t.Fatalf("context_size = %d, want 131072", dto.ContextSize)
	}
	if dto.GenTokensPerSecond != 40 {
		t.Fatalf("gen_tokens_per_second = %v, want 40", dto.GenTokensPerSecond)
	}
	if !dto.IsMtp {
		t.Fatalf("is_mtp = false, want true")
	}
	if !dto.MetricsLocked {
		t.Fatalf("metrics_locked = false, want true")
	}
	if dto.MetricsSource != "manual" {
		t.Fatalf("metrics_source = %q, want manual", dto.MetricsSource)
	}
	if dto.MetricsUpdatedAt == nil {
		t.Fatalf("metrics_updated_at not stamped")
	}

	// Lock-only create is policy, not a measurement: it must NOT stamp provenance.
	lockOnly, err := svc.CreateMapping(context.Background(), ownerToken(), app.ID, CreateMappingRequest{
		GatewayModelName: "lock-only",
		AppModelName:     "lock-only-app",
		MetricsLocked:    true,
	})
	if err != nil {
		t.Fatalf("CreateMapping (lock-only): %v", err)
	}
	if !lockOnly.MetricsLocked {
		t.Fatalf("lock-only metrics_locked = false, want true")
	}
	if lockOnly.MetricsSource != "" {
		t.Fatalf("lock-only metrics_source = %q, want empty (no measured value)", lockOnly.MetricsSource)
	}
	if lockOnly.MetricsUpdatedAt != nil {
		t.Fatalf("lock-only metrics_updated_at = %v, want nil (no measured value)", lockOnly.MetricsUpdatedAt)
	}

	// IsMTP alone is NOT a measured metric any more (capability-table task 5):
	// it no longer participates in metricValuesPresent, so it must NOT stamp
	// the mapping's metrics provenance -- a capability now carries its OWN
	// provenance on its model_mapping_capabilities row instead.
	mtpOnly, err := svc.CreateMapping(context.Background(), ownerToken(), app.ID, CreateMappingRequest{
		GatewayModelName: "mtp-only",
		AppModelName:     "mtp-only-app",
		IsMTP:            true,
	})
	if err != nil {
		t.Fatalf("CreateMapping (mtp-only): %v", err)
	}
	if !mtpOnly.IsMtp {
		t.Fatalf("mtp-only is_mtp = false, want true")
	}
	if mtpOnly.MetricsSource != "" {
		t.Fatalf("mtp-only metrics_source = %q, want empty (IsMTP alone no longer stamps metrics provenance)", mtpOnly.MetricsSource)
	}
	if mtpOnly.MetricsUpdatedAt != nil {
		t.Fatalf("mtp-only metrics_updated_at = %v, want nil (IsMTP alone no longer stamps metrics provenance)", mtpOnly.MetricsUpdatedAt)
	}
}

func TestCreateMappingDefaultsIsMTPFromName(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")
	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"})
	if err != nil {
		t.Fatalf("create app: %v", err)
	}

	dto, err := svc.CreateMapping(context.Background(), ownerToken(), app.ID, CreateMappingRequest{
		GatewayModelName: "deepseek-v3", AppModelName: "deepseek-v3",
	})
	if err != nil || !dto.IsMtp {
		t.Fatalf("expected is_mtp defaulted true for deepseek-v3, dto=%+v err=%v", dto, err)
	}
	// A name-derived default is NOT a manual measurement -> no provenance stamp.
	if dto.MetricsSource != "" || dto.MetricsUpdatedAt != nil {
		t.Fatalf("heuristic default must not stamp provenance: source=%q updated=%v", dto.MetricsSource, dto.MetricsUpdatedAt)
	}

	plain, err := svc.CreateMapping(context.Background(), ownerToken(), app.ID, CreateMappingRequest{
		GatewayModelName: "qwen-coder", AppModelName: "qwen-coder",
	})
	if err != nil || plain.IsMtp {
		t.Fatalf("expected is_mtp false for qwen-coder, dto=%+v err=%v", plain, err)
	}
}

func TestUpdateMappingPatchesMetricsAndRejectsNegative(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")
	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"})
	if err != nil {
		t.Fatalf("create app: %v", err)
	}
	created, err := svc.CreateMapping(context.Background(), ownerToken(), app.ID, CreateMappingRequest{GatewayModelName: "g", AppModelName: "a"})
	if err != nil {
		t.Fatalf("create mapping: %v", err)
	}

	patched, err := svc.UpdateMapping(context.Background(), ownerToken(), created.ID, UpdateMappingRequest{ContextSize: intPtr(8192)})
	if err != nil {
		t.Fatalf("UpdateMapping (context_size): %v", err)
	}
	if patched.ContextSize != 8192 {
		t.Fatalf("context_size = %d, want 8192", patched.ContextSize)
	}
	if patched.MetricsSource != "manual" {
		t.Fatalf("metrics_source = %q, want manual", patched.MetricsSource)
	}

	if _, err := svc.UpdateMapping(context.Background(), ownerToken(), created.ID, UpdateMappingRequest{LoadTimeMS: intPtr(-5)}); !errors.Is(err, ErrMappingMetricInvalid) {
		t.Fatalf("negative load_time_ms err = %v, want ErrMappingMetricInvalid", err)
	}

	// Reset-to-zero: an explicit 0 pointer resets ContextSize to "unknown" AND is a
	// value change (distinguished from "not provided"), so it stamps provenance.
	reset, err := svc.UpdateMapping(context.Background(), ownerToken(), created.ID, UpdateMappingRequest{ContextSize: intPtr(0)})
	if err != nil {
		t.Fatalf("UpdateMapping (reset context_size to 0): %v", err)
	}
	if reset.ContextSize != 0 {
		t.Fatalf("context_size after reset = %d, want 0", reset.ContextSize)
	}
	if reset.MetricsSource != "manual" {
		t.Fatalf("reset metrics_source = %q, want manual", reset.MetricsSource)
	}

	// Combined patch of all four numerics to DISTINCT values catches any
	// value/pointer transposition among them.
	gen := 40.5
	prompt := 200.25
	load := 1500
	ctx := 32768
	combined, err := svc.UpdateMapping(context.Background(), ownerToken(), created.ID, UpdateMappingRequest{
		GenTokensPerSecond:    &gen,
		PromptTokensPerSecond: &prompt,
		LoadTimeMS:            &load,
		ContextSize:           &ctx,
	})
	if err != nil {
		t.Fatalf("UpdateMapping (combined): %v", err)
	}
	if combined.GenTokensPerSecond != 40.5 {
		t.Fatalf("gen_tokens_per_second = %v, want 40.5", combined.GenTokensPerSecond)
	}
	if combined.PromptTokensPerSecond != 200.25 {
		t.Fatalf("prompt_tokens_per_second = %v, want 200.25", combined.PromptTokensPerSecond)
	}
	if combined.LoadTimeMS != 1500 {
		t.Fatalf("load_time_ms = %d, want 1500", combined.LoadTimeMS)
	}
	if combined.ContextSize != 32768 {
		t.Fatalf("context_size = %d, want 32768", combined.ContextSize)
	}
}

func TestMappingConcurrencyCapacityMetrics(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")
	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"})
	if err != nil {
		t.Fatalf("create app: %v", err)
	}

	// Create carries the three concurrency-capacity fields onto the DTO, and
	// setting any of them is a measured write -> stamps manual provenance.
	created, err := svc.CreateMapping(context.Background(), ownerToken(), app.ID, CreateMappingRequest{
		GatewayModelName:             "g",
		AppModelName:                 "a",
		MaxConcurrency:               8,
		RecommendedConcurrency:       4,
		GenTokensPerSecondAtCapacity: 320.5,
	})
	if err != nil {
		t.Fatalf("CreateMapping: %v", err)
	}
	if created.MaxConcurrency != 8 {
		t.Fatalf("max_concurrency = %d, want 8", created.MaxConcurrency)
	}
	if created.RecommendedConcurrency != 4 {
		t.Fatalf("recommended_concurrency = %d, want 4", created.RecommendedConcurrency)
	}
	if created.GenTokensPerSecondAtCapacity != 320.5 {
		t.Fatalf("gen_tokens_per_second_at_capacity = %v, want 320.5", created.GenTokensPerSecondAtCapacity)
	}
	if created.MetricsSource != "manual" {
		t.Fatalf("metrics_source = %q, want manual (a capacity metric was set)", created.MetricsSource)
	}
	if created.MetricsUpdatedAt == nil {
		t.Fatalf("metrics_updated_at not stamped after a capacity metric write")
	}

	// Partial PATCH of all three to DISTINCT values survives round-trip and
	// catches any value/pointer transposition among them.
	maxC := 16
	recC := 12
	genCap := 640.25
	patched, err := svc.UpdateMapping(context.Background(), ownerToken(), created.ID, UpdateMappingRequest{
		MaxConcurrency:               &maxC,
		RecommendedConcurrency:       &recC,
		GenTokensPerSecondAtCapacity: &genCap,
	})
	if err != nil {
		t.Fatalf("UpdateMapping (capacity patch): %v", err)
	}
	if patched.MaxConcurrency != 16 {
		t.Fatalf("patched max_concurrency = %d, want 16", patched.MaxConcurrency)
	}
	if patched.RecommendedConcurrency != 12 {
		t.Fatalf("patched recommended_concurrency = %d, want 12", patched.RecommendedConcurrency)
	}
	if patched.GenTokensPerSecondAtCapacity != 640.25 {
		t.Fatalf("patched gen_tokens_per_second_at_capacity = %v, want 640.25", patched.GenTokensPerSecondAtCapacity)
	}
	if patched.MetricsSource != "manual" {
		t.Fatalf("patched metrics_source = %q, want manual", patched.MetricsSource)
	}

	// Negative rejection on the CREATE path, each field independently.
	negCreates := []struct {
		name string
		req  CreateMappingRequest
	}{
		{"max_concurrency", CreateMappingRequest{GatewayModelName: "n1", AppModelName: "n1a", MaxConcurrency: -1}},
		{"recommended_concurrency", CreateMappingRequest{GatewayModelName: "n2", AppModelName: "n2a", RecommendedConcurrency: -1}},
		{"gen_tokens_per_second_at_capacity", CreateMappingRequest{GatewayModelName: "n3", AppModelName: "n3a", GenTokensPerSecondAtCapacity: -0.5}},
	}
	for _, tc := range negCreates {
		if _, err := svc.CreateMapping(context.Background(), ownerToken(), app.ID, tc.req); !errors.Is(err, ErrMappingMetricInvalid) {
			t.Fatalf("create negative %s err = %v, want ErrMappingMetricInvalid", tc.name, err)
		}
	}

	// Negative rejection on the UPDATE path, each field independently.
	negMax := -1
	if _, err := svc.UpdateMapping(context.Background(), ownerToken(), created.ID, UpdateMappingRequest{MaxConcurrency: &negMax}); !errors.Is(err, ErrMappingMetricInvalid) {
		t.Fatalf("update negative max_concurrency err = %v, want ErrMappingMetricInvalid", err)
	}
	negRec := -1
	if _, err := svc.UpdateMapping(context.Background(), ownerToken(), created.ID, UpdateMappingRequest{RecommendedConcurrency: &negRec}); !errors.Is(err, ErrMappingMetricInvalid) {
		t.Fatalf("update negative recommended_concurrency err = %v, want ErrMappingMetricInvalid", err)
	}
	negGen := -0.5
	if _, err := svc.UpdateMapping(context.Background(), ownerToken(), created.ID, UpdateMappingRequest{GenTokensPerSecondAtCapacity: &negGen}); !errors.Is(err, ErrMappingMetricInvalid) {
		t.Fatalf("update negative gen_tokens_per_second_at_capacity err = %v, want ErrMappingMetricInvalid", err)
	}
}

// TestCreateMappingVisionCapableRoundTrip: a `vision_capable: true` create
// round-trips onto ModelMappingDTO.VisionCapable and writes an authoritative
// "vision"/"yes" model_mapping_capabilities row with source "manual" -- but,
// unlike before capability-table task 5, no longer stamps the mapping's
// METRICS provenance (metricValuesPresent dropped IsMTP/VisionCapable: a
// capability's provenance now lives on its own row, not on the mapping's
// metrics_source/metrics_updated_at). An UpdateMapping patch of the flag
// round-trips too, in EITHER direction, because UpdateMappingRequest's
// pointer unambiguously means "the operator changed it right now" (see
// writeManualVisionCapability's own doc-comment for why CreateMapping's
// plain-bool request only ever writes the true direction).
func TestCreateMappingVisionCapableRoundTrip(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, routeStore := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")
	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"})
	if err != nil {
		t.Fatalf("create app: %v", err)
	}

	created, err := svc.CreateMapping(context.Background(), ownerToken(), app.ID, CreateMappingRequest{
		GatewayModelName: "g",
		AppModelName:     "a",
		VisionCapable:    true,
	})
	if err != nil {
		t.Fatalf("CreateMapping: %v", err)
	}
	if !created.VisionCapable {
		t.Fatalf("vision_capable = false, want true")
	}
	if created.MetricsSource != "" {
		t.Fatalf("metrics_source = %q, want empty (vision_capable no longer stamps metrics provenance)", created.MetricsSource)
	}
	if created.MetricsUpdatedAt != nil {
		t.Fatalf("metrics_updated_at = %v, want nil (vision_capable no longer stamps metrics provenance)", created.MetricsUpdatedAt)
	}
	visionRows, err := routeStore.MappingCapabilities(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("MappingCapabilities(created): %v", err)
	}
	visionRow, ok := routing.CapabilityRowsByName(visionRows)[routing.CapabilityVision]
	if !ok || visionRow.Verdict != routing.CapabilityYes || visionRow.Source != routing.CapabilitySourceManual {
		t.Fatalf("created vision capability row = %+v (ok=%v), want yes/manual", visionRow, ok)
	}

	// A mapping created without vision_capable defaults to false AND writes
	// NO capability row at all: CreateMappingRequest.VisionCapable is a plain
	// bool, so this unset `false` cannot be told apart from "the operator
	// never touched the checkbox" -- the overwhelmingly common case -- and
	// must not permanently freeze this mapping's vision capability to a
	// manual "no", closing off the vision benchmark and every probe from
	// ever determining the real answer.
	plain, err := svc.CreateMapping(context.Background(), ownerToken(), app.ID, CreateMappingRequest{
		GatewayModelName: "plain",
		AppModelName:     "plain-app",
	})
	if err != nil {
		t.Fatalf("CreateMapping (plain): %v", err)
	}
	if plain.VisionCapable {
		t.Fatalf("plain vision_capable = true, want false (unset)")
	}
	plainRows, err := routeStore.MappingCapabilities(context.Background(), plain.ID)
	if err != nil {
		t.Fatalf("MappingCapabilities(plain): %v", err)
	}
	if len(plainRows) != 0 {
		t.Fatalf("plain capability rows = %+v, want none (an unset create-time checkbox writes nothing)", plainRows)
	}

	// UpdateMapping can flip it back to false: the pointer is unambiguous, so
	// THIS direction DOES write an authoritative "no" row, but it still does
	// NOT stamp the mapping's metrics provenance.
	falseVal := false
	patched, err := svc.UpdateMapping(context.Background(), ownerToken(), created.ID, UpdateMappingRequest{VisionCapable: &falseVal})
	if err != nil {
		t.Fatalf("UpdateMapping (vision_capable): %v", err)
	}
	if patched.VisionCapable {
		t.Fatalf("patched vision_capable = true, want false")
	}
	if patched.MetricsSource != "" {
		t.Fatalf("patched metrics_source = %q, want empty (vision_capable no longer stamps metrics provenance)", patched.MetricsSource)
	}
	patchedRows, err := routeStore.MappingCapabilities(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("MappingCapabilities(patched): %v", err)
	}
	patchedVisionRow, ok := routing.CapabilityRowsByName(patchedRows)[routing.CapabilityVision]
	if !ok || patchedVisionRow.Verdict != routing.CapabilityNo || patchedVisionRow.Source != routing.CapabilitySourceManual {
		t.Fatalf("patched vision capability row = %+v (ok=%v), want no/manual", patchedVisionRow, ok)
	}
}

// TestUpdateMappingVisionCapableSurvivesSubsequentProbe: the end-to-end proof
// of the operator's rule (capability-table task 3's precedence, task 5's
// manual write path) -- once UpdateMapping has written an authoritative
// "vision" row with source manual, a later probe attempting to write a
// DIFFERENT verdict at probe rank is outranked and never reaches the store,
// so the operator's verdict survives unchanged. This exercises the exact
// call sequence every real probe writer uses (routing.WritableCapabilityRows
// then, only if it returns rows, UpsertMappingCapabilities) rather than
// calling UpsertMappingCapabilities directly: the caller is the primary
// precedence check, and since issue #79 the store also enforces the same rank
// order as a backstop against a racing write (see its own doc-comment).
func TestUpdateMappingVisionCapableSurvivesSubsequentProbe(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, routeStore := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")
	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"})
	if err != nil {
		t.Fatalf("create app: %v", err)
	}
	mapping, err := svc.CreateMapping(context.Background(), ownerToken(), app.ID, CreateMappingRequest{GatewayModelName: "g", AppModelName: "a"})
	if err != nil {
		t.Fatalf("CreateMapping: %v", err)
	}
	trueVal := true
	if _, err := svc.UpdateMapping(context.Background(), ownerToken(), mapping.ID, UpdateMappingRequest{VisionCapable: &trueVal}); err != nil {
		t.Fatalf("UpdateMapping (vision_capable=true): %v", err)
	}

	ctx := context.Background()
	stored, err := routeStore.MappingCapabilities(ctx, mapping.ID)
	if err != nil {
		t.Fatalf("MappingCapabilities: %v", err)
	}
	storedByName := routing.CapabilityRowsByName(stored)
	if storedByName[routing.CapabilityVision].Source != routing.CapabilitySourceManual {
		t.Fatalf("stored vision source = %q, want manual (precondition)", storedByName[routing.CapabilityVision].Source)
	}

	// A probe determines the OPPOSITE verdict at probe rank -- exactly what a
	// real llama.cpp /props re-probe or the vision benchmark would do if the
	// operator's own answer were wrong. The shared precedence rule must
	// refuse this write.
	probed := []routing.CapabilityRow{{
		Capability: routing.CapabilityVision, Verdict: routing.CapabilityNo,
		Source: routing.CapabilitySourceLlamaCppProps, CheckedAt: now.Add(time.Hour),
	}}
	writable := routing.WritableCapabilityRows(probed, storedByName)
	if len(writable) != 0 {
		t.Fatalf("probe was able to write over a manual vision verdict: %+v", writable)
	}
	// The vision benchmark (rank 2) is outranked too -- only another manual
	// write could ever change this mapping's vision verdict again.
	benchmarked := []routing.CapabilityRow{{
		Capability: routing.CapabilityVision, Verdict: routing.CapabilityNo,
		Source: routing.CapabilitySourceVisionBenchmark, CheckedAt: now.Add(time.Hour),
	}}
	if writable := routing.WritableCapabilityRows(benchmarked, storedByName); len(writable) != 0 {
		t.Fatalf("vision benchmark was able to write over a manual vision verdict: %+v", writable)
	}

	// Nothing was written (both callers correctly skipped their Upsert given
	// zero writable rows) -- confirm the store still reflects the operator's
	// original verdict, unchanged.
	after, err := routeStore.MappingCapabilities(ctx, mapping.ID)
	if err != nil {
		t.Fatalf("MappingCapabilities (after): %v", err)
	}
	afterVision := routing.CapabilityRowsByName(after)[routing.CapabilityVision]
	if afterVision.Verdict != routing.CapabilityYes || afterVision.Source != routing.CapabilitySourceManual {
		t.Fatalf("vision capability after probe attempts = %+v, want unchanged yes/manual", afterVision)
	}
}

// capabilityWriteRecorder wraps a *routing.MemoryStore and records every
// UpsertMappingCapabilities call made through it -- the instrument for "a
// form save that changed NOTHING about a capability must not write at all".
// The stored row surviving intact is necessary but not sufficient evidence: a
// re-write of the same verdict would still stamp source manual and a fresh
// checked_at, and only a call count proves the write never happened. Every
// other method is the embedded store's own (promoted), unchanged.
type capabilityWriteRecorder struct {
	*routing.MemoryStore
	upserts []capabilityUpsert
}

type capabilityUpsert struct {
	mappingID string
	rows      []routing.CapabilityRow
}

func (c *capabilityWriteRecorder) UpsertMappingCapabilities(ctx context.Context, mappingID string, rows []routing.CapabilityRow) error {
	c.upserts = append(c.upserts, capabilityUpsert{mappingID: mappingID, rows: rows})
	return c.MemoryStore.UpsertMappingCapabilities(ctx, mappingID, rows)
}

// TestUpdateMappingUnchangedFormSubmissionDoesNotWriteAManualRow is the
// regression guard for the legacy request booleans: a client may submit
// vision_capable and is_mtp on every save whatever field the operator
// actually came to edit -- MappingForm.tsx did exactly that until it learnt
// to send only a control the operator moved, and an old cached bundle or a
// script still can -- so a non-nil pointer means "the form was submitted",
// NOT "the operator changed this". Writing a manual row on the pointer alone
// meant that editing an unrelated field -- context_size here -- replaced a
// probe's verdict with a manual one, and a manual row outranks every probe
// AND the vision benchmark for as long as it stands: the portal chat's image
// attach would go dark for that model until someone cleared the row.
//
// So: probe-written vision AND mtp rows, then a FULL always-submit body
// (every field the old mask emitted) that edits context_size and re-submits
// both capability values exactly as the DTO handed them over. Nothing may be
// written, and both rows must survive byte-identical -- source and
// checked_at included, since a manual re-write of the same verdict would
// change both while leaving the verdict alone.
func TestUpdateMappingUnchangedFormSubmissionDoesNotWriteAManualRow(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC)
	recorder := &capabilityWriteRecorder{MemoryStore: routing.NewMemoryStore()}
	svc := newServerTestServiceWithRoutes(t, now, recorder)
	server := createTestServer(t, svc, "S", "s.example.test")
	app, err := svc.CreateApplication(ctx, ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"})
	if err != nil {
		t.Fatalf("create app: %v", err)
	}
	mapping, err := svc.CreateMapping(ctx, ownerToken(), app.ID, CreateMappingRequest{
		GatewayModelName: "g", AppModelName: "a", ContextSize: 4096,
	})
	if err != nil {
		t.Fatalf("CreateMapping: %v", err)
	}

	// A probe determines both capabilities. probedAt is deliberately NOT the
	// service clock's `now`, so a manual re-write (which stamps s.clock())
	// would be visible in checked_at even if the verdict matched.
	probedAt := now.Add(-3 * time.Hour)
	probed := []routing.CapabilityRow{
		{Capability: routing.CapabilityVision, Verdict: routing.CapabilityYes, Source: routing.CapabilitySourceLlamaCppProps, CheckedAt: probedAt},
		{Capability: routing.CapabilityMTP, Verdict: routing.CapabilityYes, Source: routing.CapabilitySourceLlamaCppProps, CheckedAt: probedAt},
	}
	if err := recorder.MemoryStore.UpsertMappingCapabilities(ctx, mapping.ID, probed); err != nil {
		t.Fatalf("seed probe rows: %v", err)
	}
	recorder.upserts = nil // the seed is not a write under test

	// What the form is SEEDED with, which is what it submits back untouched:
	// the DTO's own capability-derived booleans, re-read the way the portal
	// re-reads them (ListMappings) rather than hand-written here.
	list, err := svc.ListMappings(ctx, ownerToken(), app.ID)
	if err != nil {
		t.Fatalf("ListMappings: %v", err)
	}
	if len(list.Data) != 1 {
		t.Fatalf("ListMappings returned %d mappings, want 1", len(list.Data))
	}
	seeded := list.Data[0]
	if !seeded.VisionCapable || !seeded.IsMtp {
		t.Fatalf("form seed = (vision %v, mtp %v), want both true -- the DTO must expose the probe-written ROW", seeded.VisionCapable, seeded.IsMtp)
	}

	// The full form submission: only context_size differs from what is
	// stored; both checkboxes carry the values the form was seeded with.
	gateway, appModel, status := seeded.GatewayModelName, seeded.AppModelName, seeded.Status
	genTPS, promptTPS, energy := 55.0, 900.0, 0.004
	loadMS, contextSize, maxConc, recConc := 1200, 262144, 6, 3
	genCap := 40.0
	locked := true
	visionSubmitted, mtpSubmitted := seeded.VisionCapable, seeded.IsMtp
	patched, err := svc.UpdateMapping(ctx, ownerToken(), mapping.ID, UpdateMappingRequest{
		GatewayModelName: &gateway, AppModelName: &appModel, Status: &status,
		GenTokensPerSecond: &genTPS, PromptTokensPerSecond: &promptTPS,
		LoadTimeMS: &loadMS, ContextSize: &contextSize,
		MaxConcurrency: &maxConc, RecommendedConcurrency: &recConc,
		GenTokensPerSecondAtCapacity: &genCap, EnergyWhPerToken: &energy,
		MetricsLocked: &locked,
		IsMTP:         &mtpSubmitted, VisionCapable: &visionSubmitted,
	})
	if err != nil {
		t.Fatalf("UpdateMapping (unchanged capability values): %v", err)
	}
	if patched.ContextSize != 262144 {
		t.Fatalf("patched context_size = %d, want 262144 (the edit the operator actually made)", patched.ContextSize)
	}
	if len(recorder.upserts) != 0 {
		t.Fatalf("capability upserts = %+v, want NONE -- an unchanged form submission must not write a manual verdict it was never given", recorder.upserts)
	}
	after := routing.CapabilityRowsByName(mustMappingCapabilities(t, recorder.MemoryStore, mapping.ID))
	for _, want := range probed {
		got := after[want.Capability]
		if got.Verdict != want.Verdict || got.Source != want.Source || !got.CheckedAt.Equal(want.CheckedAt) {
			t.Fatalf("%s row after an unrelated edit = %+v, want the probe's own row %+v (verdict, SOURCE and checked_at all intact)", want.Capability, got, want)
		}
	}
	// And the DTO still reports the probe's verdicts, so the next form render
	// is seeded with the truth too.
	if !patched.VisionCapable || !patched.IsMtp {
		t.Fatalf("patched DTO = (vision %v, mtp %v), want both true (the probe's rows are untouched)", patched.VisionCapable, patched.IsMtp)
	}

	// An ACTUAL change is an operator decision and DOES write manual, for
	// both capabilities and in the falsifying direction -- the half of the
	// rule that keeps the checkbox meaningful at all.
	changedVision, changedMTP := false, false
	changed, err := svc.UpdateMapping(ctx, ownerToken(), mapping.ID, UpdateMappingRequest{
		VisionCapable: &changedVision, IsMTP: &changedMTP,
	})
	if err != nil {
		t.Fatalf("UpdateMapping (changed capability values): %v", err)
	}
	if changed.VisionCapable || changed.IsMtp {
		t.Fatalf("changed DTO = (vision %v, mtp %v), want both false", changed.VisionCapable, changed.IsMtp)
	}
	if len(recorder.upserts) != 1 {
		t.Fatalf("capability upserts = %d (%+v), want exactly 1 -- both changed rows in ONE write", len(recorder.upserts), recorder.upserts)
	}
	changedRows := routing.CapabilityRowsByName(mustMappingCapabilities(t, recorder.MemoryStore, mapping.ID))
	for _, capability := range []string{routing.CapabilityVision, routing.CapabilityMTP} {
		got := changedRows[capability]
		if got.Verdict != routing.CapabilityNo || got.Source != routing.CapabilitySourceManual || !got.CheckedAt.Equal(now) {
			t.Fatalf("%s row after a real change = %+v, want no/manual@%v", capability, got, now)
		}
	}
}

// mustMappingCapabilities reads one mapping's capability rows or fails.
func mustMappingCapabilities(t *testing.T, routeStore *routing.MemoryStore, mappingID string) []routing.CapabilityRow {
	t.Helper()
	rows, err := routeStore.MappingCapabilities(context.Background(), mappingID)
	if err != nil {
		t.Fatalf("MappingCapabilities(%s): %v", mappingID, err)
	}
	return rows
}

// TestListMappingsCapabilityReadFailureIsAnError pins the one capability read
// in this package that is deliberately NOT best-effort. ListMappings is what
// MappingForm.tsx seeds its vision/MTP checkboxes from, and the form submits
// both back on every save; if a failed read degraded to "nothing determined"
// the form would render a `false` the store does not hold, and UpdateMapping's
// differs-from-stored rule would then read that lie as an operator decision
// and write a PERMANENT manual row. An error the operator can see and retry is
// the only safe outcome -- so this read must propagate, unlike the two
// listing reads (which only decorate).
func TestListMappingsCapabilityReadFailureIsAnError(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC)
	routeStore := routing.NewMemoryStore()
	svc := newServerTestServiceWithRoutes(t, now, routeStore)
	server := createTestServer(t, svc, "S", "s.example.test")
	app, err := svc.CreateApplication(ctx, ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"})
	if err != nil {
		t.Fatalf("create app: %v", err)
	}
	if _, err := svc.CreateMapping(ctx, ownerToken(), app.ID, CreateMappingRequest{GatewayModelName: "g", AppModelName: "a"}); err != nil {
		t.Fatalf("CreateMapping: %v", err)
	}

	capErr := errors.New("capability table unavailable")
	failingSvc := newServerTestServiceWithRoutes(t, now, &failingCapabilityStore{MemoryStore: routeStore, err: capErr})
	if _, err := failingSvc.ListMappings(ctx, adminToken(), app.ID); !errors.Is(err, capErr) {
		t.Fatalf("ListMappings error = %v, want the capability read's own error -- the mapping form must never be seeded from a degraded read", err)
	}
}

// TestCreateMappingMTPHeuristicWritesALegacyRowAProbeCanReplace: a mapping
// created with an MTP-suggesting name must write an "mtp" capability row at
// source LEGACY (rank 1) -- a GUESS, not an operator statement. The scorer no
// longer reads this row at all (routing deleted the flat MTP bonus that once
// did, since it duplicated the measured throughput term already in the same
// tiebreak); what survives is that the row must stay beatable by a real
// detector reporting at the same rank, which a manual row (rank 3) never
// could be.
//
// Proved by driving the exact sequence every capability writer makes --
// WritableCapabilityRows(detected, stored) at equal rank, then the store
// write -- and reading the row back afterward, so the assertion is that the
// replacement actually reached the store, not merely that the precedence
// function said it may.
func TestCreateMappingMTPHeuristicWritesALegacyRowAProbeCanReplace(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC)
	svc, routeStore := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")
	app, err := svc.CreateApplication(ctx, ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"})
	if err != nil {
		t.Fatalf("create app: %v", err)
	}
	mtpMapping, err := svc.CreateMapping(ctx, ownerToken(), app.ID, CreateMappingRequest{GatewayModelName: "deepseek-v3", AppModelName: "deepseek-v3"})
	if err != nil {
		t.Fatalf("CreateMapping (mtp name): %v", err)
	}

	// The heuristic's row is a GUESS at probe rank, so a real detector can
	// replace it -- the exact call sequence every capability writer makes.
	stored := routing.CapabilityRowsByName(mustMappingCapabilities(t, routeStore, mtpMapping.ID))
	if got := stored[routing.CapabilityMTP]; got.Verdict != routing.CapabilityYes || got.Source != routing.CapabilitySourceLegacy {
		t.Fatalf("heuristic mtp row = %+v, want yes/legacy (beatable by a probe)", got)
	}
	detected := []routing.CapabilityRow{{
		Capability: routing.CapabilityMTP, Verdict: routing.CapabilityNo,
		Source: routing.CapabilitySourceLlamaCppProps, CheckedAt: now.Add(time.Hour),
	}}
	writable := routing.WritableCapabilityRows(detected, stored)
	if len(writable) != 1 {
		t.Fatalf("detector-vs-legacy writable rows = %+v, want 1 (a real detector must be able to correct a name guess)", writable)
	}
	if err := routeStore.UpsertMappingCapabilities(ctx, mtpMapping.ID, writable); err != nil {
		t.Fatalf("UpsertMappingCapabilities (detector): %v", err)
	}

	// The replacement must actually land in the store -- not just be
	// permitted in the abstract by WritableCapabilityRows.
	after := routing.CapabilityRowsByName(mustMappingCapabilities(t, routeStore, mtpMapping.ID))
	if got := after[routing.CapabilityMTP]; got.Verdict != routing.CapabilityNo || got.Source != routing.CapabilitySourceLlamaCppProps {
		t.Fatalf("mtp row after detector write = %+v, want no/llama_cpp_props (the probe replaced the legacy guess)", got)
	}
}

// TestMappingEnergyWhPerTokenRoundTrip: an `energy_wh_per_token` create
// round-trips onto ModelMappingDTO.EnergyWhPerToken, is a measured write
// (stamps manual provenance), an UpdateMapping patch of it round-trips too,
// and a negative value is rejected on both the create and update paths.
func TestMappingEnergyWhPerTokenRoundTrip(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")
	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"})
	if err != nil {
		t.Fatalf("create app: %v", err)
	}

	created, err := svc.CreateMapping(context.Background(), ownerToken(), app.ID, CreateMappingRequest{
		GatewayModelName: "g",
		AppModelName:     "a",
		EnergyWhPerToken: 0.0025,
	})
	if err != nil {
		t.Fatalf("CreateMapping: %v", err)
	}
	if created.EnergyWhPerToken != 0.0025 {
		t.Fatalf("energy_wh_per_token = %v, want 0.0025", created.EnergyWhPerToken)
	}
	if created.MetricsSource != "manual" {
		t.Fatalf("metrics_source = %q, want manual (energy_wh_per_token was set)", created.MetricsSource)
	}
	if created.MetricsUpdatedAt == nil {
		t.Fatalf("metrics_updated_at not stamped after an energy_wh_per_token write")
	}

	// A mapping created without energy_wh_per_token defaults to 0 (unknown).
	plain, err := svc.CreateMapping(context.Background(), ownerToken(), app.ID, CreateMappingRequest{
		GatewayModelName: "plain",
		AppModelName:     "plain-app",
	})
	if err != nil {
		t.Fatalf("CreateMapping (plain): %v", err)
	}
	if plain.EnergyWhPerToken != 0 {
		t.Fatalf("plain energy_wh_per_token = %v, want 0 (unset)", plain.EnergyWhPerToken)
	}

	// UpdateMapping patches it to a distinct value and stamps provenance.
	energyVal := 0.0091
	patched, err := svc.UpdateMapping(context.Background(), ownerToken(), created.ID, UpdateMappingRequest{EnergyWhPerToken: &energyVal})
	if err != nil {
		t.Fatalf("UpdateMapping (energy_wh_per_token): %v", err)
	}
	if patched.EnergyWhPerToken != 0.0091 {
		t.Fatalf("patched energy_wh_per_token = %v, want 0.0091", patched.EnergyWhPerToken)
	}
	if patched.MetricsSource != "manual" {
		t.Fatalf("patched metrics_source = %q, want manual (energy_wh_per_token change)", patched.MetricsSource)
	}

	// Negative rejection on the CREATE path.
	if _, err := svc.CreateMapping(context.Background(), ownerToken(), app.ID, CreateMappingRequest{
		GatewayModelName: "neg", AppModelName: "neg-a", EnergyWhPerToken: -0.5,
	}); !errors.Is(err, ErrMappingMetricInvalid) {
		t.Fatalf("create negative energy_wh_per_token err = %v, want ErrMappingMetricInvalid", err)
	}

	// Negative rejection on the UPDATE path.
	negEnergy := -0.5
	if _, err := svc.UpdateMapping(context.Background(), ownerToken(), created.ID, UpdateMappingRequest{EnergyWhPerToken: &negEnergy}); !errors.Is(err, ErrMappingMetricInvalid) {
		t.Fatalf("update negative energy_wh_per_token err = %v, want ErrMappingMetricInvalid", err)
	}
}

// fakeLister is a test double for provider.ModelLister. It captures the upstream auth
// carried on the ctx so a test can assert the model-discovery call authenticates. The
// capture fields are mutex-guarded because a concurrent-reconcile test drives ListModels
// from several goroutines against one shared lister.
type fakeLister struct {
	models []string
	err    error

	mu            sync.Mutex
	gotAuthHeader string
	gotAuthToken  string
	gotAuthOK     bool
}

func (f *fakeLister) ListModels(ctx context.Context, target routing.Target) ([]string, error) {
	auth, ok := provider.UpstreamAuthFrom(ctx)
	f.mu.Lock()
	f.gotAuthOK = ok
	f.gotAuthHeader = auth.Header
	f.gotAuthToken = auth.Token
	f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	return f.models, nil
}

// auth returns the captured upstream credential under the lock (for sequential assertions).
func (f *fakeLister) auth() (header, token string, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gotAuthHeader, f.gotAuthToken, f.gotAuthOK
}

func newServerTestServiceWithLister(t *testing.T, now time.Time, lister provider.ModelLister) (*Service, *routing.MemoryStore) {
	t.Helper()
	dir := NewMemoryDirectory(auth.NewTokenStore())
	for _, u := range []string{"usr_admin", "usr_owner", "usr_other"} {
		if err := dir.CreateUser(context.Background(), store.User{ID: u, Email: u + "@example.test", DisplayName: u, Role: "user", Status: store.UserStatusActive, PreferredLanguage: "de", CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatalf("CreateUser %s: %v", u, err)
		}
	}
	seedServerTestGroups(t, dir, now)
	routeStore := routing.NewMemoryStore()
	svc := NewService(ServiceDeps{Users: dir, Groups: dir, Routes: routeStore, ModelLister: lister, Clock: func() time.Time { return now }})
	return svc, routeStore
}

func TestSyncApplicationModelsAddsFreshMappings(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestServiceWithLister(t, now, &fakeLister{models: []string{"a", "b"}})
	server := createTestServer(t, svc, "S", "s.example.test")
	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"})
	if err != nil {
		t.Fatalf("create app: %v", err)
	}

	result, err := svc.SyncApplicationModels(context.Background(), ownerToken(), app.ID)
	if err != nil {
		t.Fatalf("SyncApplicationModels: %v", err)
	}
	if result.Added != 2 || result.Disabled != 0 || result.Unchanged != 0 || result.Conflicted != 0 {
		t.Fatalf("result = %#v", result)
	}
	list, err := svc.ListMappings(context.Background(), ownerToken(), app.ID)
	if err != nil {
		t.Fatalf("ListMappings: %v", err)
	}
	if len(list.Data) != 2 {
		t.Fatalf("mappings = %#v", list.Data)
	}
	for _, m := range list.Data {
		if m.Status != routing.ServerStatusActive {
			t.Fatalf("mapping not active: %#v", m)
		}
		if m.GatewayModelName != m.AppModelName {
			t.Fatalf("expected 1:1 mapping, got %#v", m)
		}
	}
}

// TestReconcileApplicationModelsMTPHeuristicWritesALegacyRowAProbeCanReplace
// mirrors TestCreateMappingMTPHeuristicWritesALegacyRowAProbeCanReplace for
// the OTHER mapping write path that applies routing.IsMTPModelName:
// reconcileApplicationModels, i.e. the manual "Sync models" button and the
// background model_sync probe loop -- the automatic path most mappings
// arrive through (see that function's own "FOURTH mapping write path"
// comment). It used to set the since-dropped ModelMapping.IsMTP column from
// the heuristic and stop there. The scorer no longer reads the "mtp" row at
// all (the flat MTP bonus that once did is deleted); what survives is that
// the row this write path leaves behind is source LEGACY (rank 1), so a real
// detector reporting at the same rank can still replace it -- a manual row
// (rank 3) never could.
//
// Proved, like its CreateMapping twin, by driving the actual
// WritableCapabilityRows(detected, stored) call and the follow-up store
// write, then reading the row back -- not by inspecting the stored source
// alone, which would still pass even if WritableCapabilityRows had stopped
// permitting the replacement.
func TestReconcileApplicationModelsMTPHeuristicWritesALegacyRowAProbeCanReplace(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC)
	lister := &fakeLister{models: []string{"deepseek-v3", "qwen-coder"}}
	svc, routeStore := newServerTestServiceWithLister(t, now, lister)
	server := createTestServer(t, svc, "S", "s.example.test")
	app, err := svc.CreateApplication(ctx, ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"})
	if err != nil {
		t.Fatalf("create app: %v", err)
	}

	result, err := svc.SyncApplicationModels(ctx, ownerToken(), app.ID)
	if err != nil {
		t.Fatalf("SyncApplicationModels: %v", err)
	}
	if result.Added != 2 {
		t.Fatalf("result = %#v, want added=2", result)
	}

	mappings, err := routeStore.MappingsByApplication(ctx, app.ID)
	if err != nil {
		t.Fatalf("MappingsByApplication: %v", err)
	}
	var mtpMappingID string
	for _, m := range mappings {
		if m.AppModelName == "deepseek-v3" {
			mtpMappingID = m.ID
		}
	}
	if mtpMappingID == "" {
		t.Fatalf("no mapping found for deepseek-v3 among %#v", mappings)
	}

	// The row landed at the same rank CreateMapping uses for the identical
	// heuristic: legacy (rank 1).
	stored := routing.CapabilityRowsByName(mustMappingCapabilities(t, routeStore, mtpMappingID))
	if got := stored[routing.CapabilityMTP]; got.Verdict != routing.CapabilityYes || got.Source != routing.CapabilitySourceLegacy {
		t.Fatalf("heuristic mtp row = %+v, want yes/legacy (beatable by a probe)", got)
	}

	// A real detector reporting at the same rank must be allowed to correct
	// the name guess -- a manual row (rank 3) could never be touched this way.
	detected := []routing.CapabilityRow{{
		Capability: routing.CapabilityMTP, Verdict: routing.CapabilityNo,
		Source: routing.CapabilitySourceLlamaCppProps, CheckedAt: now.Add(time.Hour),
	}}
	writable := routing.WritableCapabilityRows(detected, stored)
	if len(writable) != 1 {
		t.Fatalf("detector-vs-legacy writable rows = %+v, want 1 (a real detector must be able to correct a name guess)", writable)
	}
	if err := routeStore.UpsertMappingCapabilities(ctx, mtpMappingID, writable); err != nil {
		t.Fatalf("UpsertMappingCapabilities (detector): %v", err)
	}

	// The replacement must actually land in the store -- not just be
	// permitted in the abstract by WritableCapabilityRows.
	after := routing.CapabilityRowsByName(mustMappingCapabilities(t, routeStore, mtpMappingID))
	if got := after[routing.CapabilityMTP]; got.Verdict != routing.CapabilityNo || got.Source != routing.CapabilitySourceLlamaCppProps {
		t.Fatalf("mtp row after detector write = %+v, want no/llama_cpp_props (the probe replaced the legacy guess)", got)
	}
}

func TestReconcileCarriesUpstreamToken(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	lister := &fakeLister{models: []string{"a"}}
	svc, routeStore := newServerTestServiceWithLister(t, now, lister)
	server := createTestServer(t, svc, "S", "s.example.test")
	appDTO, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"})
	if err != nil {
		t.Fatalf("create app: %v", err)
	}
	routeServer, err := routeStore.AIServerByID(context.Background(), server.ID)
	if err != nil {
		t.Fatalf("AIServerByID: %v", err)
	}
	app, err := routeStore.ApplicationByID(context.Background(), appDTO.ID)
	if err != nil {
		t.Fatalf("ApplicationByID: %v", err)
	}

	// Default header: a plain: token (openable without a cipher) → Authorization: Bearer.
	app.APIToken = "plain:sk-9"
	app.APITokenHeader = ""
	if _, err := svc.SyncApplicationModelsForApp(context.Background(), routeServer, app); err != nil {
		t.Fatalf("sync default header: %v", err)
	}
	if h, tok, ok := lister.auth(); !ok || tok != "sk-9" || h != "" {
		t.Fatalf("discovery auth = ok:%v header:%q token:%q, want ok:true header:\"\" token:sk-9", ok, h, tok)
	}

	// Custom header variant.
	app.APITokenHeader = "x-api-key"
	if _, err := svc.SyncApplicationModelsForApp(context.Background(), routeServer, app); err != nil {
		t.Fatalf("sync custom header: %v", err)
	}
	if h, tok, _ := lister.auth(); h != "x-api-key" || tok != "sk-9" {
		t.Fatalf("custom-header discovery auth = header:%q token:%q, want x-api-key/sk-9", h, tok)
	}

	// No token → no auth attached (fail-open / no-op — the pre-feature behavior).
	app.APIToken = ""
	app.APITokenHeader = ""
	if _, err := svc.SyncApplicationModelsForApp(context.Background(), routeServer, app); err != nil {
		t.Fatalf("sync no token: %v", err)
	}
	if h, tok, ok := lister.auth(); ok {
		t.Fatalf("expected no auth when token empty, got header:%q token:%q", h, tok)
	}
}

func TestSyncApplicationModelsForAppReconcilesWithoutPrincipal(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	lister := &fakeLister{models: []string{"a", "b"}}
	svc, routeStore := newServerTestServiceWithLister(t, now, lister)
	server := createTestServer(t, svc, "S", "s.example.test")
	appDTO, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"})
	if err != nil {
		t.Fatalf("create app: %v", err)
	}
	routeServer, err := routeStore.AIServerByID(context.Background(), server.ID)
	if err != nil {
		t.Fatalf("AIServerByID: %v", err)
	}
	app, err := routeStore.ApplicationByID(context.Background(), appDTO.ID)
	if err != nil {
		t.Fatalf("ApplicationByID: %v", err)
	}

	// System path: no auth.Token; server + app supplied directly (as the probe
	// loop has them in hand).
	result, err := svc.SyncApplicationModelsForApp(context.Background(), routeServer, app)
	if err != nil {
		t.Fatalf("SyncApplicationModelsForApp: %v", err)
	}
	if result.Added != 2 {
		t.Fatalf("result = %#v, want added=2", result)
	}
	mappings, err := routeStore.MappingsByApplication(context.Background(), app.ID)
	if err != nil {
		t.Fatalf("MappingsByApplication: %v", err)
	}
	if len(mappings) != 2 {
		t.Fatalf("mappings = %d, want 2", len(mappings))
	}

	// A second cycle with the same upstream is idempotent (all unchanged),
	// proving the reconcile is safe to run every interval.
	result, err = svc.SyncApplicationModelsForApp(context.Background(), routeServer, app)
	if err != nil {
		t.Fatalf("second SyncApplicationModelsForApp: %v", err)
	}
	if result.Unchanged != 2 || result.Added != 0 {
		t.Fatalf("second result = %#v, want unchanged=2 added=0", result)
	}

	// A listing error fails closed: ErrApplicationSyncFailed and no further
	// mapping changes.
	lister.err = errors.New("upstream down")
	if _, err := svc.SyncApplicationModelsForApp(context.Background(), routeServer, app); !errors.Is(err, ErrApplicationSyncFailed) {
		t.Fatalf("want ErrApplicationSyncFailed, got %v", err)
	}
}

func TestSyncApplicationModelsForAppSerializesGatewayNameConflict(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	// Two apps on one server whose upstreams serve the SAME model id (a redundant
	// backend). Concurrent reconciles must not both create an ACTIVE mapping for
	// it — the reconcileMu makes the per-server gateway-name check-then-act atomic.
	lister := &fakeLister{models: []string{"shared"}}
	svc, routeStore := newServerTestServiceWithLister(t, now, lister)
	server := createTestServer(t, svc, "S", "s.example.test")
	appA, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8001, Scheme: "https"})
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	appB, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8002, Scheme: "https"})
	if err != nil {
		t.Fatalf("create B: %v", err)
	}
	rs, err := routeStore.AIServerByID(context.Background(), server.ID)
	if err != nil {
		t.Fatalf("AIServerByID: %v", err)
	}
	ra, err := routeStore.ApplicationByID(context.Background(), appA.ID)
	if err != nil {
		t.Fatalf("ApplicationByID A: %v", err)
	}
	rb, err := routeStore.ApplicationByID(context.Background(), appB.ID)
	if err != nil {
		t.Fatalf("ApplicationByID B: %v", err)
	}

	var wg sync.WaitGroup
	for _, app := range []routing.Application{ra, rb} {
		wg.Add(1)
		go func(a routing.Application) {
			defer wg.Done()
			_, _ = svc.SyncApplicationModelsForApp(context.Background(), rs, a)
		}(app)
	}
	wg.Wait()

	mappings, err := routeStore.MappingsByServer(context.Background(), server.ID)
	if err != nil {
		t.Fatalf("MappingsByServer: %v", err)
	}
	active := 0
	for _, m := range mappings {
		if m.GatewayModelName == "shared" && m.Status == routing.ServerStatusActive {
			active++
		}
	}
	if active != 1 {
		t.Fatalf(`active mappings for "shared" on the server = %d, want exactly 1 (conflict serialized)`, active)
	}
}

func TestSyncApplicationModelsDedupesUpstream(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, routeStore := newServerTestServiceWithLister(t, now, &fakeLister{models: []string{"a", "a", "b"}})
	server := createTestServer(t, svc, "S", "s.example.test")
	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"})
	if err != nil {
		t.Fatalf("create app: %v", err)
	}

	result, err := svc.SyncApplicationModels(context.Background(), ownerToken(), app.ID)
	if err != nil {
		t.Fatalf("SyncApplicationModels: %v", err)
	}
	if result.Added != 2 || result.Disabled != 0 || result.Unchanged != 0 || result.Conflicted != 0 {
		t.Fatalf("result = %#v, want added=2 (duplicate collapsed)", result)
	}

	mappings, err := routeStore.MappingsByApplication(context.Background(), app.ID)
	if err != nil {
		t.Fatalf("MappingsByApplication: %v", err)
	}
	if len(mappings) != 2 {
		t.Fatalf("mappings = %#v, want 2 (one per distinct upstream id)", mappings)
	}
	countA := 0
	for _, m := range mappings {
		if m.AppModelName == "a" {
			countA++
		}
	}
	if countA != 1 {
		t.Fatalf("app_model_name %q rows = %d, want exactly 1", "a", countA)
	}
}

func TestSyncApplicationModelsUnchangedAndDisablesStale(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, routeStore := newServerTestServiceWithLister(t, now, &fakeLister{models: []string{"a", "c"}})
	server := createTestServer(t, svc, "S", "s.example.test")
	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"})
	if err != nil {
		t.Fatalf("create app: %v", err)
	}
	if err := routeStore.CreateMapping(context.Background(), routing.ModelMapping{
		ID: "map_seed_a", ApplicationID: app.ID, GatewayModelName: "a", AppModelName: "a",
		Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed mapping a: %v", err)
	}
	if err := routeStore.CreateMapping(context.Background(), routing.ModelMapping{
		ID: "map_seed_stale", ApplicationID: app.ID, GatewayModelName: "stale", AppModelName: "stale",
		Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed mapping stale: %v", err)
	}

	result, err := svc.SyncApplicationModels(context.Background(), ownerToken(), app.ID)
	if err != nil {
		t.Fatalf("SyncApplicationModels: %v", err)
	}
	if result.Added != 1 || result.Unchanged != 1 || result.Disabled != 1 || result.Conflicted != 0 {
		t.Fatalf("result = %#v", result)
	}

	mappings, err := routeStore.MappingsByApplication(context.Background(), app.ID)
	if err != nil {
		t.Fatalf("MappingsByApplication: %v", err)
	}
	if len(mappings) != 3 {
		t.Fatalf("mappings = %#v", mappings)
	}
	byAppName := map[string]routing.ModelMapping{}
	for _, m := range mappings {
		byAppName[m.AppModelName] = m
	}
	if byAppName["a"].Status != routing.ServerStatusActive {
		t.Fatalf("a should remain active: %#v", byAppName["a"])
	}
	if byAppName["c"].Status != routing.ServerStatusActive {
		t.Fatalf("c should be added active: %#v", byAppName["c"])
	}
	if byAppName["stale"].Status != routing.ServerStatusDisabled {
		t.Fatalf("stale should be disabled: %#v", byAppName["stale"])
	}
}

func TestSyncApplicationModelsGatewayNameClashWithAnotherAppDisablesAndConflicts(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestServiceWithLister(t, now, &fakeLister{models: []string{"shared"}})
	server := createTestServer(t, svc, "S", "s.example.test")
	app1, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"})
	if err != nil {
		t.Fatalf("create app1: %v", err)
	}
	app2, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderOllama, Port: 8001, Scheme: "http"})
	if err != nil {
		t.Fatalf("create app2: %v", err)
	}
	if _, err := svc.CreateMapping(context.Background(), ownerToken(), app1.ID, CreateMappingRequest{GatewayModelName: "shared", AppModelName: "shared-app1"}); err != nil {
		t.Fatalf("seed mapping app1: %v", err)
	}

	result, err := svc.SyncApplicationModels(context.Background(), ownerToken(), app2.ID)
	if err != nil {
		t.Fatalf("SyncApplicationModels: %v", err)
	}
	if result.Added != 0 || result.Conflicted != 1 || result.Unchanged != 0 || result.Disabled != 0 {
		t.Fatalf("result = %#v", result)
	}
	list, err := svc.ListMappings(context.Background(), ownerToken(), app2.ID)
	if err != nil {
		t.Fatalf("ListMappings app2: %v", err)
	}
	if len(list.Data) != 1 || list.Data[0].Status != routing.ServerStatusDisabled {
		t.Fatalf("app2 mappings = %#v", list.Data)
	}
}

func TestSyncApplicationModelsListerErrorAppliesNoChanges(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	listerErr := errors.New("boom")
	svc, routeStore := newServerTestServiceWithLister(t, now, &fakeLister{err: listerErr})
	server := createTestServer(t, svc, "S", "s.example.test")
	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"})
	if err != nil {
		t.Fatalf("create app: %v", err)
	}
	if err := routeStore.CreateMapping(context.Background(), routing.ModelMapping{
		ID: "map_seed", ApplicationID: app.ID, GatewayModelName: "a", AppModelName: "a",
		Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed mapping: %v", err)
	}

	if _, err := svc.SyncApplicationModels(context.Background(), ownerToken(), app.ID); !errors.Is(err, ErrApplicationSyncFailed) {
		t.Fatalf("sync err = %v, want ErrApplicationSyncFailed", err)
	}
	mappings, err := routeStore.MappingsByApplication(context.Background(), app.ID)
	if err != nil {
		t.Fatalf("MappingsByApplication: %v", err)
	}
	if len(mappings) != 1 || mappings[0].Status != routing.ServerStatusActive {
		t.Fatalf("mapping changed despite lister error: %#v", mappings)
	}
}

func TestSyncApplicationModelsNilListerFails(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")
	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"})
	if err != nil {
		t.Fatalf("create app: %v", err)
	}
	if _, err := svc.SyncApplicationModels(context.Background(), ownerToken(), app.ID); !errors.Is(err, ErrApplicationSyncFailed) {
		t.Fatalf("nil lister sync err = %v, want ErrApplicationSyncFailed", err)
	}
}

func TestSyncApplicationModelsNonOwnerNonAdminNotFound(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestServiceWithLister(t, now, &fakeLister{models: []string{"a"}})
	server := createTestServer(t, svc, "S", "s.example.test")
	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"})
	if err != nil {
		t.Fatalf("create app: %v", err)
	}
	if _, err := svc.SyncApplicationModels(context.Background(), otherToken(), app.ID); !errors.Is(err, ErrApplicationNotFound) {
		t.Fatalf("non-owner sync err = %v, want ErrApplicationNotFound", err)
	}
}

// newServerTestServiceWithCipher mirrors newServerTestService but wires a real
// cipher (and optional volatile flag) so SealSecret uses the enc:/plain: branches.
func newServerTestServiceWithCipher(t *testing.T, now time.Time, cipher *capture.Cipher, volatile bool) (*Service, *routing.MemoryStore) {
	t.Helper()
	dir := NewMemoryDirectory(auth.NewTokenStore())
	for _, u := range []string{"usr_admin", "usr_owner", "usr_other"} {
		if err := dir.CreateUser(context.Background(), store.User{ID: u, Email: u + "@example.test", DisplayName: u, Role: "user", Status: store.UserStatusActive, PreferredLanguage: "de", CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatalf("CreateUser %s: %v", u, err)
		}
	}
	seedServerTestGroups(t, dir, now)
	routeStore := routing.NewMemoryStore()
	svc := NewService(ServiceDeps{Users: dir, Groups: dir, Routes: routeStore, Cipher: cipher, SettingsVolatile: volatile, Clock: func() time.Time { return now }})
	return svc, routeStore
}

// TestApplicationPathSuffixAndTokenRoundTripEnc: with a cipher the app path
// suffix + header round-trip through the DTO, api_token_set flips true, the
// token is sealed (enc:) at rest, and the raw token NEVER appears in the DTO.
func TestApplicationPathSuffixAndTokenRoundTripEnc(t *testing.T) {
	now := time.Date(2026, 7, 24, 12, 0, 0, 0, time.UTC)
	svc, routeStore := newServerTestServiceWithCipher(t, now, newTestCipher(t), false)
	server := createTestServer(t, svc, "S", "s.example.test")

	const rawToken = "sk-secret-xyz-789"
	dto, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type:           routing.ProviderVLLM,
		Port:           8000,
		Scheme:         "https",
		AppPathSuffix:  "  v1beta/ ",
		APIToken:       rawToken,
		APITokenHeader: "x-api-key",
	})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}
	if dto.AppPathSuffix != "v1beta/" {
		t.Fatalf("app_path_suffix = %q, want trimmed %q", dto.AppPathSuffix, "v1beta/")
	}
	if !dto.APITokenSet {
		t.Fatalf("api_token_set = false, want true after setting a token")
	}
	if dto.APITokenHeader != "x-api-key" {
		t.Fatalf("api_token_header = %q, want x-api-key", dto.APITokenHeader)
	}
	assertNoRawToken(t, dto, rawToken)

	// Endpoint reflects the app path suffix appended to the origin.
	if dto.Endpoint != "https://s.example.test:8000/v1beta" {
		t.Fatalf("endpoint = %q, want app-path-suffix appended", dto.Endpoint)
	}

	// The token is sealed (enc:) at rest — never stored in plaintext.
	stored, err := routeStore.ApplicationByID(context.Background(), dto.ID)
	if err != nil {
		t.Fatalf("ApplicationByID: %v", err)
	}
	if !strings.HasPrefix(stored.APIToken, "enc:") {
		t.Fatalf("stored APIToken = %q, want enc: prefix (sealed)", stored.APIToken)
	}
	if strings.Contains(stored.APIToken, rawToken) {
		t.Fatalf("stored APIToken leaks the raw token")
	}

	// Reload via GetApplication → same DTO shape, still no raw token.
	got, err := svc.GetApplication(context.Background(), ownerToken(), dto.ID)
	if err != nil {
		t.Fatalf("GetApplication: %v", err)
	}
	if got.AppPathSuffix != "v1beta/" || !got.APITokenSet || got.APITokenHeader != "x-api-key" {
		t.Fatalf("reloaded dto = %#v", got)
	}
	assertNoRawToken(t, got, rawToken)
}

// TestApplicationTokenPlainFallbackVolatile: without a cipher on a volatile
// store, the token is stored plain: (never enc:), api_token_set is still true,
// and the DTO never exposes the raw value.
func TestApplicationTokenPlainFallbackVolatile(t *testing.T) {
	now := time.Date(2026, 7, 24, 12, 0, 0, 0, time.UTC)
	svc, routeStore := newServerTestServiceWithCipher(t, now, nil, true)
	server := createTestServer(t, svc, "S", "s.example.test")

	const rawToken = "sk-plain-abc"
	dto, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 8000, Scheme: "https", APIToken: rawToken,
	})
	if err != nil {
		t.Fatalf("CreateApplication (volatile): %v", err)
	}
	if !dto.APITokenSet {
		t.Fatalf("api_token_set = false, want true")
	}
	assertNoRawToken(t, dto, rawToken)

	stored, err := routeStore.ApplicationByID(context.Background(), dto.ID)
	if err != nil {
		t.Fatalf("ApplicationByID: %v", err)
	}
	if stored.APIToken != "plain:"+rawToken {
		t.Fatalf("stored APIToken = %q, want plain:%s", stored.APIToken, rawToken)
	}
}

// TestCreateApplicationTokenDiskWithoutKeyRejected: a disk store (non-volatile)
// with no cipher refuses to persist a plaintext token BEFORE any store write.
func TestCreateApplicationTokenDiskWithoutKeyRejected(t *testing.T) {
	now := time.Date(2026, 7, 24, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestServiceWithCipher(t, now, nil, false) // no cipher, not volatile
	server := createTestServer(t, svc, "S", "s.example.test")

	if _, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 8000, Scheme: "https", APIToken: "sk-x",
	}); !errors.Is(err, capture.ErrKeyRequired) {
		t.Fatalf("disk-without-key create err = %v, want capture.ErrKeyRequired", err)
	}
}

// TestUpdateApplicationTokenSentinel exercises the keep/clear/replace sentinel on
// the write-only token and the keep/clear semantics on the header.
func TestUpdateApplicationTokenSentinel(t *testing.T) {
	now := time.Date(2026, 7, 24, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestServiceWithCipher(t, now, newTestCipher(t), false)
	server := createTestServer(t, svc, "S", "s.example.test")

	const firstToken = "sk-first"
	dto, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 8000, Scheme: "https",
		APIToken: firstToken, APITokenHeader: "x-api-key", AppPathSuffix: "a",
	})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}
	if !dto.APITokenSet {
		t.Fatalf("precondition: api_token_set should be true")
	}

	// nil token pointer + a benign field change ⇒ KEEP the stored token.
	kept, err := svc.UpdateApplication(context.Background(), ownerToken(), dto.ID, UpdateApplicationRequest{
		Priority: intPtr(3),
	})
	if err != nil {
		t.Fatalf("UpdateApplication (keep): %v", err)
	}
	if !kept.APITokenSet {
		t.Fatalf("nil token pointer should KEEP the token; api_token_set = false")
	}
	if kept.APITokenHeader != "x-api-key" {
		t.Fatalf("nil header pointer should KEEP the header; got %q", kept.APITokenHeader)
	}

	// value ⇒ REPLACE.
	const secondToken = "sk-second-replaced"
	replaced, err := svc.UpdateApplication(context.Background(), ownerToken(), dto.ID, UpdateApplicationRequest{
		APIToken: strPtr(secondToken),
	})
	if err != nil {
		t.Fatalf("UpdateApplication (replace): %v", err)
	}
	if !replaced.APITokenSet {
		t.Fatalf("value should keep api_token_set true")
	}
	assertNoRawToken(t, replaced, secondToken)
	assertNoRawToken(t, replaced, firstToken)

	// "" ⇒ CLEAR the token; "" ⇒ CLEAR the header.
	cleared, err := svc.UpdateApplication(context.Background(), ownerToken(), dto.ID, UpdateApplicationRequest{
		APIToken: strPtr(""), APITokenHeader: strPtr(""),
	})
	if err != nil {
		t.Fatalf("UpdateApplication (clear): %v", err)
	}
	if cleared.APITokenSet {
		t.Fatalf("empty token should CLEAR; api_token_set = true")
	}
	if cleared.APITokenHeader != "" {
		t.Fatalf("empty header should CLEAR; got %q", cleared.APITokenHeader)
	}
}

func TestApplicationPathAndHeaderValidation(t *testing.T) {
	now := time.Date(2026, 7, 24, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestServiceWithCipher(t, now, newTestCipher(t), false)
	server := createTestServer(t, svc, "S", "s.example.test")

	// create: path suffix that looks like a URL is rejected.
	if _, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 8000, Scheme: "https", AppPathSuffix: "http://evil.example",
	}); !errors.Is(err, ErrPathSuffixInvalid) {
		t.Fatalf("create bad path err = %v, want ErrPathSuffixInvalid", err)
	}
	// create: illegal header name is rejected.
	if _, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 8001, Scheme: "https", APITokenHeader: "bad header!",
	}); !errors.Is(err, ErrApplicationTokenHeaderInvalid) {
		t.Fatalf("create bad header err = %v, want ErrApplicationTokenHeaderInvalid", err)
	}

	// A valid app to update.
	dto, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderVLLM, Port: 8002, Scheme: "https",
	})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}
	// update: bad path suffix.
	if _, err := svc.UpdateApplication(context.Background(), ownerToken(), dto.ID, UpdateApplicationRequest{
		AppPathSuffix: strPtr("ftp://x"),
	}); !errors.Is(err, ErrPathSuffixInvalid) {
		t.Fatalf("update bad path err = %v, want ErrPathSuffixInvalid", err)
	}
	// update: bad header name.
	if _, err := svc.UpdateApplication(context.Background(), ownerToken(), dto.ID, UpdateApplicationRequest{
		APITokenHeader: strPtr("x api key"),
	}); !errors.Is(err, ErrApplicationTokenHeaderInvalid) {
		t.Fatalf("update bad header err = %v, want ErrApplicationTokenHeaderInvalid", err)
	}
}

// assertNoRawToken marshals the DTO to JSON (the wire representation) and fails
// if the raw token appears anywhere — the token value must be write-only.
func assertNoRawToken(t *testing.T, dto ApplicationDTO, rawToken string) {
	t.Helper()
	blob, err := json.Marshal(dto)
	if err != nil {
		t.Fatalf("json.Marshal(dto): %v", err)
	}
	if strings.Contains(string(blob), rawToken) {
		t.Fatalf("DTO JSON leaks the raw token: %s", blob)
	}
}

// TestCreateApplicationResponsesLiveTimingsDefaultsByUpstreamKind pins
// decision (d)'s create-path default for EVERY type normalizeApplicationType
// accepts, with the key ABSENT: a newly created application on an upstream
// kind whose /v1/responses implementation actually ANSWERS the live-progress
// parameter starts with the opt-in ON, and every other kind gets the DDL
// default (off).
//
// Six rows, not seven: normalizeApplicationType's set is closed at
// ollama/vllm/llama_cpp/llama_swap/litellm/server_agent (its switch has one
// case per accepted type and returns ErrApplicationTypeInvalid by default),
// and "mock" is NOT in it -- a `"type":"mock"` body dies on
// ErrApplicationTypeInvalid long before anything this test covers, so a mock
// row would prove nothing about the default.
// routing.ProviderMock's false is pinned where it is reachable, in routing's
// own TestLiveTimingsCapableKind.
//
// The rows deliberately DISAGREE: one wants true, five want false. A table
// where every row expects the same value passes against an implementation
// that ignores the kind entirely.
//
// server_agent is false and cannot be anything else at this point: such an
// application has no binary, no spec type and no mappings yet -- runtime specs
// are per-mapping and are created later by PutRuntimeSpec, which applies the
// per-kind default from the spec's OWN resolved type (Task 7). Asking this
// path to guess would be asking it about a runtime that does not exist.
func TestCreateApplicationResponsesLiveTimingsDefaultsByUpstreamKind(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")

	cases := []struct {
		appType string
		port    int
		want    bool
	}{
		{routing.ProviderLlamaCPP, 8200, true},
		// vllm was true here until 2026-09-12, when a streamed vLLM
		// /v1/responses request carrying timings_per_token was measured to
		// produce 48 frames and zero timings objects: the key is accepted and
		// inert, so defaulting the opt-in on promised a number that never
		// arrives. internal/provider's GATE still lists vllm, for the pair it
		// sends on /v1/chat/completions.
		{routing.ProviderVLLM, 8201, false},
		{routing.ProviderOllama, 8202, false},
		{routing.ProviderLlamaSwap, 8203, false},
		{routing.ProviderLiteLLM, 8204, false},
		// At most one server_agent application per server
		// (serverAgentApplicationExistsOnServer), so exactly one row may carry
		// it -- and this server is not ManagedRuntimeOnly, so the other five
		// types are accepted on it too.
		{routing.ProviderServerAgent, 8205, false},
	}
	for _, tc := range cases {
		t.Run(tc.appType, func(t *testing.T) {
			dto, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
				Type: tc.appType, Port: tc.port, Scheme: "http",
				// ResponsesLiveTimingsEnabled absent on purpose.
			})
			if err != nil {
				t.Fatalf("CreateApplication(%s): %v", tc.appType, err)
			}
			if dto.ResponsesLiveTimingsEnabled != tc.want {
				t.Fatalf("%s: ResponsesLiveTimingsEnabled = %v, want %v", tc.appType, dto.ResponsesLiveTimingsEnabled, tc.want)
			}
		})
	}
}

// TestCreateApplicationResponsesLiveTimingsAbsentIsNotFalse is the pointer's
// whole purpose in one test: an ABSENT key takes the kind-dependent default
// (true on llama_cpp), an EXPLICIT false is honoured. With a plain bool on
// CreateApplicationRequest those two are the SAME request, so one of the two
// assertions below must fail -- which is exactly what mutation (b) shows.
//
// Both halves are reloaded through GetApplication, so this pins what was
// STORED rather than what the write path happened to echo.
func TestCreateApplicationResponsesLiveTimingsAbsentIsNotFalse(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")

	absent, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderLlamaCPP, Port: 8210, Scheme: "http",
	})
	if err != nil {
		t.Fatalf("create with the key absent: %v", err)
	}
	if !absent.ResponsesLiveTimingsEnabled {
		t.Fatalf("absent key on llama_cpp = false, want true (the kind-dependent default)")
	}

	explicitFalse, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderLlamaCPP, Port: 8211, Scheme: "http",
		ResponsesLiveTimingsEnabled: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("create with an explicit false: %v", err)
	}
	if explicitFalse.ResponsesLiveTimingsEnabled {
		t.Fatalf("explicit false on llama_cpp = true, want false (the default must not override an explicit value)")
	}

	reloadedAbsent, err := svc.GetApplication(context.Background(), ownerToken(), absent.ID)
	if err != nil {
		t.Fatalf("reload the absent-key application: %v", err)
	}
	if !reloadedAbsent.ResponsesLiveTimingsEnabled {
		t.Fatalf("stored value for the absent key = false, want true")
	}
	reloadedFalse, err := svc.GetApplication(context.Background(), ownerToken(), explicitFalse.ID)
	if err != nil {
		t.Fatalf("reload the explicit-false application: %v", err)
	}
	if reloadedFalse.ResponsesLiveTimingsEnabled {
		t.Fatalf("stored value for the explicit false = true, want false")
	}
}

// TestCreateApplicationResponsesLiveTimingsHonoursAnExplicitFalseOnAnIncapableKind
// pins the half of decision (e) that is NOT a refusal: an explicit false asks
// for nothing the kind cannot do, so it is honoured on every kind, incapable
// ones included.
func TestCreateApplicationResponsesLiveTimingsHonoursAnExplicitFalseOnAnIncapableKind(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")

	dto, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderLiteLLM, Port: 8220, Scheme: "http",
		ResponsesLiveTimingsEnabled: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("explicit false on litellm was refused: %v", err)
	}
	if dto.ResponsesLiveTimingsEnabled {
		t.Fatalf("ResponsesLiveTimingsEnabled = true, want false")
	}
	reloaded, err := svc.GetApplication(context.Background(), ownerToken(), dto.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if reloaded.ResponsesLiveTimingsEnabled {
		t.Fatalf("stored value = true, want false")
	}
}

// TestCreateApplicationResponsesLiveTimingsRejectsTrueOnAnIncapableKind pins
// decision (e)'s create half: an EXPLICIT true on a kind that cannot honour it
// is REFUSED naming the kind, not quietly stored as false. A 200 that stores
// something other than what it was asked to store is a write that lies about
// its result -- ErrApplicationProxyExcludedPortConflict's own argument.
//
// Create is ALWAYS the 400 sentinel and never the 409 one:
// CreateApplicationRequest.Type is a plain string, so the type this refusal
// names is always the caller's own, on every create and for every kind, and
// there is no prior state for anything to conflict with. The
// !errors.Is(...Conflict) assertion is what holds that line.
//
// The "nothing was stored" assertion is what distinguishes a refusal from a
// rewrite, so it is not optional: mutation (c) -- the silent normalisation
// this task replaced -- fails on the error AND on that count.
func TestCreateApplicationResponsesLiveTimingsRejectsTrueOnAnIncapableKind(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")

	_, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderLiteLLM, Port: 8230, Scheme: "http",
		ResponsesLiveTimingsEnabled: boolPtr(true),
	})
	// t.Errorf, not t.Fatalf: the four assertions are independent, and the
	// "nothing was stored" one below is the whole point -- a silent rewrite
	// must be reported as a REFUSAL failure and as a WRITE failure in the same
	// run, not hidden behind the first fatal.
	if !errors.Is(err, ErrApplicationResponsesLiveTimingsUnsupported) {
		t.Errorf("err = %v, want ErrApplicationResponsesLiveTimingsUnsupported", err)
	}
	if errors.Is(err, ErrApplicationResponsesLiveTimingsConflict) {
		t.Errorf("err = %v, must NOT be the 409 conflict sentinel: a create has no prior state to conflict with", err)
	}
	if err == nil || !strings.Contains(err.Error(), routing.ProviderLiteLLM) {
		t.Errorf("err = %v, want the offending kind %q named in the message", err, routing.ProviderLiteLLM)
	}
	list, listErr := svc.ListApplications(context.Background(), ownerToken(), server.ID)
	if listErr != nil {
		t.Fatalf("ListApplications: %v", listErr)
	}
	if len(list.Data) != 0 {
		t.Fatalf("a refused create stored %d application(s): %#v", len(list.Data), list.Data)
	}
}

// TestUpdateApplicationResponsesLiveTimingsKeepsIfNil is the house keep-if-nil
// discipline for this field, mirroring
// TestUpdateApplicationPartialUpdatePreservesOtherFields: a PATCH that touches
// only Port leaves the stored opt-in exactly as it was.
func TestUpdateApplicationResponsesLiveTimingsKeepsIfNil(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")

	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderLlamaCPP, Port: 8240, Scheme: "http",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if !app.ResponsesLiveTimingsEnabled {
		t.Fatalf("precondition: created llama_cpp application has the flag off")
	}
	newPort := 8241
	upd, err := svc.UpdateApplication(context.Background(), ownerToken(), app.ID, UpdateApplicationRequest{Port: &newPort})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if !upd.ResponsesLiveTimingsEnabled {
		t.Fatalf("a PATCH that says nothing about the flag cleared it")
	}
	if upd.Port != newPort {
		t.Fatalf("port = %d, want %d", upd.Port, newPort)
	}
	reloaded, err := svc.GetApplication(context.Background(), ownerToken(), app.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if !reloaded.ResponsesLiveTimingsEnabled {
		t.Fatalf("stored value = false, want the preserved true")
	}
}

// TestUpdateApplicationResponsesLiveTimingsFlipsBothWays pins that a non-nil
// value is written in both directions on a capable kind -- the ordinary
// operator toggle.
func TestUpdateApplicationResponsesLiveTimingsFlipsBothWays(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")

	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderLlamaCPP, Port: 8250, Scheme: "http",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	off, err := svc.UpdateApplication(context.Background(), ownerToken(), app.ID, UpdateApplicationRequest{
		ResponsesLiveTimingsEnabled: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("update to false: %v", err)
	}
	if off.ResponsesLiveTimingsEnabled {
		t.Fatalf("explicit false was not stored")
	}
	if reloaded, err := svc.GetApplication(context.Background(), ownerToken(), app.ID); err != nil {
		t.Fatalf("reload after false: %v", err)
	} else if reloaded.ResponsesLiveTimingsEnabled {
		t.Fatalf("stored value after the explicit false = true")
	}
	on, err := svc.UpdateApplication(context.Background(), ownerToken(), app.ID, UpdateApplicationRequest{
		ResponsesLiveTimingsEnabled: boolPtr(true),
	})
	if err != nil {
		t.Fatalf("update to true: %v", err)
	}
	if !on.ResponsesLiveTimingsEnabled {
		t.Fatalf("explicit true was not stored")
	}
	if reloaded, err := svc.GetApplication(context.Background(), ownerToken(), app.ID); err != nil {
		t.Fatalf("reload after true: %v", err)
	} else if !reloaded.ResponsesLiveTimingsEnabled {
		t.Fatalf("stored value after the explicit true = false")
	}
}

// TestUpdateApplicationRetypeAwayFromACapableKindClearsResponsesLiveTimings
// pins the CLEAR: a retype that says nothing about the flag has asserted
// nothing, so a stored true that the resulting type can no longer honour is
// cleared rather than left behind as an "on but inert" state. That is what
// lets part 2 ship a switch with no indicator explaining why it does nothing.
//
// The pre-PATCH true is asserted explicitly: a clearing test that only checks
// the post state passes against a field that was never set in the first place.
func TestUpdateApplicationRetypeAwayFromACapableKindClearsResponsesLiveTimings(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")

	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderLlamaCPP, Port: 8260, Scheme: "http",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	before, err := svc.GetApplication(context.Background(), ownerToken(), app.ID)
	if err != nil {
		t.Fatalf("reload before the PATCH: %v", err)
	}
	if !before.ResponsesLiveTimingsEnabled {
		t.Fatalf("precondition: the stored value is already false, so a clear would prove nothing")
	}

	if _, err := svc.UpdateApplication(context.Background(), ownerToken(), app.ID, UpdateApplicationRequest{
		Type: strPtr(routing.ProviderLiteLLM),
	}); err != nil {
		t.Fatalf("retype to litellm: %v", err)
	}
	after, err := svc.GetApplication(context.Background(), ownerToken(), app.ID)
	if err != nil {
		t.Fatalf("reload after the PATCH: %v", err)
	}
	if after.Type != routing.ProviderLiteLLM {
		t.Fatalf("type = %q, want %q", after.Type, routing.ProviderLiteLLM)
	}
	if after.ResponsesLiveTimingsEnabled {
		t.Fatalf("a retype away from a capable kind left the opt-in on for %q", after.Type)
	}
}

// TestUpdateApplicationRetypeAndAssertTrueInOneBodyIsRejected pins the 400
// shape of the refusal: the request supplied the incapable type itself, so the
// body is self-contradictory on its own terms and needs no stored state to
// judge. The refusal is measured against the RESULTING type -- litellm, the
// new one -- not against the old capable llama_cpp.
//
// It also pins that a refused PATCH writes NOTHING: not the flag, and not the
// type either. The refusal lives in the validate-before-mutate block for
// exactly that reason.
func TestUpdateApplicationRetypeAndAssertTrueInOneBodyIsRejected(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")

	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderLlamaCPP, Port: 8270, Scheme: "http",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if !app.ResponsesLiveTimingsEnabled {
		t.Fatalf("precondition: created llama_cpp application has the flag off")
	}

	_, err = svc.UpdateApplication(context.Background(), ownerToken(), app.ID, UpdateApplicationRequest{
		Type:                        strPtr(routing.ProviderLiteLLM),
		ResponsesLiveTimingsEnabled: boolPtr(true),
	})
	// t.Errorf for the same reason as the create refusal above: the two state
	// assertions below must still run when the refusal itself is missing.
	if !errors.Is(err, ErrApplicationResponsesLiveTimingsUnsupported) {
		t.Errorf("err = %v, want ErrApplicationResponsesLiveTimingsUnsupported (the request supplied the type)", err)
	}
	if errors.Is(err, ErrApplicationResponsesLiveTimingsConflict) {
		t.Errorf("err = %v, must NOT be the 409 conflict sentinel: this body named the offending type itself", err)
	}
	if err == nil || !strings.Contains(err.Error(), routing.ProviderLiteLLM) {
		t.Errorf("err = %v, want the RESULTING kind %q named in the message", err, routing.ProviderLiteLLM)
	}
	reloaded, err := svc.GetApplication(context.Background(), ownerToken(), app.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if reloaded.Type != routing.ProviderLlamaCPP {
		t.Errorf("a refused PATCH wrote the type anyway: %q, want %q", reloaded.Type, routing.ProviderLlamaCPP)
	}
	if !reloaded.ResponsesLiveTimingsEnabled {
		t.Errorf("a refused PATCH cleared the stored flag")
	}
}

// TestUpdateApplicationResponsesLiveTimingsRejectsTrueOnAStoredIncapableKind
// proves two separate things at once.
//
// First, the rule is phrased over the RESULTING type, not over a retype: there
// is no transition in this request at all, and it is still refused, because
// the stored ollama cannot honour the flag.
//
// Second, the two refusal shapes return DIFFERENT sentinels. Here the
// offending type is the stored one and the request does not change it, so the
// body is well-formed and collides with the application's own state: the 409
// ...Conflict sentinel, the reading ErrServerManagedRuntimeOnly already
// established for this table. Paired with
// TestUpdateApplicationRetypeAndAssertTrueInOneBodyIsRejected's opposite
// assertion, this is what catches the likely slip -- ONE sentinel returned for
// both shapes -- inside the service, before the wire test sees it.
func TestUpdateApplicationResponsesLiveTimingsRejectsTrueOnAStoredIncapableKind(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")

	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderOllama, Port: 8280, Scheme: "http",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if app.ResponsesLiveTimingsEnabled {
		t.Fatalf("precondition: ollama must not default the flag on")
	}

	_, err = svc.UpdateApplication(context.Background(), ownerToken(), app.ID, UpdateApplicationRequest{
		ResponsesLiveTimingsEnabled: boolPtr(true),
	})
	if !errors.Is(err, ErrApplicationResponsesLiveTimingsConflict) {
		t.Errorf("err = %v, want ErrApplicationResponsesLiveTimingsConflict (the incapable type is the stored one)", err)
	}
	if errors.Is(err, ErrApplicationResponsesLiveTimingsUnsupported) {
		t.Errorf("err = %v, must NOT be the 400 sentinel: this request is well-formed and sent no type at all", err)
	}
	if err == nil || !strings.Contains(err.Error(), routing.ProviderOllama) {
		t.Errorf("err = %v, want the stored kind %q named in the message", err, routing.ProviderOllama)
	}
	reloaded, err := svc.GetApplication(context.Background(), ownerToken(), app.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if reloaded.ResponsesLiveTimingsEnabled {
		t.Fatalf("a refused PATCH stored the true anyway")
	}
}

// TestUpdateApplicationResponsesLiveTimingsRestatingTheSameIncapableTypeIsTheRequestsOwnAssertion
// pins WHY the status branch is read off req.Type != nil rather than off a
// value comparison. Nothing changes about this row -- the PATCH restates the
// ollama it already had -- yet the request still SUPPLIED the type it is being
// judged against, so it is the 400 shape.
//
// Written as `req.Type != nil && *req.Type != app.Type` instead, the branch
// would answer 409 here and no other test in this file would notice, because
// every other leg either omits "type" or changes it. It would also drop the
// portal's own saves into the 409 arm: ApplicationSection.tsx's buildBody()
// restates "type" on every save.
func TestUpdateApplicationResponsesLiveTimingsRestatingTheSameIncapableTypeIsTheRequestsOwnAssertion(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")

	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderOllama, Port: 8290, Scheme: "http",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	_, err = svc.UpdateApplication(context.Background(), ownerToken(), app.ID, UpdateApplicationRequest{
		Type:                        strPtr(routing.ProviderOllama),
		ResponsesLiveTimingsEnabled: boolPtr(true),
	})
	if !errors.Is(err, ErrApplicationResponsesLiveTimingsUnsupported) {
		t.Fatalf("err = %v, want ErrApplicationResponsesLiveTimingsUnsupported: the request supplied the type it is judged against, unchanged or not", err)
	}
	if errors.Is(err, ErrApplicationResponsesLiveTimingsConflict) {
		t.Fatalf("err = %v, must NOT be the 409 sentinel: the status is read off req.Type != nil, not off a value comparison", err)
	}
}

// TestUpdateApplicationRetypeToACapableKindDoesNotSwitchItOn scopes decision
// (d)'s kind-dependent 1 to CREATE: a retype TO llama_cpp must not silently
// switch a feature on for an operator who never asked for it. The clear is
// one-directional on purpose -- it removes an impossible true, it does not
// install a possible one.
func TestUpdateApplicationRetypeToACapableKindDoesNotSwitchItOn(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")

	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderOllama, Port: 8300, Scheme: "http",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	upd, err := svc.UpdateApplication(context.Background(), ownerToken(), app.ID, UpdateApplicationRequest{
		Type: strPtr(routing.ProviderLlamaCPP),
	})
	if err != nil {
		t.Fatalf("retype to llama_cpp: %v", err)
	}
	if upd.Type != routing.ProviderLlamaCPP {
		t.Fatalf("type = %q, want %q", upd.Type, routing.ProviderLlamaCPP)
	}
	if upd.ResponsesLiveTimingsEnabled {
		t.Fatalf("a retype to a capable kind switched the opt-in on by itself")
	}
	reloaded, err := svc.GetApplication(context.Background(), ownerToken(), app.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if reloaded.ResponsesLiveTimingsEnabled {
		t.Fatalf("stored value = true after a bare retype, want the preserved false")
	}
}

// TestApplicationDTOCarriesResponsesLiveTimings guards the hand-written
// applicationDTO mapper, where a field present on the DTO but missing from the
// mapper is the Go zero value on the wire, with no compile error and a 200 OK.
// The row is seeded straight through the routes store -- the same direct-store
// seeding seedServerAgentApplication uses, and for the same reason -- so this
// reads the mapper rather than the write path that produced the value.
//
// It is NOT the only guard on that mapper, and an earlier version of this
// comment claimed it was. Measured by deleting the mapper's
// ResponsesLiveTimingsEnabled line and running both full packages: NINE tests
// fail -- eight in internal/portal (the two create tests, the two update
// value tests, two of the three retype tests -- the third asserts false, so
// the zero value satisfies it -- the stored-row clear test and this one) and
// one in internal/gateway (TestPortalApplicationLiveTimingsJSONKeyReachesThe-
// Wire). Every create and update test reads the mapper too, because
// CreateApplication and UpdateApplication both return applicationDTO. What is
// exclusive to this test is the SEED: it is the only one whose row was written
// outside the service, so it still speaks if the write path's whole resolution
// is gone -- the same division of labour its spec-side twin,
// TestRuntimeSpecDTOCarriesResponsesLiveTimings, records.
//
// Both read paths are checked, because ListApplications and GetApplication
// are two separate call sites of the same mapper.
func TestApplicationDTOCarriesResponsesLiveTimings(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, routeStore := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")

	if err := routeStore.CreateApplication(context.Background(), routing.Application{
		ID: "app_dto_lt", ServerID: server.ID, Type: routing.ProviderLlamaCPP, Port: 8310,
		Scheme: "http", APIFlavors: []string{routing.APIFlavorOpenAI}, Status: routing.ServerStatusActive,
		ResponsesLiveTimingsEnabled: true, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed application: %v", err)
	}

	got, err := svc.GetApplication(context.Background(), ownerToken(), "app_dto_lt")
	if err != nil {
		t.Fatalf("GetApplication: %v", err)
	}
	if !got.ResponsesLiveTimingsEnabled {
		t.Fatalf("GetApplication dropped the stored true (applicationDTO is missing the field)")
	}
	list, err := svc.ListApplications(context.Background(), ownerToken(), server.ID)
	if err != nil {
		t.Fatalf("ListApplications: %v", err)
	}
	if len(list.Data) != 1 {
		t.Fatalf("listed %d applications, want 1", len(list.Data))
	}
	if !list.Data[0].ResponsesLiveTimingsEnabled {
		t.Fatalf("ListApplications dropped the stored true (applicationDTO is missing the field)")
	}
}

// TestCreateApplicationLiveTimingsRefusalRunsAfterThePreExistingValidations
// pins the ORDER of the live-timings refusal relative to the checks that
// shipped before it, on the create path.
//
// The refusal is brand new; every check in this test is not. A new check
// placed ahead of them does not merely add a rejection -- it CHANGES the
// answer to a body that was already invalid, and the change is silent because
// the body is still refused, just with a different status and code. All THREE
// legs below would pass with the refusal in either position if they asserted
// only "some error"; they assert the SPECIFIC pre-existing error precisely
// because that is the part the ordering decides.
//
// Leg 1 is the expensive one: ErrServerAgentApplicationExists is a 409, so a
// refusal running first rewrites a shipped 409 into this 400. Leg 2 is a 400
// whose CODE would change. Leg 3 is ErrApplicationProxyExcludedPortConflict,
// a second shipped 409, and it is the leg that pins the refusal BELOW
// applyProxyExclusion -- a position that only became reachable once the opt-in
// stopped being a field of the routing.Application literal, and one nothing
// but this leg holds in place. Only bodies carrying
// responses_live_timings_enabled are affected at all, which is why this
// ordering is free to fix today and would be a breaking change once a client
// depends on it.
func TestCreateApplicationLiveTimingsRefusalRunsAfterThePreExistingValidations(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, routeStore := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")
	// The server already has its one server_agent application, so a second
	// one is refused by the uniqueness invariant -- and server_agent is also
	// an incapable kind, which is what makes the body doubly invalid.
	seedServerAgentApplication(t, routeStore, server.ID, now)

	_, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderServerAgent, Port: 8330, Scheme: "http",
		ResponsesLiveTimingsEnabled: boolPtr(true),
	})
	if !errors.Is(err, ErrServerAgentApplicationExists) {
		t.Errorf("err = %v, want ErrServerAgentApplicationExists: the live-timings refusal must not pre-empt a shipped 409", err)
	}
	if errors.Is(err, ErrApplicationResponsesLiveTimingsUnsupported) || errors.Is(err, ErrApplicationResponsesLiveTimingsConflict) {
		t.Errorf("err = %v: a body invalid for a PRE-EXISTING reason reported the brand-new live-timings refusal instead", err)
	}

	// Leg 2: a pre-existing 400 whose code the new check would displace.
	_, err = svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderLiteLLM, Port: 8331, Scheme: "http", Priority: -1,
		ResponsesLiveTimingsEnabled: boolPtr(true),
	})
	if !errors.Is(err, ErrApplicationTuningInvalid) {
		t.Errorf("err = %v, want ErrApplicationTuningInvalid: the live-timings refusal must not pre-empt a shipped 400", err)
	}

	// Leg 3: applyProxyExclusion's own 409, and the reason this leg exists at
	// all. That function is called on the routing.Application literal, so for
	// as long as the opt-in was a FIELD of that literal the refusal was pinned
	// above it and this body reported the live-timings 400. Writing the value
	// as a statement after the call moved the refusal below it. Nothing but
	// this leg holds that shape in place.
	_, err = svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderLiteLLM, Port: 8332, Scheme: "http",
		ProxyExcluded: boolPtr(true), ProxyListenPort: 9000,
		ResponsesLiveTimingsEnabled: boolPtr(true),
	})
	if !errors.Is(err, ErrApplicationProxyExcludedPortConflict) {
		t.Errorf("err = %v, want ErrApplicationProxyExcludedPortConflict: the live-timings refusal must not pre-empt applyProxyExclusion's 409", err)
	}
	if errors.Is(err, ErrApplicationResponsesLiveTimingsUnsupported) {
		t.Errorf("err = %v: the refusal is still pinned above applyProxyExclusion (is the value back in the struct literal?)", err)
	}
}

// TestUpdateApplicationLiveTimingsRefusalRunsAfterThePreExistingValidations is
// the update-path half of the same ordering pin, and the path where the
// problem is worse: this path refuses bodies from TWO places -- the
// validate-before-mutate block, and then checkPathSuffix, checkHeaderName,
// the token seal and applyProxyExclusion from INSIDE the mutation block -- so
// every position ahead of applyProxyExclusion masks something. This refusal
// started midway through the validate-before-mutate block, where most PATCH
// validation lives, which is what makes such a position an easy accident; it
// now sits BELOW applyProxyExclusion, at the end of the mutation block.
//
// The four legs pin four DIFFERENT lower bounds, and only the strictest of
// them reaches that position: leg 2 is satisfied by anything below the
// benchmark-interval check, leg 1 by anything below the server_agent 409,
// leg 3 by anything below checkPathSuffix -- and LEG 4 by no position above
// applyProxyExclusion at all. So leg 4 alone holds the position this refusal
// now occupies, which is how fix round 3 measured the move: with the refusal
// put back above the two-arm clear, legs 1-3 all passed and leg 4 alone
// failed. (Fix round 2 measured the weaker move -- back to the end of the
// pre-mutation block -- as failing leg 3 alone, but leg 4 did not exist yet:
// that position sits above BOTH checkPathSuffix and applyProxyExclusion, so
// it satisfies neither of those two legs.)
//
// Leg 1 rewrites a shipped 409 (ErrServerAgentApplicationExists, reached by
// retyping onto a server that already has its server_agent application); leg 2
// rewrites a shipped 400 (ErrApplicationBenchmarkIntervalInvalid) and, unlike
// leg 1, reaches the 409 arm of the refusal rather than the 400 arm -- so the
// first two legs together cover both sentinels. Legs 3 and 4 reach past the
// validate-before-mutate block entirely: ErrPathSuffixInvalid, raised from
// inside the mutation block, and ErrApplicationProxyExcludedPortConflict,
// raised by applyProxyExclusion below the block's two-arm clear.
func TestUpdateApplicationLiveTimingsRefusalRunsAfterThePreExistingValidations(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, routeStore := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")
	seedServerAgentApplication(t, routeStore, server.ID, now)

	app, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderOllama, Port: 8340, Scheme: "http",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	// Retype onto server_agent (incapable) on a server that already has one,
	// AND assert the flag: the request supplies the type, so the refusal's 400
	// arm would fire -- over a shipped 409.
	_, err = svc.UpdateApplication(context.Background(), ownerToken(), app.ID, UpdateApplicationRequest{
		Type:                        strPtr(routing.ProviderServerAgent),
		ResponsesLiveTimingsEnabled: boolPtr(true),
	})
	if !errors.Is(err, ErrServerAgentApplicationExists) {
		t.Errorf("err = %v, want ErrServerAgentApplicationExists: the live-timings refusal must not pre-empt a shipped 409", err)
	}
	if errors.Is(err, ErrApplicationResponsesLiveTimingsUnsupported) {
		t.Errorf("err = %v: a PATCH invalid for a PRE-EXISTING reason reported the brand-new live-timings 400 instead", err)
	}

	// No type sent, so this one would hit the refusal's 409 arm instead --
	// over a shipped 400.
	_, err = svc.UpdateApplication(context.Background(), ownerToken(), app.ID, UpdateApplicationRequest{
		BenchmarkScheduleIntervalSeconds: intPtr(-1),
		ResponsesLiveTimingsEnabled:      boolPtr(true),
	})
	if !errors.Is(err, ErrApplicationBenchmarkIntervalInvalid) {
		t.Errorf("err = %v, want ErrApplicationBenchmarkIntervalInvalid: the live-timings refusal must not pre-empt a shipped 400", err)
	}
	if errors.Is(err, ErrApplicationResponsesLiveTimingsConflict) {
		t.Errorf("err = %v: a PATCH invalid for a PRE-EXISTING reason reported the brand-new live-timings 409 instead", err)
	}

	// Leg 3: checkPathSuffix, which validates from INSIDE the mutation block
	// and so could not be outrun from outside it. The same body without the
	// flag answers application.path_suffix_invalid; with the flag it used to
	// answer application.responses_live_timings_conflict. checkHeaderName and
	// the token seal sit in the same position and are covered by the same
	// move.
	_, err = svc.UpdateApplication(context.Background(), ownerToken(), app.ID, UpdateApplicationRequest{
		AppPathSuffix:               strPtr("http://evil"),
		ResponsesLiveTimingsEnabled: boolPtr(true),
	})
	if !errors.Is(err, ErrPathSuffixInvalid) {
		t.Errorf("err = %v, want ErrPathSuffixInvalid: the live-timings refusal must not pre-empt a validation that runs inside the mutation block", err)
	}
	if errors.Is(err, ErrApplicationResponsesLiveTimingsConflict) {
		t.Errorf("err = %v: the refusal still runs ahead of checkPathSuffix", err)
	}

	// Leg 4: applyProxyExclusion's RULE 1, which runs BELOW the two-arm clear
	// -- the last thing on this path that can refuse a body, and the last one
	// this refusal masked. Reaching it means the refusal sits after the clear,
	// not merely after the pre-mutation block.
	_, err = svc.UpdateApplication(context.Background(), ownerToken(), app.ID, UpdateApplicationRequest{
		ProxyExcluded: boolPtr(true), ProxyListenPort: intPtr(9000),
		ResponsesLiveTimingsEnabled: boolPtr(true),
	})
	if !errors.Is(err, ErrApplicationProxyExcludedPortConflict) {
		t.Errorf("err = %v, want ErrApplicationProxyExcludedPortConflict: the live-timings refusal must not pre-empt applyProxyExclusion's 409 on the update path either", err)
	}
	if errors.Is(err, ErrApplicationResponsesLiveTimingsConflict) {
		t.Errorf("err = %v: the refusal still runs ahead of applyProxyExclusion", err)
	}

	// No refused PATCH may have written anything -- and which leg that
	// actually tests is worth being exact about, because only one of the four
	// stages anything before it is refused.
	//
	// Legs 1-3 all return BEFORE staging any field: leg 1 at the server_agent
	// 409, which is above app.Type = appType; leg 2 inside the
	// validate-before-mutate block; leg 3 inside checkPathSuffix, which runs
	// before app.AppPathSuffix = v. So the Type, interval and path-suffix
	// assertions below pin the pre-existing validations' own
	// validate-before-stage discipline, not the position of this refusal.
	//
	// Leg 4 is the one that stages first and is refused after:
	// app.ProxyListenPort = 9000 lands, then applyProxyExclusion's RULE 1
	// refuses above its own writes. The ProxyListenPort assertion is
	// therefore the one that actually tests the claim the refusal's own
	// comment makes -- that the mutation block writes a LOCAL copy and only
	// s.routes.UpdateApplication persists anything. Measured: persisting the
	// staged copy on applyProxyExclusion's refusal path fires this assertion
	// and no other one in this test. (It does fire two tests in
	// service_applications_proxy_excluded_test.go, which guard the same
	// escape from the exclusion invariant's side; what was missing is a leg
	// of THIS test able to see it at all. Leg 4 also stages the flag itself,
	// and that half is pinned by
	// TestUpdateApplicationResponsesLiveTimingsRejectsTrueOnAStoredIncapableKind,
	// which reloads after a refusal raised below the clear.)
	reloaded, err := svc.GetApplication(context.Background(), ownerToken(), app.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if reloaded.Type != routing.ProviderOllama {
		t.Errorf("a refused PATCH wrote the type anyway: %q, want %q", reloaded.Type, routing.ProviderOllama)
	}
	if reloaded.BenchmarkScheduleIntervalSeconds != 0 {
		t.Errorf("a refused PATCH wrote the invalid interval: %d", reloaded.BenchmarkScheduleIntervalSeconds)
	}
	if reloaded.AppPathSuffix != "" {
		t.Errorf("a refused PATCH wrote the invalid path suffix: %q", reloaded.AppPathSuffix)
	}
	// Leg 4's staged write. This application was created with no proxy port
	// at all, so a non-zero value here can only be leg 4's staged 9000
	// surviving applyProxyExclusion's refusal.
	if reloaded.ProxyListenPort != 0 {
		t.Errorf("a refused PATCH wrote the staged proxy listen port: %d, want 0 -- the mutation block's writes must stay on the local copy", reloaded.ProxyListenPort)
	}
}

// TestUpdateApplicationLiveTimingsClearIsAPropertyOfTheStoredRowNotTheRequest
// closes the one hole the clear arm's own comment warns about and no other
// test reaches: whether the clear is conditioned on the RESULTING ROW's type
// or merely on the request having sent one.
//
// Every other clearing test in this file retypes, so every one of them also
// sends "type" -- which means rewriting the arm as
//
//	case req.Type != nil && !routing.LiveTimingsCapableKind(app.Type):
//
// keeps all of them green. This test is the one that does not: the row is
// seeded DIRECTLY through the store with an incapable type and the flag
// already true (the state a pre-refusal write, a migration, or a hand-edited
// database can leave behind), and the PATCH touches only the port. Nothing in
// the request mentions the type or the flag, so a request-shape check has
// nothing to fire on and the stale true survives -- which is precisely the
// state the clear exists to prevent.
//
// The shape is not hypothetical: cmd/gateway/main.go's dev seed writes an
// application straight through the store with Type: routing.ProviderMock, a
// kind normalizeApplicationType does not even accept from a request.
func TestUpdateApplicationLiveTimingsClearIsAPropertyOfTheStoredRowNotTheRequest(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	svc, routeStore := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")

	if err := routeStore.CreateApplication(context.Background(), routing.Application{
		ID: "app_stale_lt", ServerID: server.ID, Type: routing.ProviderOllama, Port: 8350,
		Scheme: "http", APIFlavors: []string{routing.APIFlavorOpenAI}, Status: routing.ServerStatusActive,
		ResponsesLiveTimingsEnabled: true, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed application: %v", err)
	}
	before, err := svc.GetApplication(context.Background(), ownerToken(), "app_stale_lt")
	if err != nil {
		t.Fatalf("reload before the PATCH: %v", err)
	}
	if !before.ResponsesLiveTimingsEnabled || routing.LiveTimingsCapableKind(before.Type) {
		t.Fatalf("precondition: want a stale true on an INCAPABLE kind, got %v on %q",
			before.ResponsesLiveTimingsEnabled, before.Type)
	}

	// Only the port. No "type", no "responses_live_timings_enabled".
	upd, err := svc.UpdateApplication(context.Background(), ownerToken(), "app_stale_lt", UpdateApplicationRequest{
		Port: intPtr(8351),
	})
	if err != nil {
		t.Fatalf("patch the port: %v", err)
	}
	if upd.Port != 8351 {
		t.Fatalf("port = %d, want 8351 (the PATCH did not take effect at all)", upd.Port)
	}
	if upd.ResponsesLiveTimingsEnabled {
		t.Errorf("the returned dto still carries the stale true on %q: the clear is keyed on the request's shape, not on the row's type", upd.Type)
	}
	reloaded, err := svc.GetApplication(context.Background(), ownerToken(), "app_stale_lt")
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if reloaded.ResponsesLiveTimingsEnabled {
		t.Errorf("stored value = true after a PATCH that touched only the port, on incapable type %q", reloaded.Type)
	}
}

// probeAfterLoadStore lands a context-probe write on a target mapping the FIRST
// time it is read, reproducing issue #65's lost-update window: the portal
// handler's authorizeMapping load returns the PRE-probe struct, and the probe
// then commits before the handler writes -- so the handler holds a stale metric
// value at write time. Armed by setting mappingID after the mapping exists so
// the create-time reads do not trip it.
type probeAfterLoadStore struct {
	*routing.MemoryStore
	mappingID   string
	contextSize int
	at          time.Time
	fired       bool
}

func (p *probeAfterLoadStore) MappingByID(ctx context.Context, id string) (routing.ModelMapping, error) {
	m, err := p.MemoryStore.MappingByID(ctx, id)
	if err == nil && !p.fired && id != "" && id == p.mappingID {
		p.fired = true
		_ = p.MemoryStore.UpdateMappingContextProbe(ctx, id, p.contextSize, p.at)
	}
	return m, err
}

// TestUpdateMappingConfigEditDoesNotRevertAConcurrentProbe is the issue #65
// regression at the service boundary: an operator's config-only save (here, a
// status change) must not revert a context probe that lands after the handler
// loaded the mapping. Pre-fix the wide UpdateMapping rewrote context_size from
// the stale struct (0) and the probe's 8192 was lost; the partial write leaves
// the unsupplied metric untouched.
func TestUpdateMappingConfigEditDoesNotRevertAConcurrentProbe(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)
	injector := &probeAfterLoadStore{MemoryStore: routing.NewMemoryStore(), contextSize: 8192, at: now.Add(time.Hour)}
	svc := newServerTestServiceWithRoutes(t, now, injector)
	server := createTestServer(t, svc, "S", "s.example.test")
	app, err := svc.CreateApplication(ctx, ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"})
	if err != nil {
		t.Fatalf("create app: %v", err)
	}
	mapping, err := svc.CreateMapping(ctx, ownerToken(), app.ID, CreateMappingRequest{GatewayModelName: "g", AppModelName: "a"})
	if err != nil {
		t.Fatalf("CreateMapping: %v", err)
	}
	injector.mappingID = mapping.ID // arm only now, so create-time reads don't fire it

	disabled := routing.ServerStatusDisabled
	if _, err := svc.UpdateMapping(ctx, ownerToken(), mapping.ID, UpdateMappingRequest{Status: &disabled}); err != nil {
		t.Fatalf("UpdateMapping (status only): %v", err)
	}
	if !injector.fired {
		t.Fatal("test bug: the concurrent probe never fired, so the race was not exercised")
	}

	got, err := injector.MemoryStore.MappingByID(ctx, mapping.ID)
	if err != nil {
		t.Fatalf("MappingByID: %v", err)
	}
	if got.ContextSize != 8192 {
		t.Fatalf("context_size = %d, want 8192 (a config-only edit must not revert a concurrently probed metric)", got.ContextSize)
	}
	if got.MetricsSource != "probe" {
		t.Fatalf("metrics_source = %q, want probe (the probe's provenance must survive)", got.MetricsSource)
	}
	if got.Status != routing.ServerStatusDisabled {
		t.Fatalf("status = %q, want disabled (the operator's edit must land)", got.Status)
	}
}

// (image, no) is reserved once `image` is a routing veto. The argument is
// asymmetric: it costs the operator nothing, because an ABSENT row already
// refuses (ADR-042), so "this model cannot generate images" is fully expressed
// by not writing a yes. And it prevents a permanent veto: a manual row is rank 3,
// outranks every automated source and nothing re-derives it, so a manual `no`
// would outrank the sd-server capability probe (sdcpp_capabilities) forever
// against a genuinely capable model.
func TestImageNoIsAReservedManualVerdict(t *testing.T) {
	if !reservedManualVerdict(routing.CapabilityImage, routing.CapabilityNo) {
		t.Error("(image, no) must be reserved")
	}
	// yes stays writable -- it is the operator's override of the probe, and
	// the enablement path where no probe verdict exists (an agent-launched
	// sd-server child that has never run, or one whose agent predates the
	// sdcpp_capabilities source).
	if reservedManualVerdict(routing.CapabilityImage, routing.CapabilityYes) {
		t.Error("(image, yes) must stay writable: it is the operator's override of the sdcpp_capabilities probe, and the enablement path for a child that has never run or an agent that predates the source")
	}
	// The reset is never refused, for any pair.
	if reservedManualVerdict(routing.CapabilityImage, "") {
		t.Error("the reset must never be refused")
	}
}

// (speech, no) is reserved for the same reason (image, no) is. A manual row is
// rank 3 and outranks every automated source, and nothing re-derives it, so a
// manual `no` would permanently veto the audio.cpp /v1/models probe
// (audiocpp_models) -- the writer entitled to establish it, because a loaded
// model's `task` is authoritative -- against a genuinely capable model. The
// cost to the operator is nil: an ABSENT row already refuses a speech request.
func TestSpeechNoIsAReservedManualVerdict(t *testing.T) {
	if !reservedManualVerdict(routing.CapabilitySpeech, routing.CapabilityNo) {
		t.Error("(speech, no) must be reserved")
	}
	// yes stays writable: it is the operator's override of the probe, and the
	// enablement path where no probe verdict exists (an audio.cpp model the
	// listing does not name).
	if reservedManualVerdict(routing.CapabilitySpeech, routing.CapabilityYes) {
		t.Error("(speech, yes) must stay writable: it is the operator's override of the audiocpp_models probe and the enablement path for a model that is not loaded")
	}
	// The reset is never refused, for any pair.
	if reservedManualVerdict(routing.CapabilitySpeech, "") {
		t.Error("the reset must never be refused")
	}
}

// (transcription, no) is reserved for the same reason (speech, no) is. A manual
// row is rank 3 and outranks every automated source, and nothing re-derives it,
// so a manual `no` would permanently veto a transcription probe -- the writer
// entitled to establish it -- against a genuinely capable model. The cost to the
// operator is nil: an ABSENT row already refuses a transcription request.
func TestTranscriptionNoIsAReservedManualVerdict(t *testing.T) {
	if !reservedManualVerdict(routing.CapabilityTranscription, routing.CapabilityNo) {
		t.Error("(transcription, no) must be reserved")
	}
	// yes stays writable: it is the operator's override of the probe and the
	// enablement path where no probe verdict exists.
	if reservedManualVerdict(routing.CapabilityTranscription, routing.CapabilityYes) {
		t.Error("(transcription, yes) must stay writable: it is the operator's override of the probe and the enablement path for a model no probe has named")
	}
	// The reset is never refused, for any pair.
	if reservedManualVerdict(routing.CapabilityTranscription, "") {
		t.Error("the reset must never be refused")
	}
}

// (transcription_streaming, no) is reserved for the same reason (transcription,
// no) is. A manual row is rank 3 and outranks every automated source, and nothing
// re-derives it, so a stale manual `no` would permanently outrank the audio.cpp
// /v1/models probe's verdict (audiocpp_models, read from the model's mode) -- the
// writer entitled to establish it -- and keep a streaming-capable model buffered
// forever. The cost to the operator is nil: an ABSENT row already answers
// buffered, which is what a `no` would say.
func TestTranscriptionStreamingNoIsAReservedManualVerdict(t *testing.T) {
	if !reservedManualVerdict(routing.CapabilityTranscriptionStreaming, routing.CapabilityNo) {
		t.Error("(transcription_streaming, no) must be reserved")
	}
	// yes stays writable: it is the operator's override of the probe and the
	// enablement path where no probe verdict exists (an agent that predates the
	// verdict, or a model the listing gives no mode).
	if reservedManualVerdict(routing.CapabilityTranscriptionStreaming, routing.CapabilityYes) {
		t.Error("(transcription_streaming, yes) must stay writable: it is the operator's override of the probe and the enablement path for a model no probe has stated a mode for")
	}
	// The reset is never refused, for any pair.
	if reservedManualVerdict(routing.CapabilityTranscriptionStreaming, "") {
		t.Error("the reset must never be refused")
	}
}

// (speech_streaming, no) is reserved for the same reason (transcription_streaming,
// no) is. A manual row is rank 3 and outranks every automated source, and nothing
// re-derives it, so a stale manual `no` would permanently outrank the audio.cpp
// /v1/models probe's verdict (audiocpp_models, read from the model's mode) -- the
// writer entitled to establish it -- and keep a streaming-capable speech model
// buffered forever. The cost to the operator is nil: an ABSENT row already answers
// buffered, which is what a `no` would say.
func TestReservedManualVerdictSpeechStreamingNo(t *testing.T) {
	if !reservedManualVerdict(routing.CapabilitySpeechStreaming, routing.CapabilityNo) {
		t.Error("(speech_streaming, no) must be reserved")
	}
	// yes stays writable: it is the operator's override of the probe and the
	// enablement path where no probe verdict exists (an agent that predates the
	// verdict, or a model the listing gives no mode).
	if reservedManualVerdict(routing.CapabilitySpeechStreaming, routing.CapabilityYes) {
		t.Error("(speech_streaming, yes) must stay writable: it is the operator's override of the probe and the enablement path for a model no probe has stated a mode for")
	}
	// The reset is never refused, for any pair.
	if reservedManualVerdict(routing.CapabilitySpeechStreaming, "") {
		t.Error("the reset must never be refused")
	}
}

// TestNormalizeFlavorsAcceptsImagesAndKeepsEmptyDefault guards the change's
// migration safety. The empty-list default must stay exactly
// [openai, anthropic]: if it ever gained openai_images, every existing
// text-only application would become an image candidate.
func TestNormalizeFlavorsAcceptsImagesAndKeepsEmptyDefault(t *testing.T) {
	got, err := normalizeApplicationFlavors(nil)
	if err != nil {
		t.Fatalf("normalizeApplicationFlavors(nil) error = %v", err)
	}
	want := []string{routing.APIFlavorOpenAI, routing.APIFlavorAnthropic}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("empty default = %v, want exactly %v (adding images here would make every text-only app an image candidate)", got, want)
	}

	got, err = normalizeApplicationFlavors([]string{routing.APIFlavorOpenAIImages})
	if err != nil {
		t.Fatalf("normalizeApplicationFlavors([images]) error = %v", err)
	}
	if !reflect.DeepEqual(got, []string{routing.APIFlavorOpenAIImages}) {
		t.Fatalf("images-only = %v, want [%s]", got, routing.APIFlavorOpenAIImages)
	}

	if _, err := normalizeApplicationFlavors([]string{"openai_pictures"}); !errors.Is(err, ErrApplicationFlavorInvalid) {
		t.Fatalf("unknown flavor error = %v, want ErrApplicationFlavorInvalid", err)
	}
}

// TestNormalizeApplicationTypeAcceptsStableDiffusionCpp also pins the timeout
// default, because 30s is not a preference for this type but a reproducible
// failure: a measured 512x512 generation takes ~17s and the server's own
// limits allow 4096x4096.
func TestNormalizeApplicationTypeAcceptsStableDiffusionCpp(t *testing.T) {
	got, err := normalizeApplicationType("stable_diffusion_cpp")
	if err != nil {
		t.Fatalf("normalizeApplicationType(stable_diffusion_cpp) error = %v", err)
	}
	if got != routing.ProviderStableDiffusionCpp {
		t.Fatalf("type = %q, want %q", got, routing.ProviderStableDiffusionCpp)
	}
	if want := defaultStableDiffusionTimeoutMS; applicationTimeoutDefaultFor(routing.ProviderStableDiffusionCpp) != want {
		t.Fatalf("timeout default = %d, want %d", applicationTimeoutDefaultFor(routing.ProviderStableDiffusionCpp), want)
	}
	if applicationTimeoutDefaultFor(routing.ProviderVLLM) != defaultApplicationTimeoutMS {
		t.Fatal("vllm's timeout default must be unchanged")
	}
}

// TestNormalizeApplicationTypeAcceptsAudioCpp pins that audio_cpp is a
// creatable application type, and its timeout default: 30s is not a preference
// for this type but a likely failure, since a long synthesis is a non-streaming
// request whose TimeoutMS is a TOTAL deadline.
func TestNormalizeApplicationTypeAcceptsAudioCpp(t *testing.T) {
	got, err := normalizeApplicationType("audio_cpp")
	if err != nil {
		t.Fatalf("normalizeApplicationType(audio_cpp) error = %v", err)
	}
	if got != routing.ProviderAudioCpp {
		t.Fatalf("type = %q, want %q", got, routing.ProviderAudioCpp)
	}
	if got := applicationTimeoutDefaultFor(routing.ProviderAudioCpp); got != 600000 {
		t.Fatalf("audio_cpp timeout default = %d, want 600000", got)
	}
	if applicationTimeoutDefaultFor(routing.ProviderVLLM) != defaultApplicationTimeoutMS {
		t.Fatal("vllm's timeout default must be unchanged")
	}
	if _, err := normalizeApplicationType("audio_cpp_typo"); !errors.Is(err, ErrApplicationTypeInvalid) {
		t.Fatalf("normalizeApplicationType(audio_cpp_typo) error = %v, want ErrApplicationTypeInvalid", err)
	}
}

// TestCreateApplicationAudioCppDefaultTimeout pins the default through the
// create path: a zero TimeoutMS becomes the audio_cpp default, and an explicit
// value is kept.
func TestCreateApplicationAudioCppDefaultTimeout(t *testing.T) {
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")

	dto, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderAudioCpp, Port: 9000, Scheme: "http",
	})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}
	if dto.Type != routing.ProviderAudioCpp || dto.TimeoutMS != 600000 {
		t.Fatalf("type/TimeoutMS = %q/%d, want audio_cpp/600000", dto.Type, dto.TimeoutMS)
	}

	explicit, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderAudioCpp, Port: 9001, Scheme: "http", TimeoutMS: 12345,
	})
	if err != nil {
		t.Fatalf("CreateApplication (explicit timeout): %v", err)
	}
	if explicit.TimeoutMS != 12345 {
		t.Fatalf("TimeoutMS = %d, want 12345 (explicit value preserved)", explicit.TimeoutMS)
	}
}

// TestNormalizeFlavorsAcceptsAudio pins openai_audio as a flavor an operator
// can save, on both write paths that share normalizeFlavors: an application's
// (ErrApplicationFlavorInvalid) and a runtime spec's (ErrRuntimeSpecFlavorInvalid),
// each keeping its own error code for a name that is not a flavor. The empty
// default must stay exactly [openai, anthropic] (see
// TestNormalizeFlavorsAcceptsImagesAndKeepsEmptyDefault): audio is opt-in, or
// every existing text-only application would become a speech candidate.
func TestNormalizeFlavorsAcceptsAudio(t *testing.T) {
	got, err := normalizeApplicationFlavors([]string{routing.APIFlavorOpenAIAudio})
	if err != nil {
		t.Fatalf("normalizeApplicationFlavors([openai_audio]) error = %v", err)
	}
	if !reflect.DeepEqual(got, []string{routing.APIFlavorOpenAIAudio}) {
		t.Fatalf("audio-only = %v, want [%s]", got, routing.APIFlavorOpenAIAudio)
	}

	got, err = normalizeApplicationFlavors([]string{routing.APIFlavorOpenAI, routing.APIFlavorOpenAIAudio, routing.APIFlavorOpenAIAudio})
	if err != nil {
		t.Fatalf("normalizeApplicationFlavors([openai, openai_audio, openai_audio]) error = %v", err)
	}
	if want := []string{routing.APIFlavorOpenAI, routing.APIFlavorOpenAIAudio}; !reflect.DeepEqual(got, want) {
		t.Fatalf("mixed = %v, want %v (deduplicated, order kept)", got, want)
	}

	got, err = normalizeRuntimeSpecFlavors([]string{routing.APIFlavorOpenAIAudio})
	if err != nil {
		t.Fatalf("normalizeRuntimeSpecFlavors([openai_audio]) error = %v", err)
	}
	if !reflect.DeepEqual(got, []string{routing.APIFlavorOpenAIAudio}) {
		t.Fatalf("spec audio-only = %v, want [%s]", got, routing.APIFlavorOpenAIAudio)
	}

	if _, err := normalizeApplicationFlavors([]string{"openai_speech"}); !errors.Is(err, ErrApplicationFlavorInvalid) {
		t.Fatalf("unknown application flavor error = %v, want ErrApplicationFlavorInvalid", err)
	}
	if _, err := normalizeRuntimeSpecFlavors([]string{"openai_speech"}); !errors.Is(err, ErrRuntimeSpecFlavorInvalid) {
		t.Fatalf("unknown spec flavor error = %v, want ErrRuntimeSpecFlavorInvalid", err)
	}
	if got, _ := normalizeApplicationFlavors(nil); !reflect.DeepEqual(got, []string{routing.APIFlavorOpenAI, routing.APIFlavorAnthropic}) {
		t.Fatalf("empty default = %v, want exactly [openai anthropic]: audio is opt-in", got)
	}
}

// TestApplicationSavesTheAudioFlavor is the end to end half of the pin above:
// an audio_cpp application is created with [openai_audio], and another one
// created without flavors takes the flavor on an update, neither refused as
// ErrApplicationFlavorInvalid. The backend never defaults an application's
// flavor from its type (the portal form does), so what is stored is exactly
// what the operator sent.
func TestApplicationSavesTheAudioFlavor(t *testing.T) {
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")

	created, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderAudioCpp, Port: 9000, Scheme: "http", APIFlavors: []string{routing.APIFlavorOpenAIAudio},
	})
	if err != nil {
		t.Fatalf("CreateApplication with openai_audio: %v", err)
	}
	if !reflect.DeepEqual(created.APIFlavors, []string{routing.APIFlavorOpenAIAudio}) {
		t.Fatalf("created api_flavors = %v, want [%s]", created.APIFlavors, routing.APIFlavorOpenAIAudio)
	}

	plain, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderAudioCpp, Port: 9001, Scheme: "http",
	})
	if err != nil {
		t.Fatalf("CreateApplication without flavors: %v", err)
	}
	if want := []string{routing.APIFlavorOpenAI, routing.APIFlavorAnthropic}; !reflect.DeepEqual(plain.APIFlavors, want) {
		t.Fatalf("api_flavors without an explicit list = %v, want the stock %v: the backend does not default by type", plain.APIFlavors, want)
	}
	audio := []string{routing.APIFlavorOpenAIAudio}
	updated, err := svc.UpdateApplication(context.Background(), ownerToken(), plain.ID, UpdateApplicationRequest{APIFlavors: &audio})
	if err != nil {
		t.Fatalf("UpdateApplication with openai_audio: %v", err)
	}
	if !reflect.DeepEqual(updated.APIFlavors, audio) {
		t.Fatalf("updated api_flavors = %v, want %v", updated.APIFlavors, audio)
	}
}

// recordingUpstream is a loopback upstream that serves fixed bodies by path
// and records every path the gateway requests, so a test can prove which
// endpoint discovery actually used.
type recordingUpstream struct {
	*httptest.Server
	mu    sync.Mutex
	paths []string
}

func newRecordingUpstream(t *testing.T, routes map[string]string) *recordingUpstream {
	t.Helper()
	u := &recordingUpstream{}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.paths = append(u.paths, r.URL.Path)
		u.mu.Unlock()
		body, ok := routes[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(u.Close)
	return u
}

func (u *recordingUpstream) requested() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.Clone(u.paths)
}

// realDiscovery is the production discovery stack in miniature: the
// OpenAI-compatible client behind a Multiplexer keyed on application type,
// as cmd/gateway's providerClients wires it.
func realDiscovery(httpClient *http.Client) provider.ModelLister {
	c := provider.NewOpenAICompatibleClient(httpClient)
	return provider.NewMultiplexer(map[string]provider.Client{
		routing.ProviderLlamaSwap:          c,
		routing.ProviderStableDiffusionCpp: c,
	}, nil)
}

// storedPointedAt loads the stored server and application rows and aims
// copies of them at the upstream. reconcileApplicationModels builds the
// discovery endpoint from the rows it is HANDED (routing.ApplicationEndpoint),
// so this reaches a loopback listener without persisting an IP domain.
func storedPointedAt(t *testing.T, routeStore *routing.MemoryStore, u *recordingUpstream, serverID, appID string) (routing.AIServer, routing.Application) {
	t.Helper()
	server, err := routeStore.AIServerByID(context.Background(), serverID)
	if err != nil {
		t.Fatalf("AIServerByID: %v", err)
	}
	app, err := routeStore.ApplicationByID(context.Background(), appID)
	if err != nil {
		t.Fatalf("ApplicationByID: %v", err)
	}
	parsed, err := url.Parse(u.URL)
	if err != nil {
		t.Fatalf("parse upstream URL: %v", err)
	}
	host, portStr, err := net.SplitHostPort(parsed.Host)
	if err != nil {
		t.Fatalf("split upstream host: %v", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("upstream port: %v", err)
	}
	server.Domain, server.ServerPathSuffix = host, ""
	app.Scheme, app.Port, app.ProxyListenPort, app.AppPathSuffix = "http", port, 0, ""
	return server, app
}

// TestSyncApplicationModelsDiscoversStableDiffusionCppRealName drives the
// production call site end to end: CreateApplication (which normalises the
// loaded-models format), then the reconcile the model_sync health loop runs,
// through the real client. The mapping must carry flux1-dev -- the name the
// mapping form, the Runtime view and the Activity list all display -- not the
// sd-cpp-local placeholder /v1/models reports.
func TestSyncApplicationModelsDiscoversStableDiffusionCppRealName(t *testing.T) {
	now := time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC)
	upstream := newRecordingUpstream(t, map[string]string{
		"/v1/models":          `{"data":[{"id":"sd-cpp-local"}]}`,
		"/sdapi/v1/sd-models": `[{"config":null,"filename":"flux1-dev.safetensors","hash":"8888888888","model_name":"flux1-dev","sha256":"88","title":"flux1-dev"}]`,
	})
	svc, routeStore := newServerTestServiceWithLister(t, now, realDiscovery(upstream.Client()))
	server := createTestServer(t, svc, "S", "s.example.test")
	appDTO, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderStableDiffusionCpp, Port: 7860, Scheme: "http",
		APIFlavors:         []string{routing.APIFlavorOpenAIImages},
		HealthCheckMode:    routing.HealthCheckModeModelSync,
		LoadedModelsPath:   "/sdapi/v1/sd-models",
		LoadedModelsFormat: "sdcpp_models",
	})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}
	routeServer, app := storedPointedAt(t, routeStore, upstream, server.ID, appDTO.ID)
	if app.LoadedModelsFormat != "sdcpp_models" {
		t.Fatalf("stored LoadedModelsFormat = %q, want sdcpp_models -- normalizeLoadedModelsFormat dropped it, so the loaded probe would never parse this shape", app.LoadedModelsFormat)
	}

	result, err := svc.SyncApplicationModelsForApp(context.Background(), routeServer, app)
	if err != nil {
		t.Fatalf("SyncApplicationModelsForApp: %v", err)
	}
	if result.Added != 1 || result.Disabled != 0 {
		t.Fatalf("result = %#v, want added=1 disabled=0", result)
	}
	mappings, err := routeStore.MappingsByApplication(context.Background(), app.ID)
	if err != nil {
		t.Fatalf("MappingsByApplication: %v", err)
	}
	if len(mappings) != 1 || mappings[0].AppModelName != "flux1-dev" {
		t.Fatalf("mappings = %#v, want one mapping with AppModelName flux1-dev", mappings)
	}
	if got := upstream.requested(); !slices.Equal(got, []string{"/sdapi/v1/sd-models"}) {
		t.Fatalf("requested %v, want exactly [/sdapi/v1/sd-models]", got)
	}
}

// TestSyncApplicationModelsNeverDiscoversFromTheLoadedModelsPath guards the
// defect this task was rebuilt over. llama_swap's stock loaded-models path
// /running lists only the model currently swapped in; discovery read from it
// would disable every other mapping, and -- because an existing mapping is
// matched by name regardless of status -- never re-enable them. It syncs
// twice: the second cycle runs against mappings that already exist, which is
// where reading the loaded set would disable them. The path assertion is the
// precise guard: no request may ever leave /v1/models.
func TestSyncApplicationModelsNeverDiscoversFromTheLoadedModelsPath(t *testing.T) {
	now := time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC)
	upstream := newRecordingUpstream(t, map[string]string{
		"/v1/models": `{"data":[{"id":"qwen"},{"id":"llama"},{"id":"gemma"}]}`,
		"/running":   `{"running":[{"model":"qwen"}]}`,
	})
	svc, routeStore := newServerTestServiceWithLister(t, now, realDiscovery(upstream.Client()))
	server := createTestServer(t, svc, "S", "s.example.test")
	appDTO, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderLlamaSwap, Port: 8080, Scheme: "http",
		LoadedModelsPath: "/running", LoadedModelsFormat: "llama_swap",
	})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}
	routeServer, app := storedPointedAt(t, routeStore, upstream, server.ID, appDTO.ID)

	for cycle := 1; cycle <= 2; cycle++ {
		result, err := svc.SyncApplicationModelsForApp(context.Background(), routeServer, app)
		if err != nil {
			t.Fatalf("cycle %d: SyncApplicationModelsForApp: %v", cycle, err)
		}
		if result.Disabled != 0 {
			t.Fatalf("cycle %d: result = %#v, want disabled=0", cycle, result)
		}
	}
	mappings, err := routeStore.MappingsByApplication(context.Background(), app.ID)
	if err != nil {
		t.Fatalf("MappingsByApplication: %v", err)
	}
	if len(mappings) != 3 {
		t.Fatalf("mappings = %d, want 3", len(mappings))
	}
	for _, m := range mappings {
		if m.Status != routing.ServerStatusActive {
			t.Fatalf("mapping %q status = %q, want active", m.AppModelName, m.Status)
		}
	}
	for _, p := range upstream.requested() {
		if p != "/v1/models" {
			t.Fatalf("discovery requested %q; it must only ever ask /v1/models for llama_swap", p)
		}
	}
}

// TestSyncApplicationModelsStableDiffusionCppUnreadableListingChangesNothing
// pins fail-closed at the call site: a 200 carrying something that is not the
// model list must fail the sync and leave every mapping as it was, exactly like
// a transport error. The trailing-data body is the subtle case: `[]` decodes on
// its own, so without the end-of-input check the sync would read an empty
// listing and disable the mapping instead of failing.
func TestSyncApplicationModelsStableDiffusionCppUnreadableListingChangesNothing(t *testing.T) {
	for name, listing := range map[string]string{
		"reverse proxy error page":   `<html><body>502 Bad Gateway</body></html>`,
		"empty list then error page": `[]<html><body>502 Bad Gateway</body></html>`,
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC)
			upstream := newRecordingUpstream(t, map[string]string{
				"/sdapi/v1/sd-models": listing,
			})
			svc, routeStore := newServerTestServiceWithLister(t, now, realDiscovery(upstream.Client()))
			server := createTestServer(t, svc, "S", "s.example.test")
			appDTO, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
				Type: routing.ProviderStableDiffusionCpp, Port: 7860, Scheme: "http",
				APIFlavors: []string{routing.APIFlavorOpenAIImages},
			})
			if err != nil {
				t.Fatalf("CreateApplication: %v", err)
			}
			if err := routeStore.CreateMapping(context.Background(), routing.ModelMapping{
				ID: "map_seed", ApplicationID: appDTO.ID, GatewayModelName: "flux1-dev", AppModelName: "flux1-dev",
				Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				t.Fatalf("seed mapping: %v", err)
			}
			routeServer, app := storedPointedAt(t, routeStore, upstream, server.ID, appDTO.ID)

			if _, err := svc.SyncApplicationModelsForApp(context.Background(), routeServer, app); !errors.Is(err, ErrApplicationSyncFailed) {
				t.Fatalf("sync err = %v, want ErrApplicationSyncFailed", err)
			}
			mappings, err := routeStore.MappingsByApplication(context.Background(), app.ID)
			if err != nil {
				t.Fatalf("MappingsByApplication: %v", err)
			}
			if len(mappings) != 1 || mappings[0].Status != routing.ServerStatusActive {
				t.Fatalf("mappings changed despite an unreadable listing: %#v", mappings)
			}
		})
	}
}

func TestNormalizeLoadedModelsFormatKeepsSdcppModels(t *testing.T) {
	for _, in := range []string{"sdcpp_models", " SDCPP_MODELS "} {
		if got := normalizeLoadedModelsFormat(in); got != "sdcpp_models" {
			t.Fatalf("normalizeLoadedModelsFormat(%q) = %q, want sdcpp_models", in, got)
		}
	}
}

// The audio metrics are editable like the text metrics: a mapping update writes
// each one it carries with manual provenance, under the same metrics_locked lock a
// later benchmark write respects. The real-time count and its limit are one pair:
// a count needs one of the three limits beside it, and a limit of "" sent alone
// clears both. Anything else is ErrMappingMetricInvalid and writes nothing.
func TestMappingAudioMetricsEditable(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)
	svc, routeStore := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")
	app, err := svc.CreateApplication(ctx, ownerToken(), server.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "https"})
	if err != nil {
		t.Fatalf("create app: %v", err)
	}
	created, err := svc.CreateMapping(ctx, ownerToken(), app.ID, CreateMappingRequest{GatewayModelName: "tts", AppModelName: "tts-up"})
	if err != nil {
		t.Fatalf("create mapping: %v", err)
	}
	update := func(body string) (ModelMappingDTO, error) {
		t.Helper()
		var req UpdateMappingRequest
		if err := json.Unmarshal([]byte(body), &req); err != nil {
			t.Fatalf("decode %s: %v", body, err)
		}
		return svc.UpdateMapping(ctx, ownerToken(), created.ID, req)
	}
	type audio struct {
		rate  float64
		ttfa  int64
		count int
		limit string
	}
	stored := func() audio {
		t.Helper()
		m, err := routeStore.MappingByID(ctx, created.ID)
		if err != nil {
			t.Fatalf("MappingByID: %v", err)
		}
		return audio{m.AudioRateX, m.AudioTTFAMS, m.AudioRealtimeConcurrency, m.AudioConcurrencyLimit}
	}

	dto, err := update(`{"audio_rate_x":2.5,"audio_ttfa_ms":300,"audio_realtime_concurrency":3,"audio_concurrency_limit":"performance","metrics_locked":true}`)
	if err != nil {
		t.Fatalf("UpdateMapping (audio): %v", err)
	}
	keys := map[string]json.RawMessage{}
	raw, _ := json.Marshal(dto)
	if err := json.Unmarshal(raw, &keys); err != nil {
		t.Fatalf("DTO wire: %v", err)
	}
	for key, want := range map[string]string{"audio_rate_x": "2.5", "audio_ttfa_ms": "300", "audio_realtime_concurrency": "3", "audio_concurrency_limit": `"performance"`} {
		if got := string(keys[key]); got != want {
			t.Fatalf("DTO %s = %s, want %s", key, got, want)
		}
	}
	if dto.MetricsSource != "manual" || dto.AudioMetricsUpdatedAt == nil || !dto.AudioMetricsUpdatedAt.Equal(now) {
		t.Fatalf("provenance = %q @ %v, want manual @ %v", dto.MetricsSource, dto.AudioMetricsUpdatedAt, now)
	}
	want := audio{2.5, 300, 3, routing.AudioLimitPerformance}
	if got := stored(); got != want {
		t.Fatalf("stored = %+v, want %+v", got, want)
	}

	// A later benchmark run respects the lock the edit set.
	if err := routeStore.UpdateMappingAudioMetrics(ctx, created.ID, routing.AudioMetrics{RateX: 9, TTFAMS: 50, RealtimeConcurrency: 7, ConcurrencyLimit: routing.AudioLimitCap}, "audio_benchmark", now.Add(time.Hour)); err != nil {
		t.Fatalf("UpdateMappingAudioMetrics: %v", err)
	}
	if got := stored(); got != want {
		t.Fatalf("after a locked benchmark write: stored = %+v, want %+v", got, want)
	}

	// An edit of something else leaves the audio metrics alone.
	if _, err := update(`{"context_size":4096}`); err != nil {
		t.Fatalf("UpdateMapping (context_size): %v", err)
	}
	if got := stored(); got != want {
		t.Fatalf("after an unrelated edit: stored = %+v, want %+v", got, want)
	}

	// Refused requests write nothing.
	for _, body := range []string{
		`{"audio_realtime_concurrency":2}`,
		`{"audio_concurrency_limit":"performance"}`,
		`{"audio_realtime_concurrency":2,"audio_concurrency_limit":"bogus"}`,
		`{"audio_realtime_concurrency":2,"audio_concurrency_limit":""}`,
		`{"audio_realtime_concurrency":-1,"audio_concurrency_limit":"performance"}`,
		// The count is an int4 column: one past its range would fail the
		// write on PostgreSQL (and wrap nowhere else), so it is refused here.
		`{"audio_realtime_concurrency":2147483648,"audio_concurrency_limit":"performance"}`,
		`{"audio_rate_x":-0.5}`,
		`{"audio_ttfa_ms":-1}`,
		// So are the text metrics' int4 columns, edited in the same request.
		`{"load_time_ms":2147483648}`,
		`{"context_size":2147483648}`,
		`{"max_concurrency":2147483648}`,
		`{"recommended_concurrency":2147483648}`,
	} {
		if _, err := update(body); !errors.Is(err, ErrMappingMetricInvalid) {
			t.Fatalf("UpdateMapping(%s) err = %v, want ErrMappingMetricInvalid", body, err)
		}
		if got := stored(); got != want {
			t.Fatalf("refused %s changed the mapping: stored = %+v, want %+v", body, got, want)
		}
	}
	for _, rate := range []float64{math.NaN(), math.Inf(1)} {
		if _, err := svc.UpdateMapping(ctx, ownerToken(), created.ID, UpdateMappingRequest{AudioRateX: &rate}); !errors.Is(err, ErrMappingMetricInvalid) {
			t.Fatalf("UpdateMapping(rate %v) err = %v, want ErrMappingMetricInvalid", rate, err)
		}
		if got := stored(); got != want {
			t.Fatalf("refused rate %v changed the mapping: stored = %+v, want %+v", rate, got, want)
		}
	}

	// A measured 0 beside a limit is a result, kept as one.
	if _, err := update(`{"audio_realtime_concurrency":0,"audio_concurrency_limit":"performance"}`); err != nil {
		t.Fatalf("UpdateMapping (measured 0): %v", err)
	}
	want = audio{2.5, 300, 0, routing.AudioLimitPerformance}
	if got := stored(); got != want {
		t.Fatalf("after a measured 0: stored = %+v, want %+v", got, want)
	}

	// The limit "" sent alone clears the pair, and only the pair.
	if _, err := update(`{"audio_realtime_concurrency":2,"audio_concurrency_limit":"resources"}`); err != nil {
		t.Fatalf("UpdateMapping (resources): %v", err)
	}
	if _, err := update(`{"audio_concurrency_limit":""}`); err != nil {
		t.Fatalf("UpdateMapping (clear the pair): %v", err)
	}
	want = audio{2.5, 300, 0, ""}
	if got := stored(); got != want {
		t.Fatalf("after clearing the pair: stored = %+v, want %+v", got, want)
	}

	// Unlocked again, the next benchmark run writes as before.
	if _, err := update(`{"metrics_locked":false}`); err != nil {
		t.Fatalf("UpdateMapping (unlock): %v", err)
	}
	if err := routeStore.UpdateMappingAudioMetrics(ctx, created.ID, routing.AudioMetrics{RateX: 1.75}, "audio_speed", now.Add(2*time.Hour)); err != nil {
		t.Fatalf("UpdateMappingAudioMetrics (unlocked): %v", err)
	}
	if got := stored(); got.rate != 1.75 {
		t.Fatalf("after an unlocked benchmark write: rate = %v, want 1.75", got.rate)
	}
}

func TestNormalizeFlavorsAcceptsDecisionsAndNeverDefaultsIt(t *testing.T) {
	got, err := normalizeApplicationFlavors([]string{routing.APIFlavorDecisions})
	if err != nil || !reflect.DeepEqual(got, []string{routing.APIFlavorDecisions}) {
		t.Fatalf("[decisions] = %v, %v, want it kept", got, err)
	}
	got, err = normalizeApplicationFlavors([]string{})
	if err != nil || !reflect.DeepEqual(got, []string{routing.APIFlavorOpenAI, routing.APIFlavorAnthropic}) {
		t.Fatalf("[] = %v, %v, want the [openai anthropic] default", got, err)
	}
	if _, err := normalizeApplicationFlavors([]string{"bogus"}); !errors.Is(err, ErrApplicationFlavorInvalid) {
		t.Fatalf("[bogus] error = %v, want ErrApplicationFlavorInvalid", err)
	}
}

// (decision, no) is reserved on the same terms as (speech, no): the
// systemone_probe is the writer entitled to establish it.
func TestReservedManualVerdictRefusesDecisionNo(t *testing.T) {
	if !reservedManualVerdict(routing.CapabilityDecision, routing.CapabilityNo) {
		t.Error("(decision, no) must be reserved")
	}
	if reservedManualVerdict(routing.CapabilityDecision, routing.CapabilityYes) {
		t.Error("(decision, yes) must stay writable")
	}
	if reservedManualVerdict(routing.CapabilityDecision, "") {
		t.Error("the reset must never be refused")
	}
}

func TestCreateApplicationVllmSRTimeoutDefault(t *testing.T) {
	now := time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC)
	svc, _ := newServerTestService(t, now)
	server := createTestServer(t, svc, "S", "s.example.test")
	dto, err := svc.CreateApplication(context.Background(), ownerToken(), server.ID, CreateApplicationRequest{
		Type: routing.ProviderVllmSR, Port: 9100, Scheme: "http",
	})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}
	if dto.TimeoutMS != 600000 {
		t.Fatalf("TimeoutMS = %d, want 600000", dto.TimeoutMS)
	}
}

// TestViewRuntimeTypeStrataApplication pins that a direct strata application's
// mappings take the strata runtime kind, and with it the chat role.
func TestViewRuntimeTypeStrataApplication(t *testing.T) {
	view := mappingView{
		app:     routing.Application{Type: routing.ProviderStrata},
		mapping: routing.ModelMapping{ID: "m1"},
	}
	if got := viewRuntimeType(view, runtimeSpecIndex{}); got != routing.RuntimeSpecTypeStrata {
		t.Fatalf("viewRuntimeType = %q, want strata", got)
	}
	if got := routing.DeriveRole(viewRuntimeType(view, runtimeSpecIndex{}), nil); got != routing.RoleChat {
		t.Fatalf("role = %q, want chat", got)
	}
}

// TestModeValidatorsAndTheEmulateMode pins where routing.EndpointModeEmulate
// may be stored (#380 part 2): the two decision-mode validators accept it
// (trimmed, case-sensitive), and the responses/messages validator never does.
func TestModeValidatorsAndTheEmulateMode(t *testing.T) {
	for name, valid := range map[string]func(string) (routing.EndpointMode, bool){
		"validDecisionsMode": validDecisionsMode,
		"validSystemOneMode": validSystemOneMode,
	} {
		for _, raw := range []string{string(routing.EndpointModeEmulate), " emulate "} {
			if m, ok := valid(raw); !ok || m != routing.EndpointModeEmulate {
				t.Fatalf("%s(%q) = %q, %v; want emulate", name, raw, m, ok)
			}
		}
		if m, ok := valid("Emulate"); ok || m != "" {
			t.Fatalf("%s(%q) = %q, %v; want rejected", name, "Emulate", m, ok)
		}
	}
	for _, raw := range []string{string(routing.EndpointModeEmulate), " emulate ", "Emulate"} {
		if m, ok := validEndpointMode(raw); ok || m != "" {
			t.Fatalf("validEndpointMode(%q) = %q, %v; want rejected", raw, m, ok)
		}
	}
}
