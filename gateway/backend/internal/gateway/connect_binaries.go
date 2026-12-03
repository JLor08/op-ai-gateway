// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"op-ai-gateway/internal/apierror"
	"os"
	"path/filepath"
	"strings"
)

var errConnectBinariesUnavailable = errors.New("connect binaries unavailable")

const (
	codeConnectBinaryNotFound      = "connect.binary_not_found"
	codeConnectBinariesUnavailable = "connect.binaries_unavailable"
	codeConnectGatewayURLMissing   = "connect.gateway_url_unavailable"
	msgNoConnectBinariesAvailable  = "no gateway-connect binaries available"
	msgConnectGatewayURLMissing    = "no HTTPS gateway URL configured (set OP_AI_GATEWAY_PUBLIC_URL)"

	// defaultPublicURL is the unconfigured PublicURL default (internal/config
	// Load: OP_AI_GATEWAY_PUBLIC_URL); as a PublicURL it carries no information
	// about how clients reach the gateway, so it is never taken from there (a
	// request that really arrives under this origin may still use it).
	// TestDefaultPublicURLMatchesConfigDefault pins it to the config default.
	defaultPublicURL = "http://localhost:8080"
)

type connectManifest struct {
	Schema    int           `json:"schema"`
	Version   string        `json:"version"`
	GoVersion string        `json:"go_version"`
	BuiltAt   string        `json:"built_at"`
	Binaries  []agentBinary `json:"binaries"`
}

type connectBinariesResponse struct {
	Version    string        `json:"version"`
	GoVersion  string        `json:"go_version"`
	BuiltAt    string        `json:"built_at"`
	Binaries   []agentBinary `json:"binaries"`
	GatewayURL string        `json:"gateway_url"`
}

// connectDir is where the agent-builder writes gateway-connect binaries and
// manifest; "" when binary distribution is off.
func connectDir(agentBinaryDir string) string {
	if agentBinaryDir == "" {
		return ""
	}
	return filepath.Join(agentBinaryDir, "connect")
}

// loadConnectManifest reads <agentBinaryDir>/connect/manifest.json with the same
// unavailable semantics as loadAgentManifest.
func loadConnectManifest(dir string) (connectManifest, error) {
	if dir == "" {
		return connectManifest{}, errConnectBinariesUnavailable
	}
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil || len(raw) == 0 {
		return connectManifest{}, errConnectBinariesUnavailable
	}
	var m connectManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return connectManifest{}, err
	}
	if len(m.Binaries) == 0 {
		return connectManifest{}, errConnectBinariesUnavailable
	}
	return m, nil
}

// connectGatewayURL picks the gateway root put into gateway-connect.json: the
// origin (scheme://host[:port]) of publicURL, else the request origin. publicURL
// is reduced to its origin because the documented deployments set it to the
// portal URL (…/portal); gateway-connect adds its own API paths. A candidate is
// skipped when it carries userinfo/query/fragment or is not https (http only for
// a loopback host). publicURL alone is also skipped when it is the unconfigured
// default (also with a path) or names a loopback host while the request does not
// come from one: such a URL is useless on the client's machine. The request
// origin must carry no path; it may be the default origin itself, which is how a
// user on the gateway host reaches the default deployment. A loopback http
// request origin counts only when the request passed no proxy (proxied false):
// its Host comes from the request, and a proxy that forwards `Host:
// localhost:8080` would otherwise hand remote users a localhost config.
func connectGatewayURL(publicURL, origin string, proxied bool) (string, bool) {
	if root, ok := gatewayRoot(publicURL, true); ok && root != defaultPublicURL {
		u, _ := url.Parse(root)
		if !isLoopbackHost(u.Hostname()) || originIsLoopback(origin) {
			return root, true
		}
	}
	if root, ok := gatewayRoot(origin, false); ok {
		u, _ := url.Parse(root)
		if !proxied || u.Scheme != "http" || !isLoopbackHost(u.Hostname()) {
			return root, true
		}
	}
	return "", false
}

// viaProxy reports whether r carries a proxy's forwarding headers
// (X-Forwarded-For, X-Forwarded-Proto or Forwarded), present even if empty.
func viaProxy(r *http.Request) bool {
	for _, h := range []string{"X-Forwarded-For", "X-Forwarded-Proto", "Forwarded"} {
		if len(r.Header.Values(h)) > 0 {
			return true
		}
	}
	return false
}

// connectURL is connectGatewayURL for r.
func (s *Server) connectURL(r *http.Request) (string, bool) {
	return connectGatewayURL(s.PublicURL, requestOrigin(r), viaProxy(r))
}

// gatewayRoot parses raw and returns its scheme://host[:port] when it is a usable
// gateway root; allowPath drops a path instead of rejecting it.
func gatewayRoot(raw string, allowPath bool) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Hostname() == "" {
		return "", false
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
		return "", false
	}
	if !allowPath && u.Path != "" && u.Path != "/" {
		return "", false
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !isLoopbackHost(u.Hostname()) {
			return "", false
		}
	default:
		return "", false
	}
	return u.Scheme + "://" + u.Host, true
}

func originIsLoopback(origin string) bool {
	u, err := url.Parse(strings.TrimSpace(origin))
	return err == nil && u.Hostname() != "" && isLoopbackHost(u.Hostname())
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// buildConnectConfigJSON renders gateway-connect.json. It never carries a token.
func buildConnectConfigJSON(gatewayURL string) []byte {
	out, _ := json.MarshalIndent(struct {
		Schema     int    `json:"schema"`
		GatewayURL string `json:"gateway_url"`
		AuthScheme string `json:"auth_scheme"`
	}{1, gatewayURL, "bearer"}, "", "  ")
	return append(out, '\n')
}

// setConnectNoStore forbids caching a connect answer: it depends on the
// request origin and the configuration.
func setConnectNoStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
}

func (s *Server) serveConnectConfig(w http.ResponseWriter, r *http.Request) {
	// The answer depends on the request origin and the configuration; no cache
	// may keep it, whatever the outcome.
	setConnectNoStore(w)
	gatewayURL, ok := s.connectURL(r)
	if !ok {
		writeJSON(w, http.StatusConflict, apierror.Response(codeConnectGatewayURLMissing, msgConnectGatewayURLMissing, ""))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="gateway-connect.json"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buildConnectConfigJSON(gatewayURL))
}

func connectListPayload(m connectManifest, gatewayURL string) connectBinariesResponse {
	if m.Binaries == nil {
		m.Binaries = []agentBinary{}
	}
	return connectBinariesResponse{Version: m.Version, GoVersion: m.GoVersion, BuiltAt: m.BuiltAt, Binaries: m.Binaries, GatewayURL: gatewayURL}
}

func (s *Server) handlePortalConnectBinaries(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	if _, ok := s.requireWebScope(w, r, scopeGatewayUse); !ok {
		return
	}
	// Not built is not an error here: the portal still offers the config. A
	// manifest that exists but does not parse is logged, not hidden.
	m, err := loadConnectManifest(connectDir(s.agentBinaryDir))
	if err != nil && !errors.Is(err, errConnectBinariesUnavailable) {
		slog.WarnContext(r.Context(), "gateway-connect manifest is malformed; listing no binaries", "err", err)
	}
	gatewayURL, _ := s.connectURL(r)
	setConnectNoStore(w)
	writeJSON(w, http.StatusOK, connectListPayload(m, gatewayURL))
}

func (s *Server) handlePortalConnectBinaryDownload(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	if _, ok := s.requireWebScope(w, r, scopeGatewayUse); !ok {
		return
	}
	s.serveConnectTarget(w, r, strings.TrimPrefix(r.URL.Path, "/api/portal/connect-binaries/"))
}

// handleConnectDownload serves gateway-connect for a normal API token
// (gateway:use). It is registered on the main mux only: the setup tool runs on
// the user's workstation, which is not on the NetBird mesh.
func (s *Server) handleConnectDownload(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	if _, ok := s.requireScope(w, r, scopeGatewayUse); !ok {
		return
	}
	s.serveConnectTarget(w, r, strings.TrimPrefix(r.URL.Path, "/api/connect/v1/download/"))
}

// serveConnectTarget handles config, manifest and os-arch targets. The config is
// generated, so it is served before the manifest is loaded.
func (s *Server) serveConnectTarget(w http.ResponseWriter, r *http.Request, target string) {
	if target == "config" {
		s.serveConnectConfig(w, r)
		return
	}
	dir := connectDir(s.agentBinaryDir)
	m, err := loadConnectManifest(dir)
	if err != nil {
		writeJSON(w, http.StatusNotFound, apierror.Response(codeConnectBinariesUnavailable, msgNoConnectBinariesAvailable, ""))
		return
	}
	if target == "manifest" {
		gatewayURL, _ := s.connectURL(r)
		setConnectNoStore(w)
		writeJSON(w, http.StatusOK, connectListPayload(m, gatewayURL))
		return
	}
	serveManifestBinaryWithCode(w, r, dir, m.Binaries, target, codeConnectBinaryNotFound)
}
