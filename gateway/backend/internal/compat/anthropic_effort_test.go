// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package compat

import (
	"errors"
	"op-ai-gateway/internal/inference"
	"testing"
)

// effortBody builds a minimal Messages body carrying the given raw JSON value as
// `output_config` (the empty string omits the key entirely).
func effortBody(outputConfig string) []byte {
	return effortThinkingBody(outputConfig, "")
}

// effortThinkingBody is effortBody plus a raw `thinking` value (the empty
// string omits that key too).
func effortThinkingBody(outputConfig, thinking string) []byte {
	extra := ""
	if outputConfig != "" {
		extra += `,"output_config":` + outputConfig
	}
	if thinking != "" {
		extra += `,"thinking":` + thinking
	}
	return []byte(`{"model":"claude-compatible-coder","messages":[{"role":"user","content":"hi"}]` + extra + `}`)
}

// TestParseAnthropicReadsEffortWithoutTokenFlag pins that the parser reads
// output_config.effort on every request: there is no per-token switch any
// more. The value is passed on as written (trimmed); mapping it onto a
// mapping's levels is the gateway's job once the target is known.
func TestParseAnthropicReadsEffortWithoutTokenFlag(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"low", `{"effort":"low"}`, "low"},
		{"as written, no enum", `{"effort":"xhigh"}`, "xhigh"},
		{"unknown string passed on (the policy drops it)", `{"effort":"turbo"}`, "turbo"},
		{"trailing space trimmed", `{"effort":"high "}`, "high"},
		{"blank stays unset", `{"effort":"   "}`, ""},
		{"null effort stays unset", `{"effort":null}`, ""},
		{"absent effort stays unset", `{"format":{"type":"json_schema"}}`, ""},
		{"null output_config stays unset", `null`, ""},
		{"no output_config at all", ``, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := ParseAnthropicMessages(effortBody(tc.body))
			if err != nil {
				t.Fatalf("ParseAnthropicMessages returned %v", err)
			}
			if req.ReasoningEffort != tc.want {
				t.Fatalf("ReasoningEffort = %q, want %q", req.ReasoningEffort, tc.want)
			}
			wantSource := ""
			if tc.want != "" {
				wantSource = inference.ReasoningEffortSourceAnthropic
			}
			if req.ReasoningEffortSource != wantSource {
				t.Fatalf("ReasoningEffortSource = %q, want %q", req.ReasoningEffortSource, wantSource)
			}
			if req.ReasoningEffortViaTemplateKwargs {
				t.Fatal("the parser must never set the template-kwargs directive; that is the gateway policy's job")
			}
		})
	}
}

// TestParseAnthropicThinkingDisabledIsOff pins that thinking
// {"type":"disabled"} requests the level off, and that no other shape of
// thinking requests anything or is ever rejected.
func TestParseAnthropicThinkingDisabledIsOff(t *testing.T) {
	cases := []struct {
		name     string
		thinking string
		want     string
	}{
		{"disabled", `{"type":"disabled"}`, "off"},
		{"enabled", `{"type":"enabled","budget_tokens":1024}`, ""},
		{"adaptive", `{"type":"adaptive"}`, ""},
		{"null", `null`, ""},
		{"malformed string", `"disabled"`, ""},
		{"malformed type", `{"type":3}`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := ParseAnthropicMessages(effortThinkingBody("", tc.thinking))
			if err != nil {
				t.Fatalf("ParseAnthropicMessages returned %v", err)
			}
			if req.ReasoningEffort != tc.want {
				t.Fatalf("ReasoningEffort = %q, want %q", req.ReasoningEffort, tc.want)
			}
			if tc.want != "" && req.ReasoningEffortSource != inference.ReasoningEffortSourceAnthropic {
				t.Fatalf("ReasoningEffortSource = %q, want anthropic", req.ReasoningEffortSource)
			}
		})
	}
}

// TestParseAnthropicOutputConfigWinsOverThinking pins the precedence: a set
// output_config.effort names the level even beside thinking disabled; a
// blank or null one leaves thinking disabled in charge.
func TestParseAnthropicOutputConfigWinsOverThinking(t *testing.T) {
	cases := []struct {
		name, outputConfig, want string
	}{
		{"effort set", `{"effort":"high"}`, "high"},
		{"effort blank", `{"effort":" "}`, "off"},
		{"effort null", `{"effort":null}`, "off"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := ParseAnthropicMessages(effortThinkingBody(tc.outputConfig, `{"type":"disabled"}`))
			if err != nil {
				t.Fatalf("ParseAnthropicMessages returned %v", err)
			}
			if req.ReasoningEffort != tc.want {
				t.Fatalf("ReasoningEffort = %q, want %q", req.ReasoningEffort, tc.want)
			}
		})
	}
}

// TestParseAnthropicRejectsMalformedOutputConfig keeps the 400 for an
// output_config that cannot carry an effort, now on every request.
func TestParseAnthropicRejectsMalformedOutputConfig(t *testing.T) {
	for name, body := range map[string]string{
		"numeric effort":      `{"effort":3}`,
		"object effort":       `{"effort":{"level":"low"}}`,
		"boolean effort":      `{"effort":true}`,
		"array effort":        `{"effort":["low"]}`,
		"non-object config":   `"low"`,
		"array output_config": `["low"]`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseAnthropicMessages(effortBody(body))
			var ie *inference.Error
			if !errors.As(err, &ie) {
				t.Fatalf("err = %v (%T), want *inference.Error", err, err)
			}
			if ie.Code != "messages.invalid_output_config" {
				t.Fatalf("Code = %q, want messages.invalid_output_config", ie.Code)
			}
		})
	}
}

// TestCountAnthropicTokensIgnoresOutputConfig pins that the token counter does
// not read the reasoning fields: a malformed output_config must not fail it.
func TestCountAnthropicTokensIgnoresOutputConfig(t *testing.T) {
	if _, err := CountAnthropicTokens(effortBody(`{"effort":3}`)); err != nil {
		t.Fatalf("CountAnthropicTokens rejected a malformed output_config: %v", err)
	}
}
