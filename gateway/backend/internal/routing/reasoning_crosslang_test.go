// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"os"
	"regexp"
	"slices"
	"sort"
	"testing"
)

// portalReasoningLevelsPath is the portal's hand-copy of ReasoningLevelOrder
// and of KindUsesChatTemplateKwargs' kinds, relative to this package's test
// working directory (the same cross-tree reach as portalLiveTimingsPath).
const portalReasoningLevelsPath = "../../../frontend/src/components/shared/reasoningLevels.ts"

var (
	portalReasoningOrderRe = regexp.MustCompile(`(?s)reasoningLevelOrder\b[^=]*=\s*\[(.*?)\]`)
	portalReasoningKindsRe = regexp.MustCompile(`(?s)reasoningLevelKinds\b[^=]*=\s*new Set\(\[(.*?)\]\)`)
	// builtinReasoningLevelsByKind = new Map([ ['strata', ['off', ...]], ... ]);
	portalBuiltinMapRe   = regexp.MustCompile(`(?s)builtinReasoningLevelsByKind\b[^=]*=\s*new Map\(\[(.*?)\]\);`)
	portalBuiltinEntryRe = regexp.MustCompile(`(?s)\[\s*'([a-z_]+)'\s*,\s*\[(.*?)\]\s*\]`)
)

// TestReasoningPortalHandCopiesMatch pins the mapping form's two hand-copies:
// the level order (its checkboxes and default select, in that order) and the
// kinds it shows the "Reasoning-Stufen" field for. A level or kind added here
// without a portal edit would leave the form offering a stale set while the
// frontend suite stays green.
func TestReasoningPortalHandCopiesMatch(t *testing.T) {
	raw, err := os.ReadFile(portalReasoningLevelsPath)
	if err != nil {
		t.Fatalf("read the portal hand-copy %s: %v -- if the file moved, repoint this guard, do not delete it", portalReasoningLevelsPath, err)
	}
	src := string(raw)

	order := portalQuotedMembers(t, portalReasoningOrderRe, src, "reasoningLevelOrder")
	if !slices.Equal(order, ReasoningLevelOrder) {
		t.Fatalf("portal reasoningLevelOrder = %v, want routing.ReasoningLevelOrder %v (same order)", order, ReasoningLevelOrder)
	}

	kinds := portalQuotedMembers(t, portalReasoningKindsRe, src, "reasoningLevelKinds")
	sort.Strings(kinds)
	var want []string
	// Every application type and runtime spec type there is: the switch in
	// KindUsesChatTemplateKwargs cannot be enumerated, so it is asked about
	// each. A new type belongs in this list too.
	for _, k := range []string{
		ProviderMock, ProviderOllama, ProviderVLLM, ProviderLlamaCPP, ProviderLlamaSwap, ProviderLiteLLM,
		ProviderServerAgent, ProviderStableDiffusionCpp, ProviderAudioCpp, ProviderVllmSR, ProviderStrata,
		ProviderVendorOpenAI, ProviderVendorAnthropic, ProviderVendorOpenAISubscription, ProviderVendorGemini,
		string(RuntimeSpecTypeTGI), string(RuntimeSpecTypeSGLang), string(RuntimeSpecTypeSGLangOmni),
		string(RuntimeSpecTypeCustom),
	} {
		if KindUsesChatTemplateKwargs(k) {
			want = append(want, k)
		}
	}
	sort.Strings(want)
	if !slices.Equal(kinds, want) {
		t.Fatalf("portal reasoningLevelKinds = %v, want the KindUsesChatTemplateKwargs kinds %v", kinds, want)
	}

	// The built-in levels the form shows on create, before the mapping API
	// can report them: one entry per kind BuiltinReasoningForKind answers,
	// with the same levels in the same order.
	m := portalBuiltinMapRe.FindStringSubmatch(src)
	if m == nil {
		t.Fatalf("could not find builtinReasoningLevelsByKind in %s: renamed or reshaped -- repoint the regex, do not delete the guard", portalReasoningLevelsPath)
	}
	portal := map[string][]string{}
	for _, e := range portalBuiltinEntryRe.FindAllStringSubmatch(m[1], -1) {
		var lv []string
		for _, q := range portalQuotedRe.FindAllStringSubmatch(e[2], -1) {
			lv = append(lv, q[1])
		}
		portal[e[1]] = lv
	}
	goSide := map[string][]string{}
	for _, k := range want {
		if rs, ok := BuiltinReasoningForKind(k); ok {
			goSide[k] = rs.Levels
		}
	}
	if len(goSide) == 0 || len(portal) != len(goSide) {
		t.Fatalf("portal builtinReasoningLevelsByKind = %v, want routing.BuiltinReasoningForKind's %v", portal, goSide)
	}
	for k, lv := range goSide {
		if !slices.Equal(portal[k], lv) {
			t.Fatalf("portal builtinReasoningLevelsByKind[%q] = %v, want %v", k, portal[k], lv)
		}
	}
}

// portalQuotedMembers extracts the quoted members of the literal re captures,
// failing when the literal cannot be found or holds nothing readable.
func portalQuotedMembers(t *testing.T, re *regexp.Regexp, src, name string) []string {
	t.Helper()
	m := re.FindStringSubmatch(src)
	if m == nil {
		t.Fatalf("could not find %s in %s: renamed or reshaped -- repoint the regex, do not delete the guard", name, portalReasoningLevelsPath)
	}
	out := make([]string, 0)
	for _, q := range portalQuotedRe.FindAllStringSubmatch(m[1], -1) {
		out = append(out, q[1])
	}
	if len(out) == 0 {
		t.Fatalf("%s in %s holds no quoted members", name, portalReasoningLevelsPath)
	}
	return out
}
