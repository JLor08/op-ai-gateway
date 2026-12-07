package routing

import (
	"errors"
	"reflect"
	"testing"
)

func TestNormalizeReasoningLevel(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"none", "off", true},
		{"disabled", "off", true},
		{"OFF", "off", true},
		{" High ", "high", true},
		{"xhigh", "xhigh", true},
		{"turbo", "", false},
		{"", "", false},
	}
	for _, c := range cases {
		got, ok := NormalizeReasoningLevel(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("NormalizeReasoningLevel(%q) = %q,%v; want %q,%v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func assertMap(t *testing.T, levels []string, cases map[string]string) {
	t.Helper()
	for in, want := range cases {
		got, ok := MapReasoningLevel(in, levels)
		if !ok || got != want {
			t.Errorf("MapReasoningLevel(%q, %v) = %q,%v; want %q,true", in, levels, got, ok, want)
		}
	}
}

func TestMapReasoningLevelQwen4(t *testing.T) {
	assertMap(t, []string{"off", "low", "high", "xhigh"}, map[string]string{
		"medium": "high", "max": "xhigh", "minimal": "low", "none": "off", "high": "high",
	})
}

func TestMapReasoningLevelQwen38(t *testing.T) {
	assertMap(t, []string{"low", "medium", "xhigh"}, map[string]string{
		"high": "xhigh", "off": "low", "max": "xhigh", "minimal": "low",
	})
}

func TestMapReasoningLevelSingle(t *testing.T) {
	assertMap(t, []string{"high"}, map[string]string{
		"off": "high", "minimal": "high", "low": "high", "high": "high", "max": "high",
	})
}

func TestMapReasoningLevelOffHigh(t *testing.T) {
	assertMap(t, []string{"off", "high"}, map[string]string{
		"off": "off", "minimal": "high", "medium": "high", "max": "high",
	})
}

func TestMapReasoningLevelEmptyOrUnknown(t *testing.T) {
	if _, ok := MapReasoningLevel("high", nil); ok {
		t.Error("empty levels must give ok=false")
	}
	if _, ok := MapReasoningLevel("turbo", []string{"low", "high"}); ok {
		t.Error("unknown request must give ok=false")
	}
	if _, ok := MapReasoningLevel("", []string{"low", "high"}); ok {
		t.Error("empty request must give ok=false")
	}
}

func TestValidateReasoningSetting(t *testing.T) {
	cases := []struct {
		name string
		rs   ReasoningSetting
		want error
	}{
		{"ok", ReasoningSetting{Levels: []string{"off", "low", "high"}, Default: "high"}, nil},
		{"none", ReasoningSetting{}, nil},
		{"unknown", ReasoningSetting{Levels: []string{"low", "turbo"}, Default: "low"}, ErrReasoningLevelInvalid},
		{"alias not canonical", ReasoningSetting{Levels: []string{"none", "low"}, Default: "low"}, ErrReasoningLevelInvalid},
		{"wrong order", ReasoningSetting{Levels: []string{"high", "low"}, Default: "low"}, ErrReasoningLevelOrder},
		{"duplicate", ReasoningSetting{Levels: []string{"low", "low"}, Default: "low"}, ErrReasoningLevelOrder},
		{"default missing", ReasoningSetting{Levels: []string{"low", "high"}, Default: "medium"}, ErrReasoningDefaultInvalid},
		{"empty default with levels", ReasoningSetting{Levels: []string{"low", "high"}}, nil},
		{"off only", ReasoningSetting{Levels: []string{"off"}, Default: "off"}, ErrReasoningOffOnly},
		{"default without levels", ReasoningSetting{Default: "high"}, ErrReasoningDefaultInvalid},
	}
	for _, c := range cases {
		err := ValidateReasoningSetting(c.rs)
		if !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v; want %v", c.name, err, c.want)
		}
	}
}

func TestIntersectReasoning(t *testing.T) {
	a := ReasoningSetting{Levels: []string{"off", "low", "high", "xhigh"}, Default: "high"}
	b := ReasoningSetting{Levels: []string{"low", "high", "max"}, Default: "high"}
	got, ok := IntersectReasoning([]ReasoningSetting{a, b})
	if !ok || !reflect.DeepEqual(got.Levels, []string{"low", "high"}) || got.Default != "high" {
		t.Errorf("agreeing: %+v %v", got, ok)
	}

	c := ReasoningSetting{Levels: []string{"low", "medium", "xhigh"}, Default: "low"}
	d := ReasoningSetting{Levels: []string{"low", "medium", "high", "xhigh"}, Default: "xhigh"}
	got, ok = IntersectReasoning([]ReasoningSetting{c, d})
	if !ok || !reflect.DeepEqual(got.Levels, []string{"low", "medium", "xhigh"}) || got.Default != "low" {
		t.Errorf("differing (first default low): %+v %v", got, ok)
	}
	// first default (high) is outside the intersection: nearest, tie -> higher.
	e := ReasoningSetting{Levels: []string{"low", "high", "xhigh"}, Default: "high"}
	f := ReasoningSetting{Levels: []string{"low", "medium", "xhigh"}, Default: "medium"}
	got, ok = IntersectReasoning([]ReasoningSetting{e, f})
	if !ok || !reflect.DeepEqual(got.Levels, []string{"low", "xhigh"}) || got.Default != "xhigh" {
		t.Errorf("nearest to first default: %+v %v", got, ok)
	}

	// first entry without a default: the intersection publishes none, even
	// when a later entry has one.
	g := ReasoningSetting{Levels: []string{"low", "high", "xhigh"}}
	h := ReasoningSetting{Levels: []string{"low", "high"}, Default: "high"}
	got, ok = IntersectReasoning([]ReasoningSetting{g, h})
	if !ok || !reflect.DeepEqual(got.Levels, []string{"low", "high"}) || got.Default != "" {
		t.Errorf("first without default: %+v %v", got, ok)
	}
	// all agree on no default: none.
	got, ok = IntersectReasoning([]ReasoningSetting{g, {Levels: []string{"low", "xhigh"}}})
	if !ok || !reflect.DeepEqual(got.Levels, []string{"low", "xhigh"}) || got.Default != "" {
		t.Errorf("agreeing on none: %+v %v", got, ok)
	}
	// first has a default, a later one has none: the first's default maps in.
	got, ok = IntersectReasoning([]ReasoningSetting{h, g})
	if !ok || !reflect.DeepEqual(got.Levels, []string{"low", "high"}) || got.Default != "high" {
		t.Errorf("first with default, later without: %+v %v", got, ok)
	}

	if _, ok = IntersectReasoning([]ReasoningSetting{a, {}}); ok {
		t.Error("an empty entry must give false")
	}
	if _, ok = IntersectReasoning([]ReasoningSetting{{Levels: []string{"low"}, Default: "low"}, {Levels: []string{"high"}, Default: "high"}}); ok {
		t.Error("disjoint must give false")
	}
	if _, ok = IntersectReasoning(nil); ok {
		t.Error("no settings must give false")
	}
}

func TestSortReasoningLevels(t *testing.T) {
	got := SortReasoningLevels([]string{"high", "turbo", "off", "high", "low"})
	if want := []string{"off", "low", "high"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v; want %v", got, want)
	}
}

func TestKindUsesChatTemplateKwargs(t *testing.T) {
	for kind, want := range map[string]bool{
		ProviderLlamaCPP:              true,
		ProviderVLLM:                  true,
		ProviderLlamaSwap:             true,
		ProviderStrata:                true,
		ProviderOllama:                false,
		ProviderLiteLLM:               false,
		ProviderServerAgent:           false,
		string(RuntimeSpecTypeTGI):    false,
		string(RuntimeSpecTypeCustom): false,
		"llama":                       false,
		"":                            false,
	} {
		if got := KindUsesChatTemplateKwargs(kind); got != want {
			t.Errorf("KindUsesChatTemplateKwargs(%q) = %v, want %v", kind, got, want)
		}
	}
}

// TestBuiltinReasoningForKind pins the built-in setting a covered mapping
// without a reasoning row gets: Strata (application type and runtime spec type,
// one string) documents off, low, medium and high and decides its own default,
// so the setting has no default and is never stored (source builtin). Every
// other kind has none, so its "no row" stays fail-closed.
func TestBuiltinReasoningForKind(t *testing.T) {
	for _, kind := range []string{ProviderStrata, string(RuntimeSpecTypeStrata)} {
		rs, ok := BuiltinReasoningForKind(kind)
		if !ok {
			t.Fatalf("BuiltinReasoningForKind(%q) = not ok, want Strata's levels", kind)
		}
		if want := []string{"off", "low", "medium", "high"}; !reflect.DeepEqual(rs.Levels, want) {
			t.Errorf("BuiltinReasoningForKind(%q).Levels = %v, want %v", kind, rs.Levels, want)
		}
		if rs.Default != "" {
			t.Errorf("BuiltinReasoningForKind(%q).Default = %q, want none (Strata decides)", kind, rs.Default)
		}
		if rs.Source != ReasoningSourceBuiltin {
			t.Errorf("BuiltinReasoningForKind(%q).Source = %q, want %q", kind, rs.Source, ReasoningSourceBuiltin)
		}
		if err := ValidateReasoningSetting(rs); err != nil {
			t.Errorf("BuiltinReasoningForKind(%q) is not a valid setting: %v", kind, err)
		}
		// A caller that edits its copy must not change the next answer.
		rs.Levels[0] = "max"
		if again, _ := BuiltinReasoningForKind(kind); again.Levels[0] != "off" {
			t.Fatalf("BuiltinReasoningForKind(%q) hands out a shared slice", kind)
		}
	}
	for _, kind := range []string{ProviderLlamaCPP, ProviderVLLM, ProviderLlamaSwap, ProviderOllama, ProviderServerAgent, ProviderVendorAnthropic, string(RuntimeSpecTypeCustom), ""} {
		if rs, ok := BuiltinReasoningForKind(kind); ok {
			t.Errorf("BuiltinReasoningForKind(%q) = %+v, want none", kind, rs)
		}
	}
	if err := ValidateReasoningSource(ReasoningSourceBuiltin); err == nil {
		t.Error("ValidateReasoningSource(builtin) = nil, want an error: a built-in setting is never stored")
	}
}

// TestKindRewritesEffortInPlace pins the native-passthrough predicate: Strata
// reads the effort from the client's own field (output_config / thinking on
// /v1/messages, reasoning.effort on /v1/responses), so its rewrite stays there;
// every chat-template kind gets chat_template_kwargs.
func TestKindRewritesEffortInPlace(t *testing.T) {
	for kind, want := range map[string]bool{
		ProviderStrata:                true, // == RuntimeSpecTypeStrata
		ProviderLlamaCPP:              false,
		ProviderVLLM:                  false,
		ProviderLlamaSwap:             false,
		ProviderOllama:                false,
		string(RuntimeSpecTypeCustom): false,
		"":                            false,
	} {
		if got := KindRewritesEffortInPlace(kind); got != want {
			t.Errorf("KindRewritesEffortInPlace(%q) = %v, want %v", kind, got, want)
		}
	}
	if KindTakesTopLevelNoneForOff(ProviderStrata) {
		t.Error("KindTakesTopLevelNoneForOff(strata) = true, want false: the top-level none is llama.cpp's")
	}
}

// TestKindRequestAlias pins the per-kind request alias: Strata groups
// none/minimal as one level (no thinking; DETAILS.md at the pinned commit), so
// a requested minimal is off for a Strata kind before it is mapped; every
// other kind and every other level is left as requested.
func TestKindRequestAlias(t *testing.T) {
	for _, tc := range []struct{ kind, requested, want string }{
		{ProviderStrata, "minimal", "off"},
		{ProviderStrata, " Minimal ", "off"},
		{ProviderStrata, "low", "low"},
		{ProviderStrata, "none", "none"},
		{ProviderStrata, "", ""},
		{ProviderStrata, "turbo", "turbo"},
		{ProviderLlamaCPP, "minimal", "minimal"},
		{ProviderVLLM, "minimal", "minimal"},
		{"", "minimal", "minimal"},
	} {
		if got := KindRequestAlias(tc.kind, tc.requested); got != tc.want {
			t.Errorf("KindRequestAlias(%q, %q) = %q, want %q", tc.kind, tc.requested, got, tc.want)
		}
	}
	// Mapped through the built-in Strata levels, minimal is off.
	rs, _ := BuiltinReasoningForKind(ProviderStrata)
	if got, ok := ResolveReasoningLevel(KindRequestAlias(ProviderStrata, "minimal"), rs); !ok || got != "off" {
		t.Errorf("Strata minimal resolves to %q (ok=%v), want off", got, ok)
	}
}

func TestEffectiveMappingKind(t *testing.T) {
	agent := Application{Type: ProviderServerAgent}
	for _, tc := range []struct {
		name string
		app  Application
		spec RuntimeSpec
		want string
	}{
		{"plain application", Application{Type: ProviderLlamaCPP}, RuntimeSpec{}, ProviderLlamaCPP},
		{"plain application ignores a spec", Application{Type: ProviderOllama}, RuntimeSpec{Type: "vllm"}, ProviderOllama},
		{"server_agent with an explicit spec type", agent, RuntimeSpec{Type: "vllm"}, ProviderVLLM},
		{"server_agent detects the binary", agent, RuntimeSpec{Binary: "/opt/llama-server"}, ProviderLlamaCPP},
		{"server_agent without a spec is custom", agent, RuntimeSpec{}, string(RuntimeSpecTypeCustom)},
		{"plain strata application", Application{Type: ProviderStrata}, RuntimeSpec{}, ProviderStrata},
		{"server_agent with a strata spec", agent, RuntimeSpec{Type: string(RuntimeSpecTypeStrata)}, ProviderStrata},
	} {
		if got := EffectiveMappingKind(tc.app, tc.spec); got != tc.want {
			t.Errorf("%s: EffectiveMappingKind = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestResolveReasoningLevel(t *testing.T) {
	withDefault := ReasoningSetting{Levels: []string{"off", "low", "high", "xhigh"}, Default: "high"}
	noDefault := ReasoningSetting{Levels: []string{"off", "low", "high", "xhigh"}}
	cases := []struct {
		name      string
		requested string
		rs        ReasoningSetting
		want      string
		wantOK    bool
	}{
		{"requested level maps", "medium", withDefault, "high", true},
		{"requested off", "none", withDefault, "off", true},
		{"nothing requested applies the default", "", withDefault, "high", true},
		{"unknown request applies the default", "turbo", withDefault, "high", true},
		{"nothing requested without a default", "", noDefault, "", false},
		{"unknown request without a default", "turbo", noDefault, "", false},
		{"requested level without a default maps", "max", noDefault, "xhigh", true},
		{"no levels", "high", ReasoningSetting{Levels: []string{}}, "", false},
	}
	for _, c := range cases {
		got, ok := ResolveReasoningLevel(c.requested, c.rs)
		if got != c.want || ok != c.wantOK {
			t.Errorf("%s: ResolveReasoningLevel(%q) = %q,%v; want %q,%v", c.name, c.requested, got, ok, c.want, c.wantOK)
		}
	}
}

func TestKindTakesTopLevelNoneForOff(t *testing.T) {
	for kind, want := range map[string]bool{
		ProviderLlamaCPP:              true,
		ProviderVLLM:                  false,
		ProviderLlamaSwap:             false,
		ProviderOllama:                false,
		string(RuntimeSpecTypeCustom): false,
		ProviderVendorOpenAI:          false,
	} {
		if got := KindTakesTopLevelNoneForOff(kind); got != want {
			t.Errorf("KindTakesTopLevelNoneForOff(%q) = %v; want %v", kind, got, want)
		}
	}
}

func TestReasoningLogLevel(t *testing.T) {
	for in, want := range map[string]string{"": "unset", "HIGH": "high", "none": "off", "x<script>": "unknown"} {
		if got := ReasoningLogLevel(in); got != want {
			t.Errorf("ReasoningLogLevel(%q) = %q; want %q", in, got, want)
		}
	}
}
