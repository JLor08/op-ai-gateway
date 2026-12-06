// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/usage"
	"reflect"
	"strings"
	"testing"
	"time"
)

// decodeJSONObject decodes raw into a generic object with UseNumber, the same
// way the helpers under test do, so two bodies compare by VALUE and a lossy
// number round-trip shows up as a difference instead of being normalised away.
func decodeJSONObject(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return obj
}

// TestRewriteNativeReasoningEffort walks the helper over every branch of the
// rewrite contract against Qwen 4's levels (off, low, high, xhigh). Three
// invariants are asserted for EVERY row rather than per-row, because each is
// the kind of thing a single forgotten row would let regress:
//
//   - the INPUT slice is never written to. proxyNative reads rel.raw again after
//     dispatch to build the payload capture, so an in-place edit would put a key
//     the client never sent into the capture;
//   - a changed body is a FRESH slice: scribbling over it afterwards must leave
//     the input untouched;
//   - an unchanged body is the ORIGINAL bytes, byte for byte.
func TestRewriteNativeReasoningEffort(t *testing.T) {
	const bigInt = "9007199254740993" // 2^53+1: a float64 round-trip would make it ...992
	none := routing.ReasoningSetting{Source: routing.CapabilitySourceManual}

	cases := []struct {
		name       string
		in         string
		setting    routing.ReasoningSetting
		hasSetting bool
		// want is the exact value-equal body expected when the helper changes
		// it; empty means the body must come back unchanged.
		want          string
		wantRequested string
		wantApplied   string
		wantErr       error
		// defaultApplies is a Responses or Messages relay, where the
		// mapping's default is written when nothing is requested.
		defaultApplies bool
		// offNone is a llama.cpp target: off also writes the top-level
		// reasoning_effort "none".
		offNone bool
		// wantNoLookup asserts the mapping's setting is never read.
		wantNoLookup bool
	}{
		// --- nothing requested: forward unchanged, never an error ---
		{name: "no effort field", in: `{"model":"m","messages":[]}`, setting: qwen4Levels, hasSetting: true, wantNoLookup: true},
		{name: "output_config null", in: `{"model":"m","output_config":null}`, setting: qwen4Levels, hasSetting: true},
		{name: "output_config without effort", in: `{"model":"m","output_config":{"format":{"type":"json_schema"}}}`, setting: qwen4Levels, hasSetting: true},
		{name: "output_config is not an object", in: `{"model":"m","output_config":"high"}`, setting: qwen4Levels, hasSetting: true},
		{name: "reasoning without effort", in: `{"model":"m","reasoning":{"summary":"auto"}}`, setting: qwen4Levels, hasSetting: true},
		{name: "thinking adaptive is no request", in: `{"model":"m","thinking":{"type":"adaptive"}}`, setting: qwen4Levels, hasSetting: true},
		{name: "no effort and a non-object chat_template_kwargs is left alone", in: `{"model":"m","chat_template_kwargs":"x"}`, setting: qwen4Levels, hasSetting: true},
		{name: "a default is never written into a non-object chat_template_kwargs", in: `{"model":"m","chat_template_kwargs":"x"}`, setting: qwen4Levels, hasSetting: true, defaultApplies: true},

		// --- nothing requested on a Responses or Messages relay: the default ---
		{
			name: "no effort field gets the mapping's default", in: `{"model":"m","messages":[]}`,
			setting: qwen4Levels, hasSetting: true, defaultApplies: true,
			want:        `{"model":"m","messages":[],"chat_template_kwargs":{"reasoning_effort":"high"}}`,
			wantApplied: "high",
		},
		{
			name: "an unknown level is no request: the default applies", in: `{"reasoning":{"effort":"turbo"}}`,
			setting: qwen4Levels, hasSetting: true, defaultApplies: true,
			want:          `{"chat_template_kwargs":{"reasoning_effort":"high"}}`,
			wantRequested: "turbo", wantApplied: "high",
		},
		{
			name: "a default of off on llama.cpp writes enable_thinking=false and the top-level none", in: `{"model":"m"}`,
			setting: routing.ReasoningSetting{Levels: []string{"off", "low", "high"}, Default: "off"}, hasSetting: true, defaultApplies: true, offNone: true,
			want:        `{"model":"m","reasoning_effort":"none","chat_template_kwargs":{"enable_thinking":false}}`,
			wantApplied: "off",
		},
		{name: "a mapping without a default writes nothing", in: `{"model":"m"}`, setting: routing.ReasoningSetting{Levels: []string{"low", "high"}}, hasSetting: true, defaultApplies: true},
		{name: "no setting writes nothing", in: `{"model":"m"}`, setting: routing.ReasoningSetting{}, hasSetting: false, defaultApplies: true},
		{name: "client enable_thinking false: no default, no read", in: `{"model":"m","chat_template_kwargs":{"enable_thinking":false}}`, setting: qwen4Levels, hasSetting: true, defaultApplies: true, wantNoLookup: true},
		{
			name: "client enable_thinking true gets the default beside it", in: `{"model":"m","chat_template_kwargs":{"enable_thinking":true}}`,
			setting: qwen4Levels, hasSetting: true, defaultApplies: true,
			want:        `{"model":"m","chat_template_kwargs":{"enable_thinking":true,"reasoning_effort":"high"}}`,
			wantApplied: "high",
		},

		// --- an effort field with no value is still removed ---
		{name: "effort null is removed", in: `{"model":"m","output_config":{"effort":null}}`, setting: qwen4Levels, hasSetting: true, want: `{"model":"m"}`},
		{name: "effort blank is removed", in: `{"model":"m","output_config":{"effort":"  \t","format":{"type":"json_schema"}}}`, setting: qwen4Levels, hasSetting: true, want: `{"model":"m","output_config":{"format":{"type":"json_schema"}}}`},
		{name: "non-string reasoning_effort alone is removed, nothing applied", in: `{"model":"m","reasoning_effort":5}`, setting: qwen4Levels, hasSetting: true, want: `{"model":"m"}`},

		// --- mapping onto the levels (Review Focus 1) ---
		{
			name:    "Responses medium maps to high, reasoning keeps its other keys",
			in:      `{"model":"m","input":"hi","reasoning":{"effort":"medium","summary":"auto"}}`,
			setting: qwen4Levels, hasSetting: true,
			want:          `{"model":"m","input":"hi","reasoning":{"summary":"auto"},"chat_template_kwargs":{"reasoning_effort":"high"}}`,
			wantRequested: "medium", wantApplied: "high",
		},
		{
			name:    "Anthropic max maps to xhigh and the emptied output_config is dropped",
			in:      `{"model":"m","output_config":{"effort":"max"},"thinking":{"type":"adaptive"}}`,
			setting: qwen4Levels, hasSetting: true,
			want:          `{"model":"m","thinking":{"type":"adaptive"},"chat_template_kwargs":{"reasoning_effort":"xhigh"}}`,
			wantRequested: "max", wantApplied: "xhigh",
		},
		{
			name:    "top-level reasoning_effort is moved into the kwargs",
			in:      `{"model":"m","reasoning_effort":"low"}`,
			setting: qwen4Levels, hasSetting: true,
			want:          `{"model":"m","chat_template_kwargs":{"reasoning_effort":"low"}}`,
			wantRequested: "low", wantApplied: "low",
		},
		{
			name:    "a client kwargs effort is mapped too, other kwargs kept",
			in:      `{"model":"m","chat_template_kwargs":{"reasoning_effort":"minimal","nested":{"a":[1,2]}}}`,
			setting: qwen4Levels, hasSetting: true,
			want:          `{"model":"m","chat_template_kwargs":{"reasoning_effort":"low","nested":{"a":[1,2]}}}`,
			wantRequested: "minimal", wantApplied: "low",
		},
		{
			name:    "the requested spelling is trimmed, the applied one canonical",
			in:      `{"output_config":{"effort":"  HIGH\n"}}`,
			setting: qwen4Levels, hasSetting: true,
			want:          `{"chat_template_kwargs":{"reasoning_effort":"high"}}`,
			wantRequested: "HIGH", wantApplied: "high",
		},
		{
			name:    "an exact match the client already sent in the kwargs is kept as the one field",
			in:      `{"output_config":{"effort":"high"},"chat_template_kwargs":{"reasoning_effort":"high"}}`,
			setting: qwen4Levels, hasSetting: true,
			want:          `{"chat_template_kwargs":{"reasoning_effort":"high"}}`,
			wantRequested: "high", wantApplied: "high",
		},
		{
			name:    "agreeing fields after normalisation are consistent and mapped once",
			in:      `{"reasoning":{"effort":"medium"},"reasoning_effort":" Medium "}`,
			setting: qwen4Levels, hasSetting: true,
			want:          `{"chat_template_kwargs":{"reasoning_effort":"high"}}`,
			wantRequested: "medium", wantApplied: "high",
		},
		{
			name:    "kwargs null is treated as absent",
			in:      `{"output_config":{"effort":"low"},"chat_template_kwargs":null}`,
			setting: qwen4Levels, hasSetting: true,
			want:          `{"chat_template_kwargs":{"reasoning_effort":"low"}}`,
			wantRequested: "low", wantApplied: "low",
		},
		{
			name:    "numbers elsewhere in the body stay lossless",
			in:      `{"max_tokens":` + bigInt + `,"temperature":0.30000000000000004,"x":{"y":[1.50,1e3]},"output_config":{"effort":"low"}}`,
			setting: qwen4Levels, hasSetting: true,
			want:          `{"max_tokens":` + bigInt + `,"temperature":0.30000000000000004,"x":{"y":[1.50,1e3]},"chat_template_kwargs":{"reasoning_effort":"low"}}`,
			wantRequested: "low", wantApplied: "low",
		},

		// --- off ---
		{
			name:    "off writes enable_thinking=false only",
			in:      `{"reasoning":{"effort":"none"},"chat_template_kwargs":{"foo":1}}`,
			setting: qwen4Levels, hasSetting: true,
			want:          `{"chat_template_kwargs":{"foo":1,"enable_thinking":false}}`,
			wantRequested: "none", wantApplied: "off",
		},
		{
			name:    "off on llama.cpp adds the top-level none",
			in:      `{"reasoning":{"effort":"none"},"chat_template_kwargs":{"foo":1}}`,
			setting: qwen4Levels, hasSetting: true, offNone: true,
			want:          `{"reasoning_effort":"none","chat_template_kwargs":{"foo":1,"enable_thinking":false}}`,
			wantRequested: "none", wantApplied: "off",
		},
		{
			name:    "thinking disabled on llama.cpp: kwargs off, the top-level none, thinking dropped",
			in:      `{"thinking":{"type":"disabled"},"max_tokens":64}`,
			setting: qwen4Levels, hasSetting: true, offNone: true,
			want:          `{"max_tokens":64,"reasoning_effort":"none","chat_template_kwargs":{"enable_thinking":false}}`,
			wantRequested: "off", wantApplied: "off",
		},
		{
			name:    "a mapped level on llama.cpp gets no top-level none",
			in:      `{"reasoning_effort":"medium"}`,
			setting: qwen4Levels, hasSetting: true, offNone: true,
			want:          `{"chat_template_kwargs":{"reasoning_effort":"high"}}`,
			wantRequested: "medium", wantApplied: "high",
		},
		{
			name:    "thinking disabled reads as off and is replaced by enable_thinking=false",
			in:      `{"thinking":{"type":"disabled"}}`,
			setting: qwen4Levels, hasSetting: true,
			want:          `{"chat_template_kwargs":{"enable_thinking":false}}`,
			wantRequested: "off", wantApplied: "off",
		},
		{
			name:    "output_config.effort wins over thinking disabled, which is dropped",
			in:      `{"thinking":{"type":"disabled"},"output_config":{"effort":"low"}}`,
			setting: qwen4Levels, hasSetting: true,
			want:          `{"chat_template_kwargs":{"reasoning_effort":"low"}}`,
			wantRequested: "low", wantApplied: "low",
		},
		{
			name:    "off without an off level maps to the lowest level",
			in:      `{"output_config":{"effort":"none"}}`,
			setting: routing.ReasoningSetting{Levels: []string{"low", "high"}, Default: "high"}, hasSetting: true,
			want:          `{"chat_template_kwargs":{"reasoning_effort":"low"}}`,
			wantRequested: "none", wantApplied: "low",
		},
		{
			name:    "thinking disabled without a setting changes nothing",
			in:      `{"thinking":{"type":"disabled"}}`,
			setting: routing.ReasoningSetting{}, hasSetting: false,
			wantRequested: "off",
		},
		{
			name:    "no levels strips the effort but keeps thinking disabled",
			in:      `{"thinking":{"type":"disabled"},"output_config":{"effort":"low"}}`,
			setting: none, hasSetting: true,
			want:          `{"thinking":{"type":"disabled"}}`,
			wantRequested: "low",
		},
		{
			name:    "thinking disabled without an off level maps to the lowest level and is dropped",
			in:      `{"thinking":{"type":"disabled"},"max_tokens":64}`,
			setting: routing.ReasoningSetting{Levels: []string{"low", "high"}, Default: "high"}, hasSetting: true,
			want:          `{"max_tokens":64,"chat_template_kwargs":{"reasoning_effort":"low"}}`,
			wantRequested: "off", wantApplied: "low",
		},
		{
			name:    "thinking enabled with a budget is kept beside the mapped level",
			in:      `{"thinking":{"type":"enabled","budget_tokens":2048},"output_config":{"effort":"high"}}`,
			setting: qwen4Levels, hasSetting: true,
			want:          `{"thinking":{"type":"enabled","budget_tokens":2048},"chat_template_kwargs":{"reasoning_effort":"high"}}`,
			wantRequested: "high", wantApplied: "high",
		},

		// --- no levels: strip, write nothing (Review Focus 2) ---
		{
			name:    "no setting strips the effort",
			in:      `{"output_config":{"effort":"max"},"reasoning_effort":"max"}`,
			setting: routing.ReasoningSetting{}, hasSetting: false,
			want:          `{}`,
			wantRequested: "max",
		},
		{
			name:    "explicit no-reasoning setting strips the effort",
			in:      `{"reasoning":{"effort":"medium"},"chat_template_kwargs":{"reasoning_effort":"medium"}}`,
			setting: none, hasSetting: true,
			want:          `{}`,
			wantRequested: "medium",
		},
		{
			name:    "an unknown level is stripped, not forwarded",
			in:      `{"reasoning":{"effort":"turbo"}}`,
			setting: qwen4Levels, hasSetting: true,
			want:          `{}`,
			wantRequested: "turbo",
		},

		// --- the client's own enable_thinking: the effort fields always go ---
		{
			name:    "client enable_thinking true gets the mapped level beside it",
			in:      `{"output_config":{"effort":"medium"},"chat_template_kwargs":{"enable_thinking":true}}`,
			setting: qwen4Levels, hasSetting: true,
			want:          `{"chat_template_kwargs":{"enable_thinking":true,"reasoning_effort":"high"}}`,
			wantRequested: "medium", wantApplied: "high",
		},
		{
			name:    "client enable_thinking false: the effort is stripped, nothing written",
			in:      `{"output_config":{"effort":"low"},"reasoning_effort":"low","chat_template_kwargs":{"enable_thinking":false,"reasoning_effort":"low"}}`,
			setting: qwen4Levels, hasSetting: true, offNone: true, wantNoLookup: true,
			want:          `{"chat_template_kwargs":{"enable_thinking":false}}`,
			wantRequested: "low",
		},
		{
			name:    "client enable_thinking null is absent",
			in:      `{"reasoning":{"effort":"low"},"chat_template_kwargs":{"enable_thinking":null}}`,
			setting: qwen4Levels, hasSetting: true,
			want:          `{"chat_template_kwargs":{"enable_thinking":null,"reasoning_effort":"low"}}`,
			wantRequested: "low", wantApplied: "low",
		},
		{
			name:    "client enable_thinking true outranks an off: nothing written",
			in:      `{"thinking":{"type":"disabled"},"chat_template_kwargs":{"enable_thinking":true}}`,
			setting: qwen4Levels, hasSetting: true, offNone: true,
			wantRequested: "off",
		},

		// --- conflicts ---
		{name: "kwargs effort differs from output_config", in: `{"output_config":{"effort":"low"},"chat_template_kwargs":{"reasoning_effort":"medium"}}`, setting: qwen4Levels, hasSetting: true, wantErr: errReasoningEffortConflict},
		{name: "Responses effort differs from top-level", in: `{"reasoning":{"effort":"low"},"reasoning_effort":"high"}`, setting: qwen4Levels, hasSetting: true, wantErr: errReasoningEffortConflict},
		{name: "non-string kwargs effort beside a value", in: `{"output_config":{"effort":"low"},"chat_template_kwargs":{"reasoning_effort":3}}`, setting: qwen4Levels, hasSetting: true, wantErr: errReasoningEffortConflict},
		{name: "a conflict is refused without a setting too", in: `{"output_config":{"effort":"low"},"reasoning_effort":"high"}`, setting: routing.ReasoningSetting{}, hasSetting: false, wantErr: errReasoningEffortConflict},
		{name: "two non-string values conflict even under the same key name", in: `{"reasoning_effort":3,"chat_template_kwargs":{"reasoning_effort":3}}`, setting: qwen4Levels, hasSetting: true, wantErr: errReasoningEffortConflict},

		// --- non-object chat_template_kwargs beside an effort ---
		{name: "kwargs is a string", in: `{"output_config":{"effort":"low"},"chat_template_kwargs":"x"}`, setting: qwen4Levels, hasSetting: true, wantErr: errChatTemplateKwargsNotObject},
		{name: "kwargs is an array", in: `{"reasoning":{"effort":"low"},"chat_template_kwargs":[]}`, setting: qwen4Levels, hasSetting: true, wantErr: errChatTemplateKwargsNotObject},
		{name: "kwargs is a number", in: `{"thinking":{"type":"disabled"},"chat_template_kwargs":1}`, setting: qwen4Levels, hasSetting: true, wantErr: errChatTemplateKwargsNotObject},
		// Only when a value will actually be written: without levels the
		// effort is stripped and the kwargs left as the client sent them.
		{
			name: "kwargs is a string, but nothing is written without levels", in: `{"output_config":{"effort":"low"},"chat_template_kwargs":"x"}`,
			setting: none, hasSetting: true,
			want: `{"chat_template_kwargs":"x"}`, wantRequested: "low",
		},
		{
			name: "kwargs is a string, but nothing is written without a setting", in: `{"reasoning_effort":"low","chat_template_kwargs":"x"}`,
			setting: routing.ReasoningSetting{}, hasSetting: false,
			want: `{"chat_template_kwargs":"x"}`, wantRequested: "low",
		},

		// --- malformed output_config.effort ---
		{name: "effort is a number", in: `{"output_config":{"effort":3}}`, setting: qwen4Levels, hasSetting: true, wantErr: errOutputConfigEffortNotString},
		{name: "effort is a bool", in: `{"output_config":{"effort":true}}`, setting: qwen4Levels, hasSetting: true, wantErr: errOutputConfigEffortNotString},
		{name: "effort is an object", in: `{"output_config":{"effort":{"level":"low"}}}`, setting: qwen4Levels, hasSetting: true, wantErr: errOutputConfigEffortNotString},
		{name: "effort is an array", in: `{"output_config":{"effort":["low"]}}`, setting: qwen4Levels, hasSetting: true, wantErr: errOutputConfigEffortNotString},

		// --- not a usable object body: same guards as injectTimingsPerToken ---
		{name: "nil body", in: ``, setting: qwen4Levels, hasSetting: true},
		{name: "null body", in: `null`, setting: qwen4Levels, hasSetting: true},
		{name: "array body", in: `[{"output_config":{"effort":"low"}}]`, setting: qwen4Levels, hasSetting: true},
		{name: "truncated body", in: `{"output_config":{"effort":"low"`, setting: qwen4Levels, hasSetting: true},
		{name: "not json", in: `hello`, setting: qwen4Levels, hasSetting: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var in []byte
			if tc.in != "" {
				in = []byte(tc.in)
			}
			before := bytes.Clone(in)

			lookups := 0
			out, requested, applied, err := rewriteNativeReasoningEffort(in, nativeEffortTarget{
				lookup: func() (routing.ReasoningSetting, bool) {
					lookups++
					return tc.setting, tc.hasSetting
				},
				defaultApplies:  tc.defaultApplies,
				offTopLevelNone: tc.offNone,
			})
			if tc.wantNoLookup && lookups != 0 {
				t.Fatalf("the mapping's setting was read %d times, want 0", lookups)
			}
			if lookups > 1 {
				t.Fatalf("the mapping's setting was read %d times, want at most 1", lookups)
			}

			if !bytes.Equal(in, before) {
				t.Fatalf("the input slice was mutated: now %s, was %s", in, before)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if requested != tc.wantRequested || applied != tc.wantApplied {
				t.Fatalf("requested, applied = %q, %q; want %q, %q", requested, applied, tc.wantRequested, tc.wantApplied)
			}

			if tc.want == "" {
				if !bytes.Equal(out, in) {
					t.Fatalf("body changed on a no-op/error path: %s, want the original %s", out, in)
				}
				return
			}

			if len(out) > 0 && len(in) > 0 && &out[0] == &in[0] {
				t.Fatal("a rewritten body must be a FRESH slice, but it shares the input's backing array")
			}
			if got, want := decodeJSONObject(t, out), decodeJSONObject(t, []byte(tc.want)); !reflect.DeepEqual(got, want) {
				t.Fatalf("body = %s\nwant a value-equal %s", out, tc.want)
			}
			for i := range out {
				out[i] = 'X'
			}
			if !bytes.Equal(in, before) {
				t.Fatalf("writing to the returned slice changed the input: now %s, was %s", in, before)
			}
		})
	}
}

// TestRewriteNativeReasoningEffortKeepsLiteralNumbers pins the claim in the
// table above at the byte level: the big integer and the trailing zero of a
// float survive as the client's own text, which a decode into float64 cannot do.
func TestRewriteNativeReasoningEffortKeepsLiteralNumbers(t *testing.T) {
	in := []byte(`{"a":9007199254740993,"b":1.50,"output_config":{"effort":"low"}}`)

	out, _, applied, err := rewriteNativeReasoningEffort(in, nativeEffortTarget{lookup: func() (routing.ReasoningSetting, bool) { return qwen4Levels, true }})
	if err != nil || applied != "low" {
		t.Fatalf("applied = %q, err = %v, want low", applied, err)
	}
	for _, literal := range []string{`"a":9007199254740993`, `"b":1.50`} {
		if !bytes.Contains(out, []byte(literal)) {
			t.Fatalf("relayed body lost the literal %s: %s", literal, out)
		}
	}
}

// ---------------------------------------------------------------------------
// Handler level: the helper through the real server, proxyNative, the capture
// and the usage record.
// ---------------------------------------------------------------------------

// effortSeed describes one seeded Messages-passthrough deployment.
type effortSeed struct {
	// appType is the application row's kind (routing.Provider*); it is what
	// Target.Provider carries for an ordinary application.
	appType string
	// spec, when non-nil, is upserted against the mapping. For a server_agent
	// application it supplies the effective runtime kind.
	spec *routing.RuntimeSpec
	// flag is the token's claude_effort_compatibility switch, which nothing
	// reads any more; it stays so tests can prove that.
	flag bool
	// translate puts the Messages endpoint on TRANSLATE (to /v1/chat/completions)
	// instead of passthrough, for the tests of the translate-path effort handling.
	translate bool
	// reasoning, when non-nil, is stored as the mapping's reasoning row.
	reasoning *routing.ReasoningSetting
}

// agentSpec is a server_agent runtime spec of the given kind with Messages on
// passthrough.
func agentSpec(kind routing.RuntimeSpecType) *routing.RuntimeSpec {
	return &routing.RuntimeSpec{
		Enabled:       true,
		Type:          string(kind),
		APIFlavors:    []string{routing.APIFlavorOpenAI, routing.APIFlavorAnthropic},
		ResponsesMode: routing.EndpointModePassthrough,
		MessagesMode:  routing.EndpointModePassthrough,
	}
}

// newEffortCompatTestServer seeds one upstream + application + mapping (gateway
// model "gw-model" -> upstream "upstream-model") with the Messages endpoint on
// passthrough, and a token whose ClaudeEffortCompatibility is seed.flag. The
// token flag is set on the STORE RECORD, so the whole request path -- bearer
// lookup, auth.Token, nativeRelay -- is what carries it to proxyNative.
func newEffortCompatTestServer(t *testing.T, prov provider.Client, seed effortSeed) *Server {
	t.Helper()
	tokens := auth.NewTokenStore()
	directory := portal.NewMemoryDirectory(tokens)
	now := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	directory.AddUser(store.User{ID: "usr_dev", Email: "dev@example.test", DisplayName: "Dev User", Role: "admin", Status: store.UserStatusActive, PreferredLanguage: "de", CreatedAt: now, UpdatedAt: now})
	if err := directory.CreatePlainToken(context.Background(), store.TokenRecord{ID: "tok_dev", UserID: "usr_dev", Name: "Dev Token", Status: store.TokenStatusActive, Scopes: `["gateway:use","admin"]`, ClaudeEffortCompatibility: seed.flag, CreatedAt: now, UpdatedAt: now}, "dev-secret"); err != nil {
		t.Fatalf("CreatePlainToken: %v", err)
	}
	recorder := usage.NewRecorder()
	routeStore := routing.NewMemoryStore()
	ctx := context.Background()
	if err := routeStore.CreateAIServer(ctx, routing.AIServer{ID: "srv-ec", Name: "Effort Upstream", Domain: "ec.example.test", Provider: routing.ProviderLlamaCPP, Endpoint: "http://ec.example.test:8000", Status: routing.ServerStatusActive, HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreateAIServer: %v", err)
	}
	messagesMode := routing.EndpointModePassthrough
	if seed.translate {
		messagesMode = routing.EndpointModeTranslate
	}
	if err := routeStore.CreateApplication(ctx, routing.Application{ID: "app-ec", ServerID: "srv-ec", Type: seed.appType, Port: 8000, Scheme: "http", APIFlavors: []string{routing.APIFlavorOpenAI, routing.APIFlavorAnthropic}, Priority: 10, Weight: 50, TimeoutMS: 30000, Status: routing.ServerStatusActive, ResponsesMode: routing.EndpointModePassthrough, MessagesMode: messagesMode, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}
	if err := routeStore.CreateMapping(ctx, routing.ModelMapping{ID: "route-ec", ApplicationID: "app-ec", GatewayModelName: "gw-model", AppModelName: "upstream-model", Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreateMapping: %v", err)
	}
	if seed.reasoning != nil {
		rs := *seed.reasoning
		rs.CheckedAt = now
		if err := routeStore.UpsertMappingReasoning(ctx, "route-ec", rs); err != nil {
			t.Fatalf("UpsertMappingReasoning: %v", err)
		}
	}
	if seed.spec != nil {
		spec := *seed.spec
		spec.ID, spec.MappingID, spec.CreatedAt, spec.UpdatedAt = "spec-ec", "route-ec", now, now
		if err := routeStore.UpsertRuntimeSpec(ctx, spec); err != nil {
			t.Fatalf("UpsertRuntimeSpec: %v", err)
		}
	}
	if err := routeStore.UpsertTelemetry(ctx, routing.ServerTelemetry{ServerID: "srv-ec", ReportedAt: now, LatencyMS: 100, ProviderHealth: `{}`, Capabilities: `{}`, RawSummary: `{}`, UpdatedAt: now}); err != nil {
		t.Fatalf("UpsertTelemetry: %v", err)
	}
	return New(ServerDeps{
		Tokens:   tokens,
		Usage:    recorder,
		Provider: prov,
		Routes:   routeStore,
		Portal:   portal.NewService(portal.ServiceDeps{Users: directory, Tokens: directory, Usage: recorder, Routes: routeStore, Clock: func() time.Time { return now }, ModelLister: provider.NewMock()}),
	})
}

// anthropicTerminalStream is a minimal Messages stream: enough for the copy and
// the usage scan to finish normally. These tests are about the REQUEST.
const anthropicTerminalStream = "event: message_delta\n" +
	`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}` + "\n\n" +
	"event: message_stop\n" + `data: {"type":"message_stop"}` + "\n\n"

// claudeCodeBody is a Claude-Code-shaped Messages request carrying effort:
// thinking, output_config, tools, a big integer (to prove the re-serialization
// is lossless) and a stream flag. extra is spliced in as additional top-level
// fields, each written with its leading comma.
func claudeCodeBody(stream bool, effortJSON, extra string) string {
	return fmt.Sprintf(`{"model":"gw-model","max_tokens":4096,"stream":%t,"thinking":{"type":"adaptive"},"output_config":{"effort":%s},"tools":[{"name":"Read","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}],"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}],"metadata":{"big":9007199254740993}%s}`, stream, effortJSON, extra)
}

// postMessages drives one /v1/messages request through the whole server.
func postMessages(srv *Server, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer dev-secret")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

// relayMessages posts body and requires that it reached the upstream exactly
// once, returning the body the provider fake was handed. The proxyCalls check
// is what keeps every "unchanged" assertion honest: a fixture that failed to
// route would satisfy a "no injection" assertion with an empty body.
func relayMessages(t *testing.T, srv *Server, prov *recordingProxyProvider, body string) []byte {
	t.Helper()
	rec := postMessages(srv, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /v1/messages: status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if prov.proxyCalls != 1 {
		t.Fatalf("ProxyNative calls = %d, want exactly 1 (the request must have reached the native passthrough path)", prov.proxyCalls)
	}
	if prov.gotPath != "/v1/messages" {
		t.Fatalf("upstream path = %q, want /v1/messages (a Messages body, not a translated OpenAI one)", prov.gotPath)
	}
	return prov.gotBody
}

// captureEnvelopeFor loads and decodes the payload capture stored for a usage
// event. No cipher is wired, so persistCapture takes its RAM fallback and the
// blob is plain gzip.
func captureEnvelopeFor(t *testing.T, captures *store.MemoryCaptureStore, eventID string) captureEnvelope {
	t.Helper()
	row, err := captures.Capture(context.Background(), eventID)
	if err != nil {
		t.Fatalf("Capture(%q): %v", eventID, err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(row.Blob))
	if err != nil {
		t.Fatalf("capture blob is not plain gzip: %v", err)
	}
	plain, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("read capture blob: %v", err)
	}
	var env captureEnvelope
	if err := json.Unmarshal(plain, &env); err != nil {
		t.Fatalf("unmarshal capture envelope: %v", err)
	}
	return env
}

// coveredEffortSeeds are the chat-template targets the native rewrite applies
// to, each with Qwen 4's levels: direct llama.cpp, vLLM and llama-swap (matched
// through Target.Provider) and agent-managed llama.cpp and vLLM (matched
// through the resolved spec's type).
func coveredEffortSeeds(reasoning *routing.ReasoningSetting) []struct {
	name string
	seed effortSeed
} {
	return []struct {
		name string
		seed effortSeed
	}{
		{"direct llama.cpp", effortSeed{appType: routing.ProviderLlamaCPP, reasoning: reasoning}},
		{"direct vLLM", effortSeed{appType: routing.ProviderVLLM, reasoning: reasoning}},
		{"direct llama-swap", effortSeed{appType: routing.ProviderLlamaSwap, reasoning: reasoning}},
		{"agent-managed llama.cpp", effortSeed{appType: routing.ProviderServerAgent, spec: agentSpec(routing.RuntimeSpecTypeLlamaCpp), reasoning: reasoning}},
		{"agent-managed vLLM", effortSeed{appType: routing.ProviderServerAgent, spec: agentSpec(routing.RuntimeSpecTypeVLLM), reasoning: reasoning}},
	}
}

// codexResponsesBody is a Codex-shaped /v1/responses request carrying
// reasoning.effort next to a summary setting, which must survive the rewrite.
func codexResponsesBody(stream bool, effort string) string {
	return fmt.Sprintf(`{"model":"gw-model","stream":%t,"input":"hi","reasoning":{"effort":%q,"summary":"auto"},"metadata":{"big":9007199254740993}}`, stream, effort)
}

// relayResponses posts body to /v1/responses and returns the upstream body.
func relayResponses(t *testing.T, srv *Server, prov *recordingProxyProvider, body string) []byte {
	t.Helper()
	got := postPassthrough(t, srv, prov, "/v1/responses", body)
	if prov.gotPath != "/v1/responses" {
		t.Fatalf("upstream path = %q, want /v1/responses", prov.gotPath)
	}
	return []byte(got)
}

// TestNativePassthroughRewritesClientEffortToMappedLevel is Review Focus 1 on
// native passthrough: a Codex `medium` and a Claude Code `max` to Qwen 4 (off,
// low, high, xhigh) reach the upstream as chat_template_kwargs high / xhigh,
// with the client's own effort field gone and nothing else changed apart from
// the mapped model name. Every covered target kind is a row, streamed and
// buffered.
func TestNativePassthroughRewritesClientEffortToMappedLevel(t *testing.T) {
	for _, sc := range coveredEffortSeeds(&qwen4Levels) {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t/responses medium", sc.name, stream), func(t *testing.T) {
				prov := &recordingProxyProvider{respBody: terminalOnlyResponsesStream}
				srv := newEffortCompatTestServer(t, prov, sc.seed)
				client := codexResponsesBody(stream, "medium")

				got := relayResponses(t, srv, prov, client)

				want := decodeJSONObject(t, []byte(client))
				want["model"] = "upstream-model"
				want["reasoning"] = map[string]any{"summary": "auto"}
				want["chat_template_kwargs"] = map[string]any{"reasoning_effort": "high"}
				if upstream := decodeJSONObject(t, got); !reflect.DeepEqual(upstream, want) {
					t.Fatalf("upstream body = %s\nwant the client body without reasoning.effort and with chat_template_kwargs.reasoning_effort=high", got)
				}
			})
			t.Run(fmt.Sprintf("%s/stream=%t/messages max", sc.name, stream), func(t *testing.T) {
				prov := &recordingProxyProvider{respBody: anthropicTerminalStream}
				srv := newEffortCompatTestServer(t, prov, sc.seed)
				client := claudeCodeBody(stream, `"max"`, ``)

				got := relayMessages(t, srv, prov, client)

				want := decodeJSONObject(t, []byte(client))
				want["model"] = "upstream-model"
				delete(want, "output_config") // held only the effort, so it is dropped
				want["chat_template_kwargs"] = map[string]any{"reasoning_effort": "xhigh"}
				if upstream := decodeJSONObject(t, got); !reflect.DeepEqual(upstream, want) {
					t.Fatalf("upstream body = %s\nwant the client body without output_config and with chat_template_kwargs.reasoning_effort=xhigh", got)
				}
				if !bytes.Contains(got, []byte(`9007199254740993`)) {
					t.Fatalf("a number elsewhere in the body lost precision: %s", got)
				}
			})
		}
	}
}

// TestNativePassthroughOffWritesEnableThinkingOnly: every way a client says
// "off" reaches a mapping with an off level as chat_template_kwargs
// enable_thinking=false and no level anywhere in the body (llama.cpp rejects
// enable_thinking false beside a level). A llama.cpp kind, direct or
// agent-managed, also gets the top-level reasoning_effort "none", which
// llama.cpp reads as off itself (and renders as kwargs none for a template
// that lists none); vLLM and llama-swap get the kwargs alone.
func TestNativePassthroughOffWritesEnableThinkingOnly(t *testing.T) {
	cases := []struct {
		name     string
		messages bool
		body     string
	}{
		{"responses effort none", false, `{"model":"gw-model","input":"hi","reasoning":{"effort":"none"},"reasoning_effort":"off"}`},
		{"messages effort none", true, claudeCodeBody(false, `"none"`, ``)},
		{"messages thinking disabled", true, `{"model":"gw-model","max_tokens":64,"thinking":{"type":"disabled"},"messages":[{"role":"user","content":"hi"}]}`},
		{"messages kwargs effort off", true, `{"model":"gw-model","max_tokens":64,"chat_template_kwargs":{"reasoning_effort":"off"},"messages":[{"role":"user","content":"hi"}]}`},
	}
	topLevelNone := map[string]bool{"direct llama.cpp": true, "agent-managed llama.cpp": true}
	for _, sc := range coveredEffortSeeds(&qwen4Levels) {
		for _, tc := range cases {
			t.Run(sc.name+"/"+tc.name, func(t *testing.T) {
				var got []byte
				if tc.messages {
					prov := &recordingProxyProvider{respBody: anthropicTerminalStream}
					got = relayMessages(t, newEffortCompatTestServer(t, prov, sc.seed), prov, tc.body)
				} else {
					prov := &recordingProxyProvider{respBody: terminalOnlyResponsesStream}
					got = relayResponses(t, newEffortCompatTestServer(t, prov, sc.seed), prov, tc.body)
				}
				upstream := decodeJSONObject(t, got)
				if kwargs, _ := upstream["chat_template_kwargs"].(map[string]any); !reflect.DeepEqual(kwargs, map[string]any{"enable_thinking": false}) {
					t.Fatalf("chat_template_kwargs = %#v, want exactly {enable_thinking:false}; body = %s", upstream["chat_template_kwargs"], got)
				}
				if bytes.Contains(got, []byte(`"effort"`)) {
					t.Fatalf("an effort field survived beside enable_thinking=false: %s", got)
				}
				top, hasTop := upstream["reasoning_effort"]
				switch {
				case topLevelNone[sc.name] && top != "none":
					t.Fatalf("top-level reasoning_effort = %#v (present %v), want \"none\" for a llama.cpp kind; body = %s", top, hasTop, got)
				case !topLevelNone[sc.name] && hasTop:
					t.Fatalf("top-level reasoning_effort = %#v, want none for %s; body = %s", top, sc.name, got)
				}
			})
		}
	}
}

// TestNativePassthroughAppliesTheDefault: a Responses or Messages relay that
// requests no effort gets the mapping's default written as if it had been
// requested, on every covered kind; a mapping without a default gets nothing,
// and the body reaches the upstream as sent apart from the model.
func TestNativePassthroughAppliesTheDefault(t *testing.T) {
	noDefault := routing.ReasoningSetting{Levels: []string{"off", "low", "high", "xhigh"}, Source: routing.CapabilitySourceLlamaCppProps}
	responses := `{"model":"gw-model","stream":false,"input":"hi","reasoning":{"summary":"auto"}}`
	messages := `{"model":"gw-model","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`
	for _, sc := range coveredEffortSeeds(&qwen4Levels) {
		t.Run(sc.name+"/responses", func(t *testing.T) {
			prov := &recordingProxyProvider{respBody: terminalOnlyResponsesStream}
			got := relayResponses(t, newEffortCompatTestServer(t, prov, sc.seed), prov, responses)
			want := decodeJSONObject(t, []byte(responses))
			want["model"] = "upstream-model"
			want["chat_template_kwargs"] = map[string]any{"reasoning_effort": "high"}
			if upstream := decodeJSONObject(t, got); !reflect.DeepEqual(upstream, want) {
				t.Fatalf("upstream body = %s\nwant the default high in the kwargs", got)
			}
		})
		t.Run(sc.name+"/messages", func(t *testing.T) {
			prov := &recordingProxyProvider{respBody: anthropicTerminalStream}
			got := relayMessages(t, newEffortCompatTestServer(t, prov, sc.seed), prov, messages)
			want := decodeJSONObject(t, []byte(messages))
			want["model"] = "upstream-model"
			want["chat_template_kwargs"] = map[string]any{"reasoning_effort": "high"}
			if upstream := decodeJSONObject(t, got); !reflect.DeepEqual(upstream, want) {
				t.Fatalf("upstream body = %s\nwant the default high in the kwargs", got)
			}
		})
	}
	for _, sc := range coveredEffortSeeds(&noDefault) {
		t.Run(sc.name+"/without a default", func(t *testing.T) {
			prov := &recordingProxyProvider{respBody: anthropicTerminalStream}
			got := relayMessages(t, newEffortCompatTestServer(t, prov, sc.seed), prov, messages)
			if want := rewriteModelField([]byte(messages), "upstream-model"); !bytes.Equal(got, want) {
				t.Fatalf("upstream body = %s\nwant exactly the model-rewritten client body %s", got, want)
			}
		})
	}
}

// TestNativePassthroughStripsEffortWithoutLevels is Review Focus 2 on native
// passthrough: a covered mapping with no levels (never probed, or the
// operator's explicit "no reasoning") gets the client's effort removed, never
// forwarded, and nothing written in its place.
func TestNativePassthroughStripsEffortWithoutLevels(t *testing.T) {
	noReasoning := routing.ReasoningSetting{Source: routing.CapabilitySourceManual}
	for name, reasoning := range map[string]*routing.ReasoningSetting{"no reasoning row": nil, "explicit no reasoning": &noReasoning} {
		for _, sc := range coveredEffortSeeds(reasoning) {
			t.Run(name+"/"+sc.name+"/responses", func(t *testing.T) {
				prov := &recordingProxyProvider{respBody: terminalOnlyResponsesStream}
				srv := newEffortCompatTestServer(t, prov, sc.seed)
				client := codexResponsesBody(false, "medium")

				got := relayResponses(t, srv, prov, client)

				want := decodeJSONObject(t, []byte(client))
				want["model"] = "upstream-model"
				want["reasoning"] = map[string]any{"summary": "auto"}
				if upstream := decodeJSONObject(t, got); !reflect.DeepEqual(upstream, want) {
					t.Fatalf("upstream body = %s\nwant the client body with reasoning.effort removed and nothing added", got)
				}
			})
			t.Run(name+"/"+sc.name+"/messages", func(t *testing.T) {
				prov := &recordingProxyProvider{respBody: anthropicTerminalStream}
				srv := newEffortCompatTestServer(t, prov, sc.seed)
				client := claudeCodeBody(false, `"max"`, ``)

				got := relayMessages(t, srv, prov, client)

				want := decodeJSONObject(t, []byte(client))
				want["model"] = "upstream-model"
				delete(want, "output_config")
				if upstream := decodeJSONObject(t, got); !reflect.DeepEqual(upstream, want) {
					t.Fatalf("upstream body = %s\nwant the client body with output_config removed and nothing added", got)
				}
			})
		}
	}
}

// TestNativePassthroughConflictStill400 drives the three invalid-request cases
// through the real server on a covered route (the token switch off, which no
// longer matters). Each must answer 400 with the stable code and a distinct
// message, send NOTHING upstream, leave no running-connections row behind, and
// be recorded and CAPTURED like the endpoint-disabled rejection. A conflict is
// compared before mapping, so it is refused whatever the levels are.
func TestNativePassthroughConflictStill400(t *testing.T) {
	cases := []struct {
		name        string
		path        string
		body        string
		wantMessage string
	}{
		{"effort is not a string", "/v1/messages", claudeCodeBody(true, `3`, ``), "output_config.effort must be a string"},
		{"kwargs is not an object", "/v1/messages", claudeCodeBody(true, `"low"`, `,"chat_template_kwargs":"x"`), "chat_template_kwargs must be an object"},
		{"conflicting kwargs reasoning_effort", "/v1/messages", claudeCodeBody(true, `"low"`, `,"chat_template_kwargs":{"reasoning_effort":"medium"}`), "reasoning effort fields conflict"},
		{"conflicting responses fields", "/v1/responses", `{"model":"gw-model","input":"hi","reasoning":{"effort":"low"},"reasoning_effort":"high"}`, "reasoning effort fields conflict"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			captures := store.NewMemoryCaptureStore(0)
			prov := &recordingProxyProvider{respBody: anthropicTerminalStream}
			srv := newEffortCompatTestServer(t, prov, effortSeed{appType: routing.ProviderLlamaCPP, reasoning: &qwen4Levels})
			srv.Captures = captures
			srv.CaptureOverride = func() bool { return true }

			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer dev-secret")
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400, body = %s", rec.Code, rec.Body.String())
			}
			if code := errorBodyOf(t, rec); code != "messages.invalid_output_config" {
				t.Fatalf("error code = %q, want messages.invalid_output_config", code)
			}
			if !strings.Contains(rec.Body.String(), tc.wantMessage) {
				t.Fatalf("error body = %s, want it to say %q", rec.Body.String(), tc.wantMessage)
			}
			if prov.proxyCalls != 0 {
				t.Fatalf("ProxyNative calls = %d, want 0 (an invalid request must never be dispatched)", prov.proxyCalls)
			}
			if rows := srv.Active.Snapshot(); len(rows) != 0 {
				t.Fatalf("running-connections rows = %+v, want none (the rejection precedes Active.Add)", rows)
			}

			events := srv.Usage.All()
			if len(events) != 1 {
				t.Fatalf("usage events = %d, want exactly 1 (the rejection is recorded)", len(events))
			}
			ev := events[0]
			if ev.Status != "error" || ev.ErrorCode != "messages.invalid_output_config" || ev.HTTPStatus != http.StatusBadRequest {
				t.Fatalf("usage event = %+v, want status=error error_code=messages.invalid_output_config http_status=400", ev)
			}
			if ev.Model != "gw-model" {
				t.Fatalf("usage event model = %q, want gw-model", ev.Model)
			}

			env := captureEnvelopeFor(t, captures, ev.ID)
			if env.ReqBody != tc.body {
				t.Fatalf("captured request body = %s, want the client's own bytes %s", env.ReqBody, tc.body)
			}
			if !strings.Contains(env.RespBody, "messages.invalid_output_config") {
				t.Fatalf("captured response body = %s, want the 400 the client received", env.RespBody)
			}
		})
	}
}

// TestNativePassthroughKeepsClientEnableThinking: a client that sets
// chat_template_kwargs.enable_thinking itself keeps it, but its effort fields
// are still consumed. enable_thinking true gets the mapped level beside it;
// enable_thinking false gets nothing written (a level beside it is the very
// conflict llama.cpp rejects).
func TestNativePassthroughKeepsClientEnableThinking(t *testing.T) {
	t.Run("messages, enable_thinking true", func(t *testing.T) {
		prov := &recordingProxyProvider{respBody: anthropicTerminalStream}
		srv := newEffortCompatTestServer(t, prov, effortSeed{appType: routing.ProviderLlamaCPP, reasoning: &qwen4Levels})
		client := claudeCodeBody(false, `"medium"`, `,"chat_template_kwargs":{"enable_thinking":true}`)

		got := relayMessages(t, srv, prov, client)

		want := decodeJSONObject(t, []byte(client))
		want["model"] = "upstream-model"
		delete(want, "output_config")
		want["chat_template_kwargs"] = map[string]any{"enable_thinking": true, "reasoning_effort": "high"}
		if upstream := decodeJSONObject(t, got); !reflect.DeepEqual(upstream, want) {
			t.Fatalf("upstream body = %s\nwant the effort consumed and high written beside enable_thinking true", got)
		}
	})
	t.Run("responses, enable_thinking false", func(t *testing.T) {
		prov := &recordingProxyProvider{respBody: terminalOnlyResponsesStream}
		srv := newEffortCompatTestServer(t, prov, effortSeed{appType: routing.ProviderLlamaCPP, reasoning: &qwen4Levels})
		client := `{"model":"gw-model","input":"hi","reasoning":{"effort":"medium"},"chat_template_kwargs":{"enable_thinking":false}}`

		got := relayResponses(t, srv, prov, client)

		want := `{"model":"upstream-model","input":"hi","chat_template_kwargs":{"enable_thinking":false}}`
		if upstream := decodeJSONObject(t, got); !reflect.DeepEqual(upstream, decodeJSONObject(t, []byte(want))) {
			t.Fatalf("upstream body = %s\nwant %s (the effort stripped, nothing written)", got, want)
		}
	})
}

// TestNativePassthroughUncoveredTargetUntouched: a target that does not read
// chat_template_kwargs keeps today's behaviour. Its body is never inspected,
// so every effort field -- Responses reasoning.effort included -- flows as the
// client sent it, and even the bodies a covered target rejects are forwarded
// untouched.
func TestNativePassthroughUncoveredTargetUntouched(t *testing.T) {
	seeds := map[string]effortSeed{
		"ollama":               {appType: routing.ProviderOllama, reasoning: &qwen4Levels},
		"agent-managed ollama": {appType: routing.ProviderServerAgent, spec: agentSpec(routing.RuntimeSpecTypeOllama), reasoning: &qwen4Levels},
	}
	messages := map[string]string{
		"effort":                       claudeCodeBody(false, `"max"`, ``),
		"effort is not a string":       claudeCodeBody(false, `3`, ``),
		"kwargs is not an object":      claudeCodeBody(false, `"low"`, `,"chat_template_kwargs":"x"`),
		"conflicting reasoning_effort": claudeCodeBody(false, `"low"`, `,"chat_template_kwargs":{"reasoning_effort":"medium"}`),
	}
	for seedName, seed := range seeds {
		for bodyName, body := range messages {
			t.Run(seedName+"/messages/"+bodyName, func(t *testing.T) {
				prov := &recordingProxyProvider{respBody: anthropicTerminalStream}
				srv := newEffortCompatTestServer(t, prov, seed)

				got := relayMessages(t, srv, prov, body)

				if want := rewriteModelField([]byte(body), "upstream-model"); !bytes.Equal(got, want) {
					t.Fatalf("upstream body = %s\nwant exactly the model-rewritten client body %s", got, want)
				}
			})
		}
		t.Run(seedName+"/responses effort keeps flowing", func(t *testing.T) {
			prov := &recordingProxyProvider{respBody: terminalOnlyResponsesStream}
			srv := newEffortCompatTestServer(t, prov, seed)
			body := codexResponsesBody(false, "medium")

			got := relayResponses(t, srv, prov, body)

			if want := rewriteModelField([]byte(body), "upstream-model"); !bytes.Equal(got, want) {
				t.Fatalf("upstream body = %s\nwant exactly the model-rewritten client body %s", got, want)
			}
		})
	}
}

// TestNativePassthroughIgnoresTokenFlag: the token's
// claude_effort_compatibility switch no longer plays any part. With it on and
// off, the same request reaches a covered target as the same mapped body, and
// a request reaches an uncovered one untouched either way.
func TestNativePassthroughIgnoresTokenFlag(t *testing.T) {
	relay := func(t *testing.T, seed effortSeed) []byte {
		t.Helper()
		prov := &recordingProxyProvider{respBody: anthropicTerminalStream}
		return relayMessages(t, newEffortCompatTestServer(t, prov, seed), prov, claudeCodeBody(false, `"medium"`, ``))
	}
	for _, appType := range []string{routing.ProviderLlamaCPP, routing.ProviderOllama} {
		t.Run(appType, func(t *testing.T) {
			on := relay(t, effortSeed{appType: appType, flag: true, reasoning: &qwen4Levels})
			off := relay(t, effortSeed{appType: appType, flag: false, reasoning: &qwen4Levels})
			if !bytes.Equal(on, off) {
				t.Fatalf("the token switch changed the upstream body:\non:  %s\noff: %s", on, off)
			}
			mapped := bytes.Contains(on, []byte(`"chat_template_kwargs":{"reasoning_effort":"high"}`))
			if covered := appType == routing.ProviderLlamaCPP; mapped != covered {
				t.Fatalf("mapped = %v, want %v for %s: %s", mapped, covered, appType, on)
			}
		})
	}
}

// TestNativePassthroughCaptureStillRecordsTheClientsBody is the rewrite's
// counterpart of TestPassthroughResponsesCaptureStillRecordsTheClientsBody, and
// the integration-level proof that rel.raw is never written to: proxyNative
// reads it AFTER dispatch to build the capture, so an in-place edit would put
// the gateway's chat_template_kwargs into the record an operator reads as the
// client's request. The relayed body is re-asserted first, because comparing
// two identical bodies would pass for the wrong reason.
func TestNativePassthroughCaptureStillRecordsTheClientsBody(t *testing.T) {
	captures := store.NewMemoryCaptureStore(0)
	prov := &recordingProxyProvider{respBody: anthropicTerminalStream}
	srv := newEffortCompatTestServer(t, prov, effortSeed{appType: routing.ProviderLlamaCPP, reasoning: &qwen4Levels})
	srv.Captures = captures
	srv.CaptureOverride = func() bool { return true }
	client := claudeCodeBody(false, `"medium"`, ``)

	relayed := relayMessages(t, srv, prov, client)

	if !bytes.Contains(relayed, []byte(`"reasoning_effort":"high"`)) {
		t.Fatalf("the relayed body carries no mapped effort, so this test would compare two identical bodies: %s", relayed)
	}
	events := srv.Usage.All()
	if len(events) != 1 {
		t.Fatalf("usage events = %d, want exactly 1 (the capture is keyed by that event's id)", len(events))
	}
	env := captureEnvelopeFor(t, captures, events[0].ID)
	if env.ReqBody != client {
		t.Fatalf("captured request body = %s, want the client's own bytes %s", env.ReqBody, client)
	}
}

// TestNativePassthroughDebugLineRecordsTheEffortRewrite: the capture records
// the CLIENT's bytes, so the per-request debug line is the one place an
// operator learns what effort was requested and what the gateway sent. Both
// fields are asserted on every row, empty values included -- a field emitted
// only when set is indistinguishable from a build that never had it.
func TestNativePassthroughDebugLineRecordsTheEffortRewrite(t *testing.T) {
	cases := []struct {
		name          string
		seed          effortSeed
		body          string
		wantRequested string
		wantApplied   string
	}{
		{"mapped onto the levels", effortSeed{appType: routing.ProviderLlamaCPP, reasoning: &qwen4Levels}, claudeCodeBody(false, `"medium"`, ``), "medium", "high"},
		{"no levels", effortSeed{appType: routing.ProviderLlamaCPP}, claudeCodeBody(false, `"medium"`, ``), "medium", ""},
		{"nothing requested, the default applies", effortSeed{appType: routing.ProviderLlamaCPP, reasoning: &qwen4Levels}, claudeCodeBody(false, `""`, ``), "unset", "high"},
		{"an unknown string is logged as unknown, never raw", effortSeed{appType: routing.ProviderLlamaCPP, reasoning: &qwen4Levels}, claudeCodeBody(false, `"<x>turbo"`, ``), "unknown", "high"},
		{"the requested spelling is logged canonical", effortSeed{appType: routing.ProviderLlamaCPP, reasoning: &qwen4Levels}, claudeCodeBody(false, `" HIGH "`, ``), "high", "high"},
		{"uncovered target", effortSeed{appType: routing.ProviderOllama, reasoning: &qwen4Levels}, claudeCodeBody(false, `"low"`, ``), "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf, restore := withCapturedSlog(t)
			defer restore()
			prov := &recordingProxyProvider{respBody: anthropicTerminalStream}
			srv := newEffortCompatTestServer(t, prov, tc.seed)

			relayMessages(t, srv, prov, tc.body)

			found := false
			for _, rec := range buf.Snapshot() {
				if rec.Msg != "inference request (native passthrough)" {
					continue
				}
				found = true
				for key, want := range map[string]string{"reasoning_effort_requested": tc.wantRequested, "reasoning_effort_applied": tc.wantApplied} {
					got, ok := rec.Attrs[key]
					if !ok {
						t.Fatalf("the per-request debug line carries no %s field: attrs = %+v", key, rec.Attrs)
					}
					if got != want {
						t.Fatalf("%s = %#v, want %q", key, got, want)
					}
				}
			}
			if !found {
				t.Fatalf("no %q debug record was emitted at all", "inference request (native passthrough)")
			}
		})
	}
}

// TestNativePassthroughDropsContradictingThinkingDisabled: when the gateway
// consumes the client's effort on a covered target, a thinking:disabled that
// would contradict the written kwargs is removed from the Messages body
// (llama.cpp's Anthropic converter may, on some builds, turn it into
// enable_thinking=false beside reasoning_effort,
// which Qwen templates reject), while an enabled thinking is kept.
func TestNativePassthroughDropsContradictingThinkingDisabled(t *testing.T) {
	lowHigh := routing.ReasoningSetting{Levels: []string{"low", "high"}, Default: "high", Source: routing.CapabilitySourceManual}
	cases := []struct {
		name         string
		reasoning    *routing.ReasoningSetting
		body         string
		wantThinking any
		wantKwargs   map[string]any
	}{
		{
			name:       "thinking disabled on a mapping with off",
			reasoning:  &qwen4Levels,
			body:       `{"model":"gw-model","max_tokens":64,"thinking":{"type":"disabled"},"messages":[{"role":"user","content":"hi"}]}`,
			wantKwargs: map[string]any{"enable_thinking": false},
		},
		{
			name:       "thinking disabled on a mapping without off",
			reasoning:  &lowHigh,
			body:       `{"model":"gw-model","max_tokens":64,"thinking":{"type":"disabled"},"messages":[{"role":"user","content":"hi"}]}`,
			wantKwargs: map[string]any{"reasoning_effort": "low"},
		},
		{
			name:         "thinking enabled beside output_config.effort high",
			reasoning:    &qwen4Levels,
			body:         `{"model":"gw-model","max_tokens":4096,"thinking":{"type":"enabled","budget_tokens":2048},"output_config":{"effort":"high"},"messages":[{"role":"user","content":"hi"}]}`,
			wantThinking: map[string]any{"type": "enabled", "budget_tokens": json.Number("2048")},
			wantKwargs:   map[string]any{"reasoning_effort": "high"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prov := &recordingProxyProvider{respBody: anthropicTerminalStream}
			srv := newEffortCompatTestServer(t, prov, effortSeed{appType: routing.ProviderLlamaCPP, reasoning: tc.reasoning})

			got := relayMessages(t, srv, prov, tc.body)

			upstream := decodeJSONObject(t, got)
			thinking, hasThinking := upstream["thinking"]
			if tc.wantThinking == nil && hasThinking {
				t.Fatalf("thinking = %#v survived beside the gateway's kwargs: %s", thinking, got)
			}
			if tc.wantThinking != nil && !reflect.DeepEqual(thinking, tc.wantThinking) {
				t.Fatalf("thinking = %#v, want %#v kept: %s", thinking, tc.wantThinking, got)
			}
			if kwargs, _ := upstream["chat_template_kwargs"].(map[string]any); !reflect.DeepEqual(kwargs, tc.wantKwargs) {
				t.Fatalf("chat_template_kwargs = %#v, want %#v: %s", upstream["chat_template_kwargs"], tc.wantKwargs, got)
			}
		})
	}
}

// TestNativePassthroughKeepsThinkingDisabledWithoutLevels: on a covered mapping
// without levels the gateway writes nothing into chat_template_kwargs, so a
// thinking:disabled contradicts nothing and is the client's own native off
// switch for a model that knows only enable_thinking (a Qwen 3 class model).
// It must reach the upstream as sent; only the effort fields are stripped.
func TestNativePassthroughKeepsThinkingDisabledWithoutLevels(t *testing.T) {
	noReasoning := routing.ReasoningSetting{Source: routing.CapabilitySourceManual}
	bodies := map[string]string{
		"thinking disabled alone":         `{"model":"gw-model","max_tokens":64,"thinking":{"type":"disabled"},"messages":[{"role":"user","content":"hi"}]}`,
		"thinking disabled beside effort": `{"model":"gw-model","max_tokens":64,"thinking":{"type":"disabled"},"output_config":{"effort":"low"},"messages":[{"role":"user","content":"hi"}]}`,
	}
	for name, reasoning := range map[string]*routing.ReasoningSetting{"no reasoning row": nil, "explicit no reasoning": &noReasoning} {
		for bodyName, body := range bodies {
			t.Run(name+"/"+bodyName, func(t *testing.T) {
				prov := &recordingProxyProvider{respBody: anthropicTerminalStream}
				srv := newEffortCompatTestServer(t, prov, effortSeed{appType: routing.ProviderLlamaCPP, reasoning: reasoning})

				got := relayMessages(t, srv, prov, body)

				want := decodeJSONObject(t, []byte(body))
				want["model"] = "upstream-model"
				delete(want, "output_config")
				if upstream := decodeJSONObject(t, got); !reflect.DeepEqual(upstream, want) {
					t.Fatalf("upstream body = %s\nwant the client body with thinking:disabled kept, the effort stripped and no chat_template_kwargs", got)
				}
			})
		}
	}
}
