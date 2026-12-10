// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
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
	// statusDelay holds back the status answer (nanoseconds).
	statusDelay atomic.Int64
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
		time.Sleep(time.Duration(l.statusDelay.Load()))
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
	if err := e.srv.Routes.UpsertTransferCapabilities(context.Background(), e.storageServer, &s, nil, nil, nil, time.Now().UTC()); err != nil {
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
		// The agent is semi-trusted: a code the gateway does not know is not
		// relayed to the browser, whatever its status.
		{"unknown code", 409, `{"code":"upload.<b>surprise</b>"}`, 502, "storage.agent_bad_response", ""},
		{"unknown code on 500", 500, `{"code":"agent.internal"}`, 502, "storage.agent_bad_response", ""},
		{"oversized code", 400, `{"code":"upload.invalid_request` + strings.Repeat("x", 4096) + `"}`, 502, "storage.agent_bad_response", ""},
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

// A session failure's job error code is relayed only when it looks like a
// code (short, lowercase, dotted); anything else is dropped from the body.
func TestUploadListenerErrorCodeSanitized(t *testing.T) {
	env := newUploadRelayEnv(t, "example.com")
	for _, bad := range []string{"upload no space", strings.Repeat("a", 200), "Upload.NoSpace", "<script>"} {
		raw, _ := json.Marshal(map[string]string{"code": "upload.session_failed", "error_code": bad})
		env.listener.put = func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			listenerJSON(w, http.StatusConflict, string(raw))
		}
		rec := env.putChunk(t, env.owner, "offset=0", strings.NewReader("abc"), 3)
		if rec.Code != http.StatusConflict || errorCode(t, rec) != "upload.session_failed" {
			t.Fatalf("%q: relay = %d %s", bad, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "error_code") {
			t.Fatalf("%q: relayed body keeps the error code: %s", bad, rec.Body.String())
		}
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

// notingPortal records the upload chunks the relay notes.
type notingPortal struct {
	portal.API
	mu    sync.Mutex
	noted []string
}

func (n *notingPortal) NoteUploadChunk(jobID string, at time.Time) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.noted = append(n.noted, jobID)
	n.API.NoteUploadChunk(jobID, at)
}

func (n *notingPortal) notes() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.noted...)
}

func TestUploadChunkNotesIdleTimerOnlyOnSuccess(t *testing.T) {
	env := newUploadRelayEnv(t, "example.com")
	np := &notingPortal{API: env.srv.Portal}
	env.srv.Portal = np
	env.listener.put = func(w http.ResponseWriter, _ *http.Request) {
		listenerJSON(w, http.StatusConflict, `{"code":"upload.offset_mismatch","received_bytes":0}`)
	}
	if rec := env.putChunk(t, env.owner, "offset=3", strings.NewReader("abc"), 3); rec.Code != http.StatusConflict {
		t.Fatalf("mismatch = %d %s", rec.Code, rec.Body.String())
	}
	if got := np.notes(); len(got) != 0 {
		t.Fatalf("a refused chunk fed the idle timer: %v", got)
	}
	env.listener.put = func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		listenerJSON(w, http.StatusOK, `{"received_bytes":3,"complete":false}`)
	}
	if rec := env.putChunk(t, env.owner, "offset=0", strings.NewReader("abc"), 3); rec.Code != http.StatusOK {
		t.Fatalf("chunk = %d %s", rec.Code, rec.Body.String())
	}
	if got := np.notes(); len(got) != 1 || got[0] != "sjb_up" {
		t.Fatalf("noted chunks = %v", got)
	}
}

func TestUploadChunkPlaintextLoopback(t *testing.T) {
	env := newUploadRelayEnv(t, "example.com")
	var auth atomic.Value
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth.Store(r.Header.Get("Authorization"))
		_, _ = io.Copy(io.Discard, r.Body)
		listenerJSON(w, http.StatusOK, `{"received_bytes":3,"complete":true}`)
	}))
	t.Cleanup(plain.Close)
	_, p, _ := net.SplitHostPort(strings.TrimPrefix(plain.URL, "http://"))
	port, _ := strconv.Atoi(p)
	env.setCaps(t, port, false) // plaintext: allowed only because the dial host is loopback
	rec := env.putChunk(t, env.owner, "offset=0", strings.NewReader("abc"), 3)
	if rec.Code != http.StatusOK || auth.Load() != "Bearer "+uploadTestSecret {
		t.Fatalf("plaintext relay = %d %s (auth %v)", rec.Code, rec.Body.String(), auth.Load())
	}
}

func TestStorageListenerTransportCacheIsBoundedLRU(t *testing.T) {
	c := newStorageListenerClient(func(context.Context) (string, error) { return "", nil })
	ctx := context.Background()
	target := func(i int) portal.StorageListenerTarget {
		return portal.StorageListenerTarget{TLS: true, ServerName: "s" + strconv.Itoa(i) + ".example.test"}
	}
	first, err := c.transport(ctx, target(0))
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i < storageListenerMaxTransports; i++ {
		if _, err := c.transport(ctx, target(i)); err != nil {
			t.Fatal(err)
		}
	}
	// A hit on the oldest makes it the most recently used ...
	if again, _ := c.transport(ctx, target(0)); again != first {
		t.Fatal("a cached transport was rebuilt")
	}
	// ... so the next new key evicts target(1) instead.
	if _, err := c.transport(ctx, target(storageListenerMaxTransports)); err != nil {
		t.Fatal(err)
	}
	if len(c.transports) != storageListenerMaxTransports || len(c.order) != storageListenerMaxTransports {
		t.Fatalf("cache holds %d transports, %d keys; want %d", len(c.transports), len(c.order), storageListenerMaxTransports)
	}
	if again, _ := c.transport(ctx, target(0)); again != first {
		t.Fatal("the recently used transport was evicted")
	}
	if _, ok := c.transports[storageTransportKey{serverName: target(1).ServerName, bundle: sha256.Sum256(nil)}]; ok {
		t.Fatal("the least recently used transport survived")
	}
	// Another CA bundle is another transport for the same name.
	c.caBundle = func(context.Context) (string, error) { return "other bundle", nil }
	if other, _ := c.transport(ctx, target(0)); other == first {
		t.Fatal("a rotated CA bundle reused the old transport")
	}
}

// realServerEnv serves the gateway through a real http.Server with short
// whole-request timeouts, standing in for the main server's 30 s ones.
func realServerEnv(t *testing.T, env uploadRelayEnv, timeout time.Duration) *httptest.Server {
	t.Helper()
	ts := httptest.NewUnstartedServer(env.srv)
	ts.Config.ReadTimeout, ts.Config.WriteTimeout = timeout, timeout
	ts.Start()
	t.Cleanup(ts.Close)
	return ts
}

func realRequest(t *testing.T, ts *httptest.Server, env uploadRelayEnv, method, path string, body io.Reader, n int64) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequest(method, ts.URL+path, body)
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = n
	req.AddCookie(env.owner)
	req.Header.Set(csrfHeaderName, "1")
	return ts.Client().Do(req)
}

// trickle writes n bytes in pieces with a pause between them, then closes.
func trickle(pw *io.PipeWriter, pieces int, piece int, pause time.Duration) {
	buf := bytes.Repeat([]byte{'x'}, piece)
	for i := 0; i < pieces; i++ {
		if _, err := pw.Write(buf); err != nil {
			return
		}
		time.Sleep(pause)
	}
	pw.Close()
}

func TestUploadChunkOutlivesServerTimeouts(t *testing.T) {
	env := newUploadRelayEnv(t, "example.com")
	defer func(d time.Duration) { storageRelayBodyIdle = d }(storageRelayBodyIdle)
	storageRelayBodyIdle = 400 * time.Millisecond
	ts := realServerEnv(t, env, 300*time.Millisecond)
	env.listener.put = func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		time.Sleep(400 * time.Millisecond) // the listener answers after the write timeout too
		listenerJSON(w, http.StatusOK, `{"received_bytes":`+strconv.FormatInt(n, 10)+`,"complete":false}`)
	}

	t.Run("a slow chunk whose bytes keep flowing succeeds", func(t *testing.T) {
		pr, pw := io.Pipe()
		go trickle(pw, 10, 1024, 100*time.Millisecond) // about 1 s in total, never idle for 400 ms
		resp, err := realRequest(t, ts, env, http.MethodPut, env.base+"/files/0?offset=0", pr, 10*1024)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"received_bytes":10240`) {
			t.Fatalf("slow chunk = %d %s", resp.StatusCode, raw)
		}
	})

	t.Run("a stalled chunk fails cleanly", func(t *testing.T) {
		pr, pw := io.Pipe()
		defer pw.Close()
		go func() { _, _ = pw.Write(bytes.Repeat([]byte{'x'}, 1024)) }() // then nothing
		done := make(chan struct{})
		var code int
		go func() {
			defer close(done)
			resp, err := realRequest(t, ts, env, http.MethodPut, env.base+"/files/0?offset=0", pr, 10*1024)
			if err == nil {
				code = resp.StatusCode
				resp.Body.Close()
			}
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("a stalled chunk hung the relay")
		}
		if code != 0 && code != http.StatusRequestTimeout {
			t.Fatalf("stalled chunk = %d, want 408 or a closed connection", code)
		}
	})

	t.Run("the status GET keeps the server's write timeout", func(t *testing.T) {
		env.listener.statusDelay.Store(int64(400 * time.Millisecond))
		defer env.listener.statusDelay.Store(0)
		resp, err := realRequest(t, ts, env, http.MethodGet, env.base, nil, 0)
		if err != nil {
			return // the server cut the response: the timeout held
		}
		defer resp.Body.Close()
		raw, rerr := io.ReadAll(resp.Body)
		if rerr == nil && resp.StatusCode == http.StatusOK && strings.Contains(string(raw), `"state":"receiving"`) {
			t.Fatalf("a status answer past the write timeout was delivered: %s", raw)
		}
	})

	t.Run("the create POST keeps the server's read timeout", func(t *testing.T) {
		pr, pw := io.Pipe()
		go trickle(pw, 10, 10, 100*time.Millisecond)
		path := "/api/portal/storage-servers/" + env.storageServer + "/uploads"
		resp, err := realRequest(t, ts, env, http.MethodPost, path, pr, 100)
		if err != nil {
			return // the server cut the connection: the timeout held
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("a create body trickling past the read timeout = %d %s", resp.StatusCode, raw)
		}
	})
}
