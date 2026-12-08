// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const uploadTestSecret = "s3cr3t-upload-session"

// fakeListener is a TLS storage listener (httptest's certificate: example.com
// and 127.0.0.1) whose chunk handler a test sets.
type fakeListener struct {
	srv   *httptest.Server
	put   func(w http.ResponseWriter, r *http.Request)
	hits  atomic.Int32
	query atomic.Value // last raw query of a PUT
}

func newFakeListener(t *testing.T) *fakeListener {
	t.Helper()
	l := &fakeListener{}
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /v1/uploads/{job}/files/{index}", func(w http.ResponseWriter, r *http.Request) {
		l.hits.Add(1)
		l.query.Store(r.URL.RawQuery)
		if r.Header.Get("Authorization") != "Bearer "+uploadTestSecret {
			listenerJSON(w, http.StatusUnauthorized, `{"code":"upload.unauthorized"}`)
			return
		}
		l.put(w, r)
	})
	mux.HandleFunc("GET /v1/uploads/{job}", func(w http.ResponseWriter, r *http.Request) {
		l.hits.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+uploadTestSecret {
			listenerJSON(w, http.StatusUnauthorized, `{"code":"upload.unauthorized"}`)
			return
		}
		listenerJSON(w, http.StatusOK, `{"files":[{"rel_path":"a.gguf","received_bytes":4,"complete":false}],"state":"receiving"}`)
	})
	l.srv = httptest.NewTLSServer(mux)
	t.Cleanup(l.srv.Close)
	return l
}

func listenerJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func (l *fakeListener) port(t *testing.T) int {
	t.Helper()
	u, _ := url.Parse(l.srv.URL)
	_, p, _ := net.SplitHostPort(u.Host)
	n, _ := strconv.Atoi(p)
	return n
}

func (l *fakeListener) caPEM() string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: l.srv.Certificate().Raw}))
}

type uploadRelayEnv struct {
	storageEndpointEnv
	listener *fakeListener
	base     string // .../uploads/sjb_up
}

// newUploadRelayEnv sets the storage server up behind the fake listener: a
// loopback LAN address, TLS capabilities with the listener's port, a
// certificate row for serverName, a running upload job sjb_up, and the
// listener's certificate as the gateway's CA bundle.
func newUploadRelayEnv(t *testing.T, serverName string) uploadRelayEnv {
	t.Helper()
	env := uploadRelayEnv{storageEndpointEnv: newStorageEndpointEnv(t), listener: newFakeListener(t)}
	ctx := context.Background()
	now := time.Now().UTC()
	routes := env.srv.Routes
	srv, err := routes.AIServerByID(ctx, env.storageServer)
	if err != nil {
		t.Fatal(err)
	}
	srv.LANAddress, srv.LANSource = "127.0.0.1", routing.LANSourceManual
	if err := routes.UpdateAIServer(ctx, srv); err != nil {
		t.Fatal(err)
	}
	env.setCaps(t, env.listener.port(t), true)
	if err := routes.UpsertCertificate(ctx, routing.Certificate{
		Domain: serverName, ServerID: env.storageServer, FullchainPEM: "chain", KeySealed: "key",
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour), IssuedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	snap := `{"id":"spk_up","kind":"model","category":"chat","name":"q","files":[{"rel_path":"a.gguf","size":16777216}]}`
	if err := routes.CreateStorageJob(ctx, routing.StorageJob{
		ID: "sjb_up", Kind: routing.StorageJobUpload, State: routing.StorageJobRunning, SourceServerID: env.storageServer,
		PackageID: "spk_up", PackageSnapshot: snap, SecretSealed: "plain:" + uploadTestSecret, CreatedAt: now, StartedAt: &now,
	}); err != nil {
		t.Fatal(err)
	}
	ca := env.listener.caPEM()
	env.srv.storageListener = newStorageListenerClient(func(context.Context) (string, error) { return ca, nil })
	env.base = "/api/portal/storage-servers/" + env.storageServer + "/uploads/sjb_up"
	return env
}

func (e uploadRelayEnv) setCaps(t *testing.T, port int, tls bool) {
	t.Helper()
	caps, _ := json.Marshal(portal.StorageCaps{ModelsDir: true, ListenPort: port, Listening: true, TLS: tls})
	s := string(caps)
	if err := e.srv.Routes.UpsertTransferCapabilities(context.Background(), e.storageServer, &s, nil, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
}

// putChunk sends a chunk PUT with the given body and Content-Length.
func (e uploadRelayEnv) putChunk(t *testing.T, cookie *http.Cookie, query string, body io.Reader, n int64) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, e.base+"/files/0?"+query, body)
	req.ContentLength = n
	req.AddCookie(cookie)
	req.Header.Set(csrfHeaderName, "1")
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	return rec
}

type chunkCountingReader struct {
	r io.Reader
	n atomic.Int64
}

func (c *chunkCountingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

func TestUploadChunkStreamsWithoutBuffering(t *testing.T) {
	env := newUploadRelayEnv(t, "example.com")
	const mib = 1 << 20
	firstMiB := make(chan struct{})
	var listenerSaw int64
	env.listener.put = func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength != portal.StorageUploadChunkBytes {
			listenerJSON(w, http.StatusBadRequest, `{"code":"upload.invalid_request"}`)
			return
		}
		buf := make([]byte, 64<<10)
		var got int64
		signalled := false
		for {
			n, err := r.Body.Read(buf)
			got += int64(n)
			if !signalled && got >= mib {
				signalled = true
				close(firstMiB)
			}
			if err != nil {
				break
			}
		}
		listenerSaw = got
		listenerJSON(w, http.StatusOK, `{"received_bytes":`+strconv.FormatInt(got, 10)+`,"complete":true}`)
	}

	pr, pw := io.Pipe()
	body := &chunkCountingReader{r: pr}
	var countAtFirstMiB int64
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		chunk := bytes.Repeat([]byte{'x'}, mib)
		if _, err := pw.Write(chunk); err != nil {
			return
		}
		// The rest is only written once the listener holds the first MiB: a
		// relay that buffered the whole body first would never get there.
		select {
		case <-firstMiB:
		case <-time.After(10 * time.Second):
			pw.CloseWithError(io.ErrUnexpectedEOF)
			return
		}
		countAtFirstMiB = body.n.Load()
		for i := 1; i < 8; i++ {
			if _, err := pw.Write(chunk); err != nil {
				return
			}
		}
		pw.Close()
	}()
	rec := env.putChunk(t, env.owner, "offset=16", body, portal.StorageUploadChunkBytes)
	wg.Wait()
	if rec.Code != http.StatusOK {
		t.Fatalf("chunk = %d %s", rec.Code, rec.Body.String())
	}
	if countAtFirstMiB == 0 || countAtFirstMiB >= portal.StorageUploadChunkBytes {
		t.Fatalf("the relay had read %d bytes when the listener held the first MiB; want streaming", countAtFirstMiB)
	}
	if listenerSaw != portal.StorageUploadChunkBytes || env.listener.query.Load() != "offset=16" {
		t.Fatalf("listener saw %d bytes, query %v", listenerSaw, env.listener.query.Load())
	}
	var res struct {
		ReceivedBytes int64 `json:"received_bytes"`
		Complete      bool  `json:"complete"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil || res.ReceivedBytes != portal.StorageUploadChunkBytes || !res.Complete {
		t.Fatalf("relayed answer = %s (%v)", rec.Body.String(), err)
	}
}

func TestUploadChunkTooLarge(t *testing.T) {
	env := newUploadRelayEnv(t, "example.com")
	env.listener.put = func(w http.ResponseWriter, _ *http.Request) { listenerJSON(w, http.StatusOK, `{}`) }
	n := int64(portal.StorageUploadChunkBytes + 1)
	rec := env.putChunk(t, env.owner, "offset=0", io.LimitReader(zeroReader{}, n), n)
	if rec.Code != http.StatusRequestEntityTooLarge || errorCode(t, rec) != "upload.chunk_too_large" {
		t.Fatalf("oversized chunk = %d %s", rec.Code, rec.Body.String())
	}
	rec = env.putChunk(t, env.owner, "offset=0", strings.NewReader("abc"), -1)
	if rec.Code != http.StatusLengthRequired || errorCode(t, rec) != "storage.length_required" {
		t.Fatalf("chunk without length = %d %s", rec.Code, rec.Body.String())
	}
	for _, q := range []string{"", "offset=-1", "offset=x", "offset=1&offset=2"} {
		if rec = env.putChunk(t, env.owner, q, strings.NewReader("abc"), 3); rec.Code != http.StatusBadRequest || errorCode(t, rec) != "upload.invalid_request" {
			t.Fatalf("query %q = %d %s", q, rec.Code, rec.Body.String())
		}
	}
	if env.listener.hits.Load() != 0 {
		t.Fatalf("refused chunks reached the listener %d times", env.listener.hits.Load())
	}
	// A viewer and a stranger never reach the listener either.
	if rec = env.putChunk(t, env.viewer, "offset=0", strings.NewReader("abc"), 3); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer chunk = %d %s", rec.Code, rec.Body.String())
	}
	if rec = env.putChunk(t, env.other, "offset=0", strings.NewReader("abc"), 3); rec.Code != http.StatusNotFound {
		t.Fatalf("stranger chunk = %d %s", rec.Code, rec.Body.String())
	}
	if env.listener.hits.Load() != 0 {
		t.Fatalf("unauthorized chunks reached the listener %d times", env.listener.hits.Load())
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestUploadPendingMapsToRetry(t *testing.T) {
	env := newUploadRelayEnv(t, "example.com")
	env.listener.put = func(w http.ResponseWriter, _ *http.Request) {
		listenerJSON(w, http.StatusNotFound, `{"code":"upload.session_unknown"}`)
	}
	rec := env.putChunk(t, env.owner, "offset=0", strings.NewReader("abc"), 3)
	if rec.Code != http.StatusConflict || errorCode(t, rec) != "storage.upload_pending" || rec.Header().Get("Retry-After") != "1" {
		t.Fatalf("pending = %d %s (Retry-After %q)", rec.Code, rec.Body.String(), rec.Header().Get("Retry-After"))
	}
}

func TestUploadListenerAnswersRelayed(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		body       string
		wantStatus int
		wantCode   string
		wantExtra  string // a substring of the relayed body
	}{
		{"offset mismatch", 409, `{"code":"upload.offset_mismatch","received_bytes":4096}`, 409, "upload.offset_mismatch", `"received_bytes":4096`},
		{"session failed", 409, `{"code":"upload.session_failed","error_code":"upload.no_space"}`, 409, "upload.session_failed", `"error_code":"upload.no_space"`},
		{"hash mismatch", 409, `{"code":"upload.hash_mismatch"}`, 409, "upload.hash_mismatch", `"code":"upload.hash_mismatch"`},
		{"size exceeded", 409, `{"code":"upload.size_exceeded"}`, 409, "upload.size_exceeded", ""},
		{"too large", 413, `{"code":"upload.chunk_too_large"}`, 413, "upload.chunk_too_large", ""},
		{"invalid request", 400, `{"code":"upload.invalid_request"}`, 400, "upload.invalid_request", ""},
		{"no space", 507, `{"code":"upload.no_space"}`, 507, "upload.no_space", ""},
		{"io failed retries", 500, `{"code":"upload.io_failed"}`, 502, "upload.io_failed", ""},
		{"unauthorized", 401, `{"code":"upload.unauthorized"}`, 502, "upload.unauthorized", ""},
		{"garbage", 418, `teapot`, 502, "storage.agent_bad_response", ""},
		{"unexpected 200 body", 200, `not json`, 502, "storage.agent_bad_response", ""},
	}
	env := newUploadRelayEnv(t, "example.com") // one env: a login costs a password hash
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env.listener.put = func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				listenerJSON(w, tc.status, tc.body)
			}
			rec := env.putChunk(t, env.owner, "offset=0", strings.NewReader("abc"), 3)
			if rec.Code != tc.wantStatus || errorCode(t, rec) != tc.wantCode {
				t.Fatalf("relay = %d %s", rec.Code, rec.Body.String())
			}
			if tc.wantExtra != "" && !strings.Contains(rec.Body.String(), tc.wantExtra) {
				t.Fatalf("relayed body %s lacks %s", rec.Body.String(), tc.wantExtra)
			}
		})
	}
}

func TestUploadStatusRelayed(t *testing.T) {
	env := newUploadRelayEnv(t, "example.com")
	var status map[string]any
	doGroupReq(t, env.srv, env.owner, http.MethodGet, env.base, nil, http.StatusOK, &status)
	if status["state"] != "receiving" || len(status["files"].([]any)) != 1 {
		t.Fatalf("status = %v", status)
	}
	doGroupReq(t, env.srv, env.viewer, http.MethodGet, env.base, nil, http.StatusForbidden, nil)
	doGroupReq(t, env.srv, env.owner, http.MethodGet, "/api/portal/storage-servers/"+env.storageServer+"/uploads/sjb_nope", nil, http.StatusNotFound, nil)
	doGroupReq(t, env.srv, env.owner, http.MethodPost, env.base, nil, http.StatusMethodNotAllowed, nil)
}

func TestUploadServerNameVerified(t *testing.T) {
	env := newUploadRelayEnv(t, "wrong.example.test")
	env.listener.put = func(w http.ResponseWriter, _ *http.Request) {
		listenerJSON(w, http.StatusOK, `{"received_bytes":3,"complete":false}`)
	}
	rec := env.putChunk(t, env.owner, "offset=0", strings.NewReader("abc"), 3)
	if rec.Code != http.StatusBadGateway || errorCode(t, rec) != "storage.agent_unreachable" {
		t.Fatalf("wrong server name = %d %s", rec.Code, rec.Body.String())
	}
	if env.listener.hits.Load() != 0 {
		t.Fatal("a chunk reached a listener whose certificate does not match")
	}
}

func TestUploadUntrustedCertificateRefused(t *testing.T) {
	env := newUploadRelayEnv(t, "example.com")
	env.srv.storageListener = newStorageListenerClient(func(context.Context) (string, error) { return "", portal.ErrCertificateNotFound })
	env.listener.put = func(w http.ResponseWriter, _ *http.Request) {
		listenerJSON(w, http.StatusOK, `{"received_bytes":3,"complete":false}`)
	}
	rec := env.putChunk(t, env.owner, "offset=0", strings.NewReader("abc"), 3)
	if rec.Code != http.StatusBadGateway || errorCode(t, rec) != "storage.agent_unreachable" || env.listener.hits.Load() != 0 {
		t.Fatalf("untrusted certificate = %d %s", rec.Code, rec.Body.String())
	}
}

func TestUploadAgentUnreachable(t *testing.T) {
	env := newUploadRelayEnv(t, "example.com")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	env.setCaps(t, port, true)
	rec := env.putChunk(t, env.owner, "offset=0", strings.NewReader("abc"), 3)
	if rec.Code != http.StatusBadGateway || errorCode(t, rec) != "storage.agent_unreachable" {
		t.Fatalf("closed port = %d %s", rec.Code, rec.Body.String())
	}
}

func TestUploadCreateEndpointErrors(t *testing.T) {
	env := newUploadRelayEnv(t, "example.com")
	path := "/api/portal/storage-servers/" + env.storageServer + "/uploads"
	model := portal.CreateStorageUploadRequest{Kind: "model", Category: "chat", Name: "q", Files: []portal.UploadFileRequest{{RelPath: "a.gguf", Size: 1}}}
	rec := doGroupReqRecorder(t, env.srv, env.viewer, http.MethodPost, path, model)
	if rec.Code != http.StatusForbidden || errorCode(t, rec) != "storage.manage_forbidden" {
		t.Fatalf("viewer create = %d %s", rec.Code, rec.Body.String())
	}
	withVersion := model
	withVersion.Version = "v1"
	rec = doGroupReqRecorder(t, env.srv, env.owner, http.MethodPost, path, withVersion)
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "storage.version_not_allowed" {
		t.Fatalf("model with version = %d %s", rec.Code, rec.Body.String())
	}
	bad := model
	bad.Files = []portal.UploadFileRequest{{RelPath: "../a", Size: 1}}
	rec = doGroupReqRecorder(t, env.srv, env.owner, http.MethodPost, path, bad)
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "storage.upload_invalid" || strings.Contains(rec.Body.String(), "storage.upload_invalid:") {
		t.Fatalf("invalid upload = %d %s", rec.Code, rec.Body.String())
	}
	// The agent declared no storage_role in this test server: not effective.
	rec = doGroupReqRecorder(t, env.srv, env.owner, http.MethodPost, path, model)
	if rec.Code != http.StatusConflict || errorCode(t, rec) != "storage.dir_not_configured" {
		t.Fatalf("not effective = %d %s", rec.Code, rec.Body.String())
	}
	if rec = doGroupReqRecorder(t, env.srv, env.owner, http.MethodGet, path, nil); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET uploads = %d", rec.Code)
	}
}
