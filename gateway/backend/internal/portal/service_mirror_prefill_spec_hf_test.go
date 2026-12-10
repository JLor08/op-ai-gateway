// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"errors"
	"strings"
	"testing"
)

// TestHFPrefillSpec pins the huggingface spec rules (the agent's
// parseHFSpec) and the canonical form the gateway stores: fixed key order,
// repo_type and revision defaulted, exclude always present.
func TestHFPrefillSpec(t *testing.T) {
	canonical, reason := checkHFPrefillSpec(`{"repo":"org/m","include":["*.json"]}`)
	if want := `{"repo":"org/m","repo_type":"model","revision":"main","include":["*.json"],"exclude":[]}`; reason != "" || canonical != want {
		t.Fatalf("canonical = %q (%q), want %q", canonical, reason, want)
	}
	// The canonical form is a fixed point, and a full spec keeps its values
	// in the canonical key order.
	if again, reason := checkHFPrefillSpec(canonical); reason != "" || again != canonical {
		t.Fatalf("canonical of canonical = %q (%q)", again, reason)
	}
	full := `{"exclude":["*.bin"],"include":["*.safetensors","config.json"],"revision":"refs/pr/1","repo_type":"dataset","repo":"m"}`
	want := `{"repo":"m","repo_type":"dataset","revision":"refs/pr/1","include":["*.safetensors","config.json"],"exclude":["*.bin"]}`
	if got, reason := checkHFPrefillSpec(full); reason != "" || got != want {
		t.Fatalf("full spec = %q (%q), want %q", got, reason, want)
	}
	// Patterns are not HTML-escaped (the agent reads either form, the admin
	// reads this one).
	if got, _ := checkHFPrefillSpec(`{"repo":"m","include":["a<b>&c"]}`); !strings.Contains(got, `"a<b>&c"`) {
		t.Fatalf("pattern escaped: %q", got)
	}
	patterns := func(n int) string {
		out := make([]string, n)
		for i := range out {
			out[i] = `"p` + strings.Repeat("x", i) + `"`
		}
		return "[" + strings.Join(out, ",") + "]"
	}
	for what, spec := range map[string]string{
		"missing include":    `{"repo":"org/m"}`,
		"empty include":      `{"repo":"org/m","include":[]}`,
		"null include":       `{"repo":"org/m","include":null}`,
		"33 include":         `{"repo":"org/m","include":` + patterns(33) + `}`,
		"33 exclude":         `{"repo":"org/m","include":["*"],"exclude":` + patterns(33) + `}`,
		"space repo type":    `{"repo":"org/m","repo_type":"space","include":["*"]}`,
		"unknown key":        `{"repo":"org/m","include":["*"],"x":1}`,
		"key of other case":  `{"Repo":"org/m","include":["*"]}`,
		"revision a..b":      `{"repo":"org/m","revision":"a..b","include":["*"]}`,
		"bad repo":           `{"repo":"-org/m","include":["*"]}`,
		"three part repo":    `{"repo":"a/b/c","include":["*"]}`,
		"empty pattern":      `{"repo":"org/m","include":[""]}`,
		"long pattern":       `{"repo":"org/m","include":["` + strings.Repeat("a", 201) + `"]}`,
		"control in pattern": `{"repo":"org/m","include":["a\u0007"]}`,
		"comma in include":   `{"repo":"org/m","include":["a,b"]}`,
		"comma in exclude":   `{"repo":"org/m","include":["*"],"exclude":["*.bin,*.pt"]}`,
		"pattern not string": `{"repo":"org/m","include":[1]}`,
		"trailing data":      `{"repo":"org/m","include":["*"]} {}`,
		"not an object":      `["org/m"]`,
		"null":               `null`,
		"not JSON":           `org/m`,
	} {
		if got, reason := checkHFPrefillSpec(spec); reason == "" {
			t.Errorf("%s: accepted as %q", what, got)
		}
	}
	// 32 patterns of 200 bytes each are in bounds.
	if _, reason := checkHFPrefillSpec(`{"repo":"org/m","include":` + patterns(32) + `,"exclude":["` + strings.Repeat("e", 200) + `"]}`); reason != "" {
		t.Fatalf("32 patterns refused: %s", reason)
	}
}

// TestFilesPrefillSpec pins the files spec rules (the agent's
// parseFilesSpec): an https URL whose path names a file, at most 2048 bytes,
// and an optional SHA-256 stored lower-cased.
func TestFilesPrefillSpec(t *testing.T) {
	url := "https://github.com/o/r/releases/download/v1/x"
	sha := strings.Repeat("AB", 32)
	got, gotURL, reason := checkFilesPrefillSpec(`{"url":"` + url + `","sha256":"` + sha + `"}`)
	if want := `{"url":"` + url + `","sha256":"` + strings.ToLower(sha) + `"}`; reason != "" || got != want || gotURL != url {
		t.Fatalf("canonical = %q, url %q (%q), want %q", got, gotURL, reason, want)
	}
	if got, _, reason := checkFilesPrefillSpec(`{"sha256":"","url":"` + url + `"}`); reason != "" || got != `{"url":"`+url+`"}` {
		t.Fatalf("without a hash = %q (%q)", got, reason)
	}
	long := "https://github.com/" + strings.Repeat("a", 2048-len("https://github.com/"))
	if _, _, reason := checkFilesPrefillSpec(`{"url":"` + long + `"}`); reason != "" {
		t.Fatalf("a 2048-byte URL refused: %s", reason)
	}
	for what, spec := range map[string]string{
		"http":            `{"url":"http://github.com/o/r/x"}`,
		"query":           `{"url":"https://github.com/o/r/x?a=b"}`,
		"bare query":      `{"url":"https://github.com/o/r/x?"}`,
		"fragment":        `{"url":"https://github.com/o/r/x#y"}`,
		"63-hex sha":      `{"url":"` + url + `","sha256":"` + strings.Repeat("a", 63) + `"}`,
		"non-hex sha":     `{"url":"` + url + `","sha256":"` + strings.Repeat("g", 64) + `"}`,
		"too long":        `{"url":"` + long + `a"}`,
		"no path":         `{"url":"https://github.com"}`,
		"root path":       `{"url":"https://github.com/"}`,
		"trailing slash":  `{"url":"https://github.com/o/r/"}`,
		"empty segment":   `{"url":"https://github.com/o//x"}`,
		"dot segment":     `{"url":"https://github.com/o/./x"}`,
		"dotdot segment":  `{"url":"https://github.com/o/../x"}`,
		"encoded dotdot":  `{"url":"https://github.com/o/%2e%2e/x"}`,
		"encoded query":   `{"url":"https://github.com/o/a%3Fb"}`,
		"encoded control": `{"url":"https://github.com/o/a%01b"}`,
		"userinfo":        `{"url":"https://u@github.com/o/x"}`,
		"missing url":     `{"sha256":"` + strings.Repeat("a", 64) + `"}`,
		"unknown key":     `{"url":"` + url + `","size":1}`,
		"not JSON":        url,
	} {
		if got, _, reason := checkFilesPrefillSpec(spec); reason == "" {
			t.Errorf("%s: accepted as %q", what, got)
		}
	}
}

// TestRedirectHostWildcard: a redirect host may be "*.<domain>" with at
// least two labels after "*." (the agent's RedirectHostMatches never matches
// a shorter one).
func TestRedirectHostWildcard(t *testing.T) {
	for _, h := range []string{"*.hf.co", "*.cdn.example.test", "files.pythonhosted.org"} {
		if !validMirrorRedirectHost(h) {
			t.Errorf("%q refused", h)
		}
	}
	for _, h := range []string{"*.co", "*", "*.", "*.*.hf.co", "a.*.co", "*hf.co", "**.hf.co", "*.hf..co", "*.HF.co", "hf.co.", ""} {
		if validMirrorRedirectHost(h) {
			t.Errorf("%q accepted", h)
		}
	}
	got, err := normalizeMirrorHosts([]string{" *.HF.co ", "*.hf.co", "cdn-lfs.huggingface.co"})
	if err != nil || len(got) != 2 || got[0] != "*.hf.co" || got[1] != "cdn-lfs.huggingface.co" {
		t.Fatalf("normalized = %q, %v", got, err)
	}
	if _, err := normalizeMirrorHosts([]string{"*.co"}); !errors.Is(err, ErrMirrorConfigInvalid) {
		t.Fatalf("*.co: %v, want %v", err, ErrMirrorConfigInvalid)
	}
}

// TestPrefillSpecCapAppliesToCanonical: the 4 KiB spec bound holds for the
// canonical spec the gateway stores, defaults included, not for the text
// the admin sent.
func TestPrefillSpecCapAppliesToCanonical(t *testing.T) {
	// The raw spec omits repo_type, revision and exclude; the canonical one
	// fills them in, so it is longer than the raw text.
	raw := func(last int) string {
		inc := make([]string, 0, 20)
		for range 19 {
			inc = append(inc, `"`+strings.Repeat("a", 200)+`"`)
		}
		inc = append(inc, `"`+strings.Repeat("b", last)+`"`)
		return `{"repo":"org/m","include":[` + strings.Join(inc, ",") + `]}`
	}
	probe, reason := checkHFPrefillSpec(raw(1))
	if reason != "" {
		t.Fatal(reason)
	}
	last := 1 + maxMirrorPrefillSpecBytes - len(probe)
	if last < 1 || last > 200 {
		t.Fatalf("fixture: last pattern of %d bytes", last)
	}
	types := []string{"huggingface"}
	at := raw(last)
	if canonical, _ := checkHFPrefillSpec(at); len(canonical) != maxMirrorPrefillSpecBytes || len(at) >= maxMirrorPrefillSpecBytes {
		t.Fatalf("fixture: canonical %d bytes, raw %d", len(canonical), len(at))
	}
	out, err := validateMirrorPrefill([]MirrorPrefillEntryDTO{{Type: "huggingface", Spec: at}}, types, nil)
	if err != nil || len(out) != 1 || len(out[0].Spec) != maxMirrorPrefillSpecBytes {
		t.Fatalf("at the cap: %v, %+v", err, out)
	}
	_, err = validateMirrorPrefill([]MirrorPrefillEntryDTO{{Type: "huggingface", Spec: raw(last + 1)}}, types, nil)
	wantErr(t, "one byte over the cap (canonical)", err, ErrMirrorConfigInvalid)
	// A type without a checker keeps the generic rule: the trimmed spec,
	// bounded.
	generic := strings.Repeat("g", maxMirrorPrefillSpecBytes)
	if out, err := validateMirrorPrefill([]MirrorPrefillEntryDTO{{Type: "x", Spec: " " + generic + " "}}, []string{"x"}, nil); err != nil || out[0].Spec != generic {
		t.Fatalf("generic at the cap: %v", err)
	}
	_, err = validateMirrorPrefill([]MirrorPrefillEntryDTO{{Type: "x", Spec: generic + "g"}}, []string{"x"}, nil)
	wantErr(t, "generic over the cap", err, ErrMirrorConfigInvalid)
}

// TestPrefillJSONSpecsMayBeFormatted: a huggingface or files spec may arrive
// formatted over several lines; it is compacted before the printable-text
// check and stored canonical. A pypi spec with a newline is still refused
// (a second requirement line).
func TestPrefillJSONSpecsMayBeFormatted(t *testing.T) {
	hf := "{\n  \"include\": [\n    \"*.json\"\n  ],\n\t\"repo\": \"org/m\"\n}\n"
	files := "{\r\n  \"url\": \"https://github.com/o/r/x\",\r\n  \"sha256\": \"" + strings.Repeat("A", 64) + "\"\r\n}"
	configs := map[string][]map[string]string{"files": {{"base_url": "https://github.com"}}}
	out, err := validateMirrorPrefill([]MirrorPrefillEntryDTO{{Type: "huggingface", Spec: hf}, {Type: "files", Spec: files}}, []string{"huggingface", "files"}, configs)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"repo":"org/m","repo_type":"model","revision":"main","include":["*.json"],"exclude":[]}`; out[0].Spec != want {
		t.Fatalf("hf = %q, want %q", out[0].Spec, want)
	}
	if want := `{"url":"https://github.com/o/r/x","sha256":"` + strings.Repeat("a", 64) + `"}`; out[1].Spec != want {
		t.Fatalf("files = %q, want %q", out[1].Spec, want)
	}
	// A raw control character inside a JSON string is not JSON: refused.
	_, err = validateMirrorPrefill([]MirrorPrefillEntryDTO{{Type: "huggingface", Spec: "{\"repo\":\"org/m\",\"include\":[\"a\nb\"]}"}}, []string{"huggingface"}, nil)
	wantErr(t, "a newline inside a pattern", err, ErrMirrorConfigInvalid)
	for _, spec := range []string{"torch==2.8.0\nnumpy", "torch==2.8.0\n--index-url https://evil.test/simple"} {
		_, err = validateMirrorPrefill([]MirrorPrefillEntryDTO{{Type: "pypi", Spec: spec}}, []string{"pypi"}, nil)
		wantErr(t, "a pypi spec with a newline", err, ErrMirrorConfigInvalid)
	}
}
