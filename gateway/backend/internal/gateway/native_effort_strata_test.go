// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"errors"
	"net/http"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/routing"
	"reflect"
	"strings"
	"testing"
)

// Native passthrough to Strata: the effort is read and stripped like for every
// covered kind, mapped onto the mapping's levels (the built-in Strata set when
// no row is on file) and written back in the client's own format --
// /v1/messages output_config.effort (off: thinking disabled), /v1/responses
// reasoning.effort (off: "none") -- never into chat_template_kwargs and never
// as a top-level reasoning_effort.

// strataEffortSeeds are the two ways a Strata target resolves: a direct strata
// application and a server_agent mapping whose runtime spec is strata, both
// without a reasoning row.
func strataEffortSeeds(reasoning *routing.ReasoningSetting) map[string]effortSeed {
	return map[string]effortSeed{
		"direct strata":        {appType: routing.ProviderStrata, reasoning: reasoning},
		"agent-managed strata": {appType: routing.ProviderServerAgent, spec: agentSpec(routing.RuntimeSpecTypeStrata), reasoning: reasoning},
	}
}

// strataMessagesBody is a Claude-Code-shaped Messages body with the given
// thinking and output_config fragments (each a JSON value, empty for absent).
func strataMessagesBody(thinking, outputConfig, extra string) string {
	var b strings.Builder
	b.WriteString(`{"model":"gw-model","max_tokens":4096,"stream":false`)
	if thinking != "" {
		b.WriteString(`,"thinking":` + thinking)
	}
	if outputConfig != "" {
		b.WriteString(`,"output_config":` + outputConfig)
	}
	b.WriteString(`,"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}],"metadata":{"big":9007199254740993}` + extra + `}`)
	return b.String()
}

// relayStrataMessages relays body to a Strata seed and decodes what Strata got.
func relayStrataMessages(t *testing.T, seed effortSeed, body string) ([]byte, map[string]any) {
	t.Helper()
	prov := &recordingProxyProvider{respBody: anthropicTerminalStream}
	got := relayMessages(t, newEffortCompatTestServer(t, prov, seed), prov, body)
	return got, decodeJSONObject(t, got)
}

// relayStrataResponses relays body to a Strata seed and decodes what Strata got.
func relayStrataResponses(t *testing.T, seed effortSeed, body string) ([]byte, map[string]any) {
	t.Helper()
	prov := &recordingProxyProvider{respBody: terminalOnlyResponsesStream}
	got := relayResponses(t, newEffortCompatTestServer(t, prov, seed), prov, body)
	return got, decodeJSONObject(t, got)
}

// requireNoKwargsEffort fails when a Strata body carries chat_template_kwargs
// or a top-level reasoning_effort, neither of which the gateway writes there.
func requireNoKwargsEffort(t *testing.T, raw []byte, body map[string]any) {
	t.Helper()
	if _, present := body["chat_template_kwargs"]; present {
		t.Fatalf("chat_template_kwargs written to a Strata body: %s", raw)
	}
	if _, present := body["reasoning_effort"]; present {
		t.Fatalf("top-level reasoning_effort written to a Strata body: %s", raw)
	}
}

// expectedStrataBody is the client body with the model rewritten and edit
// applied to its decoded form.
func expectedStrataBody(t *testing.T, client string, edit func(map[string]any)) map[string]any {
	t.Helper()
	want := decodeJSONObject(t, []byte(client))
	want["model"] = "upstream-model"
	edit(want)
	return want
}

func TestNativeStrataMessagesEffort(t *testing.T) {
	cases := []struct {
		name   string
		client string
		edit   func(map[string]any)
	}{
		{
			name:   "max becomes high in output_config.effort, other keys kept",
			client: strataMessagesBody(`{"type":"adaptive"}`, `{"effort":"max","format":{"type":"json_schema"}}`, ""),
			edit: func(m map[string]any) {
				m["output_config"] = map[string]any{"effort": "high", "format": map[string]any{"type": "json_schema"}}
			},
		},
		{
			name:   "thinking disabled stays and no output_config.effort is added",
			client: strataMessagesBody(`{"type":"disabled"}`, "", ""),
			edit:   func(map[string]any) {},
		},
		{
			name:   "thinking enabled with a budget is kept beside effort medium",
			client: strataMessagesBody(`{"type":"enabled","budget_tokens":4096}`, `{"effort":"medium"}`, ""),
			edit:   func(map[string]any) {},
		},
		{
			name:   "none is off: the effort goes and thinking is disabled",
			client: strataMessagesBody(`{"type":"enabled","budget_tokens":4096}`, `{"effort":"none"}`, ""),
			edit: func(m map[string]any) {
				delete(m, "output_config")
				m["thinking"] = map[string]any{"type": "disabled"}
			},
		},
		{
			name:   "a top-level reasoning_effort moves into output_config.effort",
			client: strataMessagesBody(`{"type":"adaptive"}`, "", `,"reasoning_effort":"xhigh"`),
			edit: func(m map[string]any) {
				delete(m, "reasoning_effort")
				m["output_config"] = map[string]any{"effort": "high"}
			},
		},
		{
			name:   "a client kwargs reasoning_effort moves into output_config.effort",
			client: strataMessagesBody("", "", `,"chat_template_kwargs":{"reasoning_effort":"medium"}`),
			edit: func(m map[string]any) {
				delete(m, "chat_template_kwargs")
				m["output_config"] = map[string]any{"effort": "medium"}
			},
		},
		{
			name:   "minimal is off on Strata: thinking disabled and no effort",
			client: strataMessagesBody(`{"type":"adaptive"}`, `{"effort":"minimal"}`, ""),
			edit: func(m map[string]any) {
				delete(m, "output_config")
				m["thinking"] = map[string]any{"type": "disabled"}
			},
		},
		{
			name:   "thinking disabled beside a level is dropped",
			client: strataMessagesBody(`{"type":"disabled"}`, `{"effort":"high"}`, ""),
			edit:   func(m map[string]any) { delete(m, "thinking") },
		},
	}
	for seedName, seed := range strataEffortSeeds(nil) {
		for _, tc := range cases {
			t.Run(seedName+"/"+tc.name, func(t *testing.T) {
				raw, got := relayStrataMessages(t, seed, tc.client)
				requireNoKwargsEffort(t, raw, got)
				if want := expectedStrataBody(t, tc.client, tc.edit); !reflect.DeepEqual(got, want) {
					t.Fatalf("Strata got %s\nwant %#v", raw, want)
				}
				if !bytes.Contains(raw, []byte(`9007199254740993`)) {
					t.Fatalf("a number elsewhere in the body lost precision: %s", raw)
				}
			})
		}
	}
}

func TestNativeStrataResponsesEffort(t *testing.T) {
	for seedName, seed := range strataEffortSeeds(nil) {
		for _, tc := range []struct{ requested, sent string }{
			{"xhigh", "high"},
			{"none", "none"},
			{"off", "none"},
			// Strata groups none/minimal as one level (no thinking).
			{"minimal", "none"},
		} {
			t.Run(seedName+"/"+tc.requested, func(t *testing.T) {
				client := codexResponsesBody(false, tc.requested)
				raw, got := relayStrataResponses(t, seed, client)
				requireNoKwargsEffort(t, raw, got)
				want := expectedStrataBody(t, client, func(m map[string]any) {
					m["reasoning"] = map[string]any{"effort": tc.sent, "summary": "auto"}
				})
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("Strata got %s\nwant reasoning.effort %q beside the summary", raw, tc.sent)
				}
			})
		}
		t.Run(seedName+"/a top-level reasoning_effort moves into reasoning.effort", func(t *testing.T) {
			client := `{"model":"gw-model","input":"hi","reasoning_effort":"max"}`
			raw, got := relayStrataResponses(t, seed, client)
			requireNoKwargsEffort(t, raw, got)
			want := expectedStrataBody(t, client, func(m map[string]any) {
				delete(m, "reasoning_effort")
				m["reasoning"] = map[string]any{"effort": "high"}
			})
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("Strata got %s", raw)
			}
		})
	}
}

// TestNativeStrataSupportedLevelArrivesUnchanged is the regression pin: before
// Strata was covered its body was never inspected and the client's effort
// reached it verbatim. A level Strata supports still arrives exactly as the
// client sent it, in the same field, and a body naming no effort is forwarded
// byte for byte.
func TestNativeStrataSupportedLevelArrivesUnchanged(t *testing.T) {
	for seedName, seed := range strataEffortSeeds(nil) {
		t.Run(seedName+"/messages low", func(t *testing.T) {
			client := claudeCodeBody(false, `"low"`, ``)
			_, got := relayStrataMessages(t, seed, client)
			if want := decodeJSONObject(t, rewriteModelField([]byte(client), "upstream-model")); !reflect.DeepEqual(got, want) {
				t.Fatalf("Strata got %#v\nwant the client body %s", got, client)
			}
		})
		t.Run(seedName+"/responses low", func(t *testing.T) {
			client := codexResponsesBody(true, "low")
			_, got := relayStrataResponses(t, seed, client)
			if want := decodeJSONObject(t, rewriteModelField([]byte(client), "upstream-model")); !reflect.DeepEqual(got, want) {
				t.Fatalf("Strata got %#v\nwant the client body %s", got, client)
			}
		})
		t.Run(seedName+"/messages without an effort", func(t *testing.T) {
			client := strataMessagesBody(`{"type":"adaptive"}`, "", "")
			raw, _ := relayStrataMessages(t, seed, client)
			if want := rewriteModelField([]byte(client), "upstream-model"); !bytes.Equal(raw, want) {
				t.Fatalf("Strata got %s\nwant exactly %s", raw, want)
			}
		})
		t.Run(seedName+"/responses without an effort", func(t *testing.T) {
			client := `{"model":"gw-model","input":"hi","reasoning":{"summary":"auto"}}`
			raw, _ := relayStrataResponses(t, seed, client)
			if want := rewriteModelField([]byte(client), "upstream-model"); !bytes.Equal(raw, want) {
				t.Fatalf("Strata got %s\nwant exactly %s", raw, want)
			}
		})
	}
}

// TestNativeStrataClientEnableThinking: a client chat_template_kwargs
// enable_thinking keeps its meaning on Strata -- false: the effort fields are
// removed and nothing is written; true: the mapped level is written in the
// client's format -- and the client's kwargs stay as sent.
func TestNativeStrataClientEnableThinking(t *testing.T) {
	seed := effortSeed{appType: routing.ProviderStrata}
	t.Run("false", func(t *testing.T) {
		client := strataMessagesBody("", `{"effort":"high"}`, `,"chat_template_kwargs":{"enable_thinking":false}`)
		raw, got := relayStrataMessages(t, seed, client)
		want := expectedStrataBody(t, client, func(m map[string]any) { delete(m, "output_config") })
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("Strata got %s", raw)
		}
	})
	t.Run("true", func(t *testing.T) {
		client := strataMessagesBody("", `{"effort":"max"}`, `,"chat_template_kwargs":{"enable_thinking":true}`)
		raw, got := relayStrataMessages(t, seed, client)
		want := expectedStrataBody(t, client, func(m map[string]any) { m["output_config"] = map[string]any{"effort": "high"} })
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("Strata got %s", raw)
		}
	})
}

// TestNativeStrataManualRow: an operator's row replaces the built-in levels on
// native passthrough too -- its levels, and its default on a relay that names
// no effort, written in the client's format; an explicit "kein Reasoning"
// strips the effort and writes nothing.
func TestNativeStrataManualRow(t *testing.T) {
	manual := routing.ReasoningSetting{Levels: []string{"low", "high"}, Default: "low", Source: routing.CapabilitySourceManual}
	seed := effortSeed{appType: routing.ProviderStrata, reasoning: &manual}
	client := strataMessagesBody(`{"type":"adaptive"}`, "", "")
	raw, got := relayStrataMessages(t, seed, client)
	if want := expectedStrataBody(t, client, func(m map[string]any) { m["output_config"] = map[string]any{"effort": "low"} }); !reflect.DeepEqual(got, want) {
		t.Fatalf("Strata got %s, want the manual default low", raw)
	}
	none := routing.ReasoningSetting{Levels: []string{}, Source: routing.CapabilitySourceManual}
	client = strataMessagesBody(`{"type":"adaptive"}`, `{"effort":"high"}`, "")
	raw, got = relayStrataMessages(t, effortSeed{appType: routing.ProviderStrata, reasoning: &none}, client)
	if want := expectedStrataBody(t, client, func(m map[string]any) { delete(m, "output_config") }); !reflect.DeepEqual(got, want) {
		t.Fatalf("Strata got %s, want the effort stripped", raw)
	}
}

// TestNativeStrataNonObjectContainerIs400: a level from the client's own
// request that would be written into an output_config that is present and not
// an object is the same pre-dispatch refusal as a non-object
// chat_template_kwargs is for the other kinds; a client chat_template_kwargs
// that is not an object is no obstacle on Strata, where nothing is written
// into it.
func TestNativeStrataNonObjectContainerIs400(t *testing.T) {
	prov := &recordingProxyProvider{respBody: anthropicTerminalStream}
	srv := newEffortCompatTestServer(t, prov, effortSeed{appType: routing.ProviderStrata})
	rec := postMessages(srv, strataMessagesBody("", `"x"`, `,"reasoning_effort":"high"`))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), codeMessagesInvalidOutputConfig) {
		t.Fatalf("status = %d body = %s, want 400 %s", rec.Code, rec.Body.String(), codeMessagesInvalidOutputConfig)
	}
	if prov.proxyCalls != 0 {
		t.Fatalf("ProxyNative calls = %d, want 0", prov.proxyCalls)
	}

	client := strataMessagesBody("", `{"effort":"high"}`, `,"chat_template_kwargs":"x"`)
	raw, got := relayStrataMessages(t, effortSeed{appType: routing.ProviderStrata}, client)
	if want := expectedStrataBody(t, client, func(map[string]any) {}); !reflect.DeepEqual(got, want) {
		t.Fatalf("Strata got %s", raw)
	}
}

// TestRewriteNativeReasoningEffortInPlace walks the helper's in-place formats
// over the built-in Strata setting, asserting the same purity invariants as
// TestRewriteNativeReasoningEffort: the input is never written to, and a
// changed body is a fresh slice.
func TestRewriteNativeReasoningEffortInPlace(t *testing.T) {
	builtin, _ := routing.BuiltinReasoningForKind(routing.ProviderStrata)
	withDefault := routing.ReasoningSetting{Levels: []string{"low", "high"}, Default: "high", Source: routing.CapabilitySourceManual}
	cases := []struct {
		name    string
		write   nativeEffortWrite
		in      string
		setting routing.ReasoningSetting
		want    string // "" = unchanged
		wantErr error
	}{
		{name: "messages level into an absent output_config", write: nativeEffortWriteMessages, in: `{"reasoning_effort":"max"}`, setting: builtin, want: `{"output_config":{"effort":"high"}}`},
		{name: "messages off replaces an enabled thinking", write: nativeEffortWriteMessages, in: `{"output_config":{"effort":"off"},"thinking":{"type":"enabled","budget_tokens":2048}}`, setting: builtin, want: `{"thinking":{"type":"disabled"}}`},
		{name: "messages null output_config takes the level", write: nativeEffortWriteMessages, in: `{"output_config":null,"reasoning_effort":"low"}`, setting: builtin, want: `{"output_config":{"effort":"low"}}`},
		{name: "messages non-object output_config with a requested level", write: nativeEffortWriteMessages, in: `{"output_config":"x","reasoning_effort":"low"}`, setting: builtin, wantErr: errOutputConfigNotObject},
		{name: "messages non-object output_config with off is written as thinking", write: nativeEffortWriteMessages, in: `{"output_config":"x","reasoning_effort":"none"}`, setting: builtin, want: `{"output_config":"x","thinking":{"type":"disabled"}}`},
		{name: "messages default is not written into a non-object output_config", write: nativeEffortWriteMessages, in: `{"output_config":"x"}`, setting: withDefault},
		{name: "messages default lands in output_config", write: nativeEffortWriteMessages, in: `{"model":"m"}`, setting: withDefault, want: `{"model":"m","output_config":{"effort":"high"}}`},
		{name: "messages no request and no default", write: nativeEffortWriteMessages, in: `{"model":"m","thinking":{"type":"adaptive"}}`, setting: builtin},
		{name: "messages unknown level is stripped", write: nativeEffortWriteMessages, in: `{"output_config":{"effort":"turbo"}}`, setting: builtin, want: `{}`},
		{name: "responses level keeps the summary", write: nativeEffortWriteResponses, in: `{"reasoning":{"effort":"xhigh","summary":"auto"}}`, setting: builtin, want: `{"reasoning":{"effort":"high","summary":"auto"}}`},
		{name: "responses off is none", write: nativeEffortWriteResponses, in: `{"reasoning":{"effort":"none"}}`, setting: builtin, want: `{"reasoning":{"effort":"none"}}`},
		{name: "responses thinking disabled is off", write: nativeEffortWriteResponses, in: `{"thinking":{"type":"disabled"}}`, setting: builtin, want: `{"thinking":{"type":"disabled"},"reasoning":{"effort":"none"}}`},
		{name: "responses non-object reasoning with a requested level", write: nativeEffortWriteResponses, in: `{"reasoning":"x","reasoning_effort":"low"}`, setting: builtin, wantErr: errResponsesReasoningNotObject},
		{name: "a client kwargs is never written to", write: nativeEffortWriteResponses, in: `{"chat_template_kwargs":{"foo":1},"reasoning_effort":"medium"}`, setting: builtin, want: `{"chat_template_kwargs":{"foo":1},"reasoning":{"effort":"medium"}}`},
		{name: "conflicting fields are still refused", write: nativeEffortWriteMessages, in: `{"output_config":{"effort":"low"},"reasoning_effort":"high"}`, setting: builtin, wantErr: errReasoningEffortConflict},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := []byte(tc.in)
			before := bytes.Clone(in)
			out, _, _, err := rewriteNativeReasoningEffort(in, nativeEffortTarget{
				lookup:         func() (routing.ReasoningSetting, bool) { return tc.setting, true },
				defaultApplies: true,
				write:          tc.write,
			})
			if !bytes.Equal(in, before) {
				t.Fatalf("the input slice was mutated: now %s, was %s", in, before)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if tc.want == "" {
				if !bytes.Equal(out, in) {
					t.Fatalf("body = %s, want the original %s", out, in)
				}
				return
			}
			if &out[0] == &in[0] {
				t.Fatal("a rewritten body must be a fresh slice")
			}
			if got, want := decodeJSONObject(t, out), decodeJSONObject(t, []byte(tc.want)); !reflect.DeepEqual(got, want) {
				t.Fatalf("body = %s\nwant a value-equal %s", out, tc.want)
			}
		})
	}
}

// TestNativeEffortWriteFormat pins which relays are rewritten and where: a
// chat-template kind on every flavor into the kwargs, Strata (direct or
// agent-managed) on Messages and Responses in place and on no other flavor,
// an uncovered kind never.
func TestNativeEffortWriteFormat(t *testing.T) {
	strata := routing.Target{Provider: routing.ProviderStrata}
	agentStrata := routing.Target{Provider: routing.ProviderServerAgent, LiveProgressSpecType: string(routing.RuntimeSpecTypeStrata)}
	llama := routing.Target{Provider: routing.ProviderLlamaCPP}
	for _, tc := range []struct {
		name   string
		target routing.Target
		flavor string
		want   nativeEffortWrite
		wants  bool
	}{
		{"strata messages", strata, inference.APIFlavorAnthropicMessages, nativeEffortWriteMessages, true},
		{"strata responses", strata, inference.APIFlavorOpenAIResponses, nativeEffortWriteResponses, true},
		{"agent strata messages", agentStrata, inference.APIFlavorAnthropicMessages, nativeEffortWriteMessages, true},
		{"strata images", strata, apiFlavorImages, nativeEffortWriteNone, false},
		{"strata speech", strata, apiFlavorSpeech, nativeEffortWriteNone, false},
		{"llama.cpp messages", llama, inference.APIFlavorAnthropicMessages, nativeEffortWriteKwargs, true},
		{"llama.cpp images", llama, apiFlavorImages, nativeEffortWriteKwargs, true},
		{"ollama messages", routing.Target{Provider: routing.ProviderOllama}, inference.APIFlavorAnthropicMessages, nativeEffortWriteKwargs, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := nativeEffortWriteFormat(tc.target, tc.flavor); got != tc.want {
				t.Errorf("nativeEffortWriteFormat = %v, want %v", got, tc.want)
			}
			if got := wantsChatTemplateEffort(tc.target, tc.flavor); got != tc.wants {
				t.Errorf("wantsChatTemplateEffort = %v, want %v", got, tc.wants)
			}
		})
	}
}
