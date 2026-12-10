// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package pypi

import (
	"encoding/json"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
)

func readTestdata(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func mustURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func allowHosts(hosts ...string) func(string) bool {
	return func(h string) bool { return slices.Contains(hosts, h) }
}

const (
	six117 = "../../files/six/files.pythonhosted.org/packages/b7/ce/149a00dd41f10bc29e5921b496af8b574d8413afcd5e30dfa0ed46c2cc5e/six-1.17.0-py2.py3-none-any.whl"
	sha117 = "4721f391ed90541fddacab5acf947aa0d3dc7d27b2e1e8eda2be8970586c3274"
)

func TestRewritePyPIJSON(t *testing.T) {
	in := readTestdata(t, "pypi-six.json")
	out, dropped, err := rewritePage(in, "application/vnd.pypi.simple.v1+json", "six",
		mustURL(t, "https://pypi.org/simple/six/"), allowHosts("pypi.org", "files.pythonhosted.org"))
	if err != nil {
		t.Fatal(err)
	}
	if len(dropped) != 0 {
		t.Fatalf("dropped = %v", dropped)
	}
	if strings.Contains(string(out), "https://") {
		t.Fatalf("absolute URL left in page: %s", out)
	}
	var doc struct {
		Meta  map[string]any `json:"meta"`
		Name  string         `json:"name"`
		Files []struct {
			Filename     string            `json:"filename"`
			URL          string            `json:"url"`
			Hashes       map[string]string `json:"hashes"`
			CoreMetadata json.RawMessage   `json:"core-metadata"`
			Requires     string            `json:"requires-python"`
		} `json:"files"`
		Versions []string `json:"versions"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Name != "six" || doc.Meta["api-version"] != "1.4" || len(doc.Versions) != 2 || len(doc.Files) != 3 {
		t.Fatalf("page fields lost: %+v", doc)
	}
	f := doc.Files[1]
	if f.URL != six117 {
		t.Fatalf("url = %q, want %q", f.URL, six117)
	}
	if f.Hashes["sha256"] != sha117 || f.Requires != ">=2.7, !=3.0.*, !=3.1.*, !=3.2.*" || len(f.CoreMetadata) == 0 {
		t.Fatalf("file fields lost: %+v", f)
	}
}

func TestRewritePyPIHTML(t *testing.T) {
	in := readTestdata(t, "pypi-six.html")
	out, dropped, err := rewritePage(in, "text/html", "six",
		mustURL(t, "https://pypi.org/simple/six/"), allowHosts("pypi.org", "files.pythonhosted.org"))
	if err != nil {
		t.Fatal(err)
	}
	if len(dropped) != 0 {
		t.Fatalf("dropped = %v", dropped)
	}
	page := string(out)
	if strings.Contains(page, "https://") {
		t.Fatalf("absolute URL left in page: %s", page)
	}
	want := `<a href="` + six117 + `#sha256=` + sha117 + `" data-requires-python="&gt;=2.7, !=3.0.*, !=3.1.*, !=3.2.*" data-dist-info-metadata="sha256=5b2fa2bce6d2cd2ac3e7ad8d0f1d2ee0d4f8d0bd18f4a1df5a4f8b1c3dbc0a77" data-core-metadata="sha256=5b2fa2bce6d2cd2ac3e7ad8d0f1d2ee0d4f8d0bd18f4a1df5a4f8b1c3dbc0a77">six-1.17.0-py2.py3-none-any.whl</a>`
	if !strings.Contains(page, want) {
		t.Fatalf("rewritten anchor missing:\nwant %s\nin   %s", want, page)
	}
	// Everything but the hrefs is kept verbatim.
	if !strings.Contains(page, `<meta name="pypi:repository-version" content="1.4">`) || !strings.Contains(page, "<!--SERIAL 26193574-->") {
		t.Fatalf("page structure lost: %s", page)
	}
	if n := strings.Count(page, `href="../../files/six/files.pythonhosted.org/`); n != 3 {
		t.Fatalf("%d rewritten links, want 3", n)
	}
}

func TestRewritePyTorchRootRelative(t *testing.T) {
	in := readTestdata(t, "pytorch-torch.html")
	out, dropped, err := rewritePage(in, "text/html", "torch",
		mustURL(t, "https://download.pytorch.org/whl/cu128/torch/"), allowHosts("download.pytorch.org"))
	if err != nil {
		t.Fatal(err)
	}
	if len(dropped) != 0 {
		t.Fatalf("dropped = %v", dropped)
	}
	want := `href="../../files/torch/download.pytorch.org/whl/cu128/torch-2.8.0%2Bcu128-cp312-cp312-manylinux_2_28_x86_64.whl#sha256=43938cc7f9a4bf8bd2c1c1bd88a5d1bda10356bdfc5e7a9b3fb2d1d6e8ed3a9c" data-dist-info-metadata="sha256=a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f90"`
	if !strings.Contains(string(out), want) {
		t.Fatalf("rewritten anchor missing:\nwant %s\nin   %s", want, out)
	}
	if n := strings.Count(string(out), `href="../../files/torch/download.pytorch.org/whl/cu128/`); n != 3 {
		t.Fatalf("%d rewritten links, want 3", n)
	}
}

func TestRewriteRelativeLinks(t *testing.T) {
	in := []byte(`<a href="../../packages/x/pkg-1.0-py3-none-any.whl#sha256=ab">pkg</a>`)
	out, _, err := rewritePage(in, "text/html", "pkg", mustURL(t, "https://hub.example/simple/pkg/"), allowHosts("hub.example"))
	if err != nil {
		t.Fatal(err)
	}
	if want := `<a href="../../files/pkg/hub.example/packages/x/pkg-1.0-py3-none-any.whl#sha256=ab">pkg</a>`; string(out) != want {
		t.Fatalf("got  %s\nwant %s", out, want)
	}
}

func TestRewriteDropsForeignHost(t *testing.T) {
	t.Run("html", func(t *testing.T) {
		in := []byte("<html><body>\n" +
			`<a href="https://files.pythonhosted.org/p/a-1.0-py3-none-any.whl#sha256=aa">a-1.0-py3-none-any.whl</a><br/>` + "\n" +
			`<A HREF='https://evil.example/p/b-1.0-py3-none-any.whl#sha256=bb' data-x="1">b-1.0-py3-none-any.whl</A><br/>` + "\n" +
			`<a href="http://files.pythonhosted.org/p/c-1.0-py3-none-any.whl">c</a>` + "\n" +
			"</body></html>")
		out, dropped, err := rewritePage(in, "text/html", "a", mustURL(t, "https://pypi.org/simple/a/"),
			allowHosts("pypi.org", "files.pythonhosted.org"))
		if err != nil {
			t.Fatal(err)
		}
		page := string(out)
		if strings.Contains(page, "evil.example") || strings.Contains(page, "b-1.0") || strings.Contains(page, "c-1.0") {
			t.Fatalf("foreign link kept: %s", page)
		}
		if !strings.Contains(page, `<a href="../../files/a/files.pythonhosted.org/p/a-1.0-py3-none-any.whl#sha256=aa">`) {
			t.Fatalf("allowed link lost: %s", page)
		}
		if dropped["evil.example"] != 1 || dropped["files.pythonhosted.org"] != 1 {
			t.Fatalf("dropped = %v", dropped)
		}
	})
	t.Run("json", func(t *testing.T) {
		in := []byte(`{"meta":{"api-version":"1.1"},"name":"a","files":[` +
			`{"filename":"a-1.0-py3-none-any.whl","url":"https://files.pythonhosted.org/p/a-1.0-py3-none-any.whl","hashes":{"sha256":"aa"}},` +
			`{"filename":"b-1.0-py3-none-any.whl","url":"https://evil.example/p/b-1.0-py3-none-any.whl","hashes":{"sha256":"bb"}}]}`)
		out, dropped, err := rewritePage(in, "application/vnd.pypi.simple.v1+json", "a", mustURL(t, "https://pypi.org/simple/a/"),
			allowHosts("pypi.org", "files.pythonhosted.org"))
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Files []struct{ Filename, URL string } `json:"files"`
		}
		if err := json.Unmarshal(out, &doc); err != nil {
			t.Fatal(err)
		}
		if len(doc.Files) != 1 || doc.Files[0].URL != "../../files/a/files.pythonhosted.org/p/a-1.0-py3-none-any.whl" {
			t.Fatalf("files = %+v", doc.Files)
		}
		if dropped["evil.example"] != 1 {
			t.Fatalf("dropped = %v", dropped)
		}
	})
}

func TestRewriteInvalidJSON(t *testing.T) {
	if _, _, err := rewritePage([]byte("{not json"), "application/vnd.pypi.simple.v1+json", "a",
		mustURL(t, "https://pypi.org/simple/a/"), allowHosts("pypi.org")); err == nil {
		t.Fatal("want an error for a broken JSON page")
	}
}

func TestRewriteUnclosedRefusedAnchors(t *testing.T) {
	pageURL := mustURL(t, "https://pypi.org/simple/a/")
	allowed := allowHosts("pypi.org", "files.pythonhosted.org")
	for _, c := range []struct{ name, in, want string }{
		{
			"unclosed refused, then allowed",
			`<a href="https://evil.example/x.whl">x<a href="https://files.pythonhosted.org/p/a.whl">a</a>`,
			`x<a href="../../files/a/files.pythonhosted.org/p/a.whl">a</a>`,
		},
		{
			"two refused in a row",
			`<a href="https://evil.example/x.whl">x</a><a href="https://evil.example/y.whl">y</a><a href="https://files.pythonhosted.org/p/a.whl">a</a>`,
			`<a href="../../files/a/files.pythonhosted.org/p/a.whl">a</a>`,
		},
		{
			"two unclosed refused in a row",
			`<a href="https://evil.example/x.whl">x<a href="https://evil.example/y.whl">y<a href="https://files.pythonhosted.org/p/a.whl">a</a>`,
			`xy<a href="../../files/a/files.pythonhosted.org/p/a.whl">a</a>`,
		},
		{
			"refused last on the page without </a>",
			`<a href="https://files.pythonhosted.org/p/a.whl">a</a><a href="https://evil.example/x.whl">x`,
			`<a href="../../files/a/files.pythonhosted.org/p/a.whl">a</a>x`,
		},
		{
			"refused tag ends the page",
			`<a href="https://files.pythonhosted.org/p/a.whl">a</a><a href="https://evil.example/x.whl">`,
			`<a href="../../files/a/files.pythonhosted.org/p/a.whl">a</a>`,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, _, err := rewritePage([]byte(c.in), "text/html", "a", pageURL, allowed)
			if err != nil {
				t.Fatal(err)
			}
			if string(out) != c.want {
				t.Fatalf("got  %s\nwant %s", out, c.want)
			}
		})
	}
}

// FuzzRewriteHTML checks that no page makes the rewrite or the stored-page
// reader panic: the transform runs on upstream bytes.
func FuzzRewriteHTML(f *testing.F) {
	for _, seed := range []string{
		`<a href="https://evil.example/x.whl">x<a href="https://files.pythonhosted.org/p/a.whl">a</a>`,
		`<a href="/p/a.whl#sha256=00">a</a><!-- <a href="https://evil.example/c"> --><A HREF='https://evil.example/b'>b</A>`,
		`<a href=https://evil.example/x.whl>x</a`,
		`<a href="https://evil.example/x.whl"`,
		`</a><a><a href=""></a>`,
	} {
		f.Add([]byte(seed))
	}
	pageURL, _ := url.Parse("https://pypi.org/simple/a/")
	allowed := allowHosts("pypi.org", "files.pythonhosted.org")
	f.Fuzz(func(t *testing.T, in []byte) {
		out, _, err := rewritePage(in, "text/html", "a", pageURL, allowed)
		if err != nil {
			t.Fatal(err)
		}
		_ = pageLinks(out, "text/html")
	})
}

func TestFileLinksListsServedPageLinks(t *testing.T) {
	jsonPage := `{"meta":{"api-version":"1.0"},"name":"a","files":[` +
		`{"filename":"a-1.0-py3-none-any.whl","url":"../../files/a/h.example/p/a-1.0-py3-none-any.whl#sha256=00"},` +
		`{"filename":"a-1.0.tar.gz","url":"../../files/a/h.example/p/a-1.0.tar.gz"}]}`
	if got, want := FileLinks([]byte(jsonPage), "application/vnd.pypi.simple.v1+json"), []string{
		"../../files/a/h.example/p/a-1.0-py3-none-any.whl#sha256=00",
		"../../files/a/h.example/p/a-1.0.tar.gz",
	}; !slices.Equal(got, want) {
		t.Errorf("JSON links = %q, want %q", got, want)
	}
	htmlPage := `<html><body><a href="../../files/a/h.example/p/a-1.0%2Bx-py3-none-any.whl#sha256=00">a</a>` +
		`<!-- <a href="../../files/a/h.example/p/hidden.whl"> --><a name="x">no href</a></body></html>`
	if got, want := FileLinks([]byte(htmlPage), "text/html"), []string{
		"../../files/a/h.example/p/a-1.0%2Bx-py3-none-any.whl#sha256=00",
	}; !slices.Equal(got, want) {
		t.Errorf("HTML links = %q, want %q", got, want)
	}
}
