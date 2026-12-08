// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package transfer

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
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
