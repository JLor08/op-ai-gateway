// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"op-ai-gateway/internal/apierror"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var errAgentBinariesUnavailable = errors.New("agent binaries unavailable")

const (
	codeAgentBinaryNotFound      = "agent.binary_not_found"
	codeAgentBinariesUnavailable = "agent.binaries_unavailable"
	msgNoAgentBinariesAvailable  = "no agent binaries available"
)

type agentBinary struct {
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	Filename string `json:"filename"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256"`
}

type agentManifest struct {
	Schema       int           `json:"schema"`
	AgentVersion string        `json:"agent_version"`
	GoVersion    string        `json:"go_version"`
	BuiltAt      string        `json:"built_at"`
	Binaries     []agentBinary `json:"binaries"`
}

// agentConfigMaterial is the single public/runtime-derived input shared by the
// direct config download and both portal agent-token responses. It deliberately
// cannot carry the gateway leaf's private key.
type agentConfigMaterial struct {
	GatewayURL  string `json:"gateway_url"`
	CAFile      string `json:"ca_file"`
	CACacheFile string `json:"ca_cache_file"`
	CAPEM       string `json:"ca_pem"`
}

// loadAgentManifest reads <dir>/manifest.json. An empty dir (feature off), a
// missing/empty file, or a manifest with no binaries yields errAgentBinariesUnavailable.
func loadAgentManifest(dir string) (agentManifest, error) {
	if dir == "" {
		return agentManifest{}, errAgentBinariesUnavailable
	}
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil || len(raw) == 0 {
		return agentManifest{}, errAgentBinariesUnavailable
	}
	var m agentManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return agentManifest{}, err
	}
	if len(m.Binaries) == 0 {
		return agentManifest{}, errAgentBinariesUnavailable
	}
	return m, nil
}

// allowedAgentTargets is the fixed whitelist; user input is only ever matched
// against this set, never joined into a filesystem path.
var allowedAgentTargets = map[string]bool{
	"linux-amd64": true, "linux-arm64": true,
	"darwin-amd64": true, "darwin-arm64": true,
	"windows-amd64": true, "windows-arm64": true,
}

func agentTargetAllowed(target string) bool { return allowedAgentTargets[target] }

func (m agentManifest) find(target string) (agentBinary, bool) {
	for _, b := range m.Binaries {
		if b.OS+"-"+b.Arch == target {
			return b, true
		}
	}
	return agentBinary{}, false
}

// agentBinariesResponse is the portal list payload: the manifest + the mesh-restriction
// state so the frontend can pick the curl base URL.
type agentBinariesResponse struct {
	AgentVersion             string        `json:"agent_version"`
	GoVersion                string        `json:"go_version"`
	BuiltAt                  string        `json:"built_at"`
	Binaries                 []agentBinary `json:"binaries"`
	NetbirdAgentDownloadOnly bool          `json:"netbird_agent_download_only"`
	AgentDownloadBase        string        `json:"agent_download_base"`
}

// buildMeshDownloadBase returns the mesh base URL (http://<dns-or-ip>:<port>) the
// agent-token download must use, or "" when the restriction is not in force. Pure +
// unit-tested; the caller supplies the resolved DNS label (may be "").
func buildMeshDownloadBase(downloadOnly, listenerActive bool, listenerAddr, dnsLabel string) string {
	if !downloadOnly || !listenerActive {
		return ""
	}
	host, port, err := net.SplitHostPort(listenerAddr)
	if err != nil || port == "" {
		return ""
	}
	if dnsLabel != "" {
		host = dnsLabel
	}
	if host == "" {
		return ""
	}
	return "http://" + net.JoinHostPort(host, port)
}

// agentDownloadBase computes the mesh base for the current request context. downloadOnly
// is the caller's already-read NetbirdAgentDownloadOnly value (read once per request, not
// re-read here). A coherently active mesh-TLS leaf wins; before TLS is really active the
// existing HTTP mesh fallback remains available. Gateway peer DNS is TTL-cached, so a
// portal list GET never triggers a live NetBird call every time.
func (s *Server) agentDownloadBase(ctx context.Context, downloadOnly bool) string {
	if s.Portal == nil || !downloadOnly || !s.AgentListenerActive() {
		return ""
	}
	material, meshTLS := s.resolveAgentConfigMaterial(ctx, "")
	return s.agentDownloadBaseFromMaterial(ctx, downloadOnly, material, meshTLS)
}

// agentDownloadBaseFromMaterial applies the restriction/listener decision to an
// already resolved config snapshot. Token responses use this form so their config
// and download base cannot come from two different certificate-store reads.
func (s *Server) agentDownloadBaseFromMaterial(ctx context.Context, downloadOnly bool, material agentConfigMaterial, meshTLS bool) string {
	if s.Portal == nil || !downloadOnly || !s.AgentListenerActive() {
		return ""
	}
	if meshTLS {
		return material.GatewayURL
	}
	dns := s.cachedGatewayPeerDNS(ctx) // best-effort; "" → IP:port fallback
	return buildMeshDownloadBase(true, true, s.AgentListenerAddr(), dns)
}

// agentDNSCacheTTL bounds how often agentDownloadBase re-resolves the gateway peer's
// NetBird DNS name via a live NetBird admin-API call (up to ~15s).
const agentDNSCacheTTL = 60 * time.Second

// cachedGatewayPeerDNS returns the gateway peer's NetBird DNS name, refreshing at most
// once per agentDNSCacheTTL. Best-effort: on a resolve error it caches "" for the TTL
// (fail-open to the IP:port fallback). The lock is held across the (timeout-bounded)
// resolve so concurrent callers single-flight one NetBird call.
func (s *Server) cachedGatewayPeerDNS(ctx context.Context) string {
	s.agentDNSMu.Lock()
	defer s.agentDNSMu.Unlock()
	if time.Now().Before(s.agentDNSExp) {
		return s.agentDNSVal
	}
	dns, _ := s.Portal.ResolveGatewayPeerDNS(ctx)
	s.agentDNSVal = dns
	s.agentDNSExp = time.Now().Add(agentDNSCacheTTL)
	return dns
}

func agentBinariesPayload(m agentManifest, downloadOnly bool, base string) agentBinariesResponse {
	return agentBinariesResponse{
		AgentVersion:             m.AgentVersion,
		GoVersion:                m.GoVersion,
		BuiltAt:                  m.BuiltAt,
		Binaries:                 m.Binaries,
		NetbirdAgentDownloadOnly: downloadOnly,
		AgentDownloadBase:        base,
	}
}

// serveAgentBinary streams a whitelisted target from the manifest dir. Target is only
// ever matched against the whitelist + the manifest; the filename comes from the
// manifest (builder-written), never from user input → no path traversal.
func (s *Server) serveAgentBinary(w http.ResponseWriter, r *http.Request, m agentManifest, target string) {
	serveManifestBinary(w, r, s.agentBinaryDir, m.Binaries, target)
}

// serveManifestBinary is the shared whitelist + manifest lookup + streaming used by
// the server-agent and gateway-connect downloads: target must be a whitelisted
// os-arch pair present in binaries, and the file is read from dir by the
// manifest's filename (never user input).
func serveManifestBinary(w http.ResponseWriter, r *http.Request, dir string, binaries []agentBinary, target string) {
	serveManifestBinaryWithCode(w, r, dir, binaries, target, codeAgentBinaryNotFound)
}

// serveManifestBinaryWithCode is serveManifestBinary with the 404 error code
// chosen by the caller, so each distribution reports its own code namespace.
func serveManifestBinaryWithCode(w http.ResponseWriter, r *http.Request, dir string, binaries []agentBinary, target, notFoundCode string) {
	if !agentTargetAllowed(target) {
		writeJSON(w, http.StatusNotFound, apierror.Response(notFoundCode, "unknown target", ""))
		return
	}
	b, ok := agentManifest{Binaries: binaries}.find(target)
	if !ok {
		writeJSON(w, http.StatusNotFound, apierror.Response(notFoundCode, "target not built", ""))
		return
	}
	f, err := os.Open(filepath.Join(dir, b.Filename))
	if err != nil {
		writeJSON(w, http.StatusNotFound, apierror.Response(notFoundCode, "binary missing", ""))
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apierror.Response("agent.binary_read_failed", "stat failed", ""))
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment; filename=\""+b.Filename+"\"")
	if b.SHA256 != "" {
		w.Header().Set("X-Checksum-SHA256", b.SHA256)
	}
	http.ServeContent(w, r, b.Filename, info.ModTime(), f)
}

// --- Portal (session) handlers ---

func (s *Server) handlePortalAgentBinaries(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	if _, ok := s.requireWebScope(w, r, scopeGatewayUse); !ok {
		return
	}
	m, err := loadAgentManifest(s.agentBinaryDir)
	if err != nil {
		writeJSON(w, http.StatusNotFound, apierror.Response(codeAgentBinariesUnavailable, msgNoAgentBinariesAvailable, ""))
		return
	}
	downloadOnly := s.Portal != nil && s.Portal.NetbirdAgentDownloadOnly(r.Context())
	writeJSON(w, http.StatusOK, agentBinariesPayload(m, downloadOnly, s.agentDownloadBase(r.Context(), downloadOnly)))
}

func (s *Server) handlePortalAgentBinaryDownload(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	if _, ok := s.requireWebScope(w, r, scopeGatewayUse); !ok {
		return
	}
	m, err := loadAgentManifest(s.agentBinaryDir)
	if err != nil {
		writeJSON(w, http.StatusNotFound, apierror.Response(codeAgentBinariesUnavailable, msgNoAgentBinariesAvailable, ""))
		return
	}
	target := strings.TrimPrefix(r.URL.Path, "/api/portal/agent-binaries/")
	s.serveAgentBinary(w, r, m, target)
}

// --- Agent-token handler (both muxes; the public-mux route is gated in routes()) ---

func (s *Server) handleAgentDownload(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	principal, ok := s.authenticateAgent(w, r)
	if !ok {
		return
	}
	target := strings.TrimPrefix(r.URL.Path, "/api/agent/v1/download/")
	// The config download is independent of the built binaries (it is generated,
	// not served from the manifest), so handle it BEFORE loading the manifest — a
	// missing/unbuilt manifest must not 404 the config. The token is filled from the
	// caller's own bearer, so the downloaded server-agent.json is ready to use.
	if target == "config" {
		s.serveAgentConfig(w, r, principal.Secret)
		return
	}
	m, err := loadAgentManifest(s.agentBinaryDir)
	if err != nil {
		writeJSON(w, http.StatusNotFound, apierror.Response(codeAgentBinariesUnavailable, msgNoAgentBinariesAvailable, ""))
		return
	}
	if target == "manifest" {
		writeJSON(w, http.StatusOK, agentBinariesPayload(m, false, ""))
		return
	}
	s.serveAgentBinary(w, r, m, target)
}

// serveAgentConfig returns a ready-to-use, annotated server-agent.json. The
// request origin is the fallback until mesh TLS is really active; once it is,
// the listener's runtime address and stored public certificate material take
// precedence. The token is the caller's own bearer, so the file needs no manual edit.
func (s *Server) serveAgentConfig(w http.ResponseWriter, r *http.Request, token string) {
	// The document carries the agent's token and a fresh agent_key: no cache
	// may keep it, whatever the outcome.
	w.Header().Set("Cache-Control", "no-store")
	agentKey, err := newAgentConfigKey()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apierror.Response("agent.config_key_failed", "could not generate the agent key", ""))
		return
	}
	body := buildAgentConfigJSON(s.agentConfigMaterial(r.Context(), requestOrigin(r)), token, agentKey)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="server-agent.json"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

// newAgentConfigKey returns a fresh agent_key: 32 random bytes as 64 lowercase
// hex characters. Each generated config gets its own; the gateway neither logs
// nor stores it.
func newAgentConfigKey() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// agentConfigMaterial derives the generated agent's transport and trust from
// what the mesh listener can really serve now. A stored certificate alone is
// insufficient: until the runtime status is active, requestOrigin remains the
// safe and backward-compatible source.
func (s *Server) agentConfigMaterial(ctx context.Context, fallbackOrigin string) agentConfigMaterial {
	result, _ := s.resolveAgentConfigMaterial(ctx, fallbackOrigin)
	return result
}

// resolveAgentConfigMaterial additionally reports whether the returned material
// represents the coherently active mesh-TLS leaf rather than the request fallback.
// Keeping that bit outside the JSON DTO lets download routing reuse this exact
// snapshot without adding transport bookkeeping to the public config object.
func (s *Server) resolveAgentConfigMaterial(ctx context.Context, fallbackOrigin string) (agentConfigMaterial, bool) {
	result := agentConfigMaterial{GatewayURL: fallbackOrigin}
	state := s.AgentListenerTLSState()
	if !state.Active || s.Portal == nil {
		return result, false
	}
	material, err := s.Portal.GatewayMeshCertificate(ctx)
	if err != nil {
		return result, false
	}
	domain := strings.TrimSpace(material.Domain)
	_, port, err := net.SplitHostPort(strings.TrimSpace(state.Address))
	if domain == "" || port == "" || err != nil {
		return result, false
	}
	if state.Fingerprint != "" && material.Fingerprint != "" && state.Fingerprint != material.Fingerprint {
		return result, false
	}
	result.GatewayURL = "https://" + net.JoinHostPort(domain, port)
	if strings.TrimSpace(material.IssuerFingerprint) != "" && strings.TrimSpace(material.CABundlePEM) != "" {
		result.CACacheFile = "server-agent-ca.pem"
		result.CAPEM = material.CABundlePEM
	}
	return result, true
}

// requestOrigin reconstructs the scheme://host the client used. The bundled nginx sets
// `Host $host` (the real public host) + `X-Forwarded-Proto $scheme`; the mesh listener
// is reached directly (plain http). A chain of proxies sends X-Forwarded-Proto as a
// comma-separated list whose first entry is the client-facing scheme: that entry,
// trimmed and lowercased, is used when it is http or https. Without a forwarded proto,
// or with any other value, r.TLS decides.
func requestOrigin(r *http.Request) string {
	first, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Proto"), ",")
	scheme := strings.ToLower(strings.TrimSpace(first))
	if scheme != "http" && scheme != "https" {
		if r.TLS != nil {
			scheme = "https"
		} else {
			scheme = "http"
		}
	}
	return scheme + "://" + r.Host
}

// buildAgentConfigJSON produces the annotated (JSONC) server-agent.json. The agent's
// config loader strips whole-line // comments before parsing, so the comments are
// the operator's primary documentation for this file -- an operator who downloads
// it reads nothing else before starting the agent.
//
// Every key the agent can read belongs here, at its own default, with a comment
// saying what the value does AND what its empty value means -- the two are not the
// same thing per key, which is the whole reason the comments exist:
// runtime_allowed_binaries empty means NOTHING may start, while
// runtime_allowed_dirs empty means ANY work_dir is accepted.
//
// This text is duplicated, unavoidably (two languages, two Go modules), in the
// frontend's buildServerAgentConfig (AgentTokenSection.tsx) behind the portal's
// download button. Neither copy can import the other, so both are held to one
// generated golden -- server-agent/testdata/server-agent.config.jsonc -- byte for
// byte, and that golden's key set is checked against every json tag on the agent's
// own fileConfig by reflection. See the golden's doc in agent_binaries_test.go for
// the full chain and how to regenerate it.
func buildAgentConfigJSON(material agentConfigMaterial, token, agentKey string) string {
	gw, _ := json.Marshal(material.GatewayURL)
	caFile, _ := json.Marshal(material.CAFile)
	caCacheFile, _ := json.Marshal(material.CACacheFile)
	caPEM, _ := json.Marshal(material.CAPEM)
	tok, _ := json.Marshal(token)
	key, _ := json.Marshal(agentKey)
	return `{
  // The gateway base URL the agent sends telemetry to (origin only, no path).
  // Required. Example: https://gateway.example.com. Under a NetBird-only
  // restriction, use the gateway's mesh URL here instead.
  "gateway_url": ` + string(gw) + `,

  // The per-server agent bearer token, shown once when generated in the portal.
  // It identifies this server to the gateway. Required. Keep this file private
  // (e.g. chmod 600) because it holds the token.
  "token": ` + string(tok) + `,

  // A random local secret (64 hex characters = 32 bytes) generated with this
  // file. The agent derives per-purpose subkeys from it; it never leaves this
  // host and is never sent to the gateway. Keep this file private. Empty
  // disables the features that need it.
  "agent_key": ` + string(key) + `,

  // Telemetry transport: "websocket" (default; one persistent connection, cheap
  // for high-frequency sending) or "post" (one HTTP POST per sample).
  "transport": "websocket",

  // Collection cadence as a Go duration, e.g. "500ms", "1s", "5s". Clamped up to
  // a 250ms floor. Default "1s".
  "interval": "1s",

  // POST-mode re-send cadence for the static hardware inventory (self-heals a
  // gateway restart). Floored at "1m"; ignored under the websocket transport.
  // Default "30m".
  "system_report_interval": "30m",

  // Optional inference /metrics (Prometheus) URL to scrape for active/queued
  // request counts. Empty disables it.
  "metrics_url": "",

  // Optional endpoint polled each cycle for currently-loaded models, e.g.
  // "/running" for llama-swap, "/props" for llama.cpp, "/v1/models" for vLLM.
  // Empty disables it.
  "model_status_url": "",

  // How to parse model_status_url: "openai" | "llama_swap" | "llama_cpp" |
  // "litellm" | "" or "auto" (tolerant union of all shapes). Empty = auto.
  "model_status_format": "",

  // Optional LibreHardwareMonitor Remote Web Server /data.json URL for CPU (and
  // best-effort system) power watts. Empty disables it.
  "lhm_url": "",

  // Optional powercap root for CPU power, e.g. a Proxmox hostpower virtiofs
  // mount carrying this VM's share of the host CPU package power. Read on
  // Linux and Windows (Windows: the virtiofs drive root, e.g. drive Z);
  // ignored on macOS. Empty = /sys/class/powercap on Linux, off on Windows.
  "powercap_root": "",

  // Optional hostpower HTTP endpoint on the Proxmox host (e.g.
  // http://<host>:9873). Empty disables it. Without a token the host
  // identifies this VM by its network port (MAC mode).
  "hostpower_url": "",

  // Optional per-VM token for the hostpower HTTP endpoint (token mode).
  // Create it on the host with: server-agent hostpower token create <vmid>
  "hostpower_token": "",

  // Optional SHA-256 fingerprint of the hostpower TLS certificate, used
  // with an https:// hostpower_url. Print it on the host with:
  // server-agent hostpower tls fingerprint
  "hostpower_tls_fingerprint": "",

  // Unix socket of the privileged "server-agent helper" (Linux only), which
  // lets an agent that does not run as root report CPU/system watts and
  // memory modules like a root agent. Empty = /run/op-agent-helper/agent.sock
  // on Linux; "off" disables it. Ignored on macOS and Windows.
  "helper_socket": "",

  // Certificate installation mode: "off" (default, never fetch a certificate),
  // "files" (write fullchain/cert/chain/ca/privkey into cert_dir and run
  // cert_reload_command on change), or "proxy" (everything "files" does, and
  // additionally runs the agent-side TLS-terminating reverse proxy: it serves
  // the routes the gateway publishes -- merged with cert_proxy_routes below --
  // with the installed leaf). cert_dir is required when this is not "off".
  "cert_mode": "off",

  // Directory certificate files are written to. Required when cert_mode is not
  // "off".
  "cert_dir": "",

  // Local command run after a changed certificate is fully installed on disk.
  // This value comes ONLY from this local file -- the gateway can never deliver
  // a command to run. On Windows, keep the value quote-free (no embedded quotes).
  "cert_reload_command": "",

  // Certificate poll cadence as a Go duration, e.g. "15m". Empty or "0"/"0s" means
  // automatic (websocket transport polls every 6h, post every 15m). A configured
  // positive value below "1m" is clamped up to "1m".
  "cert_poll_interval": "",

  // Local routes for the cert_mode "proxy" listener, each an object
  // {"listen": <port>, "upstream": "http://host:port"}. Config-file only: no
  // env var, no flag. Empty (the default) means the agent serves only the
  // routes the gateway publishes. Ignored unless cert_mode is "proxy".
  "cert_proxy_routes": [],

  // How a cert_proxy_routes entry is merged with a gateway-published route on
  // the SAME listen port: "fallback" (the default; the local route fills only
  // a port the gateway did not publish) or "override" (the local route wins).
  // Empty resolves to "fallback".
  "cert_proxy_routes_mode": "fallback",

  // Optional operator-managed CA bundle. Generated configs leave this empty;
  // the agent never writes this file.
  "ca_file": ` + string(caFile) + `,

  // Optional agent-managed CA cache, relative to this config file when not
  // absolute. Self-signed gateway configs use "server-agent-ca.pem".
  "ca_cache_file": ` + string(caCacheFile) + `,

  // Optional inline CA bootstrap bundle. Present only when the gateway's
  // currently served leaf is signed by the internal CA.
  "ca_pem": ` + string(caPEM) + `,

  // Where the agent-managed model runtime's launch specs come from: "gateway"
  // (the default -- fetched from the portal-maintained runtime-config
  // endpoint) or "file" (read from runtime_config below and reported upward
  // read-only, so the portal shows them but cannot change them).
  "runtime_source": "gateway",

  // Path to the local runtime-config JSON file. REQUIRED when runtime_source
  // is "file"; never read otherwise. Relative to this config file when not
  // absolute.
  "runtime_config": "",

  // Absolute paths a launch spec's "binary" must match EXACTLY -- compared
  // byte for byte, so spell each one as the spec does:
  // "/opt/llama/llama-server" on POSIX, "C:/llama/llama-server.exe" on
  // Windows (forward slashes; a backslash would need JSON escaping).
  // EMPTY (the default) MEANS NOTHING MAY START -- a deliberate hard refusal,
  // not a permissive default: every spec reports not_permitted until its
  // binary is listed here. Comes ONLY from this local file, and it is the
  // operator's half of the contract: the gateway decides when and how a model
  // process runs, this list decides whether it may run at all.
  // A binary INSIDE a WSL2 distro is an entry of the form
  // wsl://<distro>/<absolute Linux path>, for example
  // "wsl://Ubuntu-24.04/home/ai/vllm-env/bin/vllm" (lowercase scheme, forward
  // slashes). Such an entry permits only specs that run in that distro, and
  // native specs ignore it. A malformed one permits nothing and is reported
  // in the agent log at startup.
  "runtime_allowed_binaries": [],

  // Permitted "work_dir" prefixes for launch specs. Empty (the default) means
  // ANY work_dir is accepted -- deliberately the inverse of the list above,
  // so an operator who does not care need not enumerate the filesystem. A
  // spec that sets no work_dir runs in the directory its binary lives in
  // (which is on the allowlist above, so it is trusted), whether or not this
  // list is set. A bare entry, or a trailing "/*" ("/srv/models" and
  // "/srv/models/*" are the same), permits that directory and its whole
  // subtree; it is not a glob. Containment is a lexical path-prefix check that
  // does not resolve symlinks: defense in depth, not the boundary.
  // An entry of the form wsl://<distro>/<absolute Linux path> (for example
  // "wsl://Ubuntu-24.04/srv/models/*") bounds the work_dir of WSL specs in
  // that distro only; with no entry for a distro, any absolute work_dir is
  // accepted there, unless runtime_allow_binary_dirs below restricts it to the
  // binary directories or a malformed wsl: entry in this list keeps WSL
  // work_dir containment on (then only well-formed entries permit one).
  "runtime_allowed_dirs": [],

  // Directories, besides a runtime spec's own ${CONFIG_DIR}, from which the
  // agent may tail the log files that spec declares (log_files) for the
  // portal's runtime log dialog. Empty (the default) means ONLY the spec's own
  // ${CONFIG_DIR} -- fail closed, deliberately the inverse of
  // runtime_allowed_dirs above (empty there means ANY work_dir), which is why
  // that list is not reused. Comes ONLY from this local file (or
  // OP_AGENT_RUNTIME_ALLOWED_LOG_DIRS); the gateway can never widen it. A bare
  // entry, or a trailing "/*" ("/var/log/models" and "/var/log/models/*" are
  // the same), permits that directory and its whole subtree; it is not a
  // glob. wsl://<distro>/<absolute Linux path> entries name a WSL distro.
  "runtime_allowed_log_dirs": [],

  // When true, each runtime_allowed_binaries entry's PARENT directory is
  // treated as an allowed work_dir prefix WITHOUT listing it in
  // runtime_allowed_dirs above -- convenient when a model's work_dir sits
  // beside its binary. false (the default) leaves work_dir handling unchanged.
  // NOTE: turning this on while runtime_allowed_dirs is empty flips work_dir
  // from "any is accepted" to "only the binary directories and their subtrees"
  // (a spec that sets no work_dir still runs beside its binary either way).
  "runtime_allow_binary_dirs": false,

  // When true, a binary this agent installed itself through a verified copy
  // job may start without being listed in runtime_allowed_binaries -- but only
  // while every file of its package (the binary and its libraries) still
  // matches the hashes recorded at install time, checked before every start.
  // Takes effect only together with install_binaries_dir. false (the default)
  // permits nothing beyond runtime_allowed_binaries. Comes ONLY from this local
  // file (or OP_AGENT_RUNTIME_ALLOW_INSTALLED_BINARIES); the gateway can never
  // turn it on.
  "runtime_allow_installed_binaries": false,

  // Path of the wsl.exe the agent launches WSL2-hosted model processes through
  // (a launch spec whose execution mode is "wsl"). Empty (the default) means
  // C:\Program Files\WSL\wsl.exe on Windows and "WSL not configured"
  // elsewhere, in which case every WSL spec is refused. Comes ONLY from this
  // local file.
  "runtime_wsl_exe": "",

  // The distro user every WSL process runs as (wsl.exe -u). No default: empty
  // refuses every WSL spec. "root" is refused too -- the agent never hands a
  // gateway-supplied command line or environment to a root process.
  // WSL models also need networkingMode=mirrored under [wsl2] in the Windows
  // user's %UserProfile%\.wslconfig (then wsl --shutdown): the agent reaches
  // them at 127.0.0.1:<port> from Windows, and in a live test the default NAT
  // mode did not forward that port, so the spec stayed "starting" until its
  // startup timeout. See the server-agent README, "WSL2 workloads".
  "runtime_wsl_user": "",

  // Where the last known-good runtime-config document from the gateway is
  // cached, so the agent can start (and keep) model processes before its first
  // successful gateway contact. Empty (the default) means
  // "server-agent-runtime.cache.json" next to the agent binary; a relative
  // value is resolved beside this config file.
  "runtime_cache": "",

  // Base directory the agent writes the config files a model's runtime spec
  // asks for, one subdirectory per spec. This value comes ONLY from this local
  // file: the gateway supplies a file's relative name and content, never where
  // on this host it is written. Point it at a directory of your choosing to
  // keep these files out of the agent's own directory. Empty (the default)
  // means "server-agent-config-files" next to the agent binary; a relative
  // value is resolved beside this config file.
  "config_files_dir": "",

  // Bind host for the agent-managed model runtime's router port -- the port the
  // gateway sends inference requests to for a server_agent application. This
  // value comes ONLY from this local file: the gateway supplies the router's
  // PORT, never its bind host. Empty (the default) means derive one from the
  // mesh leaf installed in cert_dir, and ALL INTERFACES -- with a warning in
  // the agent log -- when there is none, which is what the empty cert_dir this
  // file ships with gives you. Set it explicitly (the mesh IP, or
  // "127.0.0.1") on any host that is not mesh-only.
  "runtime_router_bind": "",

  // How much of each managed model process's stdout+stderr this agent keeps
  // in memory, in BYTES, so an operator can read it AFTER the fact -- the
  // buffer belongs to the SPEC and outlives the process, so a crashed model's
  // output is still there when its log view is opened, and a restart appends
  // with a visible boundary marker instead of wiping the history. 0 (the
  // default) means 1048576 (1 MiB), enough for a full model startup plus its
  // context; anything below 65536 is raised to it. Kept in RAM only and NEVER
  // written to disk -- this content can include prompt text.
  "runtime_log_buffer_bytes": 0,

  // Ceiling on the SUM of those buffers across every spec, in BYTES, so a
  // server with twenty specs is not twenty times the number above. 0 (the
  // default) means 16777216 (16 MiB). It is a hard bound over every ring --
  // the process output and each declared log file have one of their own --
  // kept by dropping whole specs nobody is watching, least-recently-written
  // first. Raised to at least the number above plus 4 x 64 KiB.
  "runtime_log_buffer_total_bytes": 0,

  // Absolute directory for storage-server binaries. File or environment only
  // (OP_AGENT_STORAGE_BINARIES_DIR), no flag. Empty (the default) means not
  // configured. When set, this server keeps its catalog of binary packages
  // here (uploads and Hugging Face imports, plus their staging), serves them
  // to copy targets through the storage listener and deletes them on request;
  // its volume is also reported in the disk telemetry.
  "storage_binaries_dir": "",

  // Absolute directory for storage-server models. File or environment only
  // (OP_AGENT_STORAGE_MODELS_DIR), no flag. Empty (the default) means not
  // configured. Like storage_binaries_dir, for model packages.
  "storage_models_dir": "",

  // Absolute directory for installed binaries on this server. File or
  // environment only (OP_AGENT_INSTALL_BINARIES_DIR), no flag. Empty (the
  // default) means not configured. When set, binary packages copied from a
  // storage server are installed here (recorded in the install ledger next to
  // the runtime cache) and can be deleted through the portal; they run only
  // with runtime_allow_installed_binaries. Keep it writable by the agent's
  // account only. Its volume is also reported in the disk telemetry.
  "install_binaries_dir": "",

  // Absolute directory for installed models on this server. File or
  // environment only (OP_AGENT_INSTALL_MODELS_DIR), no flag. Empty (the
  // default) means not configured. Like install_binaries_dir, for model
  // packages copied from a storage server.
  "install_models_dir": "",

  // Run install scripts of binary packages. File or environment only
  // (OP_AGENT_INSTALL_ALLOW_SCRIPTS), no flag. false (the default) refuses
  // every package whose op-package.json names an install script. When true,
  // the script runs with sh at the package's final path, with a minimal
  // environment and network access, never as root (the agent refuses scripts
  // while it runs as uid 0, and never runs them natively on Windows). Needs
  // install_binaries_dir.
  "install_allow_scripts": false,

  // Upper bound for one install script's run, a Go duration. File or
  // environment only (OP_AGENT_INSTALL_SCRIPT_TIMEOUT), no flag. Empty means
  // the default 2h; valid 1m..24h (anything else fails startup). A script
  // still running then is killed and the install fails.
  "install_script_timeout": "2h",

  // Install roots inside WSL distros (Windows only), as
  // wsl://<distro>/<absolute Linux path> entries, at most one per distro.
  // File or environment only (OP_AGENT_INSTALL_WSL_ROOTS, comma-separated), no
  // flag. Empty (the default) means no WSL install target. Each root holds
  // binaries/, models/ and its own .staging/; a copy into it is pulled and
  // staged in the native install directory of its kind first, which must be
  // set. Needs runtime_wsl_exe, a runtime_wsl_user other than root and an
  // install_wsl_helpers entry for the distro.
  "install_wsl_roots": [],

  // The install helper per WSL install root's distro: the Linux build of this
  // agent inside the distro, as wsl://<distro>/<absolute Linux path>. File or
  // environment only (OP_AGENT_INSTALL_WSL_HELPERS, comma-separated), no flag.
  // Empty (the default) means none; every install_wsl_roots distro needs
  // exactly one, and every entry needs a root.
  "install_wsl_helpers": [],

  // Bind host of the storage-server listener. File or environment only
  // (OP_AGENT_STORAGE_LISTEN), no flag. Empty (the default) means the agent
  // derives it from its gateway-issued certificate, else all interfaces with
  // a warning (without a certificate only mesh or loopback peers are
  // accepted). Only used when storage_binaries_dir or storage_models_dir is
  // set.
  "storage_listen": "",

  // TCP port of the storage-server listener. File or environment only
  // (OP_AGENT_STORAGE_LISTEN_PORT), no flag. Default 8700 when absent; valid 1..65535 (an explicit 0 is
  // refused).
  "storage_listen_port": 8700,

  // NAME of the environment variable holding the Hugging Face access token
  // (never the token itself). File or environment only
  // (OP_AGENT_STORAGE_HF_TOKEN_ENV), no flag. Empty (the default) means no
  // token: only public repositories can be fetched.
  "storage_hf_token_env": "",

  // Hugging Face base URL used for storage downloads. File or environment only
  // (OP_AGENT_STORAGE_HF_ENDPOINT), no flag. Must be an absolute http(s) URL;
  // empty means the default https://huggingface.co.
  // Credentials, a query or a fragment in the URL are refused.
  "storage_hf_endpoint": "https://huggingface.co",

  // Maximum parallel storage transfers. File or environment only
  // (OP_AGENT_STORAGE_MAX_CONCURRENT_TRANSFERS), no flag. Default 2 when
  // absent; valid 1..16 (an explicit 0 is refused).
  "storage_max_concurrent_transfers": 2,

  // Aggregate rate cap for storage transfers in Mbit/s. File or environment
  // only (OP_AGENT_STORAGE_MAX_TRANSFER_MBPS), no flag. 0 (the default) means
  // unlimited.
  "storage_max_transfer_mbps": 0,

  // Absolute store directory of the storage mirror (pypi and other package
  // indexes for offline installs). File or environment only
  // (OP_AGENT_MIRROR_DIR), no flag. Empty (the default) means this server
  // serves no mirror. Needs storage_binaries_dir or storage_models_dir, and
  // must not be, contain or lie inside a storage or install directory. Its
  // volume is also reported in the disk telemetry.
  "mirror_dir": "",

  // Let the mirror fetch from the internet. File or environment only
  // (OP_AGENT_MIRROR_ALLOW_INTERNET), no flag. false (the default) serves
  // only what the store already holds, whatever the gateway says; the mirror
  // goes online only while this AND the gateway's internet setting are on.
  "mirror_allow_internet": false,

  // Local size cap of the mirror store in bytes. File or environment only
  // (OP_AGENT_MIRROR_MAX_BYTES), no flag. 0 (the default) means no local
  // cap (the gateway's retention cap still applies); negative is refused.
  "mirror_max_bytes": 0,

  // Absolute path of the uv binary pypi prefill runs. File or environment
  // only (OP_AGENT_MIRROR_TOOL_UV), no flag. Empty (the default) means none:
  // pypi prefill entries fail until it is set.
  "mirror_tool_uv": "",

  // Absolute path of the apt-get binary apt prefill runs; it counts only on
  // a Debian-family storage server. File or environment only
  // (OP_AGENT_MIRROR_TOOL_APT_GET), no flag. Empty (the default) means none:
  // apt prefill entries fail until it is set.
  "mirror_tool_apt_get": "",

  // Run the mirror client: a local forwarder that routes pip and uv to the
  // storage servers' mirror. File or environment only
  // (OP_AGENT_MIRROR_CLIENT), no flag. false (the default) means no
  // forwarder and no generated client config on this server.
  "mirror_client": false,

  // Port of the mirror client's forwarder, which listens on loopback and,
  // with container access, also on the docker0 bridge. File or environment
  // only (OP_AGENT_MIRROR_CLIENT_PORT), no flag. Default 7480 when absent;
  // valid 1024..65535 (anything else, an explicit 0 included, is refused).
  "mirror_client_port": 7480,

  // First port of the mirror client's per-source OCI listeners: an oci source
  // with a port offset listens on 127.0.0.1 (and, with container access, the
  // docker0 bridge) at this port plus its offset, as a registry mirror for
  // docker. File or environment only (OP_AGENT_MIRROR_CLIENT_OCI_BASE_PORT),
  // no flag. Default 7481 when absent; valid 1024..65535 (anything else, an
  // explicit 0 included, is refused). A source whose port equals
  // mirror_client_port is reported down, not refused.
  "mirror_client_oci_base_port": 7481,

  // Skip TLS certificate verification. Self-signed dev gateways only. Default false.
  "tls_insecure": false,

  // Verbose mode: emit detailed debug logs to stderr. Default false.
  "verbose": false
}
`
}
