// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"errors"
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
	// Load: OP_AI_GATEWAY_PUBLIC_URL); it carries no information about how
	// clients reach the gateway, so it is never put into gateway-connect.json.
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

// connectGatewayURL picks the first of publicURL and the request origin that is
// a usable gateway root: not the unconfigured default, no path/userinfo/query/
// fragment, and https (or http only for a loopback host).
func connectGatewayURL(publicURL, origin string) (string, bool) {
	for _, candidate := range []string{publicURL, origin} {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" || strings.TrimRight(candidate, "/") == defaultPublicURL {
			continue
		}
		u, err := url.Parse(candidate)
		if err != nil || u.Host == "" || u.Hostname() == "" {
			continue
		}
		if (u.Path != "" && u.Path != "/") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
			continue
		}
		switch u.Scheme {
		case "https":
		case "http":
			if !isLoopbackHost(u.Hostname()) {
				continue
			}
		default:
			continue
		}
		return u.Scheme + "://" + u.Host, true
	}
	return "", false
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

func (s *Server) serveConnectConfig(w http.ResponseWriter, r *http.Request) {
	gatewayURL, ok := connectGatewayURL(s.PublicURL, requestOrigin(r))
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
	// Not built is not an error here: the portal still offers the config.
	m, _ := loadConnectManifest(connectDir(s.agentBinaryDir))
	gatewayURL, _ := connectGatewayURL(s.PublicURL, requestOrigin(r))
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
		gatewayURL, _ := connectGatewayURL(s.PublicURL, requestOrigin(r))
		writeJSON(w, http.StatusOK, connectListPayload(m, gatewayURL))
		return
	}
	serveManifestBinaryWithCode(w, r, dir, m.Binaries, target, codeConnectBinaryNotFound)
}
