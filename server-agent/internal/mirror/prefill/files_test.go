// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package prefill

import (
	"net/http"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/transfer"
	"strings"
	"testing"
)

func filesSources() []transfer.MirrorRouteSource {
	return []transfer.MirrorRouteSource{
		{Name: "pypi", Type: "pypi", Primary: true},
		{Name: "gh", Type: "files", Primary: true, Config: map[string]string{"base_url": "https://github.com"}},
		{Name: "ghcli", Type: "files", Config: map[string]string{"base_url": "https://github.com/cli/"}},
	}
}

func filesRun(specs ...string) transfer.MirrorPrefillRun {
	pr := transfer.MirrorPrefillRun{RunID: "run-1", Target: map[string]string{}, Sources: filesSources()}
	for i, s := range specs {
		pr.Entries = append(pr.Entries, transfer.MirrorPrefillEntry{Index: i, Type: "files", Spec: s})
	}
	return pr
}

// TestFilesEntryLongestBase: the files source with the longest covering
// base_url serves the entry; the reported path is the decoded rest.
func TestFilesEntryLongestBase(t *testing.T) {
	e := newRouted(t)
	e.set("ghcli/cli/releases/download/v1/x", answer{holder: "srv-b"})
	e.set("gh/o/r/releases/download/v1/my%20file.tar.gz", answer{})
	res, progress := run(t, newHTTPRunner(), filesRun(
		`{"url":"https://github.com/cli/cli/releases/download/v1/x"}`,
		`{"url":"https://github.com/o/r/releases/download/v1/my%20file.tar.gz"}`,
	), e.base())
	if res.State != "done" || entryOf(t, res, 0).State != "ok" || entryOf(t, res, 1).State != "ok" {
		t.Fatalf("result %+v, requests %q", res, e.requests())
	}
	assertArtifacts(t, res.Artifacts, []transfer.MirrorArtifacts{
		{Source: "ghcli", HolderServerID: "srv-b", Paths: []string{"cli/releases/download/v1/x"}},
		{Source: "gh", Paths: []string{"o/r/releases/download/v1/my file.tar.gz"}},
	})
	if len(progress) != 2 {
		t.Fatalf("progress reports = %d, want one per entry", len(progress))
	}
}

func TestFilesEntrySendsExpectHeader(t *testing.T) {
	e := newRouted(t)
	e.set("gh/o/r/a", answer{})
	e.set("gh/o/r/b", answer{})
	hash := strings.Repeat("AB", 32)
	res, _ := run(t, newHTTPRunner(), filesRun(
		`{"url":"https://github.com/o/r/a","sha256":"`+hash+`"}`,
		`{"url":"https://github.com/o/r/b"}`,
	), e.base())
	if res.State != "done" || entryOf(t, res, 0).State != "ok" {
		t.Fatalf("result %+v", res)
	}
	if got := e.header(t, "gh/o/r/a").Values(mirror.HeaderExpectSHA256); len(got) != 1 || got[0] != strings.ToLower(hash) {
		t.Fatalf("expected hash header %q, want the lower-cased hash", got)
	}
	if got := e.header(t, "gh/o/r/b").Values(mirror.HeaderExpectSHA256); len(got) != 0 {
		t.Fatalf("expected hash header %q without a hash in the spec", got)
	}
}

func TestFilesEntryNoSource(t *testing.T) {
	e := newRouted(t)
	res, _ := run(t, newHTTPRunner(), filesRun(
		`{"url":"https://example.org/x"}`,
		`{"url":"https://github.comx/y"}`,
	), e.base())
	for i := range 2 {
		wantCode(t, res, i, "mirror.prefill_no_source")
	}
	if got := e.requests(); len(got) != 0 {
		t.Fatalf("requests %q", got)
	}
}

func TestFilesEntryMutable(t *testing.T) {
	e := newRouted(t)
	e.set("gh/o/r/releases/latest/download/x", answer{status: http.StatusConflict, body: `{"code":"mirror.mutable_path"}`})
	res, _ := run(t, newHTTPRunner(), filesRun(`{"url":"https://github.com/o/r/releases/latest/download/x"}`), e.base())
	wantCode(t, res, 0, "mirror.mutable_path")
}

// TestFilesEntryStatusMapping: how endpoint answers map to entry codes.
func TestFilesEntryStatusMapping(t *testing.T) {
	for _, c := range []struct {
		name string
		a    answer
		want string
	}{
		{"not found", answer{status: 404, body: "Not Found"}, "mirror.prefill_not_found"},
		{"miss offline", answer{status: 404, header: map[string]string{mirror.HeaderMirror: mirror.MissOffline}}, "mirror.upstream_failed"},
		{"integrity", answer{status: 502, body: `{"code":"mirror.integrity_failed"}`}, "mirror.integrity_failed"},
		{"other conflict", answer{status: 409, body: `{"code":"mirror.integrity_unknown"}`}, "mirror.upstream_failed"},
		{"bad request", answer{status: 400, body: `{"code":"mirror.bad_request"}`}, "mirror.upstream_failed"},
		{"upstream", answer{status: 502, body: `{"code":"mirror.upstream_failed"}`}, "mirror.upstream_failed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newRouted(t)
			e.set("gh/o/r/a", c.a)
			res, _ := run(t, newHTTPRunner(), filesRun(`{"url":"https://github.com/o/r/a"}`), e.base())
			wantCode(t, res, 0, c.want)
			if len(res.Artifacts) != 0 {
				t.Fatalf("artifacts %+v for a failed file", res.Artifacts)
			}
		})
	}
}

func TestFilesSpecInvalid(t *testing.T) {
	e := newRouted(t)
	specs := []string{
		`{"url":"http://github.com/o/r/a"}`,
		`{"url":"https://github.com/o/r/a?x=1"}`,
		`{"url":"https://github.com/o/r/a#f"}`,
		`{"url":"https://user@github.com/o/r/a"}`,
		`{"url":"https://github.com/o/r/a","sha256":"zz"}`,
		`{"url":"https://github.com/o/r/a","x":1}`,
		`{"url":""}`,
		`{"url":"https://github.com/o/../x"}`,
		`{"url":"https://github.com/o/./x"}`,
		`{"url":"https://github.com/o/%2e%2e/x"}`,
		`{"url":"https://github.com/o//x"}`,
		`{"url":"https://github.com/o/r/"}`,
		`{"url":"https://github.com/"}`,
		`{"url":"https://github.com/o/a%00b"}`,
		`{"url":"https://github.com/o/a%3Fb"}`,
		`{"url":"https://github.com/` + strings.Repeat("a", 2048) + `"}`,
		`not json`,
	}
	res, _ := run(t, newHTTPRunner(), filesRun(specs...), e.base())
	for i := range specs {
		wantCode(t, res, i, "mirror.prefill_spec_invalid")
	}
	if got := e.requests(); len(got) != 0 {
		t.Fatalf("requests %q", got)
	}
}

// TestPrefillDispatchesByType: pypi, huggingface and files entries run;
// any other type stays unsupported.
func TestPrefillDispatchesByType(t *testing.T) {
	e := newRouted(t)
	pr := filesRun(`{"url":"https://github.com/o/r/a"}`)
	pr.Entries = append(pr.Entries, transfer.MirrorPrefillEntry{Index: 1, Type: "npm", Spec: "x"})
	e.set("gh/o/r/a", answer{})
	res, _ := run(t, newHTTPRunner(), pr, e.base())
	if entryOf(t, res, 0).State != "ok" {
		t.Fatalf("files entry %+v", entryOf(t, res, 0))
	}
	wantCode(t, res, 1, "mirror.prefill_type_unsupported")
}
