// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/config"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/usage"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const connectManifestBody = `{"schema":1,"version":"0.1.0","go_version":"go1.26","built_at":"2026-12-02T00:00:00Z","binaries":[{"os":"linux","arch":"amd64","filename":"gateway-connect-linux-amd64","size":5,"sha256":"deadbeef"}]}`

// writeConnectDir lays out <root>/connect/{manifest.json,gateway-connect-linux-amd64}
// and returns root (the agentBinaryDir).
func writeConnectDir(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "connect")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeManifest(t, dir, connectManifestBody)
	if err := os.WriteFile(filepath.Join(dir, "gateway-connect-linux-amd64"), []byte("ELF!!"), 0o755); err != nil {
		t.Fatal(err)
	}
	return root
}

func connectGet(t *testing.T, srv *Server, path string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	return rec
}

var devAuth = map[string]string{"Authorization": "Bearer dev-secret"}

func TestConnectGatewayURLPrefersConfiguredHTTPSPublicURL(t *testing.T) {
	got, ok := connectGatewayURL("https://gw.example.test/", "https://other.example.test", false)
	if !ok || got != "https://gw.example.test" {
		t.Fatalf("got %q ok=%v", got, ok)
	}
	got, ok = connectGatewayURL("https://gw.example.test:8443", "", false)
	if !ok || got != "https://gw.example.test:8443" {
		t.Fatalf("got %q ok=%v", got, ok)
	}
}

func TestConnectGatewayURLFallsBackToOriginForDefaultOrHTTPPublicURL(t *testing.T) {
	for _, pub := range []string{"", defaultPublicURL, "http://gw.example.test", "https://u:p@gw.example.test", "https://gw.example.test?q=1", "https://gw.example.test#f", "ftp://gw.example.test"} {
		got, ok := connectGatewayURL(pub, "https://origin.example.test", false)
		if !ok || got != "https://origin.example.test" {
			t.Errorf("public %q: got %q ok=%v, want origin", pub, got, ok)
		}
	}
	if got, ok := connectGatewayURL(defaultPublicURL, "", false); ok {
		t.Errorf("default only: got %q, want unusable", got)
	}
}

func TestConnectGatewayURLReducesPublicURLToItsOrigin(t *testing.T) {
	for pub, want := range map[string]string{
		"https://gw.example.test/portal":       "https://gw.example.test",
		"https://gw.example.test/portal/":      "https://gw.example.test",
		"https://gw.example.test:8443/a/b":     "https://gw.example.test:8443",
		"https://gw.example.test/x":            "https://gw.example.test",
		"http://localhost:9090/portal":         "http://localhost:9090",
		"http://127.0.0.1:8080/portal/":        "http://127.0.0.1:8080",
		"  https://gw.example.test/portal  \t": "https://gw.example.test",
	} {
		got, ok := connectGatewayURL(pub, "http://localhost:3000", false)
		if !ok || got != want {
			t.Errorf("public %q: got %q ok=%v, want %q", pub, got, ok, want)
		}
	}
}

func TestConnectGatewayURLTreatsDefaultWithPathAsDefault(t *testing.T) {
	// The documented deployments set http://localhost:8080/portal; its origin is
	// the unconfigured default and carries no information either.
	for _, pub := range []string{"http://localhost:8080/portal", "http://localhost:8080/portal/", "http://localhost:8080/"} {
		got, ok := connectGatewayURL(pub, "https://origin.example.test", false)
		if !ok || got != "https://origin.example.test" {
			t.Errorf("public %q: got %q ok=%v, want origin", pub, got, ok)
		}
		if got, ok := connectGatewayURL(pub, "", false); ok {
			t.Errorf("public %q without origin: got %q, want unusable", pub, got)
		}
	}
}

func TestConnectGatewayURLSkipsLoopbackPublicURLForRemoteOrigin(t *testing.T) {
	// A loopback PublicURL is only meaningful to a client on that same host.
	got, ok := connectGatewayURL("http://localhost:9090/portal", "https://gw.example.test", false)
	if !ok || got != "https://gw.example.test" {
		t.Fatalf("remote origin: got %q ok=%v, want origin", got, ok)
	}
	got, ok = connectGatewayURL("https://127.0.0.1:9443", "https://gw.example.test", false)
	if !ok || got != "https://gw.example.test" {
		t.Fatalf("remote origin, https loopback: got %q ok=%v, want origin", got, ok)
	}
	if got, ok := connectGatewayURL("http://localhost:9090", "http://gw.example.test", false); ok {
		t.Fatalf("remote http origin: got %q, want unusable", got)
	}
	got, ok = connectGatewayURL("http://localhost:9090/portal", "http://127.0.0.1:3000", false)
	if !ok || got != "http://localhost:9090" {
		t.Fatalf("loopback origin: got %q ok=%v, want the loopback PublicURL", got, ok)
	}
}

func TestConnectGatewayURLAcceptsLoopbackHTTPAndRejectsRemoteHTTP(t *testing.T) {
	for _, origin := range []string{"http://127.0.0.1:9090", "http://localhost:3000", "http://[::1]:8080"} {
		got, ok := connectGatewayURL("", origin, false)
		if !ok || got != origin {
			t.Errorf("origin %q: got %q ok=%v", origin, got, ok)
		}
	}
	if got, ok := connectGatewayURL("", "http://gw.example.test", false); ok {
		t.Errorf("remote http accepted: %q", got)
	}
	if got, ok := connectGatewayURL("http://10.0.0.5:8080", "http://10.0.0.5:8080", false); ok {
		t.Errorf("remote http accepted: %q", got)
	}
}

func TestDefaultPublicURLMatchesConfigDefault(t *testing.T) {
	cfgFile := filepath.Join(t.TempDir(), "gateway.json")
	if err := os.WriteFile(cfgFile, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OP_AI_GATEWAY_CONFIG", cfgFile)
	t.Setenv("OP_AI_GATEWAY_PUBLIC_URL", "")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if cfg.PublicURL != defaultPublicURL {
		t.Fatalf("config default PublicURL = %q, defaultPublicURL = %q", cfg.PublicURL, defaultPublicURL)
	}
}

func TestBuildConnectConfigJSONHasNoTokenAndExactSchema(t *testing.T) {
	got := string(buildConnectConfigJSON("https://gw.example.test"))
	want := "{\n  \"schema\": 1,\n  \"gateway_url\": \"https://gw.example.test\",\n  \"auth_scheme\": \"bearer\"\n}\n"
	if got != want {
		t.Fatalf("config =\n%q\nwant\n%q", got, want)
	}
	if strings.Contains(strings.ToLower(got), "token") {
		t.Fatalf("config mentions a token: %s", got)
	}
}

func TestPortalConnectBinariesListsManifestAndURL(t *testing.T) {
	srv := newAgentBinTestServer(t, writeConnectDir(t))
	srv.PublicURL = "https://gw.example.test"
	rec := connectGet(t, srv, "/api/portal/connect-binaries", devAuth)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var got struct {
		Version    string        `json:"version"`
		GoVersion  string        `json:"go_version"`
		BuiltAt    string        `json:"built_at"`
		Binaries   []agentBinary `json:"binaries"`
		GatewayURL string        `json:"gateway_url"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Version != "0.1.0" || got.GoVersion != "go1.26" || got.BuiltAt != "2026-12-02T00:00:00Z" || len(got.Binaries) != 1 || got.GatewayURL != "https://gw.example.test" {
		t.Fatalf("unexpected payload: %+v", got)
	}
}

func TestConnectResponsesAreNotCached(t *testing.T) {
	srv := newAgentBinTestServer(t, writeConnectDir(t))
	srv.PublicURL = "https://gw.example.test"
	for _, p := range []string{"/api/portal/connect-binaries", "/api/portal/connect-binaries/config", "/api/portal/connect-binaries/manifest", "/api/connect/v1/download/config", "/api/connect/v1/download/manifest"} {
		rec := connectGet(t, srv, p, devAuth)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: status = %d body=%s", p, rec.Code, rec.Body.String())
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("%s: Cache-Control = %q, want no-store", p, cc)
		}
	}
	// The 409 of an unusable config URL is not cacheable either.
	srv.PublicURL = defaultPublicURL
	rec := connectGet(t, srv, "/api/connect/v1/download/config", devAuth)
	if rec.Code != http.StatusConflict || rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("409 config: status = %d Cache-Control = %q", rec.Code, rec.Header().Get("Cache-Control"))
	}
}

func TestPortalConnectBinariesLogsMalformedManifest(t *testing.T) {
	buf, restore := withCapturedSlog(t)
	defer restore()
	root := t.TempDir()
	dir := filepath.Join(root, "connect")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeManifest(t, dir, `{"schema":1,"binaries":[`)
	srv := newAgentBinTestServer(t, root)
	srv.PublicURL = "https://gw.example.test"
	rec := connectGet(t, srv, "/api/portal/connect-binaries", devAuth)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if !findLogRecord(buf.Snapshot(), "WARN", "gateway-connect manifest") {
		t.Fatalf("no WARN record for the malformed manifest; got %+v", buf.Snapshot())
	}
	// Not built (no manifest) stays silent.
	buf2, restore2 := withCapturedSlog(t)
	defer restore2()
	empty := newAgentBinTestServer(t, t.TempDir())
	_ = connectGet(t, empty, "/api/portal/connect-binaries", devAuth)
	if findLogRecord(buf2.Snapshot(), "WARN", "gateway-connect manifest") {
		t.Fatalf("not-built logged a warning: %+v", buf2.Snapshot())
	}
}

func TestPortalConnectBinariesEmptyWhenNotBuilt(t *testing.T) {
	srv := newAgentBinTestServer(t, t.TempDir()) // no connect/ dir
	srv.PublicURL = "https://gw.example.test"
	rec := connectGet(t, srv, "/api/portal/connect-binaries", devAuth)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	bins, ok := raw["binaries"].([]any)
	if !ok || len(bins) != 0 {
		t.Fatalf("binaries = %#v, want empty array", raw["binaries"])
	}
	for _, k := range []string{"version", "go_version", "built_at"} {
		if raw[k] != "" {
			t.Errorf("%s = %#v, want empty string", k, raw[k])
		}
	}
	if raw["gateway_url"] != "https://gw.example.test" {
		t.Errorf("gateway_url = %#v", raw["gateway_url"])
	}
}

func TestPortalConnectConfigServedWithoutBinaries(t *testing.T) {
	srv := newAgentBinTestServer(t, t.TempDir())
	srv.PublicURL = "https://gw.example.test"
	rec := connectGet(t, srv, "/api/portal/connect-binaries/config", devAuth)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Errorf("content-type = %q", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); cd != `attachment; filename="gateway-connect.json"` {
		t.Errorf("content-disposition = %q", cd)
	}
	if rec.Body.String() != string(buildConnectConfigJSON("https://gw.example.test")) {
		t.Errorf("body = %s", rec.Body.String())
	}
}

func TestPortalConnectConfig409WithoutUsableURL(t *testing.T) {
	srv := newAgentBinTestServer(t, t.TempDir())
	srv.PublicURL = defaultPublicURL
	rec := connectGet(t, srv, "/api/portal/connect-binaries/config", devAuth) // origin is http://example.com
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	requireErrorCode(t, rec.Body.String(), "connect.gateway_url_unavailable")
	if !strings.Contains(rec.Body.String(), "no HTTPS gateway URL configured (set OP_AI_GATEWAY_PUBLIC_URL)") {
		t.Errorf("body = %s", rec.Body.String())
	}
}

func TestConnectDownloadRequiresGatewayUseToken(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	tokens := auth.NewTokenStore()
	directory := portal.NewMemoryDirectory(tokens)
	directory.AddUser(store.User{ID: "usr_dev", Email: "dev@example.test", DisplayName: "Dev", Role: "system_admin", Status: store.UserStatusActive, PreferredLanguage: "de", CreatedAt: now, UpdatedAt: now})
	for id, tok := range map[string][2]string{"tok_use": {`["gateway:use"]`, "use-secret"}, "tok_invoke": {`["llm:invoke"]`, "invoke-secret"}} {
		if err := directory.CreatePlainToken(context.Background(), store.TokenRecord{ID: id, UserID: "usr_dev", Name: id, Status: store.TokenStatusActive, Scopes: tok[0], CreatedAt: now, UpdatedAt: now}, tok[1]); err != nil {
			t.Fatal(err)
		}
	}
	recorder := usage.NewRecorder()
	routeStore := routing.NewMemoryStore()
	seedGatewayTestRoutes(routeStore, now)
	svc := portal.NewService(portal.ServiceDeps{Users: directory, Tokens: directory, Usage: recorder, Routes: routeStore, Clock: func() time.Time { return now }, ModelLister: provider.NewMock(), SystemSettings: portal.NewMemorySystemSettings()})
	srv := New(ServerDeps{Tokens: tokens, Usage: recorder, Provider: provider.NewMock(), Routes: routeStore, Portal: svc, AgentBinaryDir: writeConnectDir(t)})
	srv.PublicURL = "https://gw.example.test"

	const path = "/api/connect/v1/download/manifest"
	if rec := connectGet(t, srv, path, nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("no token: status = %d", rec.Code)
	}
	rec := connectGet(t, srv, path, map[string]string{"Authorization": "Bearer invoke-secret"})
	if rec.Code != http.StatusForbidden {
		t.Errorf("llm:invoke-only: status = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := connectGet(t, srv, path, map[string]string{"Authorization": "Bearer use-secret"}); rec.Code != http.StatusOK {
		t.Errorf("gateway:use: status = %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestConnectDownloadRejectsUnknownTargetAndTraversal(t *testing.T) {
	srv := newAgentBinTestServer(t, writeConnectDir(t))
	for _, target := range []string{"..%2Fmanifest.json", "../manifest.json", "linux-mips", "linux-arm64", ""} {
		rec := connectGet(t, srv, "/api/connect/v1/download/"+target, devAuth)
		// The mux either 404s or path-cleans "../x" into a redirect to a different
		// route; in neither case is a file served.
		if rec.Code != http.StatusNotFound && rec.Code != http.StatusTemporaryRedirect {
			t.Errorf("target %q: status = %d body=%s", target, rec.Code, rec.Body.String())
		}
	}
	// Bypassing the mux cleaning, the whitelist still rejects a traversal target.
	direct := httptest.NewRecorder()
	srv.serveConnectTarget(direct, httptest.NewRequest(http.MethodGet, "/x", nil), "../manifest.json")
	if direct.Code != http.StatusNotFound {
		t.Errorf("direct traversal: status = %d", direct.Code)
	}
	requireErrorCode(t, direct.Body.String(), "connect.binary_not_found")
	rec := connectGet(t, srv, "/api/connect/v1/download/linux-mips", devAuth)
	requireErrorCode(t, rec.Body.String(), "connect.binary_not_found")
}

func TestConnectDownloadServesChecksumHeader(t *testing.T) {
	srv := newAgentBinTestServer(t, writeConnectDir(t))
	rec := connectGet(t, srv, "/api/connect/v1/download/linux-amd64", devAuth)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Checksum-SHA256") != "deadbeef" {
		t.Errorf("checksum header = %q", rec.Header().Get("X-Checksum-SHA256"))
	}
	if rec.Body.String() != "ELF!!" {
		t.Errorf("body = %q", rec.Body.String())
	}
	if cd := rec.Header().Get("Content-Disposition"); cd != `attachment; filename="gateway-connect-linux-amd64"` {
		t.Errorf("content-disposition = %q", cd)
	}
	// Portal route serves the same bytes.
	if p := connectGet(t, srv, "/api/portal/connect-binaries/linux-amd64", devAuth); p.Code != http.StatusOK || p.Body.String() != "ELF!!" {
		t.Errorf("portal download: %d %q", p.Code, p.Body.String())
	}
	// Unbuilt: binaries_unavailable.
	empty := newAgentBinTestServer(t, t.TempDir())
	rec = connectGet(t, empty, "/api/connect/v1/download/linux-amd64", devAuth)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unbuilt status = %d", rec.Code)
	}
	requireErrorCode(t, rec.Body.String(), "connect.binaries_unavailable")
}

func TestConnectRoutesIgnoreNetbirdAgentDownloadOnly(t *testing.T) {
	srv := newAgentBinTestServerWithDownloadOnly(t, writeConnectDir(t), true)
	srv.PublicURL = "https://gw.example.test"
	for _, p := range []string{"/api/connect/v1/download/linux-amd64", "/api/connect/v1/download/config", "/api/connect/v1/download/manifest"} {
		if rec := connectGet(t, srv, p, devAuth); rec.Code != http.StatusOK {
			t.Errorf("%s: status = %d body=%s", p, rec.Code, rec.Body.String())
		}
	}
}

// TestConnectGatewayURLUsesDefaultOriginOnTheGatewayHost: the default
// http://localhost:8080 is skipped only as an (unconfigured) PublicURL. A user
// who opens the default deployment's portal on the gateway host reaches the
// gateway exactly under that origin, so it is a usable request origin.
func TestConnectGatewayURLUsesDefaultOriginOnTheGatewayHost(t *testing.T) {
	for _, pub := range []string{"", defaultPublicURL, "http://localhost:8080/portal"} {
		got, ok := connectGatewayURL(pub, "http://localhost:8080", false)
		if !ok || got != "http://localhost:8080" {
			t.Errorf("public %q: got %q ok=%v, want http://localhost:8080", pub, got, ok)
		}
	}
}

func TestPortalConnectConfigServesDefaultOriginOnTheGatewayHost(t *testing.T) {
	srv := newAgentBinTestServer(t, t.TempDir())
	srv.PublicURL = defaultPublicURL
	req := httptest.NewRequest(http.MethodGet, "/api/portal/connect-binaries/config", nil)
	req.Host = "localhost:8080"
	req.Header.Set("Authorization", "Bearer dev-secret")
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != string(buildConnectConfigJSON("http://localhost:8080")) {
		t.Errorf("body = %s", rec.Body.String())
	}
}

// TestConnectConfigUsesFirstForwardedProto: a chain of proxies sends
// X-Forwarded-Proto as a list; the first entry is the client-facing scheme.
func TestConnectConfigUsesFirstForwardedProto(t *testing.T) {
	srv := newAgentBinTestServer(t, t.TempDir())
	srv.PublicURL = defaultPublicURL
	rec := connectGet(t, srv, "/api/connect/v1/download/config",
		map[string]string{"Authorization": "Bearer dev-secret", "X-Forwarded-Proto": "https, http"}) // host example.com
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != string(buildConnectConfigJSON("https://example.com")) {
		t.Errorf("body = %s", rec.Body.String())
	}
}

// TestConnectGatewayURLSkipsProxiedLoopbackHTTPOrigin: a proxy that forwards
// `Host: localhost:8080` (proxy_pass without proxy_set_header Host) would hand
// remote users a localhost config. A loopback http request origin therefore
// counts only for a request that passed no proxy.
func TestConnectGatewayURLSkipsProxiedLoopbackHTTPOrigin(t *testing.T) {
	for _, origin := range []string{"http://localhost:8080", "http://127.0.0.1:3000", "http://[::1]:8080"} {
		if got, ok := connectGatewayURL(defaultPublicURL, origin, true); ok {
			t.Errorf("proxied %q: got %q, want unusable", origin, got)
		}
		if got, ok := connectGatewayURL(defaultPublicURL, origin, false); !ok || got != origin {
			t.Errorf("direct %q: got %q ok=%v", origin, got, ok)
		}
	}
	// A usable PublicURL and a remote https origin are unaffected.
	if got, ok := connectGatewayURL("https://gw.example.test/portal", "http://localhost:8080", true); !ok || got != "https://gw.example.test" {
		t.Errorf("PublicURL: got %q ok=%v", got, ok)
	}
	if got, ok := connectGatewayURL(defaultPublicURL, "https://gw.example.test", true); !ok || got != "https://gw.example.test" {
		t.Errorf("proxied https origin: got %q ok=%v", got, ok)
	}
}

func TestPortalConnectConfigRefusesProxiedLocalhostHost(t *testing.T) {
	for _, h := range []string{"X-Forwarded-For", "X-Forwarded-Proto", "Forwarded"} {
		srv := newAgentBinTestServer(t, t.TempDir())
		srv.PublicURL = defaultPublicURL
		req := httptest.NewRequest(http.MethodGet, "/api/portal/connect-binaries/config", nil)
		req.Host = "localhost:8080"
		req.Header.Set("Authorization", "Bearer dev-secret")
		if h == "X-Forwarded-Proto" {
			req.Header.Set(h, "http")
		} else {
			req.Header.Set(h, "for=203.0.113.9")
		}
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusConflict {
			t.Errorf("%s: status = %d body=%s", h, rec.Code, rec.Body.String())
		}
	}
}
