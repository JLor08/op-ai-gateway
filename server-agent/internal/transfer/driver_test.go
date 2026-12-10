// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package transfer

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/gwapi"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"
)

type fakeConsumer struct {
	applied []Document
	report  Report
}

func (f *fakeConsumer) Apply(d Document) { f.applied = append(f.applied, d) }
func (f *fakeConsumer) Report() Report   { return f.report }

func TestTransferDriverGateOffDoesNothing(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(docV1))
	}))
	defer srv.Close()
	c := &fakeConsumer{}
	d := NewDriver(newTestSource(t, srv.URL, ""), func(context.Context) bool { return false }, c)
	d.Sync(context.Background(), nil)
	d.Sync(context.Background(), json.RawMessage(docV1))
	if calls.Load() != 0 || len(c.applied) != 0 || d.Applied() {
		t.Fatalf("gate off: calls=%d applied=%d", calls.Load(), len(c.applied))
	}
}

func TestTransferDriverAppliesAfterRestartWithSameETag(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "transfers.json")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") != "" {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		_, _ = w.Write([]byte(docV1))
	}))
	defer srv.Close()
	open := func(context.Context) bool { return true }

	first := &fakeConsumer{}
	NewDriver(newTestSource(t, srv.URL, cache), open, first).Sync(context.Background(), nil)
	if len(first.applied) != 1 {
		t.Fatalf("first process applied %d", len(first.applied))
	}

	// Restart: the cache seeds the etag, the gateway answers 304 (changed=false).
	second := &fakeConsumer{}
	d := NewDriver(newTestSource(t, srv.URL, cache), open, second)
	d.Sync(context.Background(), nil)
	d.Sync(context.Background(), nil)
	if len(second.applied) != 1 || second.applied[0].ETag != "v1" || !d.Applied() {
		t.Fatalf("after restart: applied=%+v", second.applied)
	}
}

func TestTransferDriverMergesReports(t *testing.T) {
	a := &fakeConsumer{report: Report{Jobs: []JobReport{{JobID: "a", Phase: PhaseDone}}}}
	b := &fakeConsumer{report: Report{
		Jobs:    []JobReport{{JobID: "b", Phase: PhaseTransferring, BytesDone: 5}},
		HFLists: []HFListResult{{RequestID: "r1", Commit: "c"}},
	}}
	d := NewDriver(newTestSource(t, "http://127.0.0.1:1", ""), func(context.Context) bool { return true }, a, b)
	raw, ok := d.Report()
	if !ok {
		t.Fatal("report empty")
	}
	var got Report
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Jobs) != 2 || got.Jobs[0].JobID != "a" || got.Jobs[1].BytesDone != 5 || len(got.HFLists) != 1 {
		t.Fatalf("merged = %s", raw)
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if _, ok := m["jobs"]; !ok {
		t.Fatalf("snake_case wire names missing: %s", raw)
	}

	empty := NewDriver(newTestSource(t, "http://127.0.0.1:1", ""), nil, &fakeConsumer{})
	if _, ok := empty.Report(); ok {
		t.Fatal("empty report must be false")
	}
}

func TestTransferDriverNeverAppliesBeforeADocumentIsHeld(t *testing.T) {
	var up atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !up.Load() {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(docV1))
	}))
	defer srv.Close()
	c := &fakeConsumer{}
	src := newTestSource(t, srv.URL, "")
	d := NewDriver(src, func(context.Context) bool { return true }, c)

	d.Sync(context.Background(), nil)
	d.Sync(context.Background(), json.RawMessage(`{"etag":`)) // malformed push
	if len(c.applied) != 0 || d.Applied() || src.Held() {
		t.Fatalf("applied %d before any document was held", len(c.applied))
	}
	up.Store(true)
	d.Sync(context.Background(), nil)
	d.Sync(context.Background(), nil)
	if len(c.applied) != 1 || c.applied[0].ETag != "v1" || !d.Applied() {
		t.Fatalf("after 200: applied=%+v", c.applied)
	}
}

// TestReportFitsTheGatewayFrameLimit pins the report bound: sixteen scripted
// jobs whose 16 KiB logs escape six-fold would come to about 1.5 MiB, over the
// gateway's 1 MiB frame read limit. The marshalled report stays within it,
// every log keeping its tail, and a report that fits is left as it is.
func TestReportFitsTheGatewayFrameLimit(t *testing.T) {
	log := strings.Repeat("<\x01", 8<<10-2) + "end ✓"
	jobs := make([]JobReport, 16)
	for i := range jobs {
		jobs[i] = JobReport{JobID: fmt.Sprintf("job_%02d", i), Phase: PhaseScripting, ScriptLog: log}
	}
	full, _ := json.Marshal(Report{Jobs: jobs})
	if len(full) <= int(gwapi.MaxWSFrameBytes) {
		t.Fatalf("setup: the unbounded report is %d bytes, not over the limit", len(full))
	}
	d := NewDriver(newTestSource(t, "http://127.0.0.1:1", ""), nil, &fakeConsumer{report: Report{Jobs: jobs}})
	raw, ok := d.Report()
	if !ok || len(raw)+reportFrameEnvelopeBytes > int(gwapi.MaxWSFrameBytes) {
		t.Fatalf("report = %d bytes, ok %v", len(raw), ok)
	}
	frame, _ := json.Marshal(struct {
		Type string          `json:"type"`
		Data json.RawMessage `json:"data"`
	}{"transfer_report", raw})
	if len(frame) > int(gwapi.MaxWSFrameBytes) {
		t.Fatalf("frame = %d bytes", len(frame))
	}
	var got Report
	if err := json.Unmarshal(raw, &got); err != nil || len(got.Jobs) != 16 {
		t.Fatalf("decoded = %d jobs, %v", len(got.Jobs), err)
	}
	for _, j := range got.Jobs {
		if j.ScriptLog == "" || !strings.HasSuffix(log, j.ScriptLog) || !strings.HasSuffix(j.ScriptLog, "end ✓") || !utf8.ValidString(j.ScriptLog) {
			t.Fatalf("%s log = %d bytes", j.JobID, len(j.ScriptLog))
		}
	}

	small := []JobReport{{JobID: "a", Phase: PhaseScripting, ScriptLog: log}}
	raw, _ = NewDriver(newTestSource(t, "http://127.0.0.1:1", ""), nil, &fakeConsumer{report: Report{Jobs: small}}).Report()
	if err := json.Unmarshal(raw, &got); err != nil || got.Jobs[0].ScriptLog != log {
		t.Fatalf("a report that fits must keep its log whole: %v", err)
	}
}

// TestReportMergesMirror pins the mirror part of the merged report: the
// consumers' mirror lists are concatenated, a report that carries only mirror
// state is not empty, and a mirror report with nothing in it is.
func TestReportMergesMirror(t *testing.T) {
	a := &fakeConsumer{report: Report{Mirror: &MirrorReport{
		Prefill: []MirrorPrefillResult{{RunID: "r1", State: "running"}},
	}}}
	b := &fakeConsumer{report: Report{
		Jobs: []JobReport{{JobID: "j", Phase: PhaseDone}},
		Mirror: &MirrorReport{
			Fills:        []MirrorFillResult{{RunID: "r1", Source: "pypi", State: "done", Done: 1}},
			CacheDeletes: []MirrorCacheDeleteResult{{ID: "d1", State: "done"}},
		},
	}}
	c := &fakeConsumer{}
	open := func(context.Context) bool { return true }
	raw, ok := NewDriver(newTestSource(t, "http://127.0.0.1:1", ""), open, a, b, c).Report()
	if !ok {
		t.Fatal("report empty")
	}
	var got Report
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Jobs) != 1 || got.Mirror == nil || len(got.Mirror.Prefill) != 1 || len(got.Mirror.Fills) != 1 || len(got.Mirror.CacheDeletes) != 1 {
		t.Fatalf("merged = %s", raw)
	}

	// Mirror state alone is a report; its absent lists travel as [].
	raw, ok = NewDriver(newTestSource(t, "http://127.0.0.1:1", ""), open, a).Report()
	if !ok {
		t.Fatal("a mirror-only report must not be empty")
	}
	if !strings.Contains(string(raw), `"fills":[]`) || !strings.Contains(string(raw), `"cache_deletes":[]`) || strings.Contains(string(raw), "null") {
		t.Fatalf("mirror-only report = %s", raw)
	}

	// Nothing in any list: no report.
	empty := &fakeConsumer{report: Report{Mirror: &MirrorReport{}}}
	if _, ok := NewDriver(newTestSource(t, "http://127.0.0.1:1", ""), open, empty, c).Report(); ok {
		t.Fatal("an empty mirror report must count as empty")
	}

	// A report whose script logs are cut to fit the frame keeps its mirror part.
	jobs := make([]JobReport, 16)
	for i := range jobs {
		jobs[i] = JobReport{JobID: fmt.Sprintf("job_%02d", i), Phase: PhaseScripting, ScriptLog: strings.Repeat("<", 16<<10)}
	}
	big := &fakeConsumer{report: Report{Jobs: jobs, Mirror: a.report.Mirror}}
	raw, ok = NewDriver(newTestSource(t, "http://127.0.0.1:1", ""), open, big).Report()
	var cut Report
	if err := json.Unmarshal(raw, &cut); !ok || err != nil || len(raw) > maxReportBytes || cut.Mirror == nil || len(cut.Mirror.Prefill) != 1 {
		t.Fatalf("cut report = %d bytes, ok %v, err %v, mirror %+v", len(raw), ok, err, cut.Mirror)
	}
}

func TestReportMergesCacheLists(t *testing.T) {
	a := &fakeConsumer{report: Report{Mirror: &MirrorReport{CacheLists: []MirrorCacheListResult{{ID: "l1", State: "done", Entries: []MirrorCacheEntry{{Key: "k", Size: 1, Kind: "artifact", Origin: "prefill"}}, Matched: 1}}}}}
	b := &fakeConsumer{report: Report{Mirror: &MirrorReport{CacheLists: []MirrorCacheListResult{{ID: "l2", State: "failed", Code: "mirror.config_invalid"}}}}}
	open := func(context.Context) bool { return true }
	raw, ok := NewDriver(newTestSource(t, "http://127.0.0.1:1", ""), open, a, b).Report()
	if !ok {
		t.Fatal("a cache-list-only report must not be empty")
	}
	var got Report
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Mirror.CacheLists) != 2 || got.Mirror.CacheLists[1].Code != "mirror.config_invalid" || got.Mirror.CacheLists[0].Entries[0].Origin != "prefill" {
		t.Fatalf("merged = %s", raw)
	}
	for _, want := range []string{`"cache_lists":[`, `"prefill":[]`, `"entries":[]`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("report lacks %s: %s", want, raw)
		}
	}
}
