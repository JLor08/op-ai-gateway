// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package huggingface

import (
	"net/url"
	"strings"
	"testing"
)

const keySHA = "4b2c8f0e1d3a5b6c7d8e9f0a1b2c3d4e5f607182"

func TestKeysAreCanonical(t *testing.T) {
	if got, want := TreeKey("models", "org/m", keySHA, "", TreeQuery{Recursive: true}), "api/models/org/m/tree/"+keySHA+"?expand=false&recursive=true"; got != want {
		t.Errorf("TreeKey = %q, want %q", got, want)
	}
	if got, want := TreeKey("datasets", "org/d", keySHA, "data/sub", TreeQuery{Expand: true, Cursor: "a+b/c", Limit: 50}),
		"api/datasets/org/d/tree/"+keySHA+"/data/sub?cursor=a%2Bb%2Fc&expand=true&limit=50&recursive=false"; got != want {
		t.Errorf("TreeKey with every parameter = %q, want %q", got, want)
	}
	if got, want := ResolveKey("datasets", "org/d", keySHA, "a/b"), "datasets/org/d/resolve/"+keySHA+"/a/b"; got != want {
		t.Errorf("ResolveKey = %q, want %q", got, want)
	}
	if got, want := ResolveKey("models", "gpt2", keySHA, "config.json"), "gpt2/resolve/"+keySHA+"/config.json"; got != want {
		t.Errorf("ResolveKey = %q, want %q", got, want)
	}
	if got, want := RevisionKey("models", "org/m", "main"), "api/models/org/m/revision/main"; got != want {
		t.Errorf("RevisionKey = %q, want %q", got, want)
	}
}

func TestValidRepoAndRevision(t *testing.T) {
	for repo, ok := range map[string]bool{
		"gpt2": true, "org/m": true, "Org-1/m_2.v3": true,
		"": false, "/m": false, "org/": false, "a/b/c": false, ".org/m": false, "org/-m": false,
		strings.Repeat("a", 96) + "/m": true, strings.Repeat("a", 97) + "/m": false,
	} {
		if ValidRepo(repo) != ok {
			t.Errorf("ValidRepo(%q) = %v, want %v", repo, !ok, ok)
		}
	}
	for rev, ok := range map[string]bool{
		"main": true, "refs/pr/1": true, "v1.0": true, keySHA: true,
		"": false, "a..b": false, "../x": false, "a b": false, "a?b": false, strings.Repeat("a", 128): true, strings.Repeat("a", 129): false,
	} {
		if ValidRevision(rev) != ok {
			t.Errorf("ValidRevision(%q) = %v, want %v", rev, !ok, ok)
		}
	}
}

func TestTreeQueryParsing(t *testing.T) {
	for raw, want := range map[string]string{
		"":                                   "expand=false&recursive=false",
		"recursive=True&expand=FALSE":        "expand=false&recursive=true",
		"recursive=1&expand=0&foo=bar":       "expand=false&recursive=true",
		"cursor=abc&limit=1000":              "cursor=abc&expand=false&limit=1000&recursive=false",
		"cursor=&expand=tRuE":                "expand=true&recursive=false",
		"recursive=true&recursive=false":     "", // repeated
		"recursive=yes":                      "",
		"limit=0":                            "",
		"limit=1001":                         "",
		"limit=x":                            "",
		"cursor=" + strings.Repeat("c", 513): "",
		"cursor=a%20b":                       "",
	} {
		v, err := url.ParseQuery(raw)
		if err != nil {
			t.Fatal(err)
		}
		q, ok := ParseTreeQuery(v)
		got := ""
		if ok {
			got = q.Encode()
		}
		if got != want {
			t.Errorf("ParseTreeQuery(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestNextLinkParsing(t *testing.T) {
	for link, want := range map[string]string{
		`<https://huggingface.co/api/models/org/m/tree/` + keySHA + `?recursive=True&expand=False&cursor=abc>; rel="next"`: "cursor=abc&expand=false&recursive=true",
		`<?cursor=abc&expand=false&recursive=false>; rel="next"`:                                                           "cursor=abc&expand=false&recursive=false",
		`<https://other.example/x?cursor=z&secret=1>; rel=next`:                                                            "cursor=z&expand=false&recursive=false",
		`<https://h/x?cursor=p>; rel="prev", <https://h/x?cursor=n>; rel="next"`:                                           "cursor=n&expand=false&recursive=false",
		`<https://h/x?cursor=p>; rel="prev"`:                                                                               "",
		`<https://h/x?limit=0&cursor=n>; rel="next"`:                                                                       "error",
		`<https://h/x?cursor=` + strings.Repeat("c", 513) + `>; rel="next"`:                                                "error",
		`<%zz>; rel="next"`: "error",
		``:                  "",
	} {
		q, ok, err := nextTreeQuery(link)
		got := ""
		switch {
		case err != nil:
			got = "error"
		case ok:
			got = q.Encode()
		}
		if got != want {
			t.Errorf("nextTreeQuery(%q) = %q, want %q", link, got, want)
		}
	}
}

func TestStripXetHash(t *testing.T) {
	out, _, err := stripXetHash([]byte(`[{"path":"a","xetHash":"x","lfs":{"oid":"o"}},{"path":"b"}]`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "xetHash") || !strings.Contains(string(out), `"lfs":{"oid":"o"}`) {
		t.Fatalf("out = %s", out)
	}
	if _, _, err := stripXetHash([]byte(`{"error":"x"}`), nil); err == nil {
		t.Fatal("a non-array page was accepted")
	}
}
