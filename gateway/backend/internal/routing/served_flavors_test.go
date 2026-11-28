// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"slices"
	"testing"
)

// TestFlavorsAreImagesOnly pins the predicate's rule on its own: images-only
// means openai_images listed and neither text flavor; an empty list is not.
func TestFlavorsAreImagesOnly(t *testing.T) {
	cases := []struct {
		flavors []string
		want    bool
	}{
		{nil, false},
		{[]string{}, false},
		{[]string{APIFlavorOpenAIImages}, true},
		{[]string{APIFlavorOpenAIImages, "custom"}, true},
		{[]string{APIFlavorOpenAI}, false},
		{[]string{APIFlavorAnthropic}, false},
		{[]string{APIFlavorOpenAI, APIFlavorOpenAIImages}, false},
		{[]string{APIFlavorOpenAIImages, APIFlavorAnthropic}, false},
	}
	for _, tc := range cases {
		if got := FlavorsAreImagesOnly(tc.flavors); got != tc.want {
			t.Errorf("FlavorsAreImagesOnly(%q) = %v, want %v", tc.flavors, got, tc.want)
		}
	}
}

// TestFlavorsAreAudioOnly pins the speech twin of the predicate: audio-only
// means openai_audio listed and neither text flavor; an empty list is not.
func TestFlavorsAreAudioOnly(t *testing.T) {
	cases := []struct {
		flavors []string
		want    bool
	}{
		{nil, false},
		{[]string{}, false},
		{[]string{APIFlavorOpenAIAudio}, true},
		{[]string{APIFlavorOpenAIAudio, "custom"}, true},
		{[]string{APIFlavorOpenAI}, false},
		{[]string{APIFlavorAnthropic}, false},
		{[]string{APIFlavorOpenAIImages}, false},
		{[]string{APIFlavorOpenAI, APIFlavorOpenAIAudio}, false},
		{[]string{APIFlavorOpenAIAudio, APIFlavorAnthropic}, false},
	}
	for _, tc := range cases {
		if got := FlavorsAreAudioOnly(tc.flavors); got != tc.want {
			t.Errorf("FlavorsAreAudioOnly(%q) = %v, want %v", tc.flavors, got, tc.want)
		}
	}
}

// TestEffectiveHasAPIFlavor pins the effective half of both mapping rules on
// its own. For openai the answer is "not images-only and not audio-only", so a
// server that can only generate images or speech does not serve chat, while an
// empty list, a text flavor, or a text flavor beside a non-text one does. For
// every other flavor it is plain membership.
func TestEffectiveHasAPIFlavor(t *testing.T) {
	cases := []struct {
		name    string
		flavors []string
		flavor  string
		want    bool
	}{
		{"audio-only does not serve openai", []string{APIFlavorOpenAIAudio}, APIFlavorOpenAI, false},
		{"audio-only serves openai_audio", []string{APIFlavorOpenAIAudio}, APIFlavorOpenAIAudio, true},
		{"audio-only does not serve anthropic", []string{APIFlavorOpenAIAudio}, APIFlavorAnthropic, false},
		{"audio-only plus a custom flavor does not serve openai", []string{APIFlavorOpenAIAudio, "custom"}, APIFlavorOpenAI, false},
		{"openai serves openai", []string{APIFlavorOpenAI}, APIFlavorOpenAI, true},
		{"openai does not serve openai_audio", []string{APIFlavorOpenAI}, APIFlavorOpenAIAudio, false},
		{"openai and openai_audio serve openai", []string{APIFlavorOpenAI, APIFlavorOpenAIAudio}, APIFlavorOpenAI, true},
		{"openai and openai_audio serve openai_audio", []string{APIFlavorOpenAI, APIFlavorOpenAIAudio}, APIFlavorOpenAIAudio, true},
		{"anthropic and openai_audio serve openai", []string{APIFlavorAnthropic, APIFlavorOpenAIAudio}, APIFlavorOpenAI, true},
		{"images and audio together do not serve openai", []string{APIFlavorOpenAIImages, APIFlavorOpenAIAudio}, APIFlavorOpenAI, false},
		{"images-only does not serve openai", []string{APIFlavorOpenAIImages}, APIFlavorOpenAI, false},
		{"images-only serves openai_images", []string{APIFlavorOpenAIImages}, APIFlavorOpenAIImages, true},
		{"images-only does not serve openai_audio", []string{APIFlavorOpenAIImages}, APIFlavorOpenAIAudio, false},
		{"an empty list keeps openai", []string{}, APIFlavorOpenAI, true},
		{"a nil list keeps openai", nil, APIFlavorOpenAI, true},
		{"an empty list does not serve openai_audio", []string{}, APIFlavorOpenAIAudio, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eff := EffectiveSpecFields{APIFlavors: tc.flavors}
			if got := effectiveHasAPIFlavor(eff, tc.flavor); got != tc.want {
				t.Fatalf("effectiveHasAPIFlavor(%q, %q) = %v, want %v", tc.flavors, tc.flavor, got, tc.want)
			}
		})
	}
}

// effectiveFieldsApp and effectiveFieldsSpec differ in all four fields, so a
// result that takes any one field from the wrong row fails its case.
func effectiveFieldsApp(appType string) Application {
	return Application{
		Type:                        appType,
		APIFlavors:                  []string{APIFlavorOpenAI, APIFlavorAnthropic},
		ResponsesMode:               EndpointModeTranslate,
		MessagesMode:                EndpointModePassthrough,
		ResponsesLiveTimingsEnabled: true,
	}
}

func effectiveFieldsSpec(flavors []string, enabled bool) RuntimeSpec {
	return RuntimeSpec{
		Enabled:                     enabled,
		APIFlavors:                  flavors,
		ResponsesMode:               EndpointModePassthrough,
		MessagesMode:                EndpointModeDisabled,
		ResponsesLiveTimingsEnabled: false,
	}
}

// TestEffectiveFields pins the spec-over-application precedence: a
// server_agent application with a spec row takes all four fields from the
// spec, whatever its Enabled flag and even when its flavors are stored as
// nil; every other combination takes all four from the application.
func TestEffectiveFields(t *testing.T) {
	fromApp := EffectiveSpecFields{
		APIFlavors:                  []string{APIFlavorOpenAI, APIFlavorAnthropic},
		ResponsesMode:               EndpointModeTranslate,
		MessagesMode:                EndpointModePassthrough,
		ResponsesLiveTimingsEnabled: true,
	}
	fromSpec := func(flavors []string) EffectiveSpecFields {
		return EffectiveSpecFields{
			APIFlavors:                  flavors,
			ResponsesMode:               EndpointModePassthrough,
			MessagesMode:                EndpointModeDisabled,
			ResponsesLiveTimingsEnabled: false,
		}
	}
	imagesOnly := []string{APIFlavorOpenAIImages}
	cases := []struct {
		name    string
		app     Application
		spec    RuntimeSpec
		hasSpec bool
		want    EffectiveSpecFields
	}{
		{
			name:    "server_agent with an enabled spec takes the spec",
			app:     effectiveFieldsApp(ProviderServerAgent),
			spec:    effectiveFieldsSpec(imagesOnly, true),
			hasSpec: true,
			want:    fromSpec(imagesOnly),
		},
		{
			name:    "server_agent with a disabled spec still takes the spec",
			app:     effectiveFieldsApp(ProviderServerAgent),
			spec:    effectiveFieldsSpec(imagesOnly, false),
			hasSpec: true,
			want:    fromSpec(imagesOnly),
		},
		{
			name:    "server_agent with a spec stored as nil flavors takes the empty list",
			app:     effectiveFieldsApp(ProviderServerAgent),
			spec:    effectiveFieldsSpec(nil, true),
			hasSpec: true,
			want:    fromSpec(nil),
		},
		{
			name:    "server_agent without a spec row takes the application",
			app:     effectiveFieldsApp(ProviderServerAgent),
			spec:    effectiveFieldsSpec(imagesOnly, true),
			hasSpec: false,
			want:    fromApp,
		},
		{
			name:    "ordinary application ignores a spec it is handed",
			app:     effectiveFieldsApp(ProviderLlamaCPP),
			spec:    effectiveFieldsSpec(imagesOnly, true),
			hasSpec: true,
			want:    fromApp,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := EffectiveFields(tc.app, tc.spec, tc.hasSpec)
			if !slices.Equal(got.APIFlavors, tc.want.APIFlavors) ||
				got.ResponsesMode != tc.want.ResponsesMode ||
				got.MessagesMode != tc.want.MessagesMode ||
				got.ResponsesLiveTimingsEnabled != tc.want.ResponsesLiveTimingsEnabled {
				t.Fatalf("EffectiveFields = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// knownFlavorsForRules is the coarse flavor set both mapping rules answer for:
// the two text flavors, openai_images and openai_audio.
var knownFlavorsForRules = []string{APIFlavorOpenAI, APIFlavorAnthropic, APIFlavorOpenAIImages, APIFlavorOpenAIAudio}

// flavorsWhere lists, in knownFlavorsForRules order, the coarse flavors rule
// accepts for the mapping.
func flavorsWhere(rule func(Application, EffectiveSpecFields, string) bool, app Application, eff EffectiveSpecFields) []string {
	out := []string{}
	for _, f := range knownFlavorsForRules {
		if rule(app, eff, f) {
			out = append(out, f)
		}
	}
	return out
}

// flavorRuleCase is one row of the mapping-rule truth table: an application
// (its type, flavors A and messages mode), an optional spec (flavors S and
// messages mode), and the flavors each rule accepts.
type flavorRuleCase struct {
	name         string
	appType      string
	appFlavors   []string
	appMessages  EndpointMode
	hasSpec      bool
	specFlavors  []string
	specMessages EndpointMode
	wantHas      []string
	wantServed   []string
}

// flavorRuleCases is the truth table over A x E x the effective messages mode
// M. Candidacy admits on A, dispatch refuses on E, and /v1/messages also reads
// M, so a row is listed under a flavor exactly when both halves let a request
// through.
var flavorRuleCases = []flavorRuleCase{
	{
		name:    "operator's case: images-only spec on an application without openai_images",
		appType: ProviderServerAgent, appFlavors: []string{APIFlavorOpenAI}, appMessages: EndpointModeTranslate,
		hasSpec: true, specFlavors: []string{APIFlavorOpenAIImages}, specMessages: EndpointModeTranslate,
		wantHas: []string{}, wantServed: []string{},
	},
	{
		name:    "documented sd child: images-only spec on a text-and-images application",
		appType: ProviderServerAgent, appFlavors: []string{APIFlavorOpenAI, APIFlavorOpenAIImages}, appMessages: EndpointModeTranslate,
		hasSpec: true, specFlavors: []string{APIFlavorOpenAIImages}, specMessages: EndpointModeDisabled,
		wantHas: []string{APIFlavorOpenAIImages}, wantServed: []string{APIFlavorOpenAIImages},
	},
	{
		name:    "text child of a mixed application",
		appType: ProviderServerAgent, appFlavors: []string{APIFlavorOpenAI, APIFlavorAnthropic, APIFlavorOpenAIImages}, appMessages: EndpointModeTranslate,
		hasSpec: true, specFlavors: []string{APIFlavorOpenAI}, specMessages: EndpointModeTranslate,
		wantHas: []string{APIFlavorOpenAI}, wantServed: []string{APIFlavorOpenAI},
	},
	{
		name:    "text-and-anthropic child of a mixed application, messages passthrough",
		appType: ProviderServerAgent, appFlavors: []string{APIFlavorOpenAI, APIFlavorAnthropic, APIFlavorOpenAIImages}, appMessages: EndpointModeTranslate,
		hasSpec: true, specFlavors: []string{APIFlavorOpenAI, APIFlavorAnthropic}, specMessages: EndpointModePassthrough,
		wantHas: []string{APIFlavorOpenAI, APIFlavorAnthropic}, wantServed: []string{APIFlavorOpenAI, APIFlavorAnthropic},
	},
	{
		name:    "text-and-anthropic child, spec messages disabled",
		appType: ProviderServerAgent, appFlavors: []string{APIFlavorOpenAI, APIFlavorAnthropic, APIFlavorOpenAIImages}, appMessages: EndpointModeTranslate,
		hasSpec: true, specFlavors: []string{APIFlavorOpenAI, APIFlavorAnthropic}, specMessages: EndpointModeDisabled,
		wantHas: []string{APIFlavorOpenAI, APIFlavorAnthropic}, wantServed: []string{APIFlavorOpenAI},
	},
	{
		name:    "spec narrowed to anthropic keeps openai",
		appType: ProviderServerAgent, appFlavors: []string{APIFlavorOpenAI, APIFlavorAnthropic}, appMessages: EndpointModeTranslate,
		hasSpec: true, specFlavors: []string{APIFlavorAnthropic}, specMessages: EndpointModeTranslate,
		wantHas: []string{APIFlavorOpenAI, APIFlavorAnthropic}, wantServed: []string{APIFlavorOpenAI, APIFlavorAnthropic},
	},
	{
		name:    "anthropic-only child with messages disabled on an application without openai",
		appType: ProviderServerAgent, appFlavors: []string{APIFlavorAnthropic}, appMessages: EndpointModeTranslate,
		hasSpec: true, specFlavors: []string{APIFlavorAnthropic}, specMessages: EndpointModeDisabled,
		wantHas: []string{APIFlavorAnthropic}, wantServed: []string{},
	},
	{
		name:    "spec stored as an empty list keeps openai",
		appType: ProviderServerAgent, appFlavors: []string{APIFlavorOpenAI, APIFlavorAnthropic}, appMessages: EndpointModeTranslate,
		hasSpec: true, specFlavors: []string{}, specMessages: EndpointModeTranslate,
		wantHas: []string{APIFlavorOpenAI}, wantServed: []string{APIFlavorOpenAI},
	},
	{
		name:    "spec stored as nil flavors keeps openai",
		appType: ProviderServerAgent, appFlavors: []string{APIFlavorOpenAI, APIFlavorAnthropic}, appMessages: EndpointModeTranslate,
		hasSpec: true, specFlavors: nil, specMessages: EndpointModeTranslate,
		wantHas: []string{APIFlavorOpenAI}, wantServed: []string{APIFlavorOpenAI},
	},
	{
		name:    "spec flavors the application lacks have no effect",
		appType: ProviderServerAgent, appFlavors: []string{APIFlavorOpenAIImages}, appMessages: EndpointModeTranslate,
		hasSpec: true, specFlavors: []string{APIFlavorOpenAI, APIFlavorAnthropic, APIFlavorOpenAIImages}, specMessages: EndpointModePassthrough,
		wantHas: []string{APIFlavorOpenAIImages}, wantServed: []string{APIFlavorOpenAIImages},
	},
	{
		name:    "a spec anthropic the application lacks has no effect",
		appType: ProviderServerAgent, appFlavors: []string{APIFlavorOpenAI, APIFlavorOpenAIImages}, appMessages: EndpointModeTranslate,
		hasSpec: true, specFlavors: []string{APIFlavorOpenAIImages, APIFlavorAnthropic}, specMessages: EndpointModeTranslate,
		wantHas: []string{APIFlavorOpenAI, APIFlavorOpenAIImages}, wantServed: []string{APIFlavorOpenAI, APIFlavorOpenAIImages},
	},
	{
		name:    "application messages disabled does not gate a spec that serves messages",
		appType: ProviderServerAgent, appFlavors: []string{APIFlavorOpenAI, APIFlavorAnthropic}, appMessages: EndpointModeDisabled,
		hasSpec: true, specFlavors: []string{APIFlavorAnthropic}, specMessages: EndpointModePassthrough,
		wantHas: []string{APIFlavorOpenAI, APIFlavorAnthropic}, wantServed: []string{APIFlavorOpenAI, APIFlavorAnthropic},
	},
	{
		name:    "spec-less agent mapping with application messages disabled",
		appType: ProviderServerAgent, appFlavors: []string{APIFlavorOpenAI, APIFlavorAnthropic}, appMessages: EndpointModeDisabled,
		wantHas: []string{APIFlavorOpenAI, APIFlavorAnthropic}, wantServed: []string{APIFlavorOpenAI},
	},
	{
		name:    "spec-less agent mapping serves the application's flavors",
		appType: ProviderServerAgent, appFlavors: []string{APIFlavorOpenAI, APIFlavorAnthropic}, appMessages: EndpointModeTranslate,
		wantHas: []string{APIFlavorOpenAI, APIFlavorAnthropic}, wantServed: []string{APIFlavorOpenAI, APIFlavorAnthropic},
	},
	{
		name:    "spec-less agent mapping on an images-only application",
		appType: ProviderServerAgent, appFlavors: []string{APIFlavorOpenAIImages}, appMessages: EndpointModeTranslate,
		wantHas: []string{APIFlavorOpenAIImages}, wantServed: []string{APIFlavorOpenAIImages},
	},
	{
		name:    "ordinary application ignores an images-only spec",
		appType: ProviderLlamaCPP, appFlavors: []string{APIFlavorOpenAI, APIFlavorAnthropic, APIFlavorOpenAIImages}, appMessages: EndpointModePassthrough,
		hasSpec: true, specFlavors: []string{APIFlavorOpenAIImages}, specMessages: EndpointModeDisabled,
		wantHas:    []string{APIFlavorOpenAI, APIFlavorAnthropic, APIFlavorOpenAIImages},
		wantServed: []string{APIFlavorOpenAI, APIFlavorAnthropic, APIFlavorOpenAIImages},
	},
	{
		name:    "ordinary application with messages disabled",
		appType: ProviderLlamaCPP, appFlavors: []string{APIFlavorOpenAI, APIFlavorAnthropic}, appMessages: EndpointModeDisabled,
		wantHas: []string{APIFlavorOpenAI, APIFlavorAnthropic}, wantServed: []string{APIFlavorOpenAI},
	},
	{
		name:    "ordinary anthropic-only application with messages disabled",
		appType: ProviderLlamaCPP, appFlavors: []string{APIFlavorAnthropic}, appMessages: EndpointModeDisabled,
		wantHas: []string{APIFlavorAnthropic}, wantServed: []string{},
	},
	{
		name:    "ordinary images-only application",
		appType: ProviderLlamaCPP, appFlavors: []string{APIFlavorOpenAIImages}, appMessages: EndpointModeTranslate,
		wantHas: []string{APIFlavorOpenAIImages}, wantServed: []string{APIFlavorOpenAIImages},
	},
	{
		name:    "spec-less agent mapping on an audio-only application",
		appType: ProviderServerAgent, appFlavors: []string{APIFlavorOpenAIAudio}, appMessages: EndpointModeTranslate,
		wantHas: []string{APIFlavorOpenAIAudio}, wantServed: []string{APIFlavorOpenAIAudio},
	},
	{
		name:    "ordinary audio-only application",
		appType: ProviderLlamaCPP, appFlavors: []string{APIFlavorOpenAIAudio}, appMessages: EndpointModeTranslate,
		wantHas: []string{APIFlavorOpenAIAudio}, wantServed: []string{APIFlavorOpenAIAudio},
	},
	{
		name:    "audio-only spec on an application without openai_audio",
		appType: ProviderServerAgent, appFlavors: []string{APIFlavorOpenAI}, appMessages: EndpointModeTranslate,
		hasSpec: true, specFlavors: []string{APIFlavorOpenAIAudio}, specMessages: EndpointModeTranslate,
		wantHas: []string{}, wantServed: []string{},
	},
	{
		name:    "audio child: audio-only spec on a text-and-audio application",
		appType: ProviderServerAgent, appFlavors: []string{APIFlavorOpenAI, APIFlavorOpenAIAudio}, appMessages: EndpointModeTranslate,
		hasSpec: true, specFlavors: []string{APIFlavorOpenAIAudio}, specMessages: EndpointModeDisabled,
		wantHas: []string{APIFlavorOpenAIAudio}, wantServed: []string{APIFlavorOpenAIAudio},
	},
	{
		name:    "text-and-audio child of a text-and-audio application keeps openai",
		appType: ProviderServerAgent, appFlavors: []string{APIFlavorOpenAI, APIFlavorOpenAIAudio}, appMessages: EndpointModeTranslate,
		hasSpec: true, specFlavors: []string{APIFlavorOpenAI, APIFlavorOpenAIAudio}, specMessages: EndpointModeTranslate,
		wantHas: []string{APIFlavorOpenAI, APIFlavorOpenAIAudio}, wantServed: []string{APIFlavorOpenAI, APIFlavorOpenAIAudio},
	},
	{
		name:    "child serving only images and audio is offered no chat",
		appType: ProviderServerAgent, appFlavors: []string{APIFlavorOpenAI, APIFlavorOpenAIImages, APIFlavorOpenAIAudio}, appMessages: EndpointModeTranslate,
		hasSpec: true, specFlavors: []string{APIFlavorOpenAIImages, APIFlavorOpenAIAudio}, specMessages: EndpointModeTranslate,
		wantHas: []string{APIFlavorOpenAIImages, APIFlavorOpenAIAudio}, wantServed: []string{APIFlavorOpenAIImages, APIFlavorOpenAIAudio},
	},
	{
		name:    "ordinary application without flavors",
		appType: ProviderLlamaCPP, appFlavors: []string{}, appMessages: EndpointModeTranslate,
		wantHas: []string{}, wantServed: []string{},
	},
}

// TestMappingFlavorRules runs the truth table through both rules, with the
// effective fields resolved by EffectiveFields as every caller resolves them.
func TestMappingFlavorRules(t *testing.T) {
	for _, tc := range flavorRuleCases {
		t.Run(tc.name, func(t *testing.T) {
			app := Application{Type: tc.appType, APIFlavors: tc.appFlavors, MessagesMode: tc.appMessages}
			spec := RuntimeSpec{APIFlavors: tc.specFlavors, MessagesMode: tc.specMessages}
			eff := EffectiveFields(app, spec, tc.hasSpec)
			if got := flavorsWhere(MappingHasAPIFlavor, app, eff); !slices.Equal(got, tc.wantHas) {
				t.Errorf("MappingHasAPIFlavor accepts %q, want %q", got, tc.wantHas)
			}
			if got := flavorsWhere(servesWithoutEmulation, app, eff); !slices.Equal(got, tc.wantServed) {
				t.Errorf("MappingServesAPIFlavor accepts %q, want %q", got, tc.wantServed)
			}
		})
	}
}

// TestMappingFlavorRulesRejectOtherFlavors pins that both rules answer only
// the known coarse flavors: a custom flavor and the empty string, which the
// application and the spec both list, a fine flavor, and a differently cased
// one are all false.
func TestMappingFlavorRulesRejectOtherFlavors(t *testing.T) {
	all := []string{APIFlavorOpenAI, APIFlavorAnthropic, APIFlavorOpenAIImages, APIFlavorOpenAIAudio, "custom", ""}
	for _, appType := range []string{ProviderServerAgent, ProviderLlamaCPP} {
		app := Application{Type: appType, APIFlavors: all, MessagesMode: EndpointModePassthrough}
		eff := EffectiveFields(app, RuntimeSpec{APIFlavors: all, MessagesMode: EndpointModePassthrough}, true)
		for _, flavor := range []string{"custom", "openai_chat_completions", "openai_responses", "anthropic_messages", "OpenAI", ""} {
			if MappingHasAPIFlavor(app, eff, flavor) {
				t.Errorf("%s: MappingHasAPIFlavor(%q) = true, want false", appType, flavor)
			}
			if MappingServesAPIFlavor(app, eff, flavor, false) {
				t.Errorf("%s: MappingServesAPIFlavor(%q) = true, want false", appType, flavor)
			}
		}
	}
}

// flavorSubsets is every subset of the known coarse flavors, in
// knownFlavorsForRules order, the empty one included.
func flavorSubsets() [][]string {
	subsets := make([][]string, 0, 1<<len(knownFlavorsForRules))
	for mask := range 1 << len(knownFlavorsForRules) {
		subset := []string{}
		for i, f := range knownFlavorsForRules {
			if mask&(1<<i) != 0 {
				subset = append(subset, f)
			}
		}
		subsets = append(subsets, subset)
	}
	return subsets
}

var messagesModesForRules = []EndpointMode{"", EndpointModeTranslate, EndpointModePassthrough, EndpointModeDisabled}

// TestMappingServesAPIFlavorOrdinaryApplicationIsItsFlavors pins the
// property that makes the rule a no-op for an ordinary application: it is
// served under exactly its own flavors, minus anthropic when its messages
// endpoint is disabled, and its flavor half is exactly its own flavors in every
// mode. A spec handed in beside it changes nothing, and neither does a
// disabled responses endpoint: openai stands for chat completions.
func TestMappingServesAPIFlavorOrdinaryApplicationIsItsFlavors(t *testing.T) {
	narrowing := RuntimeSpec{APIFlavors: []string{APIFlavorOpenAIImages}, MessagesMode: EndpointModeDisabled}
	for _, flavors := range flavorSubsets() {
		for _, mode := range messagesModesForRules {
			app := Application{
				Type:          ProviderLlamaCPP,
				APIFlavors:    append(slices.Clone(flavors), "custom"),
				ResponsesMode: EndpointModeDisabled,
				MessagesMode:  mode,
			}
			eff := EffectiveFields(app, narrowing, true)
			wantServed := flavors
			if mode == EndpointModeDisabled {
				wantServed = slices.DeleteFunc(slices.Clone(flavors), func(f string) bool { return f == APIFlavorAnthropic })
			}
			if got := flavorsWhere(MappingHasAPIFlavor, app, eff); !slices.Equal(got, flavors) {
				t.Errorf("A=%q M=%q: MappingHasAPIFlavor accepts %q, want %q", app.APIFlavors, mode, got, flavors)
			}
			if got := flavorsWhere(servesWithoutEmulation, app, eff); !slices.Equal(got, wantServed) {
				t.Errorf("A=%q M=%q: MappingServesAPIFlavor accepts %q, want %q", app.APIFlavors, mode, got, wantServed)
			}
		}
	}
}

// mappingRuleShape is one mapping the property test runs both rules on.
type mappingRuleShape struct {
	app     Application
	spec    RuntimeSpec
	hasSpec bool
}

// mappingRuleShapes is every combination of application type, A, the
// application's messages mode, and either no spec or a spec with any S (nil
// included) and any messages mode.
func mappingRuleShapes() []mappingRuleShape {
	shapes := []mappingRuleShape{}
	for _, appType := range []string{ProviderServerAgent, ProviderLlamaCPP} {
		for _, app := range applicationsOfType(appType) {
			shapes = append(shapes, shapesForApplication(app)...)
		}
	}
	return shapes
}

func applicationsOfType(appType string) []Application {
	apps := []Application{}
	for _, flavors := range flavorSubsets() {
		for _, mode := range messagesModesForRules {
			apps = append(apps, Application{Type: appType, APIFlavors: flavors, MessagesMode: mode})
		}
	}
	return apps
}

func shapesForApplication(app Application) []mappingRuleShape {
	shapes := []mappingRuleShape{{app: app}}
	for _, flavors := range append(flavorSubsets(), nil) {
		for _, mode := range messagesModesForRules {
			spec := RuntimeSpec{APIFlavors: flavors, MessagesMode: mode}
			shapes = append(shapes, mappingRuleShape{app: app, spec: spec, hasSpec: true})
		}
	}
	return shapes
}

// TestMappingServedImpliesFlavorHalf pins that the served rule only ever
// narrows the flavor half, over every shape mappingRuleShapes lists.
func TestMappingServedImpliesFlavorHalf(t *testing.T) {
	for _, s := range mappingRuleShapes() {
		eff := EffectiveFields(s.app, s.spec, s.hasSpec)
		for _, f := range knownFlavorsForRules {
			if MappingServesAPIFlavor(s.app, eff, f, false) && !MappingHasAPIFlavor(s.app, eff, f) {
				t.Errorf("%s A=%q M=%q, spec %v S=%q M=%q: served %q without its flavor half",
					s.app.Type, s.app.APIFlavors, s.app.MessagesMode, s.hasSpec, s.spec.APIFlavors, s.spec.MessagesMode, f)
			}
		}
	}
}

func TestFlavorsAreDecisionsOnly(t *testing.T) {
	cases := []struct {
		flavors []string
		want    bool
	}{
		{nil, false},
		{[]string{}, false},
		{[]string{APIFlavorDecisions}, true},
		{[]string{APIFlavorDecisions, APIFlavorOpenAI}, false},
		{[]string{APIFlavorDecisions, APIFlavorAnthropic}, false},
		{[]string{APIFlavorOpenAIAudio, APIFlavorDecisions}, true},
		{[]string{APIFlavorOpenAI}, false},
		{[]string{APIFlavorOpenAIAudio}, false},
	}
	for _, tc := range cases {
		if got := FlavorsAreDecisionsOnly(tc.flavors); got != tc.want {
			t.Errorf("FlavorsAreDecisionsOnly(%q) = %v, want %v", tc.flavors, got, tc.want)
		}
	}
}

// A decisions-only mapping answers no chat prompt, so it serves neither openai
// nor anthropic; a mapping that also lists openai serves all three.
func TestMappingServesAPIFlavorDecisionsOnlyIsNotOpenAI(t *testing.T) {
	for _, tc := range []struct {
		flavors []string
		want    map[string]bool
	}{
		{[]string{APIFlavorDecisions}, map[string]bool{APIFlavorOpenAI: false, APIFlavorAnthropic: false, APIFlavorDecisions: true}},
		{[]string{APIFlavorOpenAI, APIFlavorDecisions}, map[string]bool{APIFlavorOpenAI: true, APIFlavorAnthropic: false, APIFlavorDecisions: true}},
	} {
		app := Application{Type: ProviderLlamaCPP, APIFlavors: tc.flavors, MessagesMode: EndpointModePassthrough}
		eff := EffectiveFields(app, RuntimeSpec{}, false)
		for flavor, want := range tc.want {
			if got := MappingServesAPIFlavor(app, eff, flavor, false); got != want {
				t.Errorf("flavors %q: MappingServesAPIFlavor(%q) = %v, want %v", tc.flavors, flavor, got, want)
			}
			if got := MappingHasAPIFlavor(app, eff, flavor); got != want {
				t.Errorf("flavors %q: MappingHasAPIFlavor(%q) = %v, want %v", tc.flavors, flavor, got, want)
			}
		}
	}
	both := Application{Type: ProviderLlamaCPP, APIFlavors: []string{APIFlavorOpenAI, APIFlavorAnthropic, APIFlavorDecisions}, MessagesMode: EndpointModePassthrough}
	eff := EffectiveFields(both, RuntimeSpec{}, false)
	for _, flavor := range []string{APIFlavorOpenAI, APIFlavorAnthropic, APIFlavorDecisions} {
		if !MappingServesAPIFlavor(both, eff, flavor, false) {
			t.Errorf("[openai anthropic decisions] must serve %q", flavor)
		}
	}
}

// decisionModeCase is one (systemone_mode, decisions_mode) pair and what the
// listings and the two decision endpoints make of it.
type decisionModeCase struct {
	name                string
	systemOne, decision EndpointMode
	listed              bool // the decisions flavor in a listing: either endpoint served
	systemOneServed     bool // POST /v1/systemone: the systemone mode
	decisionsServed     bool // POST /v1/decisions: the decisions mode
}

var decisionModeCases = []decisionModeCase{
	{"both on", EndpointModePassthrough, EndpointModeAuto, true, true, true},
	{"systemone disabled", EndpointModeDisabled, EndpointModeAuto, true, false, true},
	{"decisions disabled", EndpointModePassthrough, EndpointModeDisabled, true, true, false},
	{"both disabled", EndpointModeDisabled, EndpointModeDisabled, false, false, false},
	{"blank modes", "", "", true, true, true},
}

// The decisions flavor in a listing means "at least one decision endpoint is
// served": listed, and the effective systemone mode or the effective decisions
// mode not disabled. An ordinary application and a server_agent spec answer
// alike, the spec's modes winning over its application's (which are set to the
// opposite here so a rule reading the wrong row fails).
func TestMappingServesAPIFlavorDecisionsFollowsEitherEffectiveMode(t *testing.T) {
	flip := func(m EndpointMode) EndpointMode {
		if m == EndpointModeDisabled {
			return EndpointModePassthrough
		}
		return EndpointModeDisabled
	}
	for _, tc := range decisionModeCases {
		plain := Application{Type: ProviderVLLM, APIFlavors: []string{APIFlavorDecisions}, SystemOneMode: tc.systemOne, DecisionsMode: tc.decision}
		if got := MappingServesAPIFlavor(plain, EffectiveFields(plain, RuntimeSpec{}, false), APIFlavorDecisions, false); got != tc.listed {
			t.Errorf("%s, ordinary application: MappingServesAPIFlavor(decisions) = %v, want %v", tc.name, got, tc.listed)
		}
		agent := Application{Type: ProviderServerAgent, APIFlavors: []string{APIFlavorOpenAI, APIFlavorDecisions}, SystemOneMode: flip(tc.systemOne), DecisionsMode: flip(tc.decision)}
		spec := RuntimeSpec{APIFlavors: []string{APIFlavorDecisions}, SystemOneMode: tc.systemOne, DecisionsMode: tc.decision}
		if got := MappingServesAPIFlavor(agent, EffectiveFields(agent, spec, true), APIFlavorDecisions, false); got != tc.listed {
			t.Errorf("%s, server_agent spec: MappingServesAPIFlavor(decisions) = %v, want %v", tc.name, got, tc.listed)
		}
	}
}

// MappingServesDecisionEndpoint judges each decision endpoint by its own
// effective mode: /v1/systemone (the decisions request flavor) by the
// systemone mode, /v1/decisions (openai_decisions) by the decisions mode. Any
// other flavor is not a decision endpoint.
func TestMappingServesDecisionEndpointJudgesEachEndpointByItsOwnMode(t *testing.T) {
	flip := func(m EndpointMode) EndpointMode {
		if m == EndpointModeDisabled {
			return EndpointModePassthrough
		}
		return EndpointModeDisabled
	}
	for _, tc := range decisionModeCases {
		plain := Application{Type: ProviderVLLM, APIFlavors: []string{APIFlavorDecisions}, SystemOneMode: tc.systemOne, DecisionsMode: tc.decision}
		agent := Application{Type: ProviderServerAgent, APIFlavors: []string{APIFlavorOpenAI, APIFlavorDecisions}, SystemOneMode: flip(tc.systemOne), DecisionsMode: flip(tc.decision)}
		spec := RuntimeSpec{APIFlavors: []string{APIFlavorDecisions}, SystemOneMode: tc.systemOne, DecisionsMode: tc.decision}
		for label, m := range map[string]struct {
			app Application
			eff EffectiveSpecFields
		}{
			"ordinary application": {plain, EffectiveFields(plain, RuntimeSpec{}, false)},
			"server_agent spec":    {agent, EffectiveFields(agent, spec, true)},
		} {
			if got := MappingServesDecisionEndpoint(m.app, m.eff, APIFlavorDecisions, false); got != tc.systemOneServed {
				t.Errorf("%s, %s: systemone endpoint served = %v, want %v", tc.name, label, got, tc.systemOneServed)
			}
			if got := MappingServesDecisionEndpoint(m.app, m.eff, APIFlavorOpenAIDecisions, false); got != tc.decisionsServed {
				t.Errorf("%s, %s: decisions endpoint served = %v, want %v", tc.name, label, got, tc.decisionsServed)
			}
			if MappingServesDecisionEndpoint(m.app, m.eff, APIFlavorOpenAI, false) {
				t.Errorf("%s, %s: openai is no decision endpoint", tc.name, label)
			}
		}
	}
	// The flavor half still applies: a mapping without the decisions flavor
	// serves neither endpoint, whatever its modes say.
	textOnly := Application{Type: ProviderVLLM, APIFlavors: []string{APIFlavorOpenAI}}
	eff := EffectiveFields(textOnly, RuntimeSpec{}, false)
	if MappingServesDecisionEndpoint(textOnly, eff, APIFlavorDecisions, false) || MappingServesDecisionEndpoint(textOnly, eff, APIFlavorOpenAIDecisions, false) {
		t.Error("an application without the decisions flavor must serve no decision endpoint")
	}
}

// servesWithoutEmulation is MappingServesAPIFlavor for a token without the
// decision-emulation opt-in, in flavorsWhere's shape.
func servesWithoutEmulation(app Application, eff EffectiveSpecFields, flavor string) bool {
	return MappingServesAPIFlavor(app, eff, flavor, false)
}

// The cases MappingServesDecisionEndpoint narrowed when it began judging both
// endpoints by the route function for the effective kind (#380 part 2): a stale
// decisions passthrough on a kind without /v1/decisions is no longer listed, and
// neither is a server_agent spec of such a kind with systemone translate.
func TestMappingServesDecisionEndpointNarrowedCases(t *testing.T) {
	agent := Application{Type: ProviderServerAgent, APIFlavors: []string{APIFlavorOpenAI, APIFlavorDecisions}, SystemOneMode: EndpointModeAuto, DecisionsMode: EndpointModeAuto}
	for _, tc := range []struct {
		name          string
		app           Application
		spec          RuntimeSpec
		hasSpec       bool
		requestFlavor string
		want          bool
	}{
		{"llama_cpp decisions passthrough", Application{Type: ProviderLlamaCPP, APIFlavors: []string{APIFlavorDecisions}, DecisionsMode: EndpointModePassthrough, SystemOneMode: EndpointModeAuto}, RuntimeSpec{}, false, APIFlavorOpenAIDecisions, false},
		{"vllm_sr decisions passthrough", Application{Type: ProviderVllmSR, APIFlavors: []string{APIFlavorDecisions}, DecisionsMode: EndpointModePassthrough, SystemOneMode: EndpointModeAuto}, RuntimeSpec{}, false, APIFlavorOpenAIDecisions, false},
		{"vllm decisions passthrough", Application{Type: ProviderVLLM, APIFlavors: []string{APIFlavorDecisions}, DecisionsMode: EndpointModePassthrough, SystemOneMode: EndpointModeAuto}, RuntimeSpec{}, false, APIFlavorOpenAIDecisions, true},
		{"server_agent llama_cpp spec systemone translate", agent, RuntimeSpec{Type: string(RuntimeSpecTypeLlamaCpp), APIFlavors: []string{APIFlavorDecisions}, SystemOneMode: EndpointModeTranslate, DecisionsMode: EndpointModeAuto}, true, APIFlavorDecisions, false},
		{"server_agent vllm spec systemone translate", agent, RuntimeSpec{Type: string(RuntimeSpecTypeVLLM), APIFlavors: []string{APIFlavorDecisions}, SystemOneMode: EndpointModeTranslate, DecisionsMode: EndpointModeAuto}, true, APIFlavorDecisions, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eff := EffectiveFields(tc.app, tc.spec, tc.hasSpec)
			for _, allowed := range []bool{false, true} {
				if got := MappingServesDecisionEndpoint(tc.app, eff, tc.requestFlavor, allowed); got != tc.want {
					t.Fatalf("served (emulationAllowed %v) = %v, want %v", allowed, got, tc.want)
				}
			}
		})
	}
}
