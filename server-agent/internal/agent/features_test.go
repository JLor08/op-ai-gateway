// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package agent

import (
	"encoding/json"
	"op-ai-server-agent/internal/config"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// semverLTE reports whether a <= b for two "x.y.z" SemVer strings (no
// pre-release/build metadata -- neither Version nor any Feature.Since ever
// carries one). Test-only: production code negotiates by NAME EQUALITY, never
// by comparing versions, so this helper exists solely to guard the registry
// itself (TestFeatureRegistry below), not to gate any runtime behavior.
func semverLTE(a, b string) bool {
	pa, oka := parseSemver(a)
	pb, okb := parseSemver(b)
	if !oka || !okb {
		return false
	}
	for i := 0; i < 3; i++ {
		if pa[i] != pb[i] {
			return pa[i] < pb[i]
		}
	}
	return true
}

func parseSemver(v string) ([3]int, bool) {
	var out [3]int
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

func TestSemverLTEHelper(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"0.1.0", "0.2.0", true},
		{"0.2.0", "0.2.0", true},
		{"0.3.0", "0.2.0", false},
		{"1.0.0", "0.9.9", false},
		{"0.9.9", "1.0.0", true},
	}
	for _, c := range cases {
		if got := semverLTE(c.a, c.b); got != c.want {
			t.Errorf("semverLTE(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
	if semverLTE("not-a-version", "0.2.0") {
		t.Error("semverLTE should reject a malformed version")
	}
}

// TestFeatureRegistry is the version guard: it fails the build the moment a
// feature entry's Since outruns agent.Version, which is exactly what
// happens when a new Feature is appended without the accompanying MINOR
// bump. It also enforces the registry's two other invariants: every name is
// snake_case, and no name repeats.
func TestFeatureRegistry(t *testing.T) {
	nameRe := regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	seen := map[string]bool{}
	for _, f := range Features {
		if !nameRe.MatchString(f.Name) {
			t.Errorf("feature name %q is not snake_case", f.Name)
		}
		if seen[f.Name] {
			t.Errorf("duplicate feature %q", f.Name)
		}
		seen[f.Name] = true
		if !semverLTE(f.Since, Version) {
			t.Errorf("feature %q Since %s > Version %s — bump agent.Version", f.Name, f.Since, Version)
		}
	}
}

func TestFeatureNamesMatchesRegistry(t *testing.T) {
	names := FeatureNames()
	if len(names) != len(Features) {
		t.Fatalf("FeatureNames() len = %d, want %d", len(names), len(Features))
	}
	for i, f := range Features {
		if names[i] != f.Name {
			t.Errorf("FeatureNames()[%d] = %q, want %q", i, names[i], f.Name)
		}
	}
}

// mirrorBothConfig is a config with both mirror roles on, under which every
// registry feature is declared.
func mirrorBothConfig() config.Config {
	return config.Config{StorageModelsDir: "/srv/models", MirrorDir: "/srv/mirror", MirrorClient: true}
}

// TestCapabilitiesJSONShape pins the wire shape: exactly one key,
// "features", carrying the registry names (all of them with both mirror
// roles configured). agent_version must NOT appear -- it is reported once,
// as the sample's own top-level field, so a version bump has a single place
// to touch.
func TestCapabilitiesJSONShape(t *testing.T) {
	raw := capabilitiesJSON(mirrorBothConfig())
	if raw == nil {
		t.Fatal("capabilitiesJSON() returned nil, want a valid JSON object")
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		t.Fatalf("capabilitiesJSON() is not a JSON object: %v (raw=%s)", err, raw)
	}
	if _, dup := keys["agent_version"]; dup {
		t.Errorf("capabilitiesJSON() carries agent_version (%s); the version belongs on the sample's top-level agent_version field only", raw)
	}
	if len(keys) != 1 {
		t.Errorf("capabilitiesJSON() has %d keys (%s), want exactly one (features)", len(keys), raw)
	}
	var features []string
	if err := json.Unmarshal(keys["features"], &features); err != nil {
		t.Fatalf("capabilitiesJSON().features is not a string array: %v (raw=%s)", err, raw)
	}
	if len(features) != len(Features) {
		t.Fatalf("capabilitiesJSON().features = %v, want the %d registry names", features, len(Features))
	}
	for i, f := range Features {
		if features[i] != f.Name {
			t.Errorf("capabilitiesJSON().features[%d] = %q, want %q", i, features[i], f.Name)
		}
	}
}

// TestCapabilitiesJSONReturnsAFreshSliceEachCall is the aliasing guard:
// capabilitiesJSON hands out a copy of a package-level template, so a
// caller that ever wrote through the json.RawMessage it received must not
// be able to corrupt every later sample's capabilities -- the same class of
// bug sample.EmptyCapabilities exists as a function to prevent.
func TestCapabilitiesJSONReturnsAFreshSliceEachCall(t *testing.T) {
	first := capabilitiesJSON(config.Config{})
	want := string(first)
	for i := range first {
		first[i] = 'X'
	}
	if got := string(capabilitiesJSON(config.Config{})); got != want {
		t.Fatalf("after overwriting a returned capabilities slice, the next call returned %q, want %q -- capabilitiesJSON must copy, never alias the package-level template", got, want)
	}
}

// TestRuntimeConfigAckFeatureIsDeclared pins the acknowledgement feature's
// exact wire NAME and the version it ships in. The name is the whole
// negotiation: the gateway checks this literal string before it will wait
// for an acknowledgement instead of falling back to its fixed isolation
// delay, and nothing in this module gates on it -- so a rename here breaks
// the gateway silently, with no compiler and no other test to catch it.
// This is the same two-sides-of-one-contract reasoning that makes
// internal/runtime carry its own copy of the runtime_manager literal.
func TestRuntimeConfigAckFeatureIsDeclared(t *testing.T) {
	const name = "runtime_config_ack"
	for _, f := range Features {
		if f.Name != name {
			continue
		}
		if f.Since != "0.3.0" {
			t.Fatalf("feature %q Since = %q, want 0.3.0 (the branch's single bump)", name, f.Since)
		}
		return
	}
	t.Fatalf("Features does not declare %q; the gateway cannot know an acknowledgement will ever arrive: %+v", name, Features)
}

// TestGPUSelectionFeatureIsDeclared pins the GPU-selection feature's exact wire
// NAME and the version it ships in. The gateway checks this literal string
// before it tells the portal the connected agent can honor a custom GPU order
// and expand the ${..._DEVICES} placeholders; a rename here would break that
// negotiation silently. Same two-sides-of-one-contract reasoning as
// TestRuntimeConfigAckFeatureIsDeclared.
func TestGPUSelectionFeatureIsDeclared(t *testing.T) {
	const name = "gpu_selection"
	for _, f := range Features {
		if f.Name != name {
			continue
		}
		if f.Since != "0.4.0" {
			t.Fatalf("feature %q Since = %q, want 0.4.0 (the branch's single bump)", name, f.Since)
		}
		return
	}
	t.Fatalf("Features does not declare %q; the gateway cannot know the agent honors GPU order / device placeholders: %+v", name, Features)
}

// TestRuntimeAPITokenFeatureIsDeclared pins the runtime-API-token feature's
// exact wire NAME and the version it ships in. The gateway/portal check this
// literal string before trusting that a runtime-spec api_token will actually
// be resolved, masked, and redacted by the connected agent rather than
// passed through literally or leaked in a report; a rename here would break
// that negotiation silently. Same two-sides-of-one-contract reasoning as
// TestRuntimeConfigAckFeatureIsDeclared and TestGPUSelectionFeatureIsDeclared.
func TestRuntimeAPITokenFeatureIsDeclared(t *testing.T) {
	const name = "runtime_api_token"
	for _, f := range Features {
		if f.Name != name {
			continue
		}
		if f.Since != "0.5.0" {
			t.Fatalf("feature %q Since = %q, want 0.5.0 (the branch's single bump)", name, f.Since)
		}
		return
	}
	t.Fatalf("Features does not declare %q; the gateway/portal cannot know a runtime-spec API token will be honored by this agent: %+v", name, Features)
}

// TestRuntimeModelProbeFeatureIsDeclared pins the runtime-model-probe
// feature's exact wire NAME and the version it ships in. The gateway/portal check
// this literal string before trusting that the connected agent probes each
// managed child model server for its context size and live request metrics
// and reports them in the per-runtime telemetry sample
// (sample.RuntimeSample.ContextSize/ActiveRequests/QueueDepth); a rename
// here would break that negotiation silently. Same
// two-sides-of-one-contract reasoning as TestRuntimeConfigAckFeatureIsDeclared,
// TestGPUSelectionFeatureIsDeclared, and TestRuntimeAPITokenFeatureIsDeclared.
func TestRuntimeModelProbeFeatureIsDeclared(t *testing.T) {
	const name = "runtime_model_probe"
	for _, f := range Features {
		if f.Name != name {
			continue
		}
		if f.Since != "0.6.0" {
			t.Fatalf("feature %q Since = %q, want 0.6.0 (the feature's shipped version)", name, f.Since)
		}
		return
	}
	t.Fatalf("Features does not declare %q; the gateway/portal cannot know this agent probes managed model servers for context size and live request metrics: %+v", name, Features)
}

// TestFeaturesDeclareRuntimeUpstreamProps pins the #58 capability: the
// gateway's app-health pass fail-closed-gates its /upstream/{model}/props
// probing on this exact name, so a rename here silently turns that probing
// off for every agent.
func TestFeaturesDeclareRuntimeUpstreamProps(t *testing.T) {
	found := false
	for _, f := range Features {
		if f.Name == "runtime_upstream_props" {
			found = true
			if f.Since != "0.7.0" {
				t.Fatalf("runtime_upstream_props Since = %q, want 0.7.0", f.Since)
			}
		}
	}
	if !found {
		t.Fatal("Features does not declare runtime_upstream_props")
	}
}

// TestFeaturesDeclareRuntimeEnsure pins the ensure-route capability: the
// gateway sends POST /ensure/{model} -- the Load and the VRAM probe of an
// images-only managed child -- only to an agent that declares this exact
// name, and refuses those runs for every other agent, so a rename here
// silently refuses them on every agent.
func TestFeaturesDeclareRuntimeEnsure(t *testing.T) {
	found := false
	for _, f := range Features {
		if f.Name == "runtime_ensure" {
			found = true
			if f.Since != "0.8.0" {
				t.Fatalf("runtime_ensure Since = %q, want 0.8.0", f.Since)
			}
		}
	}
	if !found {
		t.Fatal("Features does not declare runtime_ensure")
	}
}

// TestFeaturesDeclareMultipartProxy pins the multipart-edit capability: the
// gateway relays POST /v1/images/edits (a multipart/form-data body) to an
// agent-launched child only when this agent declares this exact name -- a
// router without the multipart branch json-unmarshals the body, finds no
// model, and answers 404 runtime.model_not_managed, which cannot be told apart
// from an unknown model -- so a rename here silently refuses every edit to an
// agent target. The gateway spells the same string in its own constant
// (multipartProxyFeature, gateway/backend/internal/gateway/agent_features.go);
// this module cannot import it.
func TestFeaturesDeclareMultipartProxy(t *testing.T) {
	found := false
	for _, f := range Features {
		if f.Name == "multipart_proxy" {
			found = true
			if f.Since != "0.9.0" {
				t.Fatalf("multipart_proxy Since = %q, want 0.9.0", f.Since)
			}
		}
	}
	if !found {
		t.Fatal("Features does not declare multipart_proxy")
	}
	if !slices.Contains(FeatureNames(), "multipart_proxy") {
		t.Fatal("FeatureNames() does not carry multipart_proxy, so it never reaches the gateway in capabilities.features")
	}
	// The Version assertion moved to TestFeaturesDeclareRuntimeConfigFiles,
	// beside the newest feature (see the bump-rule note there).
}

// TestFeaturesDeclareRuntimeConfigFiles pins the config-file provisioning
// capability: a launch spec's config_files facet (#257) is written by this
// agent before the model process starts, and the GATEWAY/PORTAL warns when the
// connected agent predates it -- an older agent ignores the unknown field and
// launches the child with the file missing -- so a rename here silently
// disables that warning. The agent itself always honors what it receives; the
// flag exists for the gateway's benefit. The gateway spells the same string in
// its own constant; this module cannot import it.
func TestFeaturesDeclareRuntimeConfigFiles(t *testing.T) {
	found := false
	for _, f := range Features {
		if f.Name == "runtime_config_files" {
			found = true
			if f.Since != "0.10.0" {
				t.Fatalf("runtime_config_files Since = %q, want 0.10.0", f.Since)
			}
		}
	}
	if !found {
		t.Fatal("Features does not declare runtime_config_files")
	}
	if !slices.Contains(FeatureNames(), "runtime_config_files") {
		t.Fatal("FeatureNames() does not carry runtime_config_files, so it never reaches the gateway in capabilities.features")
	}
	// The Version assertion moved to TestFeaturesDeclareRuntimeVoices, beside
	// the newest feature (see the bump-rule note there).
}

// TestFeaturesDeclareRuntimeVoices pins the voices-route capability: this
// agent's runtime router serves GET /upstream/{model}/v1/audio/voices (#251), a
// read-only, never-start passthrough to a RUNNING audio.cpp child's voice
// listing, and the GATEWAY fetches a child's voices only from an agent that
// declares this exact name, fail-closed -- an older router never serves the
// route and answers a 404 (runtime.upstream_endpoint_not_allowed from 0.7.0 on,
// runtime.model_not_managed before 0.7.0) for every such read -- so a rename
// here silently stops every agent child's voices from being cached.
// The gateway spells the same string in its own constant
// (RuntimeVoicesFeature, gateway/backend/internal/gateway/agent_features.go);
// this module cannot import it.
func TestFeaturesDeclareRuntimeVoices(t *testing.T) {
	found := false
	for _, f := range Features {
		if f.Name == "runtime_voices" {
			found = true
			if f.Since != "0.11.0" {
				t.Fatalf("runtime_voices Since = %q, want 0.11.0", f.Since)
			}
		}
	}
	if !found {
		t.Fatal("Features does not declare runtime_voices")
	}
	if !slices.Contains(FeatureNames(), "runtime_voices") {
		t.Fatal("FeatureNames() does not carry runtime_voices, so it never reaches the gateway in capabilities.features")
	}
}

// TestFeaturesDeclareFullduplexProxy pins the full-duplex relay capability: this
// agent's runtime router can relay a full-duplex chunked request body to a
// child's streaming endpoint (live transcription), and the GATEWAY mints a
// live-transcription ticket for an agent target only from an agent that
// declares this exact name, fail-closed -- an older router has no such relay
// and answers 404 for the route, which cannot be told from an unknown model --
// so a rename here silently disables live transcription through the agent. The
// gateway spells the same string in its own constant (fullduplexProxyFeature,
// gateway/backend/internal/gateway/agent_features.go); this module cannot
// import it.
func TestFeaturesDeclareFullduplexProxy(t *testing.T) {
	found := false
	for _, f := range Features {
		if f.Name == "fullduplex_proxy" {
			found = true
			if f.Since != "0.12.0" {
				t.Fatalf("fullduplex_proxy Since = %q, want 0.12.0", f.Since)
			}
		}
	}
	if !found {
		t.Fatal("Features does not declare fullduplex_proxy")
	}
	if !slices.Contains(FeatureNames(), "fullduplex_proxy") {
		t.Fatal("FeatureNames() does not carry fullduplex_proxy, so it never reaches the gateway in capabilities.features")
	}
	// The Version assertion moved to TestFeaturesDeclareRuntimeModelParams,
	// beside the newest feature (see the bump-rule note there).
}

// TestFeaturesDeclareRuntimeModelParams pins the model-params-route capability.
// This agent's runtime router serves GET /upstream/{model}/v1/models, a
// read-only, never-start passthrough to a RUNNING audio.cpp child's model
// listing relayed with the inbound query (so ?include_params=true reaches the
// child), and the GATEWAY pulls each model's declared request params (e.g.
// language) only from an agent that declares this exact name, fail-closed -- an
// older router answers a 404 (runtime.upstream_endpoint_not_allowed) for the
// route -- so a rename here silently stops every agent child's declared params
// from being read. The gateway spells the same string in its own constant; this
// module cannot import it.
func TestFeaturesDeclareRuntimeModelParams(t *testing.T) {
	found := false
	for _, f := range Features {
		if f.Name == "runtime_model_params" {
			found = true
			if f.Since != "0.13.0" {
				t.Fatalf("runtime_model_params Since = %q, want 0.13.0", f.Since)
			}
		}
	}
	if !found {
		t.Fatal("Features does not declare runtime_model_params")
	}
	if !slices.Contains(FeatureNames(), "runtime_model_params") {
		t.Fatal("FeatureNames() does not carry runtime_model_params, so it never reaches the gateway in capabilities.features")
	}
	// The Version assertion moved to TestFeaturesDeclareRuntimeRAMMeasurement,
	// beside the newest feature (see the bump-rule note there).
}

// TestFeaturesDeclareRuntimeRAMMeasurement pins the RAM-measurement capability.
// This agent measures each managed child's resident host RAM (RSS off Windows,
// the private working set on it) and reports it as the runtime sample's
// spec-level ram_measured_mb (sample.RuntimeSample.RAMMeasuredMB), and the
// GATEWAY/PORTAL read the name to know a connected agent reports it -- an older
// agent sends no such field, which no probe of the agent can tell apart from a
// spec that simply has no process -- so a rename here silently turns that
// knowledge off. The agent gates nothing on the name. The gateway spells the
// same string in its own constant (RuntimeRAMMeasurementFeature,
// gateway/backend/internal/gateway/agent_features.go); this module cannot
// import it.
func TestFeaturesDeclareRuntimeRAMMeasurement(t *testing.T) {
	found := false
	for _, f := range Features {
		if f.Name == "runtime_ram_measurement" {
			found = true
			if f.Since != "0.14.0" {
				t.Fatalf("runtime_ram_measurement Since = %q, want 0.14.0", f.Since)
			}
		}
	}
	if !found {
		t.Fatal("Features does not declare runtime_ram_measurement")
	}
	if !slices.Contains(FeatureNames(), "runtime_ram_measurement") {
		t.Fatal("FeatureNames() does not carry runtime_ram_measurement, so it never reaches the gateway in capabilities.features")
	}
	// The Version assertion moved to TestFeaturesDeclareRuntimeRAMAccounting,
	// beside the newest feature (see the bump-rule note there).
}

// TestFeaturesDeclareRuntimeRAMAccounting pins the RAM-accounting capability.
// This agent receives each spec's
// host-RAM demand on the runtime-config wire as the spec-level ram_mb
// (runtime.Spec.RAMMB) and accounts for it, so the GATEWAY/PORTAL read the name
// to know a connected agent honours that figure -- an older agent ignores the
// field entirely, which no probe of the agent can tell apart from one that
// accounts for it -- so a rename here silently turns that knowledge off. The
// gateway spells the same string in its own constant
// (RuntimeRAMAccountingFeature, gateway/backend/internal/gateway/
// agent_features.go); this module cannot import it.
func TestFeaturesDeclareRuntimeRAMAccounting(t *testing.T) {
	found := false
	for _, f := range Features {
		if f.Name == "runtime_ram_accounting" {
			found = true
			if f.Since != "0.14.0" {
				t.Fatalf("runtime_ram_accounting Since = %q, want 0.14.0", f.Since)
			}
		}
	}
	if !found {
		t.Fatal("Features does not declare runtime_ram_accounting")
	}
	if !slices.Contains(FeatureNames(), "runtime_ram_accounting") {
		t.Fatal("FeatureNames() does not carry runtime_ram_accounting, so it never reaches the gateway in capabilities.features")
	}
	// The Version assertion moved to TestFeaturesDeclareRuntimeInstances,
	// beside the newest feature (see the bump-rule note there).
}

// TestFeaturesDeclareRuntimeRoleEviction pins the role-aware eviction capability.
// This agent captures each spec's pushed model role onto its admission snapshot
// and protects a model used within the eviction grace window from being a
// victim. The flag is declared for telemetry and visibility only (so the portal
// can show that a connected agent evicts that way) and gates nothing: the
// runtime-config document stays one shared, non-feature-gated document per
// server, the role field degrades safely on an agent that ignores it, and
// co-residency stays on the existing wire field. A rename here silently turns
// the portal's knowledge off. The gateway spells the same string in its own
// constant (RuntimeRoleEvictionFeature,
// gateway/backend/internal/gateway/agent_features.go); this module cannot
// import it.
func TestFeaturesDeclareRuntimeRoleEviction(t *testing.T) {
	found := false
	for _, f := range Features {
		if f.Name == "runtime_role_eviction" {
			found = true
			if f.Since != "0.15.0" {
				t.Fatalf("runtime_role_eviction Since = %q, want 0.15.0", f.Since)
			}
		}
	}
	if !found {
		t.Fatal("Features does not declare runtime_role_eviction")
	}
	if !slices.Contains(FeatureNames(), "runtime_role_eviction") {
		t.Fatal("FeatureNames() does not carry runtime_role_eviction, so it never reaches the gateway in capabilities.features")
	}
}

// TestFeaturesDeclareRuntimeInstances pins the multi-instance capability and the
// version assertion that ships with it. This agent runs several instances
// (processes) of one replicable runtime spec: it reads the spec-level
// replicable/min_instances/max_instances fields, serves each extra instance
// under the model address "m#k" and reports one status row per instance. The
// GATEWAY gates real behavior on the name, fail-closed (it expands a replicable
// model into "m#k" candidates only on an agent that declared it), because an
// older agent silently ignores the unknown fields and answers 404
// runtime.model_not_managed for every "m#k" -- so a rename here silently turns
// the whole feature off. The gateway spells the same string in its own constant;
// this module cannot import it.
//
// The version assertion lived here, beside the then-newest feature, until
// 0.17.0 moved it to TestFeaturesDeclareRuntimeStop; it is the forcing
// function for the repository's bump rule: a change that moves Version has to
// come THROUGH this test and state which rule it followed. 0.8.0 was
// MINOR because agent.Features gained runtime_ensure; 0.8.1 and 0.8.2 were
// PATCH because they gained nothing (0.8.2 added the image_options telemetry
// field, gated on the gateway-declared capability_source_sdcpp, which is not an
// agent.Features entry); 0.9.0 was MINOR because agent.Features gained
// multipart_proxy; 0.9.1 and 0.9.2 were PATCH because they gained nothing (they
// probe an audio_cpp child's /v1/models, gated on the gateway-declared
// capability_source_audiocpp, which is not an agent.Features entry either);
// 0.10.0 was MINOR because agent.Features gained runtime_config_files; 0.10.1
// and 0.10.2 were PATCH (the speech_clone verdict, then the "clone" -> "clon"
// task-string correction, both read from the child's /v1/models task on the
// same gateway-declared capability_source_audiocpp source, which is not an
// agent.Features entry); 0.11.0 was MINOR because agent.Features gained
// runtime_voices; 0.11.1 was PATCH (the speech_streaming verdict, read from the
// audio_cpp child's /v1/models mode on the same gateway-declared
// capability_source_audiocpp source, which is not an agent.Features entry: an
// absent verdict already means the correct default, buffered); 0.12.0 was MINOR
// because agent.Features gained fullduplex_proxy; 0.13.0 was MINOR because
// agent.Features gained runtime_model_params; 0.14.0 is MINOR because
// agent.Features gained runtime_ram_measurement AND runtime_ram_accounting --
// one bump covers both, because a bump is per shipped change and the RunSpec
// RAM-accounting branch is one change (AGENTS.md, ServerAgent Version Rule), so
// the accounting flag declares Since 0.14.0 and Version did not move again;
// 0.15.0 was MINOR because agent.Features gained runtime_role_eviction -- the
// one bump for the co-residency rework branch, whatever its commit count;
// 0.16.0 is MINOR because agent.Features gained runtime_instances -- the one
// bump for the model-instance autoscaling branch (#340), whatever its commit
// count; 0.17.0 is MINOR because agent.Features gained runtime_stop, and its
// assertion lives in TestFeaturesDeclareRuntimeStop. A Since records the
// version a feature shipped in, so runtime_ensure's
// stays 0.8.0, multipart_proxy's stays 0.9.0, runtime_config_files' stays 0.10.0,
// runtime_voices' stays 0.11.0, fullduplex_proxy's stays 0.12.0,
// runtime_model_params' stays 0.13.0, runtime_ram_measurement's and
// runtime_ram_accounting's stay 0.14.0, runtime_role_eviction's stays 0.15.0 and
// runtime_instances' is 0.16.0.
func TestFeaturesDeclareRuntimeInstances(t *testing.T) {
	if FeatureRuntimeInstances != "runtime_instances" {
		t.Fatalf("FeatureRuntimeInstances = %q, want the wire literal runtime_instances", FeatureRuntimeInstances)
	}
	found := false
	for _, f := range Features {
		if f.Name == "runtime_instances" {
			found = true
			if f.Since != "0.16.0" {
				t.Fatalf("runtime_instances Since = %q, want 0.16.0", f.Since)
			}
		}
	}
	if !found {
		t.Fatal("Features does not declare runtime_instances")
	}
	if !slices.Contains(FeatureNames(), "runtime_instances") {
		t.Fatal("FeatureNames() does not carry runtime_instances, so it never reaches the gateway in capabilities.features")
	}
}

// TestFeaturesDeclareRuntimeStop pins the runtime_stop declaration and the
// version bump it brought. The GATEWAY gates the portal's Stop action on the
// name, fail-closed: a router without POST /stop/{model} hands the request to
// the model-routed proxy, which answers a bodiless POST with 404
// runtime.model_not_managed -- the same answer as an unmanaged model -- so only
// the declaration tells the two apart. The gateway spells the same string in
// its own constant; this module cannot import it.
//
// The version assertion lives here, beside the newest feature: 0.17.0 is MINOR
// because agent.Features gained runtime_stop -- the one bump for the
// live-status row actions branch, whatever its commit count. runtime_instances'
// Since stays 0.16.0 (TestFeaturesDeclareRuntimeInstances).
func TestFeaturesDeclareRuntimeStop(t *testing.T) {
	if FeatureRuntimeStop != "runtime_stop" {
		t.Fatalf("FeatureRuntimeStop = %q, want the wire literal runtime_stop", FeatureRuntimeStop)
	}
	found := false
	for _, f := range Features {
		if f.Name == "runtime_stop" {
			found = true
			if f.Since != "0.17.0" {
				t.Fatalf("runtime_stop Since = %q, want 0.17.0", f.Since)
			}
		}
	}
	if !found {
		t.Fatal("Features does not declare runtime_stop")
	}
	if !slices.Contains(FeatureNames(), "runtime_stop") {
		t.Fatal("FeatureNames() does not carry runtime_stop, so it never reaches the gateway in capabilities.features")
	}
	if Version != "0.32.0" {
		t.Fatalf("Version = %q, want 0.32.0; runtime_stop keeps Since 0.17.0", Version)
	}
}

func TestFeaturesDeclareRPCCluster(t *testing.T) {
	if FeatureRPCCluster != "rpc_cluster" {
		t.Fatalf("FeatureRPCCluster = %q, want the wire literal rpc_cluster", FeatureRPCCluster)
	}
	found := false
	for _, f := range Features {
		if f.Name == "rpc_cluster" {
			found = true
			if f.Since != "0.18.0" {
				t.Fatalf("rpc_cluster Since = %q, want 0.18.0", f.Since)
			}
		}
	}
	if !found {
		t.Fatal("Features does not declare rpc_cluster")
	}
	if !slices.Contains(FeatureNames(), "rpc_cluster") {
		t.Fatal("FeatureNames() does not carry rpc_cluster")
	}
	if Version != "0.32.0" {
		t.Fatalf("Version = %q, want 0.32.0; rpc_cluster keeps Since 0.18.0", Version)
	}
}

func TestFeaturesDeclareRuntimeExecWSL(t *testing.T) {
	if FeatureRuntimeExecWSL != "runtime_exec_wsl" {
		t.Fatalf("FeatureRuntimeExecWSL = %q, want the wire literal runtime_exec_wsl", FeatureRuntimeExecWSL)
	}
	found := false
	for _, f := range Features {
		if f.Name == "runtime_exec_wsl" {
			found = true
			if f.Since != "0.19.0" {
				t.Fatalf("runtime_exec_wsl Since = %q, want 0.19.0", f.Since)
			}
		}
	}
	if !found {
		t.Fatal("Features does not declare runtime_exec_wsl")
	}
	if !slices.Contains(FeatureNames(), "runtime_exec_wsl") {
		t.Fatal("FeatureNames() does not carry runtime_exec_wsl")
	}
}

// TestFeaturesDeclareRealtimeProxy pins the realtime relay capability and the
// version bump it brought. This agent's runtime router serves GET
// /realtime/{model}, a WebSocket relay to a managed child's /v1/realtime that
// holds the spec admitted for the whole session. The GATEWAY dials it only on
// an agent that declares this exact name, fail-closed: a router without the
// route hands the bodiless upgrade to the model-routed proxy, which answers 404
// runtime.model_not_managed -- the same answer as an unmanaged model -- so only
// the declaration tells the two apart. The gateway spells the same string in its
// own constant; this module cannot import it.
//
// 0.20.0 is MINOR because agent.Features gained realtime_proxy -- the one bump
// for the realtime branch (#395 Phase 3), whatever its commit count.
func TestFeaturesDeclareRealtimeProxy(t *testing.T) {
	if FeatureRealtimeProxy != "realtime_proxy" {
		t.Fatalf("FeatureRealtimeProxy = %q, want the wire literal realtime_proxy", FeatureRealtimeProxy)
	}
	found := false
	for _, f := range Features {
		if f.Name == "realtime_proxy" {
			found = true
			if f.Since != "0.20.0" {
				t.Fatalf("realtime_proxy Since = %q, want 0.20.0", f.Since)
			}
		}
	}
	if !found {
		t.Fatal("Features does not declare realtime_proxy")
	}
	if !slices.Contains(FeatureNames(), "realtime_proxy") {
		t.Fatal("FeatureNames() does not carry realtime_proxy, so it never reaches the gateway in capabilities.features")
	}
	if Version != "0.32.0" {
		t.Fatalf("Version = %q, want 0.32.0; realtime_proxy keeps Since 0.20.0", Version)
	}
}

func TestFeaturesDeclareStrataFlags(t *testing.T) {
	if FeatureRuntimeGPUMainLast != "runtime_gpu_main_last" {
		t.Fatalf("FeatureRuntimeGPUMainLast = %q", FeatureRuntimeGPUMainLast)
	}
	if FeatureRuntimeProcessTreeJob != "runtime_process_tree_job" {
		t.Fatalf("FeatureRuntimeProcessTreeJob = %q", FeatureRuntimeProcessTreeJob)
	}
	for _, name := range []string{"runtime_gpu_main_last", "runtime_process_tree_job"} {
		found := false
		for _, f := range Features {
			if f.Name == name {
				found = true
				if f.Since != "0.21.0" {
					t.Fatalf("%s Since = %q, want 0.21.0", name, f.Since)
				}
			}
		}
		if !found {
			t.Fatalf("Features does not declare %s", name)
		}
		if !slices.Contains(FeatureNames(), name) {
			t.Fatalf("FeatureNames() does not carry %s", name)
		}
	}
	if Version != "0.32.0" {
		t.Fatalf("Version = %q, want 0.32.0", Version)
	}
}

// TestAgentFeaturesDeclaresRuntimeLogFiles pins the log-file tailing capability
// (#430) and the version bump it brought: the agent tails a spec's declared
// log_files into their own live-log streams and adds log_file_tails to
// last_error. The gateway and the portal read the name to tell an agent that
// ignores log_files from one whose files simply say nothing yet; they spell the
// same string in their own constants, which this module cannot import.
//
// 0.26.0 is MINOR because agent.Features gained runtime_log_files -- the one
// bump for the log-files branch, whatever its commit count.
func TestAgentFeaturesDeclaresRuntimeLogFiles(t *testing.T) {
	if FeatureRuntimeLogFiles != "runtime_log_files" {
		t.Fatalf("FeatureRuntimeLogFiles = %q, want the wire literal runtime_log_files", FeatureRuntimeLogFiles)
	}
	found := false
	for _, f := range Features {
		if f.Name == FeatureRuntimeLogFiles {
			found = true
			if f.Since != "0.26.0" {
				t.Fatalf("runtime_log_files Since = %q, want 0.26.0", f.Since)
			}
		}
	}
	if !found {
		t.Fatal("Features does not declare runtime_log_files")
	}
	if !slices.Contains(FeatureNames(), "runtime_log_files") {
		t.Fatal("FeatureNames() does not carry runtime_log_files, so it never reaches the gateway in capabilities.features")
	}
	if Version != "0.32.0" {
		t.Fatalf("Version = %q, want 0.32.0", Version)
	}
}

// TestMixedVendorFeaturesAreDeclared pins the two mixed NVIDIA+AMD GPU flags
// by exact wire NAME and the version they ship in. The gateway negotiates on
// these literals before it saves vendor-aware specs or RPC cluster members
// bound to loopback, and nothing in this module gates on them, so a rename
// here would break that negotiation silently.
func TestMixedVendorFeaturesAreDeclared(t *testing.T) {
	for _, name := range []string{FeatureGPUVendorIdentity, FeatureRPCClusterSameHost} {
		if !slices.Contains(FeatureNames(), name) {
			t.Fatalf("FeatureNames() does not carry %q", name)
		}
		found := false
		for _, f := range Features {
			if f.Name == name {
				found = true
				if f.Since != "0.27.0" {
					t.Fatalf("feature %q Since = %q, want 0.27.0 (the branch's single bump)", name, f.Since)
				}
			}
		}
		if !found {
			t.Fatalf("Features does not declare %q", name)
		}
	}
	if FeatureGPUVendorIdentity != "gpu_vendor_identity" {
		t.Fatalf("FeatureGPUVendorIdentity = %q, want gpu_vendor_identity", FeatureGPUVendorIdentity)
	}
	if FeatureRPCClusterSameHost != "rpc_cluster_same_host" {
		t.Fatalf("FeatureRPCClusterSameHost = %q, want rpc_cluster_same_host", FeatureRPCClusterSameHost)
	}
}

func TestFeaturesDeclareDiskTelemetry(t *testing.T) {
	if FeatureDiskTelemetry != "disk_telemetry" {
		t.Fatalf("FeatureDiskTelemetry = %q, want the wire literal disk_telemetry", FeatureDiskTelemetry)
	}
	for _, f := range Features {
		if f.Name == FeatureDiskTelemetry {
			if f.Since != "0.28.0" {
				t.Fatalf("disk_telemetry Since = %q, want 0.28.0", f.Since)
			}
			return
		}
	}
	t.Fatal("Features does not declare disk_telemetry")
}

func TestFeaturesDeclareStorageRole(t *testing.T) {
	if FeatureStorageRole != "storage_role" {
		t.Fatalf("FeatureStorageRole = %q, want the wire literal storage_role", FeatureStorageRole)
	}
	for _, f := range Features {
		if f.Name == FeatureStorageRole {
			if f.Since != "0.28.0" {
				t.Fatalf("storage_role Since = %q, want 0.28.0", f.Since)
			}
			return
		}
	}
	t.Fatal("Features does not declare storage_role")
}

func TestFeaturesDeclareStorageTarget(t *testing.T) {
	if FeatureStorageTarget != "storage_target" {
		t.Fatalf("FeatureStorageTarget = %q, want the wire literal storage_target", FeatureStorageTarget)
	}
	for _, f := range Features {
		if f.Name == FeatureStorageTarget {
			if f.Since != "0.28.0" {
				t.Fatalf("storage_target Since = %q, want 0.28.0", f.Since)
			}
			return
		}
	}
	t.Fatal("Features does not declare storage_target")
}

func TestFeaturesDeclareRuntimeInstalledBinaries(t *testing.T) {
	if FeatureRuntimeInstalledBinaries != "runtime_installed_binaries" {
		t.Fatalf("FeatureRuntimeInstalledBinaries = %q, want the wire literal runtime_installed_binaries", FeatureRuntimeInstalledBinaries)
	}
	for _, f := range Features {
		if f.Name == FeatureRuntimeInstalledBinaries {
			if f.Since != "0.28.0" {
				t.Fatalf("runtime_installed_binaries Since = %q, want 0.28.0", f.Since)
			}
			if !slices.Contains(FeatureNames(), FeatureRuntimeInstalledBinaries) {
				t.Fatal("FeatureNames() does not carry runtime_installed_binaries")
			}
			return
		}
	}
	t.Fatal("Features does not declare runtime_installed_binaries")
}

// TestFeaturesDeclareInstallScripts pins install_scripts: the agent runs a
// binary package's install script at the final path, seals and snapshots the
// tree. Its Since is the install-packages bump, 0.29.0.
func TestFeaturesDeclareInstallScripts(t *testing.T) {
	if FeatureInstallScripts != "install_scripts" {
		t.Fatalf("FeatureInstallScripts = %q, want the wire literal install_scripts", FeatureInstallScripts)
	}
	for _, f := range Features {
		if f.Name == FeatureInstallScripts {
			if f.Since != "0.29.0" || sinceInstallPackages != "0.29.0" {
				t.Fatalf("install_scripts Since = %q, want 0.29.0", f.Since)
			}
			if !slices.Contains(FeatureNames(), FeatureInstallScripts) {
				t.Fatal("FeatureNames() does not carry install_scripts")
			}
			if Version != "0.32.0" {
				t.Fatalf("Version = %q, want 0.32.0", Version)
			}
			return
		}
	}
	t.Fatal("Features does not declare install_scripts")
}

// TestFeaturesDeclareInstallWSLTargets pins install_wsl_targets: copy targets
// inside WSL distros, listed in the install block. Its Since is the
// install-packages bump, 0.29.0.
func TestFeaturesDeclareInstallWSLTargets(t *testing.T) {
	if FeatureInstallWSLTargets != "install_wsl_targets" {
		t.Fatalf("FeatureInstallWSLTargets = %q, want the wire literal install_wsl_targets", FeatureInstallWSLTargets)
	}
	for _, f := range Features {
		if f.Name == FeatureInstallWSLTargets {
			if f.Since != "0.29.0" {
				t.Fatalf("install_wsl_targets Since = %q, want 0.29.0", f.Since)
			}
			if !slices.Contains(FeatureNames(), FeatureInstallWSLTargets) {
				t.Fatal("FeatureNames() does not carry install_wsl_targets")
			}
			return
		}
	}
	t.Fatal("Features does not declare install_wsl_targets")
}

// TestMirrorFeaturesRegistered pins mirror_serve and mirror_client: their
// wire literals, their Since (the storage-mirror bump, 0.30.0) and Version.
func TestMirrorFeaturesRegistered(t *testing.T) {
	if FeatureMirrorServe != "mirror_serve" || FeatureMirrorClient != "mirror_client" {
		t.Fatalf("FeatureMirrorServe/FeatureMirrorClient = %q/%q, want the wire literals mirror_serve/mirror_client", FeatureMirrorServe, FeatureMirrorClient)
	}
	if sinceStorageMirror != "0.30.0" || Version != "0.32.0" {
		t.Fatalf("sinceStorageMirror/Version = %q/%q, want 0.30.0/0.32.0", sinceStorageMirror, Version)
	}
	for _, name := range []string{FeatureMirrorServe, FeatureMirrorClient} {
		i := slices.IndexFunc(Features, func(f Feature) bool { return f.Name == name })
		if i < 0 {
			t.Fatalf("Features does not register %s", name)
		}
		if Features[i].Since != "0.30.0" {
			t.Errorf("%s Since = %q, want 0.30.0", name, Features[i].Since)
		}
		if !slices.Contains(FeatureNames(), name) {
			t.Errorf("FeatureNames() does not carry %s", name)
		}
	}
}

// TestMirrorFeaturesDeclaredOnlyWhenConfigured pins the one conditional part
// of capabilities.features: mirror_serve rides only while mirror_dir is set
// (MirrorConfigured), mirror_client only while mirror_client is on
// (MirrorClientEnabled); every other registry name always rides, in registry
// order.
func TestMirrorFeaturesDeclaredOnlyWhenConfigured(t *testing.T) {
	declared := func(cfg config.Config) []string {
		t.Helper()
		var caps struct {
			Features []string `json:"features"`
		}
		if err := json.Unmarshal(capabilitiesJSON(cfg), &caps); err != nil {
			t.Fatal(err)
		}
		return caps.Features
	}
	without := func(drop ...string) []string {
		return slices.DeleteFunc(FeatureNames(), func(n string) bool { return slices.Contains(drop, n) })
	}
	serveOnly := config.Config{StorageModelsDir: "/srv/models", MirrorDir: "/srv/mirror"}
	clientOnly := config.Config{MirrorClient: true}
	for name, tc := range map[string]struct {
		cfg  config.Config
		want []string
	}{
		"neither":     {config.Config{StorageModelsDir: "/srv/models"}, without(FeatureMirrorServe, FeatureMirrorClient, FeatureMirrorCacheList, FeatureMirrorOCIPorts)},
		"serve only":  {serveOnly, without(FeatureMirrorClient, FeatureMirrorOCIPorts)},
		"client only": {clientOnly, without(FeatureMirrorServe, FeatureMirrorCacheList)},
		"both":        {mirrorBothConfig(), FeatureNames()},
	} {
		if got := declared(tc.cfg); !slices.Equal(got, tc.want) {
			t.Errorf("%s: features = %v, want %v", name, got, tc.want)
		}
	}
}

// TestMirrorCacheListFeature pins mirror_cache_list: its wire literal, its
// Since (the phase 2 bump, 0.31.0) and that it is declared only with the
// mirror configured.
func TestMirrorCacheListFeature(t *testing.T) {
	if FeatureMirrorCacheList != "mirror_cache_list" || sinceMirrorPhase2 != "0.31.0" {
		t.Fatalf("FeatureMirrorCacheList/sinceMirrorPhase2 = %q/%q", FeatureMirrorCacheList, sinceMirrorPhase2)
	}
	i := slices.IndexFunc(Features, func(f Feature) bool { return f.Name == FeatureMirrorCacheList })
	if i < 0 || Features[i].Since != "0.31.0" {
		t.Fatalf("registry entry = %d", i)
	}
	has := func(cfg config.Config) bool {
		var caps struct {
			Features []string `json:"features"`
		}
		if err := json.Unmarshal(capabilitiesJSON(cfg), &caps); err != nil {
			t.Fatal(err)
		}
		return slices.Contains(caps.Features, FeatureMirrorCacheList)
	}
	if has(config.Config{StorageModelsDir: "/srv/models"}) || has(config.Config{MirrorClient: true}) {
		t.Error("declared without the serve role")
	}
	if !has(config.Config{StorageModelsDir: "/srv/models", MirrorDir: "/srv/mirror"}) {
		t.Error("not declared with the mirror configured")
	}
}

// TestMirrorOCIPortsFeature pins mirror_oci_ports: its wire literal, its
// Since (the phase 3 bump, 0.32.0) and that it is declared only with
// mirror_client.
func TestMirrorOCIPortsFeature(t *testing.T) {
	if FeatureMirrorOCIPorts != "mirror_oci_ports" || sinceMirrorPhase3 != "0.32.0" {
		t.Fatalf("FeatureMirrorOCIPorts/sinceMirrorPhase3 = %q/%q", FeatureMirrorOCIPorts, sinceMirrorPhase3)
	}
	i := slices.IndexFunc(Features, func(f Feature) bool { return f.Name == FeatureMirrorOCIPorts })
	if i < 0 || Features[i].Since != "0.32.0" {
		t.Fatalf("registry entry = %d", i)
	}
	has := func(cfg config.Config) bool {
		var caps struct {
			Features []string `json:"features"`
		}
		if err := json.Unmarshal(capabilitiesJSON(cfg), &caps); err != nil {
			t.Fatal(err)
		}
		return slices.Contains(caps.Features, FeatureMirrorOCIPorts)
	}
	if has(config.Config{StorageModelsDir: "/srv/models"}) || has(config.Config{StorageModelsDir: "/srv/models", MirrorDir: "/srv/mirror"}) {
		t.Error("declared without mirror_client")
	}
	if !has(config.Config{MirrorClient: true}) {
		t.Error("not declared with mirror_client")
	}
}
