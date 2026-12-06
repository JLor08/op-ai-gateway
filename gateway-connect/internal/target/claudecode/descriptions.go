// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package claudecode

import (
	_ "embed"
	"encoding/json"
)

// descriptionsJSON is the reference's ANTHROPIC_DESCRIPTIONS verbatim: the
// original native picker text, captured from Claude Code 2.1.292 on
// 2026-10-15 (claude-haiku-5-5 from Anthropic's public model catalog,
// version 2336). These are exact model IDs, not family-wide guesses for
// future models; prices, where present, are Anthropic list prices. Upgrade
// notices omit instructions to select a family alias, which a gateway may
// pin elsewhere.
//
//go:embed descriptions.json
var descriptionsJSON []byte

// anthropicDescriptions maps an original Anthropic model ID to its text.
var anthropicDescriptions = func() map[string]string {
	var m map[string]string
	if err := json.Unmarshal(descriptionsJSON, &m); err != nil {
		panic("claudecode: invalid descriptions.json: " + err.Error())
	}
	return m
}()

// providerFlags select another inference provider in Claude Code; an
// enabled one conflicts with the gateway setup.
var providerFlags = []string{
	"CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY",
	"CLAUDE_CODE_USE_ANTHROPIC_AWS", "CLAUDE_CODE_USE_ANTHROPIC_GOOGLE_CLOUD",
	"CLAUDE_CODE_USE_MANTLE", "CLAUDE_CODE_USE_GATEWAY",
}

// capabilityLabels are the capability flags shown in generated
// descriptions, in display order.
var capabilityLabels = []struct{ key, label string }{
	{"vision", "Vision"},
	{"trained_for_tool_use", "Tools"},
	{"image", "Bildgenerierung"},
	{"image_edit", "Bildbearbeitung"},
}

// reasoningLabel follows the capability labels when the gateway offers
// reasoning levels for the model.
const reasoningLabel = "Reasoning"

// offersReasoning reports whether v is a /v1/models reasoning object with
// at least one level; anything else makes no claim.
func offersReasoning(v any) bool {
	reasoning, ok := v.(map[string]any)
	if !ok {
		return false
	}
	levels, ok := reasoning["levels"].([]any)
	return ok && len(levels) > 0
}
