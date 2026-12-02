// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package claudecat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway-connect/internal/gatewayapi"
	"reflect"
	"strings"
	"testing"
	"time"
)

const (
	aliasA     = "anthropic-local-111111111111"
	aliasB     = "anthropic-local-222222222222"
	claudeA    = "claude-opus-4-7"
	claudeB    = "claude-sonnet-4-6"
	fakeSecret = "synthetic-test-credential-never-use"
)

// rowsOf decodes a JSON array the way the gateway client does (json.Number).
func rowsOf(t *testing.T, doc string) []gatewayapi.Row {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(doc))
	dec.UseNumber()
	var rows []gatewayapi.Row
	if err := dec.Decode(&rows); err != nil {
		t.Fatal(err)
	}
	return rows
}

func aliasRow(id, target, label string) gatewayapi.Row {
	return gatewayapi.Row{"id": id, "original_model_id": target, "display_name": label}
}

func names(models []Model) []string {
	out := make([]string, 0, len(models))
	for _, m := range models {
		out = append(out, m["name"].(string))
	}
	return out
}

func build(t *testing.T, rows []gatewayapi.Row, existing []Model) []Model {
	t.Helper()
	got, _, err := BuildModels(rows, existing)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestExistingLabelsAndUnknownFieldsSurviveSortedRefresh(t *testing.T) {
	existing := []Model{
		{"name": aliasB, "labelOverride": "Mein Qwen", "custom": map[string]any{"keep": true}},
		{"name": claudeB, "labelOverride": "Mein Sonnet", "maxTokens": json.Number("12000")},
	}
	rows := []gatewayapi.Row{
		{"id": claudeA},
		aliasRow(aliasA, "qwen-local", "Qwen Local"),
		{"id": claudeB},
		aliasRow(aliasB, "qwen-local", "Qwen Local"),
	}
	wantExisting := []Model{
		{"name": aliasB, "labelOverride": "Mein Qwen", "custom": map[string]any{"keep": true}},
		{"name": claudeB, "labelOverride": "Mein Sonnet", "maxTokens": json.Number("12000")},
	}

	got := build(t, rows, existing)

	if want := []string{claudeA, claudeB, aliasB, aliasA}; !reflect.DeepEqual(names(got), want) {
		t.Fatalf("order = %v, want %v", names(got), want)
	}
	if !reflect.DeepEqual(got[1], wantExisting[1]) || !reflect.DeepEqual(got[2], wantExisting[0]) {
		t.Errorf("settings lost: %v", got)
	}
	// Inputs untouched, results independent copies.
	got[2]["custom"].(map[string]any)["keep"] = false
	if !reflect.DeepEqual(existing, wantExisting) {
		t.Errorf("existing mutated: %v", existing)
	}
}

func TestNewRealModelsPrecedeNewAliasesInStableOrder(t *testing.T) {
	rows := []gatewayapi.Row{
		aliasRow(aliasB, "z-local", "Z Local"),
		{"id": claudeB},
		aliasRow(aliasA, "a-local", "A Local"),
		{"id": claudeA},
	}
	got := build(t, rows, nil)
	if want := []string{claudeA, claudeB, aliasA, aliasB}; !reflect.DeepEqual(names(got), want) {
		t.Fatalf("order = %v, want %v", names(got), want)
	}
	reversed := []gatewayapi.Row{rows[3], rows[2], rows[1], rows[0]}
	if !reflect.DeepEqual(got, build(t, reversed, nil)) {
		t.Error("order depends on input order")
	}
}

func TestAnthropicModelsFirstThenLocalModelsByDisplayLabel(t *testing.T) {
	rows := []gatewayapi.Row{
		aliasRow(aliasA, "z-local", "Zebra"),
		{"id": claudeB},
		aliasRow(aliasB, "a-local", "Alpha"),
		{"id": claudeA},
	}
	existing := []Model{
		{"name": aliasA, "labelOverride": "Zebra"},
		{"name": aliasB, "labelOverride": "Alpha"},
		{"name": claudeB},
		{"name": claudeA},
	}
	got := build(t, rows, existing)
	if want := []string{claudeA, claudeB, aliasB, aliasA}; !reflect.DeepEqual(names(got), want) {
		t.Fatalf("order = %v, want %v", names(got), want)
	}
}

func TestMissingModelsAreRemovedWithoutLosingRemainingSettings(t *testing.T) {
	existing := []Model{
		{"name": "claude-obsolete", "custom": "gone"},
		{"name": aliasA, "labelOverride": "Keep Me", "custom": []any{1, 2}},
	}
	got := build(t, []gatewayapi.Row{aliasRow(aliasA, "qwen-local", "Qwen Local")}, existing)
	if !reflect.DeepEqual(got, []Model{existing[1]}) {
		t.Errorf("got %v", got)
	}
}

func TestUsesDiscoveredAliasIDInsteadOfRecomputingHash(t *testing.T) {
	const supplied = "anthropic-local-baba5cebd14f"
	got := build(t, []gatewayapi.Row{aliasRow(supplied, "qwen-example", "Qwen")}, nil)
	if got[0]["name"] != supplied || got[0]["labelOverride"] != "Qwen" {
		t.Errorf("got %v", got[0])
	}
}

func TestMTPAliasesAreDistinctAndGeneratedLabelsMigrate(t *testing.T) {
	const mtp = "unsloth/Qwen3.8-27B-MTP-GGUF:UD-Q4_K_XL-Fix"
	const plain = "unsloth/Qwen3.8-27B-GGUF:UD-Q4_K_XL-Fix"
	rows := []gatewayapi.Row{aliasRow(aliasA, mtp, mtp), aliasRow(aliasB, plain, plain)}
	existing := []Model{
		{"name": aliasA, "labelOverride": "Qwen 3.8 27B Q4"},
		{"name": aliasB, "labelOverride": "Qwen 3.8 27B Q4"},
	}
	labels := map[string]any{}
	for _, m := range build(t, rows, existing) {
		labels[m["name"].(string)] = m["labelOverride"]
	}
	if labels[aliasA] != "Qwen 3.8 27B MTP Q4" || labels[aliasB] != "Qwen 3.8 27B Q4" {
		t.Errorf("labels = %v", labels)
	}
}

func TestMTPMarkerComesFromTargetEvenWhenGatewayLabelOmitsIt(t *testing.T) {
	got := build(t, []gatewayapi.Row{aliasRow(aliasA, "qwen3.8-27b-fp8-mtp", "Qwen 3.8 27B FP8")}, nil)
	if got[0]["labelOverride"] != "Qwen 3.8 27B FP8 MTP" {
		t.Errorf("label = %v", got[0]["labelOverride"])
	}
}

func TestLoadedSuffixAndShortName(t *testing.T) {
	got := build(t, []gatewayapi.Row{aliasRow(aliasA, "qwen3.8-fast-loaded", "Qwen 3.8 fast loaded")}, nil)
	if got[0]["labelOverride"] != "Qwen 3.8 Fast Loaded" {
		t.Errorf("label = %v", got[0]["labelOverride"])
	}
	got = build(t, []gatewayapi.Row{aliasRow(aliasA, "x-loaded", "X")}, nil)
	if got[0]["labelOverride"] != "X Loaded" {
		t.Errorf("label = %v", got[0]["labelOverride"])
	}
	for in, want := range map[string]string{
		"unsloth/Qwen3.8-27B-GGUF:UD-Q4_K_XL-Fix": "Qwen 3.8 27B Q4",
		"gpt-oss-20b":            "GPT-OSS 20B",
		"qwen3-coder-next-fp8":   "Qwen 3 Coder Next FP8",
		"Qwen3.5-35B-A3B:Q8_0_T": "Qwen 3.5 35B A3B Q8_0-T",
	} {
		if g := ShortName(in, true); g != want {
			t.Errorf("ShortName(%q) = %q, want %q", in, g, want)
		}
	}
	if g := ShortName("a-MTP-b", false); g != "a b" {
		t.Errorf("preserveMTP=false: %q", g)
	}
}

func TestRealAnthropicMarkerIsAccepted(t *testing.T) {
	got := build(t, []gatewayapi.Row{{"id": "anthropic/claude-sonnet-4-6"}}, nil)
	if got[0]["name"] != "anthropic/claude-sonnet-4-6" {
		t.Errorf("got %v", got)
	}
}

func TestFamilyNamesInLabelsAreAllowedButFilteredFromIDs(t *testing.T) {
	rows := []gatewayapi.Row{
		aliasRow(aliasA, "qwen-local", "Qwen GPT Local"),
		{"id": claudeB},
		{"id": "qwen3.8-fast-loaded"},
		{"id": "gpt-5"},
		{"id": "claude-qwen-local"},
		{"id": "anthropic-gpt-local"},
	}
	got := build(t, rows, nil)
	if want := []string{claudeB, aliasA}; !reflect.DeepEqual(names(got), want) {
		t.Fatalf("names = %v, want %v", names(got), want)
	}
	if got[1]["labelOverride"] != "Qwen GPT Local" {
		t.Errorf("label = %v", got[1]["labelOverride"])
	}
	if !CompatibleID(claudeA) || CompatibleID("qwen-local") || CompatibleID("claude-qwen-local") {
		t.Error("CompatibleID wrong")
	}
}

func TestEmptyOrUnusableCatalogFails(t *testing.T) {
	existing := []Model{{"name": claudeA}}
	for _, rows := range [][]gatewayapi.Row{nil, {}, {{"id": "qwen-local"}}, {{"id": "gpt-5"}}} {
		if _, _, err := BuildModels(rows, existing); err == nil {
			t.Errorf("rows %v: no error", rows)
		}
	}
	_, _, err := BuildModels([]gatewayapi.Row{{"id": "qwen-local"}}, nil)
	if err == nil || !strings.Contains(err.Error(), "Claude-Aliase") {
		t.Errorf("hint missing: %v", err)
	}
}

func TestMalformedCatalogRowsFail(t *testing.T) {
	for _, doc := range []string{
		`[null]`, `[{}]`, `[{"id":""}]`, `[{"id":"   "}]`, `[{"id":42}]`,
		`[{"id":" claude-a"}]`, `[{"id":null}]`,
	} {
		if _, _, err := BuildModels(rowsOf(t, doc), nil); err == nil {
			t.Errorf("%s: no error", doc)
		}
	}
	if _, err := IndexRows([]gatewayapi.Row{{"id": claudeA}}); err != nil {
		t.Error(err)
	}
	for _, m := range [][]Model{{{"x": 1}}, {{"name": ""}}, {{"name": 5}}, {{"name": "a"}, {"name": "a"}}} {
		if _, err := ExistingIndex(m); err == nil {
			t.Errorf("existing %v: no error", m)
		}
	}
}

func TestDuplicateDiscoveryIDsFailIncludingFilteredModels(t *testing.T) {
	for _, dup := range []string{claudeA, "qwen-local"} {
		rows := []gatewayapi.Row{{"id": claudeB}, {"id": dup}, {"id": dup}}
		if _, _, err := BuildModels(rows, nil); err == nil {
			t.Errorf("dup %s: no error", dup)
		}
	}
}

func TestGeneratedAliasRequiresNonemptyOriginalModelID(t *testing.T) {
	for _, doc := range []string{
		`{"id":"` + aliasA + `","display_name":"Q"}`,
		`{"id":"` + aliasA + `","display_name":"Q","original_model_id":""}`,
		`{"id":"` + aliasA + `","display_name":"Q","original_model_id":"   "}`,
		`{"id":"` + aliasA + `","display_name":"Q","original_model_id":12}`,
		`{"id":"` + aliasA + `","display_name":"Q","original_model_id":"` + aliasA + `"}`,
	} {
		rows := rowsOf(t, `[{"id":"`+claudeA+`"},`+doc+`]`)
		if _, _, err := BuildModels(rows, nil); err == nil {
			t.Errorf("%s: no error", doc)
		}
	}
}

func TestWarningsForMissingAliasesAndRemovedAliases(t *testing.T) {
	existing := []Model{{"name": aliasB}, {"name": claudeB}}
	_, warns, err := BuildModels([]gatewayapi.Row{{"id": claudeA}, {"id": "qwen-local"}}, existing)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(warns, "\n")
	if !strings.Contains(joined, "Claude-Aliase") || !strings.Contains(joined, "1 bisherige") {
		t.Errorf("warnings = %v", warns)
	}
	_, warns, _ = BuildModels([]gatewayapi.Row{{"id": claudeA}}, nil)
	if len(warns) != 0 {
		t.Errorf("unexpected warnings %v", warns)
	}
}

func TestManifestAliasMetadataJoinsByAliasIDAndUsesFinalLabel(t *testing.T) {
	anthropic := []gatewayapi.Row{aliasRow(aliasA, "qwen-local", "Qwen Local"), {"id": claudeA}}
	openai := rowsOf(t, `[{"id":"qwen-local","context_length":999,"capabilities":{"vision":false}},
		{"id":"`+aliasA+`","original_model_id":"qwen-local","context_length":131072,
		 "capabilities":{"vision":true,"trained_for_tool_use":true}}]`)
	models := []Model{{"name": claudeA}, {"name": aliasA, "labelOverride": "Mein Qwen"}}

	m, err := BuildManifest("https://gateway.example", anthropic, openai, models)
	if err != nil {
		t.Fatal(err)
	}
	if m["gateway"] != "https://gateway.example" || m["schema_version"] != 1 || m["source"] != "/anthropic/v1/models" {
		t.Errorf("header = %v", m)
	}
	recs := m["models"].([]map[string]any)
	if len(recs) != 1 {
		t.Fatalf("records = %v", recs)
	}
	r := recs[0]
	if r["id"] != aliasA || r["target"] != "qwen-local" || r["label"] != "Mein Qwen" || r["context_length"] != int64(131072) {
		t.Errorf("record = %v", r)
	}
	if !reflect.DeepEqual(r["capabilities"], map[string]any{"vision": true, "trained_for_tool_use": true}) {
		t.Errorf("caps = %v", r["capabilities"])
	}
}

func TestManifestFallsBackToTargetIDMetadata(t *testing.T) {
	openai := rowsOf(t, `[{"id":"qwen-local","context_length":4096}]`)
	m, err := BuildManifest("g", []gatewayapi.Row{aliasRow(aliasA, "qwen-local", "Q")}, openai,
		[]Model{{"name": aliasA, "labelOverride": "Q"}})
	if err != nil || m["models"].([]map[string]any)[0]["context_length"] != int64(4096) {
		t.Errorf("m = %v, err = %v", m, err)
	}
}

func TestManifestAbsentContextIsUnknownInsteadOfGuessed(t *testing.T) {
	m, err := BuildManifest("g", []gatewayapi.Row{aliasRow(aliasA, "qwen-local", "Qwen Local")}, nil,
		[]Model{{"name": aliasA, "labelOverride": "Qwen"}})
	if err != nil {
		t.Fatal(err)
	}
	r := m["models"].([]map[string]any)[0]
	if v, ok := r["context_length"]; !ok || v != nil {
		t.Errorf("context_length = %v, present %v", v, ok)
	}
	if _, ok := r["capabilities"]; ok {
		t.Error("capabilities guessed")
	}
}

func TestManifestRejectsInvalidContextOrCapabilities(t *testing.T) {
	models := []Model{{"name": aliasA, "labelOverride": "Q"}}
	for _, extra := range []string{
		`"context_length":0`, `"context_length":-1`, `"context_length":1.5`,
		`"context_length":"9"`, `"context_length":true`, `"capabilities":[]`, `"capabilities":{"v":1}`,
	} {
		row := rowsOf(t, `[{"id":"`+aliasA+`","original_model_id":"q-local",`+extra+`}]`)
		if _, err := BuildManifest("g", row, nil, models); err == nil {
			t.Errorf("%s: no error", extra)
		}
	}
}

func TestManifestDoesNotCopyUnrelatedFieldsOrCredentials(t *testing.T) {
	row := aliasRow(aliasA, "qwen-local", "Qwen Local")
	row["apiKey"] = fakeSecret
	models := []Model{{
		"name": aliasA, "labelOverride": "Qwen", "apiKey": fakeSecret,
		"custom": map[string]any{"token": fakeSecret},
	}}
	m, err := BuildManifest("https://gateway.example", []gatewayapi.Row{row}, nil, models)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(m)
	if bytes.Contains(raw, []byte(fakeSecret)) {
		t.Errorf("secret in manifest: %s", raw)
	}
	r := m["models"].([]map[string]any)[0]
	if _, ok := r["apiKey"]; ok {
		t.Error("apiKey copied")
	}
	if _, ok := r["custom"]; ok {
		t.Error("custom copied")
	}
}

func fetchServer(t *testing.T, anthropic, openai func(w http.ResponseWriter)) (*httptest.Server, *[]http.Header) {
	t.Helper()
	var seen []http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Clone())
		switch r.URL.Path {
		case "/gw/anthropic/v1/models":
			anthropic(w)
		case "/gw/v1/models":
			openai(w)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &seen
}

func body(s string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) { _, _ = w.Write([]byte(s)) }
}

func status(code int) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) { w.WriteHeader(code) }
}

func TestFetchReadsBothEndpointsAuthoritativeFirst(t *testing.T) {
	srv, seen := fetchServer(t, body(`{"data":[{"id":"`+claudeA+`"}]}`), body(`{"data":[{"id":"x","context_length":8}]}`))
	c := gatewayapi.New(fakeSecret, gatewayapi.Bearer, time.Second)
	a, o, warns, err := Fetch(context.Background(), c, srv.URL+"/gw")
	if err != nil || len(a) != 1 || len(o) != 1 || len(warns) != 0 {
		t.Fatalf("a=%v o=%v warns=%v err=%v", a, o, warns, err)
	}
	if len(*seen) != 2 || (*seen)[0].Get("Authorization") != "Bearer "+fakeSecret {
		t.Errorf("requests = %v", *seen)
	}
}

func TestFetchOptionalEndpointFailureIsWarning(t *testing.T) {
	for _, bad := range []func(http.ResponseWriter){status(500), status(401), body(`{"data":[{"id":"a"},{"id":"a"}]}`), body(`oops`)} {
		srv, _ := fetchServer(t, body(`{"data":[{"id":"`+claudeA+`"}]}`), bad)
		c := gatewayapi.New(fakeSecret, gatewayapi.Bearer, time.Second)
		a, o, warns, err := Fetch(context.Background(), c, srv.URL+"/gw")
		if err != nil || len(a) != 1 || len(o) != 0 || len(warns) != 1 ||
			!strings.HasPrefix(warns[0], "Optionale Kontext-/Capability-Daten fehlen: ") {
			t.Errorf("a=%v o=%v warns=%v err=%v", a, o, warns, err)
		}
		if strings.Contains(strings.Join(warns, ""), fakeSecret) {
			t.Error("secret in warning")
		}
	}
}

func TestFetchAuthoritativeFailureAbortsAndKeepsUnauthorized(t *testing.T) {
	srv, seen := fetchServer(t, status(401), body(`{"data":[]}`))
	c := gatewayapi.New(fakeSecret, gatewayapi.Bearer, time.Second)
	_, _, _, err := Fetch(context.Background(), c, srv.URL+"/gw")
	if !errors.Is(err, gatewayapi.ErrUnauthorized) || err != gatewayapi.ErrUnauthorized {
		t.Errorf("err = %v", err)
	}
	if len(*seen) != 1 {
		t.Errorf("optional endpoint queried after failure: %d", len(*seen))
	}
	srv, _ = fetchServer(t, body(`{"data":[{"id":"a"},{"id":"a"}]}`), body(`{"data":[]}`))
	if _, _, _, err := Fetch(context.Background(), c, srv.URL+"/gw"); err == nil {
		t.Error("duplicate ids in authoritative catalog accepted")
	}
}

func TestFetchPropagatesCancellationFromOptionalEndpoint(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	srv, _ := fetchServer(t, func(w http.ResponseWriter) {
		_, _ = w.Write([]byte(`{"data":[]}`))
		cancel()
	}, body(`{"data":[]}`))
	c := gatewayapi.New(fakeSecret, gatewayapi.Bearer, time.Second)
	if _, _, _, err := Fetch(ctx, c, srv.URL+"/gw"); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
}
