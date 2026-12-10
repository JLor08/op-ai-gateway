// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package serve

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"op-ai-server-agent/internal/mirror/prefill"
	"op-ai-server-agent/internal/mirror/store"
	"op-ai-server-agent/internal/transfer"
	"slices"
	"testing"
)

// The prefill runner is the service's PrefillRunner.
var _ PrefillRunner = (*prefill.Runner)(nil)

// plusWheel is a wheel whose name holds a "+", published %2B-escaped.
const plusWheel = project + "-1.1+local-py3-none-any.whl"

var plusBytes = []byte("wheel 1.1+local bytes")

// plusUpstream is fakeUpstream with plusWheel added to the project page.
type plusUpstream struct{ fakeUpstream }

func (u *plusUpstream) RoundTrip(r *http.Request) (*http.Response, error) {
	ok := func(ctype string, body []byte) (*http.Response, error) {
		h := http.Header{"Content-Type": {ctype}}
		return &http.Response{Request: r, StatusCode: 200, Header: h, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body))}, nil
	}
	switch {
	case r.URL.Host == "pypi.example.com" && r.URL.Path == "/simple/"+project+"/":
		page := `{"meta":{"api-version":"1.0"},"name":"` + project + `","files":[` +
			`{"filename":"` + wheelName("1.1") + `","url":"https://files.example.com/packages/` + wheelName("1.1") + `","hashes":{"sha256":"` + hexSum(wheels["1.1"]) + `"}},` +
			`{"filename":"` + plusWheel + `","url":"https://files.example.com/packages/` + project + `-1.1%2Blocal-py3-none-any.whl","hashes":{"sha256":"` + hexSum(plusBytes) + `"}}]}`
		return ok("application/vnd.pypi.simple.v1+json", []byte(page))
	case r.URL.Host == "files.example.com" && r.URL.Path == "/packages/"+plusWheel:
		return ok("application/octet-stream", plusBytes)
	}
	return u.fakeUpstream.RoundTrip(r)
}

// TestPrefillRunnerStoresWhatItReports runs the real prefill runner (with a
// fake uv) through the internal endpoint and the pypi adapter: every path it
// reports is a key of this server's store, taken with origin prefill, and a
// "+" in a file name stays decoded.
func TestPrefillRunnerStoresWhatItReports(t *testing.T) {
	uv := func(context.Context, string, []string, []string, []byte) ([]byte, []byte, error) {
		return []byte(project + "==1.1\n" + project + "==1.1+local\n"), nil, nil
	}
	runner := prefill.New(prefill.Options{UV: "/opt/uv/bin/uv", Run: uv})
	e := newSvc(t, func(o *Options) {
		o.Prefill = runner
		o.upstream = &plusUpstream{}
	})
	m := section(true)
	m.Prefill = []transfer.MirrorPrefillRun{{
		RunID:   "pre-1",
		Target:  map[string]string{"platform": "linux-x86_64", "python_version": "3.12"},
		Sources: []transfer.MirrorRouteSource{{Name: "pypi", Type: "pypi", Primary: true}},
		Entries: []transfer.MirrorPrefillEntry{{Index: 0, Type: "pypi", Spec: project}},
	}}
	e.s.Apply(docOf(m))
	r := waitReport(t, e.s, func(m *transfer.MirrorReport) bool { return len(m.Prefill) == 1 && m.Prefill[0].State != "running" })
	p := r.Prefill[0]
	if p.State != "done" || len(p.Entries) != 1 || p.Entries[0].State != "ok" {
		t.Fatalf("prefill result %+v", p)
	}
	plusPath := "files/" + project + "/files.example.com/packages/" + plusWheel
	if len(p.Artifacts) != 1 || p.Artifacts[0].Source != "pypi" || p.Artifacts[0].HolderServerID != "" ||
		!slices.Equal(p.Artifacts[0].Paths, []string{wheelPath("1.1"), plusPath}) {
		t.Fatalf("artifacts %+v", p.Artifacts)
	}
	for path, body := range map[string][]byte{wheelPath("1.1"): wheels["1.1"], plusPath: plusBytes} {
		ent, ok := e.s.st.Lookup("pypi", path)
		if !ok || ent.SHA256 != hexSum(body) || ent.Origin != store.OriginPrefill {
			t.Errorf("%s: entry %+v %v", path, ent, ok)
		}
	}
}

// blockingRunner holds a prefill run until its context ends, then records
// that it returned.
type blockingRunner struct {
	started  chan struct{}
	returned chan struct{}
}

func (b *blockingRunner) Run(ctx context.Context, run transfer.MirrorPrefillRun, _ string, _ func(transfer.MirrorPrefillResult)) transfer.MirrorPrefillResult {
	close(b.started)
	<-ctx.Done()
	close(b.returned)
	return transfer.MirrorPrefillResult{RunID: run.RunID, State: "failed"}
}

// TestCloseWaitsForAPrefillInFlight: Close cancels a running prefill run
// and returns only once the runner returned, so the store is never closed
// under it; an Apply after Close starts nothing.
func TestCloseWaitsForAPrefillInFlight(t *testing.T) {
	b := &blockingRunner{started: make(chan struct{}), returned: make(chan struct{})}
	e := newSvc(t, func(o *Options) { o.Prefill = b })
	m := section(true)
	m.Prefill = []transfer.MirrorPrefillRun{{RunID: "pre-1", Sources: []transfer.MirrorRouteSource{{Name: "pypi", Type: "pypi", Primary: true}}}}
	e.s.Apply(docOf(m))
	<-b.started
	if err := e.s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-b.returned:
	default:
		t.Fatal("Close returned while the prefill run was still running")
	}
	m.Prefill[0].RunID = "pre-2"
	e.s.Apply(docOf(m))
	r := e.s.Report()
	if r.Mirror == nil || len(r.Mirror.Prefill) != 1 || r.Mirror.Prefill[0].RunID != "pre-1" {
		t.Fatalf("after an Apply past Close the report holds %+v, want only the closed run pre-1", r.Mirror)
	}
}
