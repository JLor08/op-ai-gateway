// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package transfer

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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
		case "503": // the gateway holds a document it cannot derive yet
			w.Header().Set("Retry-After", "1")
			http.Error(w, "held", http.StatusServiceUnavailable)
		case "garbage":
			_, _ = w.Write([]byte("{not json"))
		}
	}))
	s := newTestSource(t, srv.URL, "")
	if _, _, err := s.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"404", "404", "500", "503", "garbage"} {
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

const copyDoc = `{"etag":"c1","target":{"copies":[{"job_id":"j1","package":{"id":"p1","kind":"binary","category":"","name":"llama","version":"1","archive_format":"tar.gz","files":[{"rel_path":"a.tgz","size":3,"sha256":"ab"}]},"source":{"host":"10.0.0.2","port":8700,"tls":true,"server_name":"s.example"},"secret":"TOPSECRET-VALUE","expires_at":"2026-12-08T10:00:00Z"}],"deletes":[]}}`

// TestDocumentInstalledDeleteJSONShape pins the target section's delete
// entries (gateway contract) and that a target section without them
// normalises to an empty list.
func TestDocumentInstalledDeleteJSONShape(t *testing.T) {
	raw := `{"etag":"d1","target":{"copies":[],"deletes":[{"job_id":"del-1","install_job_id":"job-1"}]}}`
	doc, err := parseDocument([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if d := doc.Target.Deletes; len(d) != 1 || d[0].JobID != "del-1" || d[0].InstallJobID != "job-1" {
		t.Fatalf("deletes = %+v", d)
	}
	out, err := marshalDocument(doc)
	if err != nil || string(out) != raw {
		t.Fatalf("round trip = %s (%v)", out, err)
	}
	doc, err = parseDocument([]byte(`{"etag":"d2","target":{"copies":[]}}`))
	if err != nil || doc.Target.Deletes == nil {
		t.Fatalf("missing deletes must normalise to [] (%v)", err)
	}
}

func TestDocumentCopyJSONShape(t *testing.T) {
	doc, err := parseDocument([]byte(copyDoc))
	if err != nil {
		t.Fatal(err)
	}
	c := doc.Target.Copies[0]
	if c.JobID != "j1" || c.Source.Host != "10.0.0.2" || c.Source.Port != 8700 || !c.Source.TLS || c.Source.ServerName != "s.example" ||
		c.Secret != "TOPSECRET-VALUE" || c.Package.Files[0].SHA256 != "ab" || c.ExpiresAt.IsZero() {
		t.Fatalf("copy = %+v", c)
	}
	raw, err := marshalDocument(doc)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != copyDoc {
		t.Errorf("round trip differs:\n got %s\nwant %s", raw, copyDoc)
	}
	grant := `{"etag":"g1","storage":{"uploads":[],"hf_lists":[],"hf_imports":[],"deletes":[],"grants":[{"job_id":"j1","package_id":"p1","files":[{"rel_path":"a","size":1}],"requester_addrs":["10.0.0.3"],"secret_sha256":"ff","expires_at":"2026-12-08T10:00:00Z"}]}}`
	gdoc, err := parseDocument([]byte(grant))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = marshalDocument(gdoc)
	if string(raw) != grant {
		t.Errorf("grant round trip differs:\n got %s\nwant %s", raw, grant)
	}
}

func testKey(b byte) []byte {
	k := make([]byte, 32)
	for i := range k {
		k[i] = b
	}
	return k
}

func serveDoc(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == "c1" {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestTransferCacheSealsCopySecret(t *testing.T) {
	srv := serveDoc(t, copyDoc)
	cache := filepath.Join(t.TempDir(), "transfers.json")
	s := NewGatewaySource(srv.URL, "tok", nil, cache, testKey(1))
	doc, _, err := s.Load(context.Background())
	if err != nil || doc.Target.Copies[0].Secret != "TOPSECRET-VALUE" {
		t.Fatalf("Load = %+v, %v", doc, err)
	}
	raw, err := os.ReadFile(cache)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "TOPSECRET-VALUE") || !strings.Contains(string(raw), `"secret":"sealed:v1:`) {
		t.Fatalf("cache must hold only the sealed secret: %s", raw)
	}
	again := NewGatewaySource(srv.URL, "tok", nil, cache, testKey(1))
	if !again.Held() {
		t.Fatal("cache not loaded")
	}
	got, _, _ := again.Load(context.Background())
	if got.Target.Copies[0].Secret != "TOPSECRET-VALUE" || got.ETag != "c1" {
		t.Fatalf("reloaded = %+v", got)
	}
}

func TestTransferCacheWrongKeyDropsSecretAndClearsETag(t *testing.T) {
	srv := serveDoc(t, copyDoc)
	cache := filepath.Join(t.TempDir(), "transfers.json")
	for name, key := range map[string][]byte{"other key": testKey(2), "no key": nil} {
		NewGatewaySource(srv.URL, "tok", nil, cache, testKey(1)).persistForTest(t)
		s := NewGatewaySource(srv.URL, "tok", nil, cache, key)
		if !s.Held() || s.etag != "" {
			t.Fatalf("%s: held=%v etag=%q, want held with a cleared etag", name, s.Held(), s.etag)
		}
		if got := s.cached.Target.Copies[0]; got.Secret != "" || got.JobID != "j1" {
			t.Fatalf("%s: copy = %+v, want the job kept with an empty secret", name, got)
		}
		// The first fetch is unconditional and counts as changed.
		doc, changed, _ := s.Load(context.Background())
		if !changed || doc.Target.Copies[0].Secret != "TOPSECRET-VALUE" {
			t.Fatalf("%s: Load changed=%v doc=%+v", name, changed, doc)
		}
	}
}

func (s *GatewaySource) persistForTest(t *testing.T) {
	t.Helper()
	doc, err := parseDocument([]byte(copyDoc))
	if err != nil {
		t.Fatal(err)
	}
	s.persist(doc)
}

func TestTransferCachePlaintextWithoutKey(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "transfers.json")
	newTestSource(t, "http://127.0.0.1:1", cache).persistForTest(t)
	raw, _ := os.ReadFile(cache)
	if !strings.Contains(string(raw), "TOPSECRET-VALUE") {
		t.Fatalf("no key: cache stays plaintext (0600): %s", raw)
	}
	if st, err := os.Stat(cache); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, %v", st, err)
	}
}
