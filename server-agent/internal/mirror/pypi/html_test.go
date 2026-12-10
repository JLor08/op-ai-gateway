// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package pypi

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
)

func TestAcceptsJSON(t *testing.T) {
	for accept, want := range map[string]bool{
		"":                                    false,
		"text/html":                           false, // pip before 22.2
		"*/*":                                 false,
		"application/vnd.pypi.simple.v1+json": true,
		"application/vnd.pypi.simple.latest+json":                                                            true,
		"application/vnd.pypi.simple.v1+json, text/html;q=0.1":                                               true,
		"text/html, application/vnd.pypi.simple.v1+json;q=0.5":                                               true,
		"application/vnd.pypi.simple.v1+json;q=0, text/html":                                                 false,
		"application/vnd.pypi.simple.v1+html;q=0.2, text/html;q=0.01":                                        false,
		"application/vnd.pypi.simple.v1+json, application/vnd.pypi.simple.v1+html; q=0.1, text/html; q=0.01": true,
	} {
		if got := acceptsJSON(accept); got != want {
			t.Errorf("acceptsJSON(%q) = %v, want %v", accept, got, want)
		}
	}
}

// TestProjectPageHTMLForOldPip: a client that does not accept the JSON form
// gets PEP 503 HTML rendered from the stored JSON page: the rewritten mirror
// URL with its #sha256= fragment and the data attributes; a JSON client
// still gets JSON, from the same single upstream fetch.
func TestProjectPageHTMLForOldPip(t *testing.T) {
	e := newTestEnv(t)
	raw, err := os.ReadFile("testdata/pypi-six.json")
	if err != nil {
		t.Fatal(err)
	}
	e.up.set("pypi.example.com/simple/six/", jsonType, []byte(strings.ReplaceAll(string(raw), "files.pythonhosted.org", "files.example.com")))
	a := e.getAccept(t, "/v1/mirror/pypi/simple/six/", "text/html")
	if a.status != 200 || a.header.Get("Content-Type") != "text/html; charset=utf-8" || !strings.Contains(a.header.Get("Vary"), "Accept") {
		t.Fatalf("status %d, Content-Type %q, Vary %q", a.status, a.header.Get("Content-Type"), a.header.Get("Vary"))
	}
	page := string(a.body)
	want := `<a href="../../files/six/files.example.com/packages/d9/5a/e7c31adbe875f2abbb91bd84cf2dc52d792b5a01506781dbcf25c91daf11/six-1.16.0-py2.py3-none-any.whl#sha256=8abb2f1d86890a2dfb989f9a77cfcfd3e47c2a354b01111771326f8aa26e0254"` +
		` data-requires-python="&gt;=2.7, !=3.0.*, !=3.1.*, !=3.2.*"` +
		` data-dist-info-metadata="sha256=9ed8dc1a3ac9f2ac6c3bd3d5bd3acf3bc6b9b0a4a9a2ff2bb5e5c8e1d1b0b6a1"` +
		` data-core-metadata="sha256=9ed8dc1a3ac9f2ac6c3bd3d5bd3acf3bc6b9b0a4a9a2ff2bb5e5c8e1d1b0b6a1">six-1.16.0-py2.py3-none-any.whl</a>`
	if !strings.Contains(page, want) {
		t.Fatalf("page lacks the anchor\n%s\nin\n%s", want, page)
	}
	if !strings.HasPrefix(page, "<!DOCTYPE html>") || !strings.Contains(page, "<title>Links for six</title>") {
		t.Fatalf("not a PEP 503 page:\n%s", page)
	}
	// The anchors are what the file route and the adapter's own link reader
	// accept: every one resolves to a listed file with its hash.
	if links := pageLinks(a.body, a.header.Get("Content-Type")); len(links) != 3 || links[0].sha256 == "" {
		t.Fatalf("links read back from the HTML = %+v", links)
	}
	// A JSON client still gets JSON.
	if j := e.get(t, "/v1/mirror/pypi/simple/six/"); j.header.Get("Content-Type") != jsonType {
		t.Fatalf("a JSON client got %q", j.header.Get("Content-Type"))
	}
	if n := e.up.hitCount("pypi.example.com/simple/six/"); n != 1 {
		t.Fatalf("upstream hits = %d, want 1: both forms come from one stored page", n)
	}
	if a := e.getAccept(t, "/v1/mirror/pypi/simple/six/", ""); a.header.Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("no Accept: Content-Type %q, want HTML", a.header.Get("Content-Type"))
	}
}

// TestRenderHTMLEscapesAndMapsFields: every value is HTML-escaped, yanked
// maps to data-yanked (empty for true, the reason for a string), a
// core-metadata of true to "true", and a file without a sha256 keeps its
// URL as is.
func TestRenderHTMLEscapesAndMapsFields(t *testing.T) {
	doc := map[string]any{
		"name": `evil<pkg>&"`,
		"files": []map[string]any{
			{
				"filename": `a"><script>x</script>.whl`, "url": `../../files/p/h/a.whl?x=1&y="2"`,
				"hashes": map[string]string{"sha256": strings.Repeat("A", 64)}, "requires-python": `<3.13,>=3.9`,
				"yanked": `broken "release" <b>`, "core-metadata": true,
			},
			{"filename": "b.whl", "url": "../../files/p/h/b.whl#md5=abc", "hashes": map[string]string{}, "yanked": true},
			{"filename": "c.whl", "url": "../../files/p/h/c.whl", "yanked": false, "requires-python": "", "dist-info-metadata": map[string]string{"sha256": strings.Repeat("b", 64)}},
		},
	}
	body, _ := json.Marshal(doc)
	out, err := renderHTML(body, "evil-pkg")
	if err != nil {
		t.Fatal(err)
	}
	page := string(out)
	for _, want := range []string{
		`<title>Links for evil&lt;pkg&gt;&amp;&#34;</title>`,
		`<a href="../../files/p/h/a.whl?x=1&amp;y=&#34;2&#34;#sha256=` + strings.Repeat("a", 64) + `"`,
		` data-requires-python="&lt;3.13,&gt;=3.9"`,
		` data-yanked="broken &#34;release&#34; &lt;b&gt;"`,
		` data-dist-info-metadata="true" data-core-metadata="true">a&#34;&gt;&lt;script&gt;x&lt;/script&gt;.whl</a>`,
		`<a href="../../files/p/h/b.whl#md5=abc" data-yanked="">b.whl</a>`,
		`<a href="../../files/p/h/c.whl" data-dist-info-metadata="sha256=` + strings.Repeat("b", 64) + `" data-core-metadata="sha256=` + strings.Repeat("b", 64) + `">c.whl</a>`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %s", want)
		}
	}
	if strings.Contains(page, "<script>") || strings.Contains(page, `<b>`) {
		t.Fatalf("unescaped markup in\n%s", page)
	}
	if _, err := renderHTML([]byte("not json"), "x"); err == nil {
		t.Fatal("invalid JSON rendered")
	}
}

// TestRenderHTMLNullIsAbsent: a JSON null for yanked or a metadata key (not
// allowed by PEP 691, but a lax index may send it) reads as absent: the file
// is not yanked, and a later metadata name still counts.
func TestRenderHTMLNullIsAbsent(t *testing.T) {
	body := []byte(`{"name":"p","files":[` +
		`{"filename":"a.whl","url":"../../files/p/h/a.whl","yanked":null,"core-metadata":null,"dist-info-metadata":{"sha256":"` + strings.Repeat("c", 64) + `"}},` +
		`{"filename":"b.whl","url":"../../files/p/h/b.whl","yanked":null,"core-metadata":null,"dist-info-metadata":null}]}`)
	out, err := renderHTML(body, "p")
	if err != nil {
		t.Fatal(err)
	}
	page := string(out)
	if strings.Contains(page, "data-yanked") {
		t.Errorf("a null yanked renders as yanked:\n%s", page)
	}
	meta := `sha256=` + strings.Repeat("c", 64)
	if !strings.Contains(page, `<a href="../../files/p/h/a.whl" data-dist-info-metadata="`+meta+`" data-core-metadata="`+meta+`">a.whl</a>`) {
		t.Errorf("a null core-metadata hides the later name:\n%s", page)
	}
	if !strings.Contains(page, `<a href="../../files/p/h/b.whl">b.whl</a>`) {
		t.Errorf("all-null file carries attributes:\n%s", page)
	}
}

// TestHTMLStoredPageServedAsStored: an index that publishes HTML (the
// PyTorch indexes) is served as stored, whatever the client accepts.
func TestHTMLStoredPageServedAsStored(t *testing.T) {
	e := newTestEnv(t)
	e.up.set("pypi.example.com/simple/torch/", "text/html", []byte(`<a href="https://files.example.com/t/torch-2.0-cp312-none-any.whl#sha256=`+strings.Repeat("c", 64)+`">torch</a>`))
	a := e.getAccept(t, "/v1/mirror/pypi/simple/torch/", "text/html")
	if a.status != http.StatusOK || a.header.Get("Content-Type") != "text/html" || !strings.Contains(string(a.body), "../../files/torch/files.example.com/t/") {
		t.Fatalf("status %d, Content-Type %q, body %s", a.status, a.header.Get("Content-Type"), a.body)
	}
}
