// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package transfer

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

const docV1 = `{"etag":"v1","storage":{"uploads":[{"job_id":"j1","secret_sha256":"ab","package":{"id":"p1","kind":"model","category":"chat","name":"n","version":"1","archive_format":"","files":[{"rel_path":"a.gguf","size":3}]}}],"hf_lists":[],"hf_imports":[],"deletes":[]}}`

func newTestSource(t *testing.T, url, cache string) *GatewaySource {
	t.Helper()
	return NewGatewaySource(url, "tok", nil, cache, nil)
}

func TestTransferSourceConditionalGet(t *testing.T) {
	var gotINM atomic.Value
	var gotPath, gotAuth atomic.Value
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		gotINM.Store(r.Header.Get("If-None-Match"))
		gotPath.Store(r.URL.Path)
		gotAuth.Store(r.Header.Get("Authorization"))
		if n == 1 {
			_, _ = w.Write([]byte(docV1))
			return
		}
		w.WriteHeader(http.StatusNotModified)
	}))
	defer srv.Close()
	s := newTestSource(t, srv.URL, "")

	doc, changed, err := s.Load(context.Background())
	if err != nil || !changed || doc.ETag != "v1" || doc.Storage == nil || len(doc.Storage.Uploads) != 1 {
		t.Fatalf("first load = %+v changed=%v err=%v", doc, changed, err)
	}
	if gotPath.Load() != "/api/agent/v1/transfers" || gotAuth.Load() != "Bearer tok" {
		t.Fatalf("path/auth = %v / %v", gotPath.Load(), gotAuth.Load())
	}
	doc, changed, err = s.Load(context.Background())
	if err != nil || changed || doc.ETag != "v1" {
		t.Fatalf("second load = %+v changed=%v err=%v", doc, changed, err)
	}
	if inm, _ := gotINM.Load().(string); inm != "v1" && inm != `"v1"` {
		t.Fatalf("If-None-Match = %q, want the body etag", inm)
	}
}

func TestTransferSourceNon200KeepsLastKnownGood(t *testing.T) {
	var mode atomic.Value
	mode.Store("ok")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case "ok":
			_, _ = w.Write([]byte(docV1))
		case "404":
			http.NotFound(w, r)
		case "500":
			http.Error(w, "boom", http.StatusInternalServerError)
		case "garbage":
			_, _ = w.Write([]byte("{not json"))
		}
	}))
	s := newTestSource(t, srv.URL, "")
	if _, _, err := s.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"404", "404", "500", "garbage"} {
		mode.Store(m)
		doc, changed, err := s.Load(context.Background())
		if err != nil || changed || doc.ETag != "v1" {
			t.Fatalf("mode %s: doc=%+v changed=%v err=%v", m, doc, changed, err)
		}
	}
	srv.Close() // transport error
	doc, changed, err := s.Load(context.Background())
	if err != nil || changed || doc.ETag != "v1" {
		t.Fatalf("transport error: doc=%+v changed=%v err=%v", doc, changed, err)
	}
}

func TestTransferSourceCacheLoadedBeforeContact(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "sub", "transfers.json")
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(docV1))
	}))
	s := newTestSource(t, srv.URL, cache)
	if _, _, err := s.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(cache); err != nil || fi.Mode().Perm() != 0o600 && !isWindows() {
		t.Fatalf("cache stat = %v, %v", fi, err)
	}
	srv.Close()
	calls.Store(0)

	// A new source over a dead gateway returns the cached document at once.
	s2 := newTestSource(t, srv.URL, cache)
	if calls.Load() != 0 {
		t.Fatal("construction contacted the gateway")
	}
	doc, changed, err := s2.Load(context.Background())
	if err != nil || changed || doc.ETag != "v1" || doc.Storage == nil || len(doc.Storage.Uploads) != 1 {
		t.Fatalf("cached load = %+v changed=%v err=%v", doc, changed, err)
	}
}

func TestTransferSourceApplyPushedMalformedKeepsDoc(t *testing.T) {
	s := newTestSource(t, "http://127.0.0.1:1", "")
	if _, changed, err := s.ApplyPushed([]byte(docV1)); err != nil || !changed {
		t.Fatalf("push v1: changed=%v err=%v", changed, err)
	}
	doc, changed, err := s.ApplyPushed([]byte(`{"etag":`))
	if err == nil || changed || doc.ETag != "v1" {
		t.Fatalf("malformed push: doc=%+v changed=%v err=%v", doc, changed, err)
	}
	if _, changed, err := s.ApplyPushed([]byte(docV1)); err != nil || changed {
		t.Fatalf("same etag: changed=%v err=%v", changed, err)
	}
}

func TestTransferSourceUnknownFieldsTolerated(t *testing.T) {
	s := newTestSource(t, "http://127.0.0.1:1", "")
	raw := `{"etag":"v2","future":{"x":1},"storage":{"uploads":[],"hf_lists":[],"hf_imports":[],"deletes":[],"grants":[{"a":1}]},"target":{"copies":[]}}`
	doc, changed, err := s.ApplyPushed([]byte(raw))
	if err != nil || !changed || doc.ETag != "v2" || doc.Storage == nil || doc.Target == nil {
		t.Fatalf("doc=%+v changed=%v err=%v", doc, changed, err)
	}
}

func isWindows() bool { return os.PathSeparator == '\\' }
