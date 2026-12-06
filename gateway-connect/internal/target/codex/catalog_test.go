// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway-connect/internal/fsx"
	"op-ai-gateway-connect/internal/gatewayapi"
	"op-ai-gateway-connect/internal/jsonobj"
	"op-ai-gateway-connect/internal/targetutil"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Ports of CX/test_update_model_catalog.py (catalog, fetch and install
// tests; the Windows, locate and transport tests belong to Task 12).

func obj(t *testing.T, raw string) *jsonobj.Object {
	t.Helper()
	o, err := jsonobj.DecodeObject([]byte(raw))
	if err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return o
}

func rowsOf(t *testing.T, raw string) []gatewayapi.Row {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var rows []gatewayapi.Row
	if err := dec.Decode(&rows); err != nil {
		t.Fatalf("rows %s: %v", raw, err)
	}
	return rows
}

func testBundled(t *testing.T) *jsonobj.Object {
	return obj(t, `{"models": [
		{"slug": "gpt-current", "display_name": "GPT Current",
		 "description": "Official metadata", "visibility": "list",
		 "supported_in_api": true, "context_window": 272000,
		 "max_context_window": 872000, "base_instructions": "Official prompt"},
		{"slug": "internal-model", "visibility": "hide",
		 "supported_in_api": true, "base_instructions": "Internal prompt"}
	]}`)
}

func emptyCatalog(t *testing.T) *jsonobj.Object { return obj(t, `{"models": []}`) }

func catalogModels(t *testing.T, catalog *jsonobj.Object) []*jsonobj.Object {
	t.Helper()
	list, ok := targetutil.Get(catalog, "models").([]any)
	if !ok {
		t.Fatalf("catalog without models list")
	}
	out := make([]*jsonobj.Object, 0, len(list))
	for _, m := range list {
		out = append(out, m.(*jsonobj.Object))
	}
	return out
}

func bySlug(t *testing.T, catalog *jsonobj.Object) map[string]*jsonobj.Object {
	t.Helper()
	out := map[string]*jsonobj.Object{}
	for _, m := range catalogModels(t, catalog) {
		out[targetutil.Get(m, "slug").(string)] = m
	}
	return out
}

func visibleModels(t *testing.T, catalog *jsonobj.Object) []*jsonobj.Object {
	t.Helper()
	var out []*jsonobj.Object
	for _, m := range catalogModels(t, catalog) {
		if targetutil.Get(m, "visibility") == "list" {
			out = append(out, m)
		}
	}
	return out
}

func build(t *testing.T, rows string, bundled, existing *jsonobj.Object) (*jsonobj.Object, []string) {
	t.Helper()
	catalog, warnings, err := BuildCatalog(rowsOf(t, rows), bundled, existing, "")
	if err != nil {
		t.Fatalf("BuildCatalog: %v", err)
	}
	return catalog, warnings
}

func efforts(t *testing.T, m *jsonobj.Object) []string {
	t.Helper()
	var out []string
	for _, l := range targetutil.Get(m, "supported_reasoning_levels").([]any) {
		out = append(out, targetutil.Get(l.(*jsonobj.Object), "effort").(string))
	}
	return out
}

func strs(v any) []string {
	var out []string
	for _, e := range v.([]any) {
		out = append(out, e.(string))
	}
	return out
}

func asInt(v any) int64 {
	switch n := v.(type) {
	case int:
		return int64(n)
	case int64:
		return n
	case json.Number:
		i, _ := n.Int64()
		return i
	}
	return -1
}

func TestBuildsWithoutOldCatalogAndExposesNewLocalModel(t *testing.T) {
	data, warnings := build(t, `[{"id": "gpt-current"},
		{"id": "unsloth/Qwen3.8-27B-MTP-GGUF:UD-Q4_K_XL-Fix", "context_length": 262144}]`,
		testBundled(t), emptyCatalog(t))
	qwen := bySlug(t, data)["unsloth/Qwen3.8-27B-MTP-GGUF:UD-Q4_K_XL-Fix"]
	if got := targetutil.Get(qwen, "display_name"); got != "Qwen 3.8 27B MTP Q4" {
		t.Errorf("display_name %v", got)
	}
	if d := targetutil.Get(qwen, "description").(string); !strings.Contains(d, "unsloth/Qwen3.8-27B-MTP-GGUF:UD-Q4_K_XL-Fix") {
		t.Errorf("description %q", d)
	}
	if got := asInt(targetutil.Get(qwen, "context_window")); got != 262144 {
		t.Errorf("context %v", got)
	}
	if len(warnings) != 0 {
		t.Errorf("warnings %v", warnings)
	}
}

func TestMTPNamesRemainDistinctAndOldGeneratedNamesMigrate(t *testing.T) {
	mtp := "unsloth/Qwen3.8-27B-MTP-GGUF:UD-Q4_K_XL-Fix"
	plain := "unsloth/Qwen3.8-27B-GGUF:UD-Q4_K_XL-Fix"
	old := obj(t, `{"models": [
		{"slug": "`+mtp+`", "display_name": "Qwen 3.8 27B Q4 (2)"},
		{"slug": "`+plain+`", "display_name": "Qwen 3.8 27B Q4"}]}`)
	data, _ := build(t, `[{"id": "`+mtp+`"}, {"id": "`+plain+`"}]`, testBundled(t), old)
	models := bySlug(t, data)
	if got := targetutil.Get(models[mtp], "display_name"); got != "Qwen 3.8 27B MTP Q4" {
		t.Errorf("mtp %v", got)
	}
	if got := targetutil.Get(models[plain], "display_name"); got != "Qwen 3.8 27B Q4" {
		t.Errorf("plain %v", got)
	}
}

func TestCustomMTPNameSurvivesRefresh(t *testing.T) {
	mtp := "qwen3.8-27b-fp8-mtp"
	old := obj(t, `{"models": [{"slug": "`+mtp+`", "display_name": "Mein schneller Qwen"}]}`)
	data, _ := build(t, `[{"id": "`+mtp+`"}]`, testBundled(t), old)
	if got := targetutil.Get(bySlug(t, data)[mtp], "display_name"); got != "Mein schneller Qwen" {
		t.Errorf("display_name %v", got)
	}
}

func TestCodexModelsFirstThenOtherVisibleModelsAlphabetically(t *testing.T) {
	rows := []string{
		`{"id": "zeta-local"}`, `{"id": "gpt-6.2-sol"}`, `{"id": "gpt-oss-20b"}`,
		`{"id": "alpha-local"}`, `{"id": "gpt-current"}`,
	}
	previous := obj(t, `{"models": [
		{"slug": "zeta-local", "display_name": "Zeta", "priority": 1},
		{"slug": "gpt-6.2-sol", "display_name": "GPT-6.2-Sol", "priority": 999},
		{"slug": "gpt-oss-20b", "display_name": "GPT-OSS 20B", "priority": 2},
		{"slug": "alpha-local", "display_name": "Alpha", "priority": 999}]}`)
	catalog, _ := build(t, "["+strings.Join(rows, ",")+"]", testBundled(t), previous)
	var slugs []string
	var priorities []int64
	for _, m := range visibleModels(t, catalog) {
		slugs = append(slugs, targetutil.Get(m, "slug").(string))
		priorities = append(priorities, asInt(targetutil.Get(m, "priority")))
	}
	if want := []string{"gpt-current", "gpt-6.2-sol", "alpha-local", "gpt-oss-20b", "zeta-local"}; !reflect.DeepEqual(slugs, want) {
		t.Errorf("order %v", slugs)
	}
	if want := []int64{1, 2, 3, 4, 5}; !reflect.DeepEqual(priorities, want) {
		t.Errorf("priorities %v", priorities)
	}
	all := catalogModels(t, catalog)
	if got := targetutil.Get(all[len(all)-1], "slug"); got != "internal-model" {
		t.Errorf("last %v", got)
	}
	reversed := make([]string, len(rows))
	for i, r := range rows {
		reversed[len(rows)-1-i] = r
	}
	again, _ := build(t, "["+strings.Join(reversed, ",")+"]", testBundled(t), catalog)
	var first, second []string
	for _, m := range catalogModels(t, catalog) {
		first = append(first, targetutil.Get(m, "slug").(string))
	}
	for _, m := range catalogModels(t, again) {
		second = append(second, targetutil.Get(m, "slug").(string))
	}
	if !reflect.DeepEqual(first, second) {
		t.Errorf("unstable order %v vs %v", first, second)
	}
}

func TestRefreshesContextAndPreservesCustomLocalMetadata(t *testing.T) {
	old := obj(t, `{"models": [{"slug": "qwen3.6-bf16", "display_name": "Mein Modell",
		"context_window": 32768, "max_context_window": 32768,
		"base_instructions": "My prompt", "input_modalities": ["text", "image"]}]}`)
	data, _ := build(t, `[{"id": "qwen3.6-bf16", "context_length": 262144}]`, testBundled(t), old)
	m := bySlug(t, data)["qwen3.6-bf16"]
	if asInt(targetutil.Get(m, "context_window")) != 262144 || asInt(targetutil.Get(m, "max_context_window")) != 262144 {
		t.Errorf("context %v/%v", targetutil.Get(m, "context_window"), targetutil.Get(m, "max_context_window"))
	}
	if targetutil.Get(m, "display_name") != "Mein Modell" || targetutil.Get(m, "base_instructions") != "My prompt" {
		t.Errorf("custom metadata lost: %v / %v", targetutil.Get(m, "display_name"), targetutil.Get(m, "base_instructions"))
	}
	if got := strs(targetutil.Get(m, "input_modalities")); !reflect.DeepEqual(got, []string{"text", "image"}) {
		t.Errorf("modalities %v", got)
	}
}

func TestMissingContextKeepsExistingLimitAndWarnsForNewModels(t *testing.T) {
	old := obj(t, `{"models": [{"slug": "existing", "context_window": 131072, "max_context_window": 131072}]}`)
	data, warnings := build(t, `[{"id": "existing"}, {"id": "new-model"}]`, testBundled(t), old)
	models := bySlug(t, data)
	if got := asInt(targetutil.Get(models["existing"], "context_window")); got != 131072 {
		t.Errorf("existing %v", got)
	}
	if got := asInt(targetutil.Get(models["new-model"], "context_window")); got != 32768 {
		t.Errorf("new %v", got)
	}
	found := false
	for _, w := range warnings {
		found = found || strings.Contains(w, "new-model")
	}
	if !found {
		t.Errorf("warnings %v", warnings)
	}
}

func TestRefreshesBundledMetadataAndHidesDisappearedModels(t *testing.T) {
	old := obj(t, `{"models": [
		{"slug": "gpt-current", "base_instructions": "Outdated prompt"},
		{"slug": "removed-local", "visibility": "list", "display_name": "Keep me"}]}`)
	data, _ := build(t, `[{"id": "gpt-current"}]`, testBundled(t), old)
	models := bySlug(t, data)
	if got := targetutil.Get(models["gpt-current"], "base_instructions"); got != "Official prompt" {
		t.Errorf("prompt %v", got)
	}
	if targetutil.Get(models["internal-model"], "visibility") != "hide" || targetutil.Get(models["removed-local"], "visibility") != "hide" {
		t.Errorf("not hidden")
	}
	if got := targetutil.Get(models["removed-local"], "display_name"); got != "Keep me" {
		t.Errorf("name %v", got)
	}
}

func TestGatewayVisionEnablesImagesWithoutClaimingOriginalImageDetail(t *testing.T) {
	data, _ := build(t, `[{"id": "qwen3.8-27b-fp8", "context_length": 262144,
		"capabilities": {"vision": true, "image": false, "image_edit": false, "trained_for_tool_use": true}}]`,
		testBundled(t), emptyCatalog(t))
	m := bySlug(t, data)["qwen3.8-27b-fp8"]
	if got := strs(targetutil.Get(m, "input_modalities")); !reflect.DeepEqual(got, []string{"text", "image"}) {
		t.Errorf("modalities %v", got)
	}
	if targetutil.Get(m, "supports_image_detail_original") != false {
		t.Errorf("original detail claimed")
	}
	d := targetutil.Get(m, "description").(string)
	for _, want := range []string{"Bildeingabe: ja", "Bildgenerierung: nein", "Bildbearbeitung: nein", "Tool-Nutzung: ja"} {
		if !strings.Contains(d, want) {
			t.Errorf("description %q lacks %q", d, want)
		}
	}
}

func TestGatewayVisionFalseOverridesLocalButPreservesOpenAIImageSupport(t *testing.T) {
	bundled := testBundled(t)
	first := targetutil.Get(bundled, "models").([]any)[0].(*jsonobj.Object)
	first.Set("input_modalities", []any{"text", "image"})
	first.Set("supports_image_detail_original", true)
	old := obj(t, `{"models": [{"slug": "local", "input_modalities": ["text", "image"], "supports_image_detail_original": true}]}`)
	data, _ := build(t, `[{"id": "gpt-current", "capabilities": {"vision": false}},
		{"id": "local", "capabilities": {"vision": false}}]`, bundled, old)
	models := bySlug(t, data)
	gpt := models["gpt-current"]
	if got := strs(targetutil.Get(gpt, "input_modalities")); !reflect.DeepEqual(got, []string{"text", "image"}) {
		t.Errorf("gpt modalities %v", got)
	}
	if targetutil.Get(gpt, "supports_image_detail_original") != true {
		t.Errorf("gpt original detail lost")
	}
	if d := targetutil.Get(gpt, "description").(string); !strings.Contains(d, "Bildeingabe: ja") || strings.Contains(d, "Bildeingabe: nein") {
		t.Errorf("gpt description %q", d)
	}
	local := models["local"]
	if got := strs(targetutil.Get(local, "input_modalities")); !reflect.DeepEqual(got, []string{"text"}) {
		t.Errorf("local modalities %v", got)
	}
	if targetutil.Get(local, "supports_image_detail_original") != false {
		t.Errorf("local original detail kept")
	}
}

func TestPartialCapabilitiesPreserveUnspecifiedFeaturesAndDoNotImplyVision(t *testing.T) {
	old := obj(t, `{"models": [{"slug": "existing", "input_modalities": ["text", "image"], "supports_image_detail_original": true}]}`)
	data, _ := build(t, `[{"id": "existing", "capabilities": {"trained_for_tool_use": false}},
		{"id": "new-model", "capabilities": {"image": true, "image_edit": true}}]`, testBundled(t), old)
	models := bySlug(t, data)
	if got := strs(targetutil.Get(models["existing"], "input_modalities")); !reflect.DeepEqual(got, []string{"text", "image"}) {
		t.Errorf("existing modalities %v", got)
	}
	if targetutil.Get(models["existing"], "supports_image_detail_original") != true {
		t.Errorf("existing original detail lost")
	}
	if got := strs(targetutil.Get(models["new-model"], "input_modalities")); !reflect.DeepEqual(got, []string{"text"}) {
		t.Errorf("new modalities %v", got)
	}
	newDesc := targetutil.Get(models["new-model"], "description").(string)
	if !strings.Contains(newDesc, "Bildgenerierung: ja") || strings.Contains(newDesc, "Bildeingabe:") {
		t.Errorf("new description %q", newDesc)
	}
	if d := targetutil.Get(models["existing"], "description").(string); !strings.Contains(d, "Tool-Nutzung: nein") {
		t.Errorf("existing description %q", d)
	}
}

func TestRejectsMalformedCapabilitiesInsteadOfTreatingStringsAsTrue(t *testing.T) {
	for _, caps := range []string{
		`"vision"`, `[]`, `{"vision": "false"}`, `{"image": 1}`,
		`{"image_edit": null}`, `{"trained_for_tool_use": "yes"}`,
	} {
		_, _, err := BuildCatalog(rowsOf(t, `[{"id": "local", "capabilities": `+caps+`}]`), testBundled(t), emptyCatalog(t), "")
		var ue *targetutil.UserError
		if !errors.As(err, &ue) {
			t.Errorf("%s: err %v", caps, err)
		}
	}
}

func TestCapabilityRefreshIsIdempotentAndKeepsUniqueImageModality(t *testing.T) {
	rows := `[{"id": "local", "context_length": 131072, "capabilities": {"vision": true, "trained_for_tool_use": true}}]`
	first, _ := build(t, rows, testBundled(t), emptyCatalog(t))
	second, _ := build(t, rows, testBundled(t), first)
	if !jsonobj.Equal(first, second) {
		t.Fatal("second run differs")
	}
	a, _ := jsonobj.Encode(first)
	b, _ := jsonobj.Encode(second)
	if !bytes.Equal(a, b) {
		t.Fatal("second run encodes differently (install would not be idempotent)")
	}
	m := bySlug(t, second)["local"]
	if got := strs(targetutil.Get(m, "input_modalities")); !reflect.DeepEqual(got, []string{"text", "image"}) {
		t.Errorf("modalities %v", got)
	}
	if n := strings.Count(targetutil.Get(m, "description").(string), "Bildeingabe: ja"); n != 1 {
		t.Errorf("Bildeingabe count %d", n)
	}
}

func TestRejectsEmptyDuplicateOrInvalidInventory(t *testing.T) {
	for _, rows := range []string{
		`[]`, `[{"id": "same"}, {"id": "same"}]`, `[{"id": ""}]`,
		`[{"id": "bad", "context_length": -1}]`, `[{"id": "bad", "context_length": true}]`,
		`[{"id": "bad", "context_length": 1.0}]`, `[{"id": "  "}]`, `[{"id": "a\u0001b"}]`, `[{"id": 5}]`, `[{}]`,
	} {
		_, _, err := BuildCatalog(rowsOf(t, rows), testBundled(t), emptyCatalog(t), "")
		var ue *targetutil.UserError
		if !errors.As(err, &ue) {
			t.Errorf("%s: err %v", rows, err)
		}
	}
}

func TestRejectsMissingBundledCatalogAndMalformedExisting(t *testing.T) {
	rows := rowsOf(t, `[{"id": "x"}]`)
	for _, bundled := range []string{`{}`, `{"models": []}`, `{"models": null}`, `{"models": [1]}`, `{"models": [{"slug": 1}]}`} {
		if _, _, err := BuildCatalog(rows, obj(t, bundled), emptyCatalog(t), ""); err == nil {
			t.Errorf("bundled %s accepted", bundled)
		}
	}
	if _, _, err := BuildCatalog(rows, nil, emptyCatalog(t), ""); err == nil || !strings.Contains(err.Error(), "keinen eingebauten Modellkatalog") {
		t.Errorf("nil bundled: err %v", err)
	}
	for _, existing := range []string{`{"models": {}}`, `{"models": null}`, `{"models": [1]}`, `{"models": [{"slug": null}]}`} {
		if _, _, err := BuildCatalog(rows, testBundled(t), obj(t, existing), ""); err == nil {
			t.Errorf("existing %s accepted", existing)
		}
	}
	if _, _, err := BuildCatalog(rows, testBundled(t), nil, ""); err != nil {
		t.Errorf("nil existing: %v", err)
	}
	if _, _, err := BuildCatalog(rows, testBundled(t), obj(t, `{}`), ""); err != nil {
		t.Errorf("existing without models: %v", err)
	}
}

// TestBuildCatalogMatchesReferenceBytes compares with the output of the
// reference build_catalog + json.dumps(indent=2, ensure_ascii=False) for an
// input covering templates, migrations, vision, fallbacks, duplicates,
// case-folded ordering and hidden entries (testdata/catalog, generated with
// CX/update_model_catalog.py). The reasoning levels have no reference: since
// they come from the gateway's /v1/models (qwen3.8-best-loaded carries a
// reasoning object, the reference's Qwen 3.8 rule is gone) that part was
// regenerated from this implementation and reviewed by hand.
func TestBuildCatalogMatchesReferenceBytes(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "catalog", "golden-input.json"))
	if err != nil {
		t.Fatal(err)
	}
	in := obj(t, string(raw))
	// Rows arrive as gatewayapi maps: re-decode them the way the client does.
	rowsRaw, err := jsonobj.Encode(targetutil.Get(in, "rows"))
	if err != nil {
		t.Fatal(err)
	}
	catalog, warnings, err := BuildCatalog(rowsOf(t, string(rowsRaw)),
		targetutil.Get(in, "bundled").(*jsonobj.Object), targetutil.Get(in, "existing").(*jsonobj.Object),
		targetutil.Get(in, "provider").(string))
	if err != nil {
		t.Fatal(err)
	}
	got, err := jsonobj.Encode(catalog)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(filepath.Join("testdata", "catalog", "golden-catalog.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		gl, wl := strings.Split(string(got), "\n"), strings.Split(string(want), "\n")
		for i := range min(len(gl), len(wl)) {
			if gl[i] != wl[i] {
				t.Fatalf("catalog differs from reference at line %d:\n got %s\nwant %s", i+1, gl[i], wl[i])
			}
		}
		t.Fatalf("catalog differs from reference in length: %d vs %d lines", len(gl), len(wl))
	}
	wantWarnings, err := os.ReadFile(filepath.Join("testdata", "catalog", "golden-warnings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var ww []string
	if err := json.Unmarshal(wantWarnings, &ww); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(warnings, ww) {
		t.Errorf("warnings %q want %q", warnings, ww)
	}
}

func TestShortNameMatchesReference(t *testing.T) {
	for _, c := range []struct{ slug, keep, drop string }{
		{"unsloth/Qwen3.8-27B-MTP-GGUF:UD-Q4_K_XL-Fix", "Qwen 3.8 27B MTP Q4", "Qwen 3.8 27B Q4"},
		{"qwen3.8-27b-fp8-mtp", "Qwen 3.8 27B FP8 MTP", "Qwen 3.8 27B FP8"},
		{"gpt-oss-120b", "GPT-OSS 120B", "GPT-OSS 120B"},
		{"Qwen3.8-Flash-Next-FP8", "Qwen 3.8 Flash-Next FP8", "Qwen 3.8 Flash-Next FP8"},
		{"qwen3.6-bf16", "Qwen 3.6 bf16", "Qwen 3.6 bf16"},
		{"qwen3.8-fast-loaded", "Qwen 3.8 Fast Loaded", "Qwen 3.8 Fast Loaded"},
		{"org/Model-GGUF:Q8_0", "Model Q8_0", "Model Q8_0"},
		{"x:UD-IQ2_XXS_T-fix", "x IQ2_XXS-T", "x IQ2_XXS-T"},
		{"BEST-model-30B", "Best model 30B", "Best model 30B"},
		{"plain", "plain", "plain"},
	} {
		if got := ShortName(c.slug, true); got != c.keep {
			t.Errorf("ShortName(%q, true) = %q, want %q", c.slug, got, c.keep)
		}
		if got := ShortName(c.slug, false); got != c.drop {
			t.Errorf("ShortName(%q, false) = %q, want %q", c.slug, got, c.drop)
		}
	}
}

func TestFetchUsesProviderCredentialsAndQueryParameters(t *testing.T) {
	var path, auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, auth = r.URL.RequestURI(), r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"test-model"}]}`))
	}))
	defer srv.Close()
	t.Setenv("CATALOG_TEST_TOKEN", "test-secret")
	rows, err := FetchModels(context.Background(), map[string]any{
		"base_url": srv.URL + "/v1", "env_key": "CATALOG_TEST_TOKEN",
		"query_params": map[string]any{"api-version": "1"},
	}, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0]["id"] != "test-model" {
		t.Errorf("rows %v", rows)
	}
	if path != "/v1/models?api-version=1" || auth != "Bearer test-secret" {
		t.Errorf("path %q auth %q", path, auth)
	}
}

func TestFetchSendsHeadersStoredTokenAndMergedQuery(t *testing.T) {
	var got *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer srv.Close()
	t.Setenv("CATALOG_ROUTE", "blue")
	_, err := FetchModels(context.Background(), map[string]any{
		"base_url":                  srv.URL + "/proxy/v1/?a=1&b=x+y&flag",
		"experimental_bearer_token": "stored-token",
		"query_params":              map[string]any{"z": "ä b", "c": "2"},
		"http_headers":              map[string]any{"X-Static": "s"},
		"env_http_headers":          map[string]any{"X-Route": "CATALOG_ROUTE"},
	}, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if want := "/proxy/v1/models?a=1&b=x+y&flag=&c=2&z=%C3%A4+b"; got.URL.RequestURI() != want {
		t.Errorf("uri %q want %q", got.URL.RequestURI(), want)
	}
	if got.Header.Get("Authorization") != "Bearer stored-token" || got.Header.Get("X-Static") != "s" ||
		got.Header.Get("X-Route") != "blue" || got.Header.Get("Accept") != "application/json" {
		t.Errorf("headers %v", got.Header)
	}
	if got.Header.Get("anthropic-version") != "" {
		t.Errorf("anthropic header sent")
	}
}

func TestFetchWithoutTokenSendsOnlyConfiguredHeaders(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer srv.Close()
	if _, err := FetchModels(context.Background(), map[string]any{
		"base_url": srv.URL + "/v1", "http_headers": map[string]any{"Authorization": "Custom abc"},
	}, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if got.Get("Authorization") != "Custom abc" {
		t.Errorf("headers %v", got)
	}
}

func TestFetchRejectsInvalidProvidersWithoutRequest(t *testing.T) {
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer srv.Close()
	t.Setenv("CATALOG_EMPTY", "")
	for name, c := range map[string]struct {
		provider map[string]any
		want     string
	}{
		"no base":        {map[string]any{}, "base_url"},
		"ftp":            {map[string]any{"base_url": "ftp://gateway.example/v1"}, "HTTP(S)"},
		"userinfo":       {map[string]any{"base_url": "https://user:pw@gateway.example/v1"}, "Zugangsdaten"},
		"remote http":    {map[string]any{"base_url": "http://gateway.example/v1"}, "localhost"},
		"env key unset":  {map[string]any{"base_url": srv.URL, "env_key": "CATALOG_MISSING_VAR"}, "Umgebungsvariable fehlt: CATALOG_MISSING_VAR"},
		"env key empty":  {map[string]any{"base_url": srv.URL, "env_key": "CATALOG_EMPTY"}, "Umgebungsvariable fehlt"},
		"env header":     {map[string]any{"base_url": srv.URL, "env_http_headers": map[string]any{"X": "CATALOG_MISSING_VAR"}}, "Umgebungsvariable fehlt"},
		"helper auth":    {map[string]any{"base_url": srv.URL, "auth": map[string]any{"command": "x"}}, "Credential-Helper"},
		"openai auth":    {map[string]any{"base_url": srv.URL, "requires_openai_auth": true}, "Credential-Helper"},
		"gateway oauth":  {map[string]any{"base_url": srv.URL, "gateway_oauth": map[string]any{"a": 1}}, "Credential-Helper"},
		"bad header":     {map[string]any{"base_url": srv.URL, "http_headers": map[string]any{"X": 1}}, "http_headers"},
		"bad query":      {map[string]any{"base_url": srv.URL, "query_params": map[string]any{"q": true}}, "query_params"},
		"bad query type": {map[string]any{"base_url": srv.URL, "query_params": "q=1"}, "query_params"},
	} {
		_, err := FetchModels(context.Background(), c.provider, time.Second)
		var ue *targetutil.UserError
		if !errors.As(err, &ue) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err %v, want %q", name, err, c.want)
		}
	}
	if requests != 0 {
		t.Errorf("%d requests sent", requests)
	}
}

func TestFetchReportsUnauthorizedAndStatusWithoutSecrets(t *testing.T) {
	status := http.StatusForbidden
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`SECRET-BODY`))
	}))
	defer srv.Close()
	provider := map[string]any{"base_url": srv.URL + "/v1", "experimental_bearer_token": "SECRET-TOKEN"}
	if _, err := FetchModels(context.Background(), provider, time.Second); !errors.Is(err, gatewayapi.ErrUnauthorized) {
		t.Fatalf("403: %v", err)
	}
	status = http.StatusBadGateway
	_, err := FetchModels(context.Background(), provider, time.Second)
	if err == nil || err.Error() != "GET /models fehlgeschlagen: HTTP 502." {
		t.Fatalf("502: %v", err)
	}
	var se *gatewayapi.StatusError
	if !errors.As(err, &se) || se.Code != 502 {
		t.Errorf("status cause lost: %v", err)
	}
	if strings.Contains(err.Error(), "SECRET") {
		t.Errorf("leak: %v", err)
	}
}

func writeCatalogFile(t *testing.T, models ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "catalog.json")
	body := `{"models": [` + strings.Join(models, ",") + `]}`
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestValidateCatalogComparesVisibleSelection(t *testing.T) {
	p := writeCatalogFile(t, `{"slug": "a", "visibility": "list"}`, `{"slug": "b", "visibility": "hide"}`)
	t.Setenv("FAKECODEX_MODE", "ok")
	if err := ValidateCatalog(context.Background(), fakeBinary, p, nil); err != nil {
		t.Fatalf("ok mode: %v", err)
	}
	t.Setenv("FAKECODEX_MODE", "reject-catalog")
	err := ValidateCatalog(context.Background(), fakeBinary, p, nil)
	if err == nil || !strings.Contains(err.Error(), "abweichende Modellauswahl") {
		t.Fatalf("reject mode: %v", err)
	}
}

func TestValidateCatalogPassesPathAsCatalogOverride(t *testing.T) {
	p := filepath.Join(t.TempDir(), "Ä dir", "models.json")
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(`{"models": []}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKECODEX_MODE", "ok")
	if err := ValidateCatalog(context.Background(), fakeBinary, p, nil); err != nil {
		t.Fatalf("unicode path: %v", err)
	}
}

func TestBundledCatalogKeepsKeyOrderAndIntegers(t *testing.T) {
	t.Setenv("FAKECODEX_MODE", "ok")
	got, err := BundledCatalog(context.Background(), fakeBinary, nil)
	if err != nil {
		t.Fatal(err)
	}
	m := targetutil.Get(got, "models").([]any)[0].(*jsonobj.Object)
	if !reflect.DeepEqual(m.Keys(), []string{"slug", "context_window", "base_instructions"}) {
		t.Errorf("keys %v", m.Keys())
	}
	if v := targetutil.Get(m, "context_window"); v != json.Number("272000") {
		t.Errorf("context_window %#v", v)
	}
}

func catalogFixture(t *testing.T) *jsonobj.Object {
	return obj(t, `{"models": [{"slug": "new", "visibility": "list"}]}`)
}

func TestValidationFailureNeverOverwritesCatalog(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "catalog.json")
	original := []byte("{\"models\": []}\n")
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	expected, err := fsx.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKECODEX_MODE", "reject-catalog")
	if _, err := InstallCatalog(context.Background(), catalogFixture(t), path, fakeBinary, expected, false, nil); err == nil {
		t.Fatal("expected validation error")
	}
	if now, _ := os.ReadFile(path); !bytes.Equal(now, original) {
		t.Errorf("catalog overwritten: %q", now)
	}
	if _, err := os.Stat(filepath.Join(dir, "backups")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("backups created: %v", err)
	}
}

func TestInstallIsBackedUpAndIdempotentAndDryRunDoesNotWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "catalog.json")
	old := []byte("{\"models\": []}\n")
	if err := os.WriteFile(path, old, 0o600); err != nil {
		t.Fatal(err)
	}
	oldSnap, _ := fsx.Read(path)
	data := catalogFixture(t)
	t.Setenv("FAKECODEX_MODE", "ok")
	ctx := context.Background()

	if _, err := InstallCatalog(ctx, data, path, fakeBinary, oldSnap, true, nil); err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if now, _ := os.ReadFile(path); !bytes.Equal(now, old) {
		t.Fatalf("dry run wrote %q", now)
	}
	if _, err := os.Stat(filepath.Join(dir, "backups")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry run created backups: %v", err)
	}

	res, err := InstallCatalog(ctx, data, path, fakeBinary, oldSnap, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(res.BackupDir) != filepath.Join(dir, "backups") ||
		!strings.HasPrefix(filepath.Base(res.BackupDir), "model-catalog-sync-") {
		t.Fatalf("backup dir %q", res.BackupDir)
	}
	if b, _ := os.ReadFile(filepath.Join(res.BackupDir, "catalog.json")); !bytes.Equal(b, old) {
		t.Errorf("backup %q", b)
	}
	if _, err := os.Stat(filepath.Join(res.BackupDir, "restore-info.json")); err != nil {
		t.Errorf("restore-info: %v", err)
	}
	written, _ := os.ReadFile(path)
	if want, _ := jsonobj.Encode(data); !bytes.Equal(written, want) {
		t.Errorf("written %q", written)
	}

	current, _ := fsx.Read(path)
	res, err = InstallCatalog(ctx, data, path, fakeBinary, current, false, nil)
	if err != nil || res.BackupDir != "" || len(res.Changed) != 0 {
		t.Fatalf("idempotent run: %+v %v", res, err)
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "backups", "*", "catalog.json"))
	if len(matches) != 1 {
		t.Errorf("backups %v", matches)
	}

	_, err = InstallCatalog(ctx, data, path, fakeBinary, oldSnap, false, nil)
	if err == nil || !strings.Contains(err.Error(), "zwischenzeitlich geändert") {
		t.Fatalf("stale snapshot: %v", err)
	}
}

func TestInstallCreatesMissingCatalog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "model_catalog-local.json")
	t.Setenv("FAKECODEX_MODE", "ok")
	if _, err := InstallCatalog(context.Background(), catalogFixture(t), path, fakeBinary, fsx.Snapshot{Path: path}, false, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}

// reasoningOf returns a model's levels as effort -> description pairs, its
// default and its supports_reasoning_effort_updates flag.
func reasoningOf(t *testing.T, m *jsonobj.Object) ([][2]string, any, any) {
	t.Helper()
	var levels [][2]string
	for _, l := range targetutil.Get(m, "supported_reasoning_levels").([]any) {
		o := l.(*jsonobj.Object)
		levels = append(levels, [2]string{targetutil.Get(o, "effort").(string), targetutil.Get(o, "description").(string)})
	}
	return levels, targetutil.Get(m, "default_reasoning_level"), targetutil.Get(m, "supports_reasoning_effort_updates")
}

func TestCatalogTakesReasoningFromGateway(t *testing.T) {
	data, _ := build(t, `[{"id": "local", "context_length": 8192,
		"reasoning": {"levels": ["minimal", "low", "medium", "high", "xhigh", "max"], "default": "medium"}}]`,
		testBundled(t), emptyCatalog(t))
	levels, def, updates := reasoningOf(t, bySlug(t, data)["local"])
	want := [][2]string{
		{"minimal", "Minimaler Reasoning-Aufwand"},
		{"low", "Weniger Reasoning-Aufwand"},
		{"medium", "Mittlerer Reasoning-Aufwand"},
		{"high", "Hoher Reasoning-Aufwand"},
		{"xhigh", "Sehr hoher Reasoning-Aufwand"},
		{"max", "Maximaler Reasoning-Aufwand"},
	}
	if !reflect.DeepEqual(levels, want) || def != "medium" || updates != true {
		t.Fatalf("levels %v default %v updates %v", levels, def, updates)
	}
}

func TestCatalogGatewayReasoningReplacesPreviousLevels(t *testing.T) {
	old := obj(t, `{"models": [{"slug": "local", "default_reasoning_level": "xhigh",
		"supported_reasoning_levels": [{"effort": "xhigh", "description": "alt"}]}]}`)
	data, _ := build(t, `[{"id": "local", "reasoning": {"levels": ["low", "high"], "default": "low"}}]`,
		testBundled(t), old)
	levels, def, _ := reasoningOf(t, bySlug(t, data)["local"])
	if !reflect.DeepEqual(levels, [][2]string{{"low", "Weniger Reasoning-Aufwand"}, {"high", "Hoher Reasoning-Aufwand"}}) || def != "low" {
		t.Fatalf("levels %v default %v", levels, def)
	}
}

func TestCatalogMapsOffToNone(t *testing.T) {
	data, _ := build(t, `[{"id": "qwen4", "reasoning": {"levels": ["off", "low", "high", "xhigh"], "default": "off"}}]`,
		testBundled(t), emptyCatalog(t))
	levels, def, _ := reasoningOf(t, bySlug(t, data)["qwen4"])
	if len(levels) == 0 || levels[0] != [2]string{"none", "Kein Reasoning; direkte Antwort"} || def != "none" {
		t.Fatalf("levels %v default %v", levels, def)
	}
	if got := efforts(t, bySlug(t, data)["qwen4"]); !reflect.DeepEqual(got, []string{"none", "low", "high", "xhigh"}) {
		t.Fatalf("efforts %v", got)
	}
}

func TestCatalogNormalisesGatewayReasoning(t *testing.T) {
	for _, tc := range []struct {
		name, reasoning string
		efforts         []string
		def             string
	}{
		{"unknown names dropped", `{"levels": ["low", "turbo", "high"], "default": "high"}`, []string{"low", "high"}, "high"},
		{"canonical order and unique", `{"levels": ["xhigh", "off", "low", "low"], "default": "low"}`, []string{"none", "low", "xhigh"}, "low"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, _ := build(t, `[{"id": "local", "reasoning": `+tc.reasoning+`}]`, testBundled(t), emptyCatalog(t))
			m := bySlug(t, data)["local"]
			if got := efforts(t, m); !reflect.DeepEqual(got, tc.efforts) {
				t.Errorf("efforts %v want %v", got, tc.efforts)
			}
			if got := targetutil.Get(m, "default_reasoning_level"); got != tc.def {
				t.Errorf("default %v want %v", got, tc.def)
			}
		})
	}
}

// TestCatalogWithoutGatewayDefaultWritesNullDefault: a default means "what
// the gateway sends when no effort is requested", so without one -- absent,
// empty, or not among the levels -- the entry keeps the levels and gets
// default_reasoning_level null. No level is guessed (the old Qwen 3.8 rule
// picked xhigh).
func TestCatalogWithoutGatewayDefaultWritesNullDefault(t *testing.T) {
	old := obj(t, `{"models": [{"slug": "local", "default_reasoning_level": "xhigh",
		"supported_reasoning_levels": [{"effort": "xhigh", "description": "alt"}]}]}`)
	for _, reasoning := range []string{
		`{"levels": ["low", "medium", "xhigh"]}`,
		`{"levels": ["low", "medium", "xhigh"], "default": null}`,
		`{"levels": ["low", "medium", "xhigh"], "default": ""}`,
		`{"levels": ["low", "medium", "xhigh"], "default": "high"}`,
		`{"levels": ["low", "medium", "xhigh"], "default": "turbo"}`,
	} {
		data, _ := build(t, `[{"id": "local", "reasoning": `+reasoning+`}]`, testBundled(t), old)
		m := bySlug(t, data)["local"]
		levels, def, updates := reasoningOf(t, m)
		if got := efforts(t, m); !reflect.DeepEqual(got, []string{"low", "medium", "xhigh"}) || len(levels) != 3 {
			t.Errorf("%s: efforts %v", reasoning, got)
		}
		if def != nil || updates != true {
			t.Errorf("%s: default %#v updates %v, want null and true", reasoning, def, updates)
		}
		if v, present := m.Get("default_reasoning_level"); !present || v != nil {
			t.Errorf("%s: default_reasoning_level = %#v (present %v), want an explicit null", reasoning, v, present)
		}
	}
}

func TestCatalogKeepsExistingLevelsWithoutReasoning(t *testing.T) {
	old := obj(t, `{"models": [{"slug": "local", "default_reasoning_level": "high",
		"supports_reasoning_effort_updates": false,
		"supported_reasoning_levels": [{"effort": "high", "description": "eigene"}]}]}`)
	for _, rows := range []string{
		`[{"id": "local"}]`,
		`[{"id": "local", "reasoning": null}]`,
		`[{"id": "local", "reasoning": {"levels": ["turbo"]}}]`,
	} {
		data, _ := build(t, rows, testBundled(t), old)
		levels, def, updates := reasoningOf(t, bySlug(t, data)["local"])
		if !reflect.DeepEqual(levels, [][2]string{{"high", "eigene"}}) || def != "high" || updates != false {
			t.Errorf("%s: levels %v default %v updates %v", rows, levels, def, updates)
		}
	}
	data, _ := build(t, `[{"id": "gpt-current"}]`, obj(t, `{"models": [{"slug": "gpt-current",
		"default_reasoning_level": "medium", "supported_reasoning_levels": [{"effort": "medium", "description": "Official"}]}]}`),
		emptyCatalog(t))
	if levels, def, _ := reasoningOf(t, bySlug(t, data)["gpt-current"]); !reflect.DeepEqual(levels, [][2]string{{"medium", "Official"}}) || def != "medium" {
		t.Errorf("bundled: levels %v default %v", levels, def)
	}
}

func TestCatalogHasNoQwenRule(t *testing.T) {
	data, _ := build(t, `[{"id": "unsloth/Qwen3.8-27B-MTP-GGUF:UD-Q4_K_XL-Fix", "context_length": 262144},
		{"id": "qwen3.8-best-loaded"}]`, testBundled(t), emptyCatalog(t))
	for slug, m := range bySlug(t, data) {
		if slug == "gpt-current" || slug == "internal-model" {
			continue
		}
		levels, def, updates := reasoningOf(t, m)
		if len(levels) != 0 || def != nil || updates != false {
			t.Errorf("%s: levels %v default %v updates %v", slug, levels, def, updates)
		}
	}
}

func TestCatalogRejectsMalformedReasoning(t *testing.T) {
	for _, reasoning := range []string{
		`"high"`, `[]`, `{}`, `{"levels": "high"}`, `{"levels": null}`, `{"levels": {"high": true}}`,
		`{"levels": ["high", 1]}`, `{"levels": ["high"], "default": 5}`,
	} {
		_, _, err := BuildCatalog(rowsOf(t, `[{"id": "local", "reasoning": `+reasoning+`}]`), testBundled(t), emptyCatalog(t), "")
		var ue *targetutil.UserError
		if !errors.As(err, &ue) || !strings.Contains(err.Error(), "reasoning") || !strings.Contains(err.Error(), "local") {
			t.Errorf("%s: err %v", reasoning, err)
		}
	}
	// Setup with a malformed row fails before anything is written.
	r := newFakeRig(t)
	r.gw.setRows(map[string]any{"id": "local", "reasoning": map[string]any{"levels": "high"}})
	original := []byte(`{"approval_policy": "on-request"}`)
	r.write("config.toml", original)
	if _, err := r.setup(false); err == nil || !strings.Contains(err.Error(), "reasoning.levels") {
		t.Fatalf("setup err %v", err)
	}
	if got := r.files(); !reflect.DeepEqual(got, map[string]string{"config.toml": string(original)}) || r.exists("backups") {
		t.Fatalf("files changed: %v backups %v", got, r.backups())
	}
}
