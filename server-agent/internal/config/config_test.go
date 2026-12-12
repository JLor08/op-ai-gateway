// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package config

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"op-ai-server-agent/internal/collector"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// captureWarn redirects the default slog logger to a buffer at Warn level for the
// duration of the test (mirrors internal/collector/power_logging_test.go's
// captureDebug), restoring the previous logger afterward.
func captureWarn(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// warnLineCount counts non-empty output lines in buf — each slog.TextHandler
// record is exactly one line, so this is an exact call count.
func warnLineCount(buf *bytes.Buffer) int {
	n := 0
	for _, ln := range strings.Split(buf.String(), "\n") {
		if strings.TrimSpace(ln) != "" {
			n++
		}
	}
	return n
}

// writeConfig writes a JSON config file in a temp dir and returns its path.
func writeConfig(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "server-agent.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return p
}

func TestLoadFromConfigFile(t *testing.T) {
	getenv := func(string) string { return "" }
	path := writeConfig(t, `{"gateway_url":"https://file.example","token":"file-token","interval":"7s","tls_insecure":true}`)

	cfg, err := Load([]string{"-config", path}, getenv)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.GatewayURL != "https://file.example" {
		t.Errorf("GatewayURL = %q, want the file value", cfg.GatewayURL)
	}
	if cfg.Token != "file-token" {
		t.Errorf("Token = %q, want the file value", cfg.Token)
	}
	if cfg.Interval != 7*time.Second {
		t.Errorf("Interval = %v, want 7s (from file)", cfg.Interval)
	}
	if !cfg.TLSInsecure {
		t.Errorf("TLSInsecure = false, want true (from file)")
	}
}

func TestEnvOverridesConfigFile(t *testing.T) {
	path := writeConfig(t, `{"gateway_url":"https://file.example","token":"file-token","interval":"7s"}`)
	getenv := func(k string) string {
		if k == "OP_AGENT_GATEWAY_URL" {
			return "https://env.example"
		}
		return ""
	}
	cfg, err := Load([]string{"-config", path}, getenv)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.GatewayURL != "https://env.example" {
		t.Errorf("GatewayURL = %q, want the ENV value (env > file)", cfg.GatewayURL)
	}
	if cfg.Token != "file-token" {
		t.Errorf("Token = %q, want the file value (env did not set it)", cfg.Token)
	}
}

func TestFlagOverridesEnvAndConfigFile(t *testing.T) {
	path := writeConfig(t, `{"gateway_url":"https://file.example","token":"file-token"}`)
	getenv := func(k string) string {
		if k == "OP_AGENT_GATEWAY_URL" {
			return "https://env.example"
		}
		return ""
	}
	cfg, err := Load([]string{"-config", path, "-gateway-url=https://flag.example"}, getenv)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.GatewayURL != "https://flag.example" {
		t.Errorf("GatewayURL = %q, want the FLAG value (flag > env > file)", cfg.GatewayURL)
	}
}

func TestConfigFileViaEnvPath(t *testing.T) {
	path := writeConfig(t, `{"gateway_url":"https://file.example","token":"file-token"}`)
	getenv := func(k string) string {
		if k == "OP_AGENT_CONFIG" {
			return path
		}
		return ""
	}
	cfg, err := Load(nil, getenv)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.GatewayURL != "https://file.example" || cfg.Token != "file-token" {
		t.Errorf("config via OP_AGENT_CONFIG not loaded: %+v", cfg)
	}
}

func TestVerboseResolution(t *testing.T) {
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	noenv := func(string) string { return "" }

	// default: off
	if cfg, err := Load(base, noenv); err != nil || cfg.Verbose {
		t.Fatalf("default Verbose = %v (err %v), want false", cfg.Verbose, err)
	}
	// -v flag
	if cfg, err := Load(append([]string{"-v"}, base...), noenv); err != nil || !cfg.Verbose {
		t.Fatalf("-v Verbose = %v (err %v), want true", cfg.Verbose, err)
	}
	// --verbose alias
	if cfg, err := Load(append([]string{"-verbose"}, base...), noenv); err != nil || !cfg.Verbose {
		t.Fatalf("-verbose Verbose = %v (err %v), want true", cfg.Verbose, err)
	}
	// env
	envOn := func(k string) string {
		if k == "OP_AGENT_VERBOSE" {
			return "true"
		}
		return ""
	}
	if cfg, err := Load(base, envOn); err != nil || !cfg.Verbose {
		t.Fatalf("env OP_AGENT_VERBOSE Verbose = %v (err %v), want true", cfg.Verbose, err)
	}
	// config file
	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x","verbose":true}`)
	if cfg, err := Load([]string{"-config", path}, noenv); err != nil || !cfg.Verbose {
		t.Fatalf("config verbose Verbose = %v (err %v), want true", cfg.Verbose, err)
	}
}

func TestMalformedConfigFileErrors(t *testing.T) {
	path := writeConfig(t, `{ this is not json `)
	if _, err := Load([]string{"-config", path}, func(string) string { return "" }); err == nil {
		t.Fatal("expected an error for malformed config JSON")
	}
}

func TestExplicitMissingConfigErrors(t *testing.T) {
	getenv := func(string) string { return "" }
	// An explicitly-requested config that does not exist is an error...
	if _, err := Load([]string{"-config", filepath.Join(t.TempDir(), "nope.json")}, getenv); err == nil {
		t.Fatal("expected an error for an explicitly-requested missing config")
	}
	// ...but a missing DEFAULT (next-to-binary) file is fine: point the default at
	// a temp dir with no config and confirm Load falls through to env.
	orig := executable
	t.Cleanup(func() { executable = orig })
	executable = func() (string, error) { return filepath.Join(t.TempDir(), "server-agent"), nil }
	cfg, err := Load(nil, func(k string) string {
		switch k {
		case "OP_AGENT_GATEWAY_URL":
			return "https://env.example"
		case "OP_AGENT_TOKEN":
			return "env-token"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("Load with a missing default config should succeed via env: %v", err)
	}
	if cfg.GatewayURL != "https://env.example" {
		t.Errorf("GatewayURL = %q, want env value", cfg.GatewayURL)
	}
}

// Regression guard: the flag package prints non-empty string-flag DEFAULTS in
// its usage text (on -h or a bad flag). The bearer token must therefore NEVER be
// the -token flag's default, or it leaks to stderr (journald/docker logs/CI).
func TestLoadDoesNotLeakTokenInUsage(t *testing.T) {
	const secret = "SECRET-TOKEN-abc123"
	getenv := func(k string) string {
		switch k {
		case "OP_AGENT_TOKEN":
			return secret
		case "OP_AGENT_GATEWAY_URL":
			return "http://gw.example.test"
		}
		return ""
	}

	// The FlagSet's default Output() is os.Stderr, read at print time — redirect
	// it so we can inspect the usage dump.
	old := os.Stderr
	r, w, _ := os.Pipe()
	os.Stderr = w
	_, err := Load([]string{"-h"}, getenv) // -h triggers the usage print
	_ = w.Close()
	os.Stderr = old
	out, _ := io.ReadAll(r)

	if err == nil {
		t.Fatalf("Load(-h) should return a (help) error")
	}
	if strings.Contains(string(out), secret) {
		t.Fatalf("bearer token leaked into usage/stderr output:\n%s", out)
	}
	// The env-fallback must still work when the flag is absent.
	cfg, err := Load(nil, getenv)
	if err != nil {
		t.Fatalf("Load(nil): %v", err)
	}
	if cfg.Token != secret {
		t.Fatalf("Token = %q, want the env value (env fallback broken)", cfg.Token)
	}
}

func TestLoadFromEnvDefaults(t *testing.T) {
	env := map[string]string{
		"OP_AGENT_GATEWAY_URL": "https://gw.example.test",
		"OP_AGENT_TOKEN":       "secret-token",
	}
	getenv := func(k string) string { return env[k] }

	cfg, err := Load(nil, getenv)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.GatewayURL != "https://gw.example.test" {
		t.Errorf("GatewayURL = %q, want https://gw.example.test", cfg.GatewayURL)
	}
	if cfg.Token != "secret-token" {
		t.Errorf("Token = %q, want secret-token", cfg.Token)
	}
	if cfg.Interval != 1*time.Second {
		t.Errorf("Interval = %v, want 1s (default)", cfg.Interval)
	}
}

func TestFlagsOverrideEnv(t *testing.T) {
	env := map[string]string{
		"OP_AGENT_GATEWAY_URL": "https://gw.example.test",
		"OP_AGENT_TOKEN":       "secret-token",
		"OP_AGENT_INTERVAL":    "3s",
	}
	getenv := func(k string) string { return env[k] }

	cfg, err := Load([]string{"-interval=10s"}, getenv)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Interval != 10*time.Second {
		t.Errorf("Interval = %v, want 10s (flag overrides env)", cfg.Interval)
	}
}

func TestValidateRejectsMissing(t *testing.T) {
	getenv := func(string) string { return "" }

	// missing token
	if _, err := Load([]string{"-gateway-url=https://gw.example.test"}, getenv); err == nil {
		t.Error("expected error for missing token")
	}
	// bad (non-absolute) URL
	if _, err := Load([]string{"-gateway-url=notaurl", "-token=x"}, getenv); err == nil {
		t.Error("expected error for bad gateway URL")
	}
	// interval 0: no longer an error; falls back to the 1s default.
	if cfg, err := Load([]string{"-gateway-url=https://gw.example.test", "-token=x", "-interval=0s"}, getenv); err != nil || cfg.Interval != 1*time.Second {
		t.Errorf("interval 0 -> Interval=%v err=%v, want 1s default", cfg.Interval, err)
	}
}

func TestTransportResolution(t *testing.T) {
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	noenv := func(string) string { return "" }

	// default: websocket
	if cfg, err := Load(base, noenv); err != nil || cfg.Transport != "websocket" {
		t.Fatalf("default Transport = %q (err %v), want websocket", cfg.Transport, err)
	}
	// flag can still select post
	if cfg, err := Load(append([]string{"-transport=post"}, base...), noenv); err != nil || cfg.Transport != "post" {
		t.Fatalf("-transport=post -> %q (err %v)", cfg.Transport, err)
	}
	// flag
	if cfg, err := Load(append([]string{"-transport=websocket"}, base...), noenv); err != nil || cfg.Transport != "websocket" {
		t.Fatalf("-transport=websocket -> %q (err %v)", cfg.Transport, err)
	}
	// env
	env := func(k string) string {
		if k == "OP_AGENT_TRANSPORT" {
			return "websocket"
		}
		return ""
	}
	if cfg, err := Load(base, env); err != nil || cfg.Transport != "websocket" {
		t.Fatalf("env OP_AGENT_TRANSPORT -> %q (err %v)", cfg.Transport, err)
	}
	// invalid rejected
	if _, err := Load(append([]string{"-transport=grpc"}, base...), noenv); err == nil {
		t.Fatal("expected error for invalid transport")
	}
}

func TestConfigFileWithLineComments(t *testing.T) {
	// Whole-line // comments must be tolerated (the portal-generated config is
	// annotated), while a // inside a value (https:// URL) must be preserved.
	path := writeConfig(t, `{
  // the gateway base URL
  "gateway_url": "https://file.example",
  // the per-server agent token
  "token": "file-token",
  // telemetry transport
  "transport": "post"
}`)
	cfg, err := Load([]string{"-config=" + path}, func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load with comments: %v", err)
	}
	if cfg.GatewayURL != "https://file.example" {
		t.Fatalf("GatewayURL = %q, want https://file.example (the // in https:// must survive)", cfg.GatewayURL)
	}
	if cfg.Token != "file-token" || cfg.Transport != "post" {
		t.Fatalf("Token/Transport = %q/%q, want file-token/post", cfg.Token, cfg.Transport)
	}
}

func TestTransportFromConfigFile(t *testing.T) {
	path := writeConfig(t, `{"gateway_url":"https://file.example","token":"file-token","transport":"websocket"}`)
	cfg, err := Load([]string{"-config=" + path}, func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Transport != "websocket" {
		t.Fatalf("Transport = %q, want websocket (from file)", cfg.Transport)
	}
}

func TestIntervalFloorClamp(t *testing.T) {
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	noenv := func(string) string { return "" }

	// below the floor -> clamped to 250ms
	if cfg, err := Load(append([]string{"-interval=50ms"}, base...), noenv); err != nil || cfg.Interval != 250*time.Millisecond {
		t.Fatalf("-interval=50ms -> %v (err %v), want 250ms", cfg.Interval, err)
	}
	// exactly at the floor -> unchanged
	if cfg, err := Load(append([]string{"-interval=250ms"}, base...), noenv); err != nil || cfg.Interval != 250*time.Millisecond {
		t.Fatalf("-interval=250ms -> %v (err %v)", cfg.Interval, err)
	}
	// above the floor -> unchanged
	if cfg, err := Load(append([]string{"-interval=1s"}, base...), noenv); err != nil || cfg.Interval != time.Second {
		t.Fatalf("-interval=1s -> %v (err %v)", cfg.Interval, err)
	}
}

func TestLHMURLResolution(t *testing.T) {
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	noenv := func(string) string { return "" }

	// default: empty (disabled)
	if cfg, err := Load(base, noenv); err != nil || cfg.LHMURL != "" {
		t.Fatalf("default LHMURL = %q (err %v), want \"\"", cfg.LHMURL, err)
	}
	// flag
	if cfg, err := Load(append([]string{"-lhm-url=http://flag:8085/data.json"}, base...), noenv); err != nil || cfg.LHMURL != "http://flag:8085/data.json" {
		t.Fatalf("-lhm-url LHMURL = %q (err %v)", cfg.LHMURL, err)
	}
	// env
	envURL := func(k string) string {
		if k == "OP_AGENT_LHM_URL" {
			return "http://env:8085/data.json"
		}
		return ""
	}
	if cfg, err := Load(base, envURL); err != nil || cfg.LHMURL != "http://env:8085/data.json" {
		t.Fatalf("env OP_AGENT_LHM_URL LHMURL = %q (err %v)", cfg.LHMURL, err)
	}
	// config file
	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x","lhm_url":"http://file:8085/data.json"}`)
	if cfg, err := Load([]string{"-config", path}, noenv); err != nil || cfg.LHMURL != "http://file:8085/data.json" {
		t.Fatalf("config lhm_url LHMURL = %q (err %v)", cfg.LHMURL, err)
	}
}

func TestPowercapRootResolution(t *testing.T) {
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	noenv := func(string) string { return "" }
	env := func(k string) string {
		if k == "OP_AGENT_POWERCAP_ROOT" {
			return " /mnt/hp "
		}
		return ""
	}

	if cfg, err := Load(base, noenv); err != nil || cfg.PowercapRoot != "" {
		t.Fatalf("default PowercapRoot = %q (err %v), want \"\"", cfg.PowercapRoot, err)
	}
	if cfg, err := Load(append([]string{"-powercap-root=/run/op-hostpower"}, base...), noenv); err != nil || cfg.PowercapRoot != "/run/op-hostpower" {
		t.Fatalf("-powercap-root PowercapRoot = %q (err %v)", cfg.PowercapRoot, err)
	}
	if cfg, err := Load(base, env); err != nil || cfg.PowercapRoot != "/mnt/hp" {
		t.Fatalf("env OP_AGENT_POWERCAP_ROOT PowercapRoot = %q (err %v), want trimmed /mnt/hp", cfg.PowercapRoot, err)
	}
	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x","powercap_root":"/cfg"}`)
	if cfg, err := Load([]string{"-config", path}, noenv); err != nil || cfg.PowercapRoot != "/cfg" {
		t.Fatalf("config powercap_root PowercapRoot = %q (err %v)", cfg.PowercapRoot, err)
	}
	// precedence: flag > env > file
	if cfg, err := Load([]string{"-config", path, "-powercap-root=/flag"}, env); err != nil || cfg.PowercapRoot != "/flag" {
		t.Fatalf("flag over env/file PowercapRoot = %q (err %v)", cfg.PowercapRoot, err)
	}
	if cfg, err := Load([]string{"-config", path}, env); err != nil || cfg.PowercapRoot != "/mnt/hp" {
		t.Fatalf("env over file PowercapRoot = %q (err %v)", cfg.PowercapRoot, err)
	}
}

func TestSystemReportIntervalDefault(t *testing.T) {
	cfg, err := Load([]string{"-gateway-url", "http://gw", "-token", "t"}, func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.SystemReportInterval != 30*time.Minute {
		t.Fatalf("SystemReportInterval = %v, want 30m", cfg.SystemReportInterval)
	}
}

func TestSystemReportIntervalEnvAndFloor(t *testing.T) {
	env := map[string]string{
		"OP_AGENT_GATEWAY_URL":            "http://gw",
		"OP_AGENT_TOKEN":                  "t",
		"OP_AGENT_SYSTEM_REPORT_INTERVAL": "5s", // below the 1m floor -> clamped up
	}
	cfg, err := Load(nil, func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.SystemReportInterval != time.Minute {
		t.Fatalf("SystemReportInterval = %v, want 1m (floor)", cfg.SystemReportInterval)
	}
}

// --- Certificate installation config (Phase 2 distribution, Task 4) ---

func TestCertModeDefaultsToOff(t *testing.T) {
	cfg, err := Load([]string{"-gateway-url=https://gw.example", "-token=x"}, func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.CertMode != CertModeOff {
		t.Fatalf("CertMode = %q, want %q (default)", cfg.CertMode, CertModeOff)
	}
	if cfg.CertDir != "" || cfg.CertReloadCommand != "" {
		t.Fatalf("CertDir/CertReloadCommand = %q/%q, want empty defaults", cfg.CertDir, cfg.CertReloadCommand)
	}
	if cfg.CertPollInterval != 0 {
		t.Fatalf("CertPollInterval = %v, want 0 (automatic) by default", cfg.CertPollInterval)
	}
}

func TestCertModePrecedence(t *testing.T) {
	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x","cert_mode":"files","cert_dir":"/from-file"}`)
	// file only
	if cfg, err := Load([]string{"-config", path}, func(string) string { return "" }); err != nil || cfg.CertMode != "files" || cfg.CertDir != "/from-file" {
		t.Fatalf("file cert_mode/cert_dir = %q/%q (err %v), want files//from-file", cfg.CertMode, cfg.CertDir, err)
	}
	// env overrides file
	envOnly := func(k string) string {
		switch k {
		case "OP_AGENT_CERT_MODE":
			return "off"
		case "OP_AGENT_CERT_DIR":
			return "/from-env"
		}
		return ""
	}
	if cfg, err := Load([]string{"-config", path}, envOnly); err != nil || cfg.CertMode != "off" || cfg.CertDir != "/from-env" {
		t.Fatalf("env cert_mode/cert_dir = %q/%q (err %v), want off//from-env (env > file)", cfg.CertMode, cfg.CertDir, err)
	}
	// flag overrides env and file
	if cfg, err := Load([]string{"-config", path, "-cert-mode=proxy", "-cert-dir=/from-flag"}, envOnly); err != nil || cfg.CertMode != "proxy" || cfg.CertDir != "/from-flag" {
		t.Fatalf("flag cert_mode/cert_dir = %q/%q (err %v), want proxy//from-flag (flag > env > file)", cfg.CertMode, cfg.CertDir, err)
	}
}

func TestCertReloadCommandPrecedence(t *testing.T) {
	base := []string{"-gateway-url=https://gw.example", "-token=x", "-cert-mode=files", "-cert-dir=/certs"}
	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x","cert_reload_command":"systemctl reload nginx"}`)

	// file
	if cfg, err := Load(append([]string{"-config", path}, base...), func(string) string { return "" }); err != nil || cfg.CertReloadCommand != "systemctl reload nginx" {
		t.Fatalf("file CertReloadCommand = %q (err %v), want the file value", cfg.CertReloadCommand, err)
	}
	// env overrides file
	env := func(k string) string {
		if k == "OP_AGENT_CERT_RELOAD_COMMAND" {
			return "reload-from-env.sh"
		}
		return ""
	}
	if cfg, err := Load(append([]string{"-config", path}, base...), env); err != nil || cfg.CertReloadCommand != "reload-from-env.sh" {
		t.Fatalf("env CertReloadCommand = %q (err %v), want reload-from-env.sh (env > file)", cfg.CertReloadCommand, err)
	}
	// flag overrides env and file
	args := append(append([]string{"-config", path}, base...), "-cert-reload-command=reload-from-flag.sh")
	if cfg, err := Load(args, env); err != nil || cfg.CertReloadCommand != "reload-from-flag.sh" {
		t.Fatalf("flag CertReloadCommand = %q (err %v), want reload-from-flag.sh (flag > env > file)", cfg.CertReloadCommand, err)
	}
}

func TestCertPollIntervalPrecedence(t *testing.T) {
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x","cert_poll_interval":"2h"}`)

	if cfg, err := Load(append([]string{"-config", path}, base...), func(string) string { return "" }); err != nil || cfg.CertPollInterval != 2*time.Hour {
		t.Fatalf("file CertPollInterval = %v (err %v), want 2h", cfg.CertPollInterval, err)
	}
	env := func(k string) string {
		if k == "OP_AGENT_CERT_POLL_INTERVAL" {
			return "3h"
		}
		return ""
	}
	if cfg, err := Load(append([]string{"-config", path}, base...), env); err != nil || cfg.CertPollInterval != 3*time.Hour {
		t.Fatalf("env CertPollInterval = %v (err %v), want 3h (env > file)", cfg.CertPollInterval, err)
	}
	args := append(append([]string{"-config", path}, base...), "-cert-poll-interval=4h")
	if cfg, err := Load(args, env); err != nil || cfg.CertPollInterval != 4*time.Hour {
		t.Fatalf("flag CertPollInterval = %v (err %v), want 4h (flag > env > file)", cfg.CertPollInterval, err)
	}
}

func TestLoadResolvesRelativeCAPathsAgainstSelectedConfig(t *testing.T) {
	dir := t.TempDir()
	absCA := filepath.Join(t.TempDir(), "absolute-ca.pem")
	path := filepath.Join(dir, "selected-agent.json")
	body := `{"gateway_url":"https://gw.example","token":"x","ca_file":"operator.pem","ca_cache_file":"cache/server-agent-ca.pem"}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load([]string{"-config", path}, func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if want := filepath.Join(dir, "operator.pem"); cfg.CAFile != want {
		t.Errorf("CAFile = %q, want %q", cfg.CAFile, want)
	}
	if want := filepath.Join(dir, "cache", "server-agent-ca.pem"); cfg.CACacheFile != want {
		t.Errorf("CACacheFile = %q, want %q", cfg.CACacheFile, want)
	}

	cfg, err = Load([]string{"-config", path, "-ca-file", absCA}, func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load absolute CA path: %v", err)
	}
	if cfg.CAFile != absCA {
		t.Errorf("absolute CAFile = %q, want unchanged %q", cfg.CAFile, absCA)
	}
}

// TestLoadResolvesRelativeRuntimePathsAgainstSelectedConfig mirrors
// TestLoadResolvesRelativeCAPathsAgainstSelectedConfig: RuntimeConfigPath and
// RuntimeCachePath are files the agent reads/writes whose names typically
// come from the config file (RuntimeConfigPath is the closest analogue to
// CAFile/CACacheFile in this whole struct), so a relative value must be
// anchored beside the selected config file rather than left relative to the
// agent's process working directory (which, for a service, is typically
// "/" -- a relative runtime_cache would write into "/", and a relative
// runtime_config would simply never be found).
func TestLoadResolvesRelativeRuntimePathsAgainstSelectedConfig(t *testing.T) {
	dir := t.TempDir()
	absRuntimeConfig := filepath.Join(t.TempDir(), "absolute-runtime.json")
	path := filepath.Join(dir, "selected-agent.json")
	body := `{"gateway_url":"https://gw.example","token":"x","runtime_source":"file","runtime_config":"runtime.json","runtime_cache":"cache/runtime.cache.json"}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load([]string{"-config", path}, func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if want := filepath.Join(dir, "runtime.json"); cfg.RuntimeConfigPath != want {
		t.Errorf("RuntimeConfigPath = %q, want %q", cfg.RuntimeConfigPath, want)
	}
	if want := filepath.Join(dir, "cache", "runtime.cache.json"); cfg.RuntimeCachePath != want {
		t.Errorf("RuntimeCachePath = %q, want %q", cfg.RuntimeCachePath, want)
	}

	cfg, err = Load([]string{"-config", path, "-runtime-config", absRuntimeConfig}, func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load absolute runtime-config path: %v", err)
	}
	if cfg.RuntimeConfigPath != absRuntimeConfig {
		t.Errorf("absolute RuntimeConfigPath = %q, want unchanged %q", cfg.RuntimeConfigPath, absRuntimeConfig)
	}
}

func TestLoadCAFieldsRespectFlagEnvFilePrecedence(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "precedence.json")
	body := `{"gateway_url":"https://gw.example","token":"x","ca_file":"file-ca.pem","ca_cache_file":"file-cache.pem","ca_pem":"file-pem"}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	env := func(k string) string {
		switch k {
		case "OP_AGENT_CA_FILE":
			return "env-ca.pem"
		case "OP_AGENT_CA_CACHE_FILE":
			return "env-cache.pem"
		case "OP_AGENT_CA_PEM":
			return "env-pem"
		default:
			return ""
		}
	}

	cfg, err := Load([]string{"-config", path}, func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load file precedence: %v", err)
	}
	if want := filepath.Join(dir, "file-ca.pem"); cfg.CAFile != want {
		t.Errorf("file CAFile = %q, want %q", cfg.CAFile, want)
	}
	if want := filepath.Join(dir, "file-cache.pem"); cfg.CACacheFile != want {
		t.Errorf("file CACacheFile = %q, want %q", cfg.CACacheFile, want)
	}
	if cfg.CAPEM != "file-pem" {
		t.Errorf("file CAPEM = %q, want file-pem", cfg.CAPEM)
	}

	cfg, err = Load([]string{"-config", path}, env)
	if err != nil {
		t.Fatalf("Load env precedence: %v", err)
	}
	if want := filepath.Join(dir, "env-ca.pem"); cfg.CAFile != want {
		t.Errorf("env CAFile = %q, want %q", cfg.CAFile, want)
	}
	if want := filepath.Join(dir, "env-cache.pem"); cfg.CACacheFile != want {
		t.Errorf("env CACacheFile = %q, want %q", cfg.CACacheFile, want)
	}
	if cfg.CAPEM != "env-pem" {
		t.Errorf("env CAPEM = %q, want env-pem", cfg.CAPEM)
	}

	cfg, err = Load([]string{
		"-config", path,
		"-ca-file", "flag-ca.pem",
		"-ca-cache-file", "flag-cache.pem",
		"-ca-pem", "flag-pem",
	}, env)
	if err != nil {
		t.Fatalf("Load flag precedence: %v", err)
	}
	if want := filepath.Join(dir, "flag-ca.pem"); cfg.CAFile != want {
		t.Errorf("flag CAFile = %q, want %q", cfg.CAFile, want)
	}
	if want := filepath.Join(dir, "flag-cache.pem"); cfg.CACacheFile != want {
		t.Errorf("flag CACacheFile = %q, want %q", cfg.CACacheFile, want)
	}
	if cfg.CAPEM != "flag-pem" {
		t.Errorf("flag CAPEM = %q, want flag-pem", cfg.CAPEM)
	}
}

// TestCertPollIntervalAutomaticAndFloor pins the "0 = automatic" contract: Task 5b
// picks the real cadence (websocket -> 6h, post -> 15m) from a ZERO value, so 0
// must stay 0 here — it must NEVER be floored to 1m, or "unset" would be
// indistinguishable from "configured to the floor".
func TestCertPollIntervalAutomaticAndFloor(t *testing.T) {
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	noenv := func(string) string { return "" }

	// unset -> automatic (0)
	if cfg, err := Load(base, noenv); err != nil || cfg.CertPollInterval != 0 {
		t.Fatalf("default CertPollInterval = %v (err %v), want 0 (automatic)", cfg.CertPollInterval, err)
	}
	// explicit "0" -> automatic, NOT floored
	if cfg, err := Load(append([]string{"-cert-poll-interval=0"}, base...), noenv); err != nil || cfg.CertPollInterval != 0 {
		t.Fatalf("-cert-poll-interval=0 -> %v (err %v), want 0 (automatic, not the 1m floor)", cfg.CertPollInterval, err)
	}
	// explicit "0s" -> automatic, NOT floored
	if cfg, err := Load(append([]string{"-cert-poll-interval=0s"}, base...), noenv); err != nil || cfg.CertPollInterval != 0 {
		t.Fatalf("-cert-poll-interval=0s -> %v (err %v), want 0 (automatic, not the 1m floor)", cfg.CertPollInterval, err)
	}
	// negative -> error
	if _, err := Load(append([]string{"-cert-poll-interval=-5m"}, base...), noenv); err == nil {
		t.Fatal("expected an error for a negative cert-poll-interval")
	}
	// below the 1m floor -> clamped up
	if cfg, err := Load(append([]string{"-cert-poll-interval=30s"}, base...), noenv); err != nil || cfg.CertPollInterval != time.Minute {
		t.Fatalf("-cert-poll-interval=30s -> %v (err %v), want 1m (floor)", cfg.CertPollInterval, err)
	}
	// exactly at the floor -> unchanged
	if cfg, err := Load(append([]string{"-cert-poll-interval=1m"}, base...), noenv); err != nil || cfg.CertPollInterval != time.Minute {
		t.Fatalf("-cert-poll-interval=1m -> %v (err %v), want 1m", cfg.CertPollInterval, err)
	}
	// above the floor -> unchanged
	if cfg, err := Load(append([]string{"-cert-poll-interval=15m"}, base...), noenv); err != nil || cfg.CertPollInterval != 15*time.Minute {
		t.Fatalf("-cert-poll-interval=15m -> %v (err %v), want 15m", cfg.CertPollInterval, err)
	}
	// invalid duration text -> error
	if _, err := Load(append([]string{"-cert-poll-interval=not-a-duration"}, base...), noenv); err == nil {
		t.Fatal("expected an error for an unparseable cert-poll-interval")
	}
}

// TestValidateCertModeMatrix pins the full cert-mode Validate() matrix, including
// the deliberate non-fatal case: a stray cert_dir/cert_reload_command set while
// cert_mode=off must NOT block agent startup (an unused certificate stanza would
// otherwise take down all telemetry) — it logs exactly one warning and continues.
func TestValidateCertModeMatrix(t *testing.T) {
	valid := func(mode, dir, reload string) Config {
		return Config{GatewayURL: "https://gw.example", Token: "x", Interval: time.Second, Transport: TransportWebSocket, CertMode: mode, CertDir: dir, CertReloadCommand: reload}
	}

	// unknown mode -> error
	if err := valid("bogus", "", "").Validate(); err == nil {
		t.Error("unknown cert_mode should error")
	}
	// "files" without cert_dir -> error
	if err := valid(CertModeFiles, "", "").Validate(); err == nil {
		t.Error("cert_mode=files without cert_dir should error")
	}
	// "files" with cert_dir -> valid, no warning
	buf := captureWarn(t)
	if err := valid(CertModeFiles, "/certs", "").Validate(); err != nil {
		t.Errorf("cert_mode=files with cert_dir should validate: %v", err)
	}
	if n := warnLineCount(buf); n != 0 {
		t.Errorf("cert_mode=files with cert_dir logged %d warnings, want 0:\n%s", n, buf.String())
	}
	// "proxy" without cert_dir -> error (same requirement as "files")
	if err := valid(CertModeProxy, "", "").Validate(); err == nil {
		t.Error("cert_mode=proxy without cert_dir should error")
	}
	// "proxy" with cert_dir -> valid, no warning (proxy is now implemented; the
	// former "not implemented yet" warning is gone).
	buf = captureWarn(t)
	if err := valid(CertModeProxy, "/certs", "").Validate(); err != nil {
		t.Errorf("cert_mode=proxy with cert_dir should validate: %v", err)
	}
	if n := warnLineCount(buf); n != 0 {
		t.Errorf("cert_mode=proxy with cert_dir logged %d warnings, want 0:\n%s", n, buf.String())
	}
	// "off" with nothing set -> valid, no warning
	buf = captureWarn(t)
	if err := valid(CertModeOff, "", "").Validate(); err != nil {
		t.Errorf("cert_mode=off with nothing set should validate: %v", err)
	}
	if n := warnLineCount(buf); n != 0 {
		t.Errorf("cert_mode=off with nothing set logged %d warnings, want 0:\n%s", n, buf.String())
	}
	// "off" with cert_dir AND cert_reload_command set -> NO error, exactly ONE warning
	buf = captureWarn(t)
	if err := valid(CertModeOff, "/stray-dir", "stray-reload.sh").Validate(); err != nil {
		t.Fatalf("cert_mode=off with a stray cert_dir/cert_reload_command must NOT error, got: %v", err)
	}
	if n := warnLineCount(buf); n != 1 {
		t.Fatalf("cert_mode=off with cert_dir+cert_reload_command logged %d warnings, want exactly 1:\n%s", n, buf.String())
	}
	// "off" with ONLY cert_dir set (no reload command) -> still exactly one warning
	buf = captureWarn(t)
	if err := valid(CertModeOff, "/stray-dir", "").Validate(); err != nil {
		t.Fatalf("cert_mode=off with only cert_dir set must NOT error, got: %v", err)
	}
	if n := warnLineCount(buf); n != 1 {
		t.Fatalf("cert_mode=off with only cert_dir set logged %d warnings, want exactly 1:\n%s", n, buf.String())
	}
}

// TestValidateProxyRoutes pins cert_proxy_routes validation: the listen boundary
// (1..65535 inclusive), the mode allow-list (empty resolves to fallback), and the
// upstream URL shape.
func TestValidateProxyRoutes(t *testing.T) {
	base := func() Config {
		return Config{GatewayURL: "https://gw.example", Token: "x", Interval: time.Second, Transport: TransportWebSocket, CertMode: CertModeProxy, CertDir: "/certs"}
	}

	// Valid upper boundary: listen 65535 with a well-formed upstream passes.
	c := base()
	c.CertProxyRoutes = []ProxyRoute{{Listen: 65535, Upstream: "http://127.0.0.1:9000"}}
	if err := c.Validate(); err != nil {
		t.Fatalf("listen 65535 should be valid, got %v", err)
	}

	// Out-of-range listen ports are rejected (below 1 and above 65535).
	for _, bad := range []int{0, -1, 65536} {
		c := base()
		c.CertProxyRoutes = []ProxyRoute{{Listen: bad, Upstream: "http://127.0.0.1:9000"}}
		if err := c.Validate(); err == nil {
			t.Fatalf("listen %d should be rejected", bad)
		}
	}

	// Unknown mode rejected.
	c = base()
	c.CertProxyRoutesMode = "sideways"
	if err := c.Validate(); err == nil {
		t.Fatalf("cert_proxy_routes_mode=sideways should be rejected")
	}

	// Malformed upstream rejected (host without a port).
	c = base()
	c.CertProxyRoutes = []ProxyRoute{{Listen: 8600, Upstream: "http://127.0.0.1"}}
	if err := c.Validate(); err == nil {
		t.Fatalf("upstream without a port should be rejected")
	}

	// Empty mode resolves to fallback (byte-neutral) and validates with a good route.
	c = base()
	c.CertProxyRoutesMode = ""
	c.CertProxyRoutes = []ProxyRoute{{Listen: 8600, Upstream: "http://127.0.0.1:9000"}}
	if err := c.Validate(); err != nil {
		t.Fatalf("empty mode + valid route should validate, got %v", err)
	}
}

// TestLoadEnforcesCertModeValidation proves Validate() is actually reached from
// Load() (not just unit-tested in isolation) for the new fields.
func TestLoadEnforcesCertModeValidation(t *testing.T) {
	if _, err := Load([]string{"-gateway-url=https://gw.example", "-token=x", "-cert-mode=files"}, func(string) string { return "" }); err == nil {
		t.Fatal("Load should reject cert_mode=files without a cert_dir")
	}
}

// TestConfigParsesProxyRoutesAndMode covers the parsing layer:
// cert_proxy_routes + cert_proxy_routes_mode parse from the config file and the
// validator rejects an unknown mode or a malformed route. Loading config never
// starts a proxy or calls the gateway itself -- that wiring lives in main.go
// (only for cert_mode=proxy).
func TestConfigParsesProxyRoutesAndMode(t *testing.T) {
	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x",`+
		`"cert_proxy_routes":[{"listen":8600,"upstream":"http://127.0.0.1:8080"}],`+
		`"cert_proxy_routes_mode":"override"}`)

	cfg, err := Load([]string{"-config", path}, func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.CertProxyRoutes) != 1 {
		t.Fatalf("CertProxyRoutes len = %d, want 1", len(cfg.CertProxyRoutes))
	}
	if cfg.CertProxyRoutes[0].Listen != 8600 {
		t.Errorf("Listen = %d, want 8600", cfg.CertProxyRoutes[0].Listen)
	}
	if cfg.CertProxyRoutes[0].Upstream != "http://127.0.0.1:8080" {
		t.Errorf("Upstream = %q, want %q", cfg.CertProxyRoutes[0].Upstream, "http://127.0.0.1:8080")
	}
	if cfg.CertProxyRoutesMode != "override" {
		t.Errorf("CertProxyRoutesMode = %q, want %q", cfg.CertProxyRoutesMode, "override")
	}
}

// TestConfigProxyRoutesDefaultWhenAbsent proves the byte-neutral default: a
// config file that never mentions cert_proxy_routes/_mode resolves to nil
// routes and mode "fallback" (no behavior change for existing config files).
func TestConfigProxyRoutesDefaultWhenAbsent(t *testing.T) {
	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x"}`)

	cfg, err := Load([]string{"-config", path}, func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.CertProxyRoutes != nil {
		t.Errorf("CertProxyRoutes = %#v, want nil when absent", cfg.CertProxyRoutes)
	}
	if cfg.CertProxyRoutesMode != CertProxyRoutesModeFallback {
		t.Errorf("CertProxyRoutesMode = %q, want %q", cfg.CertProxyRoutesMode, CertProxyRoutesModeFallback)
	}
}

// TestConfigRejectsInvalidProxyRoutesMode proves an unknown
// cert_proxy_routes_mode fails Load (via Validate).
func TestConfigRejectsInvalidProxyRoutesMode(t *testing.T) {
	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x","cert_proxy_routes_mode":"sideways"}`)

	if _, err := Load([]string{"-config", path}, func(string) string { return "" }); err == nil {
		t.Fatal("Load should reject an unknown cert_proxy_routes_mode")
	}
}

// TestConfigRejectsInvalidProxyRoutesEntries proves the validator checks each
// route's Listen (1..65535) and Upstream (absolute http(s)://host:port).
func TestConfigRejectsInvalidProxyRoutesEntries(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"listen zero", `{"gateway_url":"https://gw.example","token":"x","cert_proxy_routes":[{"listen":0,"upstream":"http://127.0.0.1:8080"}]}`},
		{"listen negative", `{"gateway_url":"https://gw.example","token":"x","cert_proxy_routes":[{"listen":-1,"upstream":"http://127.0.0.1:8080"}]}`},
		{"listen too big", `{"gateway_url":"https://gw.example","token":"x","cert_proxy_routes":[{"listen":65536,"upstream":"http://127.0.0.1:8080"}]}`},
		{"upstream wrong scheme", `{"gateway_url":"https://gw.example","token":"x","cert_proxy_routes":[{"listen":8600,"upstream":"ftp://127.0.0.1:8080"}]}`},
		{"upstream missing port", `{"gateway_url":"https://gw.example","token":"x","cert_proxy_routes":[{"listen":8600,"upstream":"http://127.0.0.1"}]}`},
		{"upstream not a URL", `{"gateway_url":"https://gw.example","token":"x","cert_proxy_routes":[{"listen":8600,"upstream":"not-a-url"}]}`},
		{"upstream empty", `{"gateway_url":"https://gw.example","token":"x","cert_proxy_routes":[{"listen":8600,"upstream":""}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeConfig(t, tc.body)
			if _, err := Load([]string{"-config", path}, func(string) string { return "" }); err == nil {
				t.Fatalf("Load should reject invalid route: %s", tc.body)
			}
		})
	}
}

// TestValidateProxyRoutesModeZeroValueIsFallback proves a Config built
// directly (not via Load), leaving CertProxyRoutesMode at its Go zero value,
// still validates -- mirroring TestValidateCertModeMatrix's direct-construct
// style and guaranteeing the new field doesn't break byte-neutrality for
// callers that never set it.
func TestValidateProxyRoutesModeZeroValueIsFallback(t *testing.T) {
	cfg := Config{GatewayURL: "https://gw.example", Token: "x", Interval: time.Second, Transport: TransportWebSocket, CertMode: CertModeOff}
	if err := cfg.Validate(); err != nil {
		t.Errorf("zero-value CertProxyRoutesMode should validate as fallback: %v", err)
	}
}

// TestRuntimeSourceDefaultsToGateway proves an unconfigured runtime source
// resolves to RuntimeSourceGateway -- the gateway is the default supplier of
// the runtime-config document.
func TestRuntimeSourceDefaultsToGateway(t *testing.T) {
	cfg, err := Load([]string{"-gateway-url=https://gw.example", "-token=x"}, func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RuntimeSource != RuntimeSourceGateway {
		t.Fatalf("RuntimeSource = %q, want %q (default)", cfg.RuntimeSource, RuntimeSourceGateway)
	}
	if cfg.RuntimeConfigPath != "" {
		t.Errorf("RuntimeConfigPath = %q, want empty default", cfg.RuntimeConfigPath)
	}
}

// TestRuntimeSourcePrecedence mirrors TestCertModePrecedence's shape: file,
// then env-over-file, then flag-over-env, proven together with the paired
// RuntimeConfigPath field the same way CertMode is proven together with
// CertDir.
func TestRuntimeSourcePrecedence(t *testing.T) {
	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x","runtime_source":"file","runtime_config":"/from-file/runtime.json"}`)
	// file only
	if cfg, err := Load([]string{"-config", path}, func(string) string { return "" }); err != nil || cfg.RuntimeSource != "file" || cfg.RuntimeConfigPath != "/from-file/runtime.json" {
		t.Fatalf("file runtime_source/runtime_config = %q/%q (err %v), want file//from-file/runtime.json", cfg.RuntimeSource, cfg.RuntimeConfigPath, err)
	}
	// env overrides file
	envOnly := func(k string) string {
		switch k {
		case "OP_AGENT_RUNTIME_SOURCE":
			return "gateway"
		case "OP_AGENT_RUNTIME_CONFIG":
			return "/from-env/runtime.json"
		}
		return ""
	}
	if cfg, err := Load([]string{"-config", path}, envOnly); err != nil || cfg.RuntimeSource != "gateway" || cfg.RuntimeConfigPath != "/from-env/runtime.json" {
		t.Fatalf("env runtime_source/runtime_config = %q/%q (err %v), want gateway//from-env/runtime.json (env > file)", cfg.RuntimeSource, cfg.RuntimeConfigPath, err)
	}
	// flag overrides env and file
	if cfg, err := Load([]string{"-config", path, "-runtime-source=file", "-runtime-config=/from-flag/runtime.json"}, envOnly); err != nil || cfg.RuntimeSource != "file" || cfg.RuntimeConfigPath != "/from-flag/runtime.json" {
		t.Fatalf("flag runtime_source/runtime_config = %q/%q (err %v), want file//from-flag/runtime.json (flag > env > file)", cfg.RuntimeSource, cfg.RuntimeConfigPath, err)
	}
}

// TestValidateRuntimeSourceEnum pins the exact enum error format, matching
// the house pattern (e.g. Transport's error).
func TestValidateRuntimeSourceEnum(t *testing.T) {
	cfg := Config{GatewayURL: "https://gw.example", Token: "x", Interval: time.Second, Transport: TransportWebSocket, CertMode: CertModeOff, RuntimeSource: "bogus"}
	err := cfg.Validate()
	if err == nil {
		t.Fatal("unknown runtime-source should error")
	}
	want := `runtime-source must be "gateway" or "file", got "bogus"`
	if err.Error() != want {
		t.Errorf("error = %q, want %q", err.Error(), want)
	}
}

// TestRuntimeSourceZeroValueIsGateway proves a directly-constructed
// zero-value Config (RuntimeSource never set) still validates, mirroring
// TestValidateProxyRoutesModeZeroValueIsFallback's byte-neutrality guarantee.
func TestRuntimeSourceZeroValueIsGateway(t *testing.T) {
	cfg := Config{GatewayURL: "https://gw.example", Token: "x", Interval: time.Second, Transport: TransportWebSocket, CertMode: CertModeOff}
	if err := cfg.Validate(); err != nil {
		t.Errorf("zero-value RuntimeSource should validate as gateway: %v", err)
	}
}

// TestRuntimeFileModeRequiresConfigPath proves runtime-source=file without a
// runtime-config path fails Validate -- the file source is useless without
// knowing which file.
func TestRuntimeFileModeRequiresConfigPath(t *testing.T) {
	cfg := Config{GatewayURL: "https://gw.example", Token: "x", Interval: time.Second, Transport: TransportWebSocket, CertMode: CertModeOff, RuntimeSource: RuntimeSourceFile}
	if err := cfg.Validate(); err == nil {
		t.Fatal("runtime-source=file without runtime-config should error")
	}
	cfg.RuntimeConfigPath = "/some/runtime.json"
	if err := cfg.Validate(); err != nil {
		t.Errorf("runtime-source=file with runtime-config set should validate: %v", err)
	}
}

// TestRuntimeAllowedBinariesFromEnvCommaSeparated proves the comma-separated
// env encoding for the structured (no-flag) RuntimeAllowedBinaries field:
// entries are split on commas and trimmed of surrounding whitespace.
func TestRuntimeAllowedBinariesFromEnvCommaSeparated(t *testing.T) {
	env := func(k string) string {
		if k == "OP_AGENT_RUNTIME_ALLOWED_BINARIES" {
			return "/usr/bin/ollama, /usr/local/bin/llama-server ,/opt/vllm/bin/vllm"
		}
		return ""
	}
	cfg, err := Load([]string{"-gateway-url=https://gw.example", "-token=x"}, env)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := []string{"/usr/bin/ollama", "/usr/local/bin/llama-server", "/opt/vllm/bin/vllm"}
	if !reflect.DeepEqual(cfg.RuntimeAllowedBinaries, want) {
		t.Errorf("RuntimeAllowedBinaries = %#v, want %#v", cfg.RuntimeAllowedBinaries, want)
	}
}

// TestRuntimeAllowedDirsFromEnvCommaSeparated proves RuntimeAllowedDirs
// follows the identical comma-separated env pattern as RuntimeAllowedBinaries.
func TestRuntimeAllowedDirsFromEnvCommaSeparated(t *testing.T) {
	env := func(k string) string {
		if k == "OP_AGENT_RUNTIME_ALLOWED_DIRS" {
			return "/srv/models, /srv/other-models "
		}
		return ""
	}
	cfg, err := Load([]string{"-gateway-url=https://gw.example", "-token=x"}, env)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := []string{"/srv/models", "/srv/other-models"}
	if !reflect.DeepEqual(cfg.RuntimeAllowedDirs, want) {
		t.Errorf("RuntimeAllowedDirs = %#v, want %#v", cfg.RuntimeAllowedDirs, want)
	}
}

// TestRuntimeAllowedBinariesAndDirsFromConfigFile proves the JSON-array file
// encoding, and that an env value overrides the file (env > file, same
// precedence as every other tri-source-minus-flag field in this package).
func TestRuntimeAllowedBinariesAndDirsFromConfigFile(t *testing.T) {
	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x",`+
		`"runtime_allowed_binaries":["/usr/bin/ollama"],`+
		`"runtime_allowed_dirs":["/srv/models"]}`)

	cfg, err := Load([]string{"-config", path}, func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if want := []string{"/usr/bin/ollama"}; !reflect.DeepEqual(cfg.RuntimeAllowedBinaries, want) {
		t.Errorf("RuntimeAllowedBinaries = %#v, want %#v", cfg.RuntimeAllowedBinaries, want)
	}
	if want := []string{"/srv/models"}; !reflect.DeepEqual(cfg.RuntimeAllowedDirs, want) {
		t.Errorf("RuntimeAllowedDirs = %#v, want %#v", cfg.RuntimeAllowedDirs, want)
	}

	env := func(k string) string {
		if k == "OP_AGENT_RUNTIME_ALLOWED_BINARIES" {
			return "/opt/vllm/bin/vllm"
		}
		return ""
	}
	cfg, err = Load([]string{"-config", path}, env)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if want := []string{"/opt/vllm/bin/vllm"}; !reflect.DeepEqual(cfg.RuntimeAllowedBinaries, want) {
		t.Errorf("RuntimeAllowedBinaries (env-over-file) = %#v, want %#v", cfg.RuntimeAllowedBinaries, want)
	}
	// runtime_allowed_dirs untouched by env: still the file value.
	if want := []string{"/srv/models"}; !reflect.DeepEqual(cfg.RuntimeAllowedDirs, want) {
		t.Errorf("RuntimeAllowedDirs (file, env did not set it) = %#v, want %#v", cfg.RuntimeAllowedDirs, want)
	}
}

// TestRuntimeAllowedBinariesAndDirsNilWhenAbsent proves the byte-neutral
// default (mirroring TestConfigProxyRoutesDefaultWhenAbsent): a config that
// never mentions either key resolves to nil, not an allocated-but-empty
// slice, since neither env var nor file key was present at all.
func TestRuntimeAllowedBinariesAndDirsNilWhenAbsent(t *testing.T) {
	cfg, err := Load([]string{"-gateway-url=https://gw.example", "-token=x"}, func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RuntimeAllowedBinaries != nil {
		t.Errorf("RuntimeAllowedBinaries = %#v, want nil when absent", cfg.RuntimeAllowedBinaries)
	}
	if cfg.RuntimeAllowedDirs != nil {
		t.Errorf("RuntimeAllowedDirs = %#v, want nil when absent", cfg.RuntimeAllowedDirs)
	}
}

// TestRuntimeAllowBinaryDirsResolution proves the R3 bool follows the no-flag
// env > file > default(false) precedence of resolveBool (the TLSInsecure/Verbose
// family), and that the pointer *bool in fileConfig keeps an explicit false in
// the file distinguishable from "absent" -- both resolve to false, but for
// different reasons, and the env can override a file true back to false.
func TestRuntimeAllowBinaryDirsResolution(t *testing.T) {
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	noenv := func(string) string { return "" }

	// default: off, and absent stays a nil pointer in the file (byte-neutral).
	if cfg, err := Load(base, noenv); err != nil || cfg.RuntimeAllowBinaryDirs {
		t.Fatalf("default RuntimeAllowBinaryDirs = %v (err %v), want false", cfg.RuntimeAllowBinaryDirs, err)
	}

	// file true.
	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x","runtime_allow_binary_dirs":true}`)
	if cfg, err := Load([]string{"-config", path}, noenv); err != nil || !cfg.RuntimeAllowBinaryDirs {
		t.Fatalf("file RuntimeAllowBinaryDirs = %v (err %v), want true", cfg.RuntimeAllowBinaryDirs, err)
	}

	// env true over an absent file value.
	envOn := func(k string) string {
		if k == "OP_AGENT_RUNTIME_ALLOW_BINARY_DIRS" {
			return "true"
		}
		return ""
	}
	if cfg, err := Load(base, envOn); err != nil || !cfg.RuntimeAllowBinaryDirs {
		t.Fatalf("env RuntimeAllowBinaryDirs = %v (err %v), want true", cfg.RuntimeAllowBinaryDirs, err)
	}

	// env false wins over a file true (env > file).
	envOff := func(k string) string {
		if k == "OP_AGENT_RUNTIME_ALLOW_BINARY_DIRS" {
			return "false"
		}
		return ""
	}
	if cfg, err := Load([]string{"-config", path}, envOff); err != nil || cfg.RuntimeAllowBinaryDirs {
		t.Fatalf("env-over-file RuntimeAllowBinaryDirs = %v (err %v), want false (env > file)", cfg.RuntimeAllowBinaryDirs, err)
	}
}

// TestLoadRuntimeAllowInstalledBinaries proves the installed-binaries opt-in
// follows the no-flag env > file > default(false) precedence of resolveBool,
// and that it has no flag form (ADR-024: only the agent's own file or
// environment can turn it on).
func TestLoadRuntimeAllowInstalledBinaries(t *testing.T) {
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	noenv := func(string) string { return "" }
	envOf := func(v string) func(string) string {
		return func(k string) string {
			if k == "OP_AGENT_RUNTIME_ALLOW_INSTALLED_BINARIES" {
				return v
			}
			return ""
		}
	}

	if cfg, err := Load(base, noenv); err != nil || cfg.RuntimeAllowInstalledBinaries {
		t.Fatalf("default = %v (err %v), want false", cfg.RuntimeAllowInstalledBinaries, err)
	}
	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x","runtime_allow_installed_binaries":true}`)
	if cfg, err := Load([]string{"-config", path}, noenv); err != nil || !cfg.RuntimeAllowInstalledBinaries {
		t.Fatalf("file = %v (err %v), want true", cfg.RuntimeAllowInstalledBinaries, err)
	}
	if cfg, err := Load(base, envOf("true")); err != nil || !cfg.RuntimeAllowInstalledBinaries {
		t.Fatalf("env = %v (err %v), want true", cfg.RuntimeAllowInstalledBinaries, err)
	}
	if cfg, err := Load([]string{"-config", path}, envOf("false")); err != nil || cfg.RuntimeAllowInstalledBinaries {
		t.Fatalf("env-over-file = %v (err %v), want false (env > file)", cfg.RuntimeAllowInstalledBinaries, err)
	}
	if _, err := Load(append(base, "-runtime-allow-installed-binaries"), noenv); err == nil {
		t.Fatal("a flag form was accepted; the opt-in must be file or environment only")
	}
}

// TestRuntimeCachePathPrecedence proves flag > env > file > the
// next-to-binary default for RuntimeCachePath, mirroring the defaultConfigName
// precedent (TestExplicitMissingConfigErrors's use of the executable() seam).
func TestRuntimeCachePathPrecedence(t *testing.T) {
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	noenv := func(string) string { return "" }

	// default: next to the (stubbed) binary.
	orig := executable
	t.Cleanup(func() { executable = orig })
	binDir := t.TempDir()
	executable = func() (string, error) { return filepath.Join(binDir, "server-agent"), nil }
	if cfg, err := Load(base, noenv); err != nil || cfg.RuntimeCachePath != filepath.Join(binDir, "server-agent-runtime.cache.json") {
		t.Fatalf("default RuntimeCachePath = %q (err %v), want %q", cfg.RuntimeCachePath, err, filepath.Join(binDir, "server-agent-runtime.cache.json"))
	}

	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x","runtime_cache":"/from-file/runtime.cache.json"}`)
	if cfg, err := Load([]string{"-config", path}, noenv); err != nil || cfg.RuntimeCachePath != "/from-file/runtime.cache.json" {
		t.Fatalf("file RuntimeCachePath = %q (err %v), want /from-file/runtime.cache.json", cfg.RuntimeCachePath, err)
	}
	env := func(k string) string {
		if k == "OP_AGENT_RUNTIME_CACHE" {
			return "/from-env/runtime.cache.json"
		}
		return ""
	}
	if cfg, err := Load([]string{"-config", path}, env); err != nil || cfg.RuntimeCachePath != "/from-env/runtime.cache.json" {
		t.Fatalf("env RuntimeCachePath = %q (err %v), want /from-env/runtime.cache.json (env > file)", cfg.RuntimeCachePath, err)
	}
	args := append([]string{"-config", path}, "-runtime-cache=/from-flag/runtime.cache.json")
	if cfg, err := Load(args, env); err != nil || cfg.RuntimeCachePath != "/from-flag/runtime.cache.json" {
		t.Fatalf("flag RuntimeCachePath = %q (err %v), want /from-flag/runtime.cache.json (flag > env > file)", cfg.RuntimeCachePath, err)
	}
}

// TestConfigFilesDirResolution proves flag > env > file > the next-to-binary
// default for ConfigFilesDir -- the base directory under which the agent
// writes the config files an agent-managed runtime spec asks for -- and that a
// relative value is anchored beside the selected config file (the
// RuntimeCachePath / CAFile precedent) rather than the agent's process working
// directory, which for a service is typically "/".
func TestConfigFilesDirResolution(t *testing.T) {
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	noenv := func(string) string { return "" }

	// default: server-agent-config-files next to the (stubbed) binary.
	orig := executable
	t.Cleanup(func() { executable = orig })
	binDir := t.TempDir()
	executable = func() (string, error) { return filepath.Join(binDir, "server-agent"), nil }
	wantDefault := filepath.Join(binDir, "server-agent-config-files")
	if cfg, err := Load(base, noenv); err != nil || cfg.ConfigFilesDir != wantDefault {
		t.Fatalf("default ConfigFilesDir = %q (err %v), want %q", cfg.ConfigFilesDir, err, wantDefault)
	}

	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x","config_files_dir":"/from-file/config-files"}`)
	if cfg, err := Load([]string{"-config", path}, noenv); err != nil || cfg.ConfigFilesDir != "/from-file/config-files" {
		t.Fatalf("file ConfigFilesDir = %q (err %v), want /from-file/config-files", cfg.ConfigFilesDir, err)
	}
	env := func(k string) string {
		if k == "OP_AGENT_CONFIG_FILES_DIR" {
			return "/from-env/config-files"
		}
		return ""
	}
	if cfg, err := Load([]string{"-config", path}, env); err != nil || cfg.ConfigFilesDir != "/from-env/config-files" {
		t.Fatalf("env ConfigFilesDir = %q (err %v), want /from-env/config-files (env > file)", cfg.ConfigFilesDir, err)
	}
	args := append([]string{"-config", path}, "-config-files-dir=/from-flag/config-files")
	if cfg, err := Load(args, env); err != nil || cfg.ConfigFilesDir != "/from-flag/config-files" {
		t.Fatalf("flag ConfigFilesDir = %q (err %v), want /from-flag/config-files (flag > env > file)", cfg.ConfigFilesDir, err)
	}

	// A relative file value is anchored beside the selected config file.
	cfgDir := t.TempDir()
	relPath := filepath.Join(cfgDir, "selected-agent.json")
	body := `{"gateway_url":"https://gw.example","token":"x","config_files_dir":"managed/config-files"}`
	if err := os.WriteFile(relPath, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	wantRel := filepath.Join(cfgDir, "managed", "config-files")
	if cfg, err := Load([]string{"-config", relPath}, noenv); err != nil || cfg.ConfigFilesDir != wantRel {
		t.Fatalf("relative ConfigFilesDir = %q (err %v), want %q (resolved beside the config file)", cfg.ConfigFilesDir, err, wantRel)
	}
}

// TestRuntimeRouterBindHostPrecedence proves flag > env > file > empty
// (the "let main.go derive a default" sentinel) for RuntimeRouterBindHost
// (docs/architecture/cross-cutting/agent-runtime-manager.md §4.6): unlike
// RuntimeCachePath this is a plain operator-supplied string, not a path
// anchored against the config file, so
// there is no defaultRuntimeCachePath-style fallback to prove -- absent
// entirely, it must simply stay "".
func TestRuntimeRouterBindHostPrecedence(t *testing.T) {
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	noenv := func(string) string { return "" }

	if cfg, err := Load(base, noenv); err != nil || cfg.RuntimeRouterBindHost != "" {
		t.Fatalf("default RuntimeRouterBindHost = %q (err %v), want empty", cfg.RuntimeRouterBindHost, err)
	}

	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x","runtime_router_bind":"10.0.0.5"}`)
	if cfg, err := Load([]string{"-config", path}, noenv); err != nil || cfg.RuntimeRouterBindHost != "10.0.0.5" {
		t.Fatalf("file RuntimeRouterBindHost = %q (err %v), want 10.0.0.5", cfg.RuntimeRouterBindHost, err)
	}
	env := func(k string) string {
		if k == "OP_AGENT_RUNTIME_ROUTER_BIND" {
			return "10.0.0.9"
		}
		return ""
	}
	if cfg, err := Load([]string{"-config", path}, env); err != nil || cfg.RuntimeRouterBindHost != "10.0.0.9" {
		t.Fatalf("env RuntimeRouterBindHost = %q (err %v), want 10.0.0.9 (env > file)", cfg.RuntimeRouterBindHost, err)
	}
	args := append([]string{"-config", path}, "-runtime-router-bind=127.0.0.1")
	if cfg, err := Load(args, env); err != nil || cfg.RuntimeRouterBindHost != "127.0.0.1" {
		t.Fatalf("flag RuntimeRouterBindHost = %q (err %v), want 127.0.0.1 (flag > env > file)", cfg.RuntimeRouterBindHost, err)
	}
}

// agentConfigGoldenPath is the generated JSONC config document the gateway
// hands a new agent, checked in as a golden. It lives in THIS module's testdata
// because this module owns the file format -- it is the code that actually has
// to read the document -- and it is generated from, and byte-for-byte pinned
// against, both producers, which cannot import each other (two languages, two
// Go modules):
//
//   - gateway/backend/internal/gateway/agent_binaries.go's
//     buildAgentConfigJSON, served over /api/agent/v1/download/config
//     (TestBuildAgentConfigJSONMatchesSharedGolden, which also regenerates
//     this file: go test ./internal/gateway -run
//     TestBuildAgentConfigJSONMatchesSharedGolden -update-agent-config-golden);
//   - gateway/frontend/src/components/AgentTokenSection.tsx's
//     buildServerAgentConfig, behind the portal's download button
//     (AgentTokenSection.test.tsx).
//
// It used to be a hand-copied const in this file, which is precisely how the
// copies drifted: each side pinned only its OWN key set, so nothing compared
// the copies to each other and the template fell five keys behind the struct
// below without a single test failing.
//
// What this module adds is the two directions no byte comparison can give:
// that the document LOADS through the real Load() to the documented defaults,
// and that its key set matches every json tag on fileConfig by reflection
// (TestGeneratedAgentConfigCoversEverySettingTheAgentCanRead).
const agentConfigGoldenPath = "../../testdata/server-agent.config.jsonc"

// readAgentConfigGolden returns the golden's exact bytes as a string.
func readAgentConfigGolden(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(agentConfigGoldenPath)
	if err != nil {
		t.Fatalf("read the generated-config golden %s: %v", agentConfigGoldenPath, err)
	}
	return string(raw)
}

// goldenKeys returns the golden's top-level key set, parsed the way the agent
// itself parses the file (whole-line // comments stripped first).
func goldenKeys(t *testing.T) map[string]bool {
	t.Helper()
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(stripJSONLineComments([]byte(readAgentConfigGolden(t))), &doc); err != nil {
		t.Fatalf("the generated-config golden is not valid JSON after comment-strip: %v", err)
	}
	keys := make(map[string]bool, len(doc))
	for k := range doc {
		keys[k] = true
	}
	return keys
}

// TestGeneratedAgentConfigCoversEverySettingTheAgentCanRead is the guard that
// subsumes every hand-maintained key list this template used to need. It
// derives the expectation from fileConfig's own json tags by reflection, so a
// setting the agent can read is caught the moment it exists without the
// template mentioning it -- which is how BOTH of the omissions this test was
// written for got in: five runtime_* keys, and the two cert_proxy_routes* keys
// belonging to a certificate mode the template additionally described as
// unimplemented.
//
// Both directions matter. A tag with no golden key is a setting an operator
// cannot discover from the file the portal gives them. A golden key with no tag
// is a key the agent silently ignores -- json.Unmarshal does not complain about
// unknown fields, so the operator would set it, see no effect, and have nothing
// to read that says why.
func TestGeneratedAgentConfigCoversEverySettingTheAgentCanRead(t *testing.T) {
	keys := goldenKeys(t)

	tags := map[string]bool{}
	fields := reflect.TypeOf(fileConfig{})
	for i := range fields.NumField() {
		tag := fields.Field(i).Tag.Get("json")
		if tag == "" || tag == "-" {
			t.Fatalf("fileConfig field %s has no usable json tag", fields.Field(i).Name)
		}
		tag = strings.Split(tag, ",")[0]
		tags[tag] = true
		if !keys[tag] {
			t.Errorf("the agent reads config key %q but the generated template never mentions it -- add it, at its own default and with a comment saying what its EMPTY value means, to BOTH gateway/backend/internal/gateway/agent_binaries.go (buildAgentConfigJSON) and gateway/frontend/src/components/AgentTokenSection.tsx (buildServerAgentConfig), then regenerate %s", tag, agentConfigGoldenPath)
		}
	}
	for k := range keys {
		if !tags[k] {
			t.Errorf("the generated template emits key %q, which fileConfig has no json tag for -- the agent would silently ignore it", k)
		}
	}
}

// TestGeneratedAgentConfigDocumentsEverySettingInTheREADME closes the last copy
// of this template that nothing watched: server-agent/README.md, the operator's
// reference for the same document. It was missing four keys when this test was
// written (model_status_url, model_status_format, cert_proxy_routes,
// cert_proxy_routes_mode), found the same way this test finds them.
//
// It deliberately checks the README as a whole rather than the settings table
// specifically, and only for a backtick-quoted mention: a stricter check would
// pin the table's markdown shape, which is not what needs guarding.
func TestGeneratedAgentConfigDocumentsEverySettingInTheREADME(t *testing.T) {
	const readmePath = "../../README.md"
	raw, err := os.ReadFile(readmePath)
	if err != nil {
		t.Fatalf("read %s: %v", readmePath, err)
	}
	readme := string(raw)
	for key := range goldenKeys(t) {
		if !strings.Contains(readme, "`"+key+"`") {
			t.Errorf("config key %q is in the generated template but not documented in %s", key, readmePath)
		}
	}
}

func TestGeneratedAgentConfigLoadsToDocumentedDefaults(t *testing.T) {
	path := writeConfig(t, readAgentConfigGolden(t))
	cfg, err := Load([]string{"-config", path}, func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load(fixture): %v", err)
	}
	if cfg.GatewayURL != "https://gw.example.test" {
		t.Errorf("GatewayURL = %q", cfg.GatewayURL)
	}
	if cfg.Token != "fixture-token" {
		t.Errorf("Token = %q", cfg.Token)
	}
	if cfg.AgentKey != testAgentKey {
		t.Errorf("AgentKey = %q, want the fixture key", cfg.AgentKey)
	}
	if cfg.Transport != TransportWebSocket {
		t.Errorf("Transport = %q, want websocket", cfg.Transport)
	}
	if cfg.Interval != time.Second {
		t.Errorf("Interval = %v, want 1s", cfg.Interval)
	}
	if cfg.SystemReportInterval != 30*time.Minute {
		t.Errorf("SystemReportInterval = %v, want 30m", cfg.SystemReportInterval)
	}
	if cfg.MetricsURL != "" || cfg.ModelStatusURL != "" || cfg.ModelStatusFormat != "" || cfg.LHMURL != "" {
		t.Errorf("optional endpoints not empty: metrics=%q model_status_url=%q model_status_format=%q lhm=%q",
			cfg.MetricsURL, cfg.ModelStatusURL, cfg.ModelStatusFormat, cfg.LHMURL)
	}
	if cfg.CertMode != CertModeOff {
		t.Errorf("CertMode = %q, want %q", cfg.CertMode, CertModeOff)
	}
	if cfg.CertDir != "" {
		t.Errorf("CertDir = %q, want empty", cfg.CertDir)
	}
	if cfg.CertReloadCommand != "" {
		t.Errorf("CertReloadCommand = %q, want empty", cfg.CertReloadCommand)
	}
	if cfg.CertPollInterval != 0 {
		t.Errorf("CertPollInterval = %v, want 0 (automatic)", cfg.CertPollInterval)
	}
	if cfg.RuntimeRouterBindHost != "" {
		t.Errorf("RuntimeRouterBindHost = %q, want empty (the documented default: derive from the mesh identity, else all interfaces)", cfg.RuntimeRouterBindHost)
	}
	// The no-op invariant for the keys the template gained. Every one of them
	// must resolve to exactly what their ABSENCE resolved to, or enlarging the
	// generated template would have changed what a downloaded config does:
	//
	//   - the two allowlists arrive as `[]`, an empty non-nil slice. Every
	//     consumer tests len(...) == 0 (runtime.LocalPolicy.Permit,
	//     main.go's proxyRoutes), so `[]` and an absent key are the same
	//     configuration: nothing may start, and any work_dir is accepted --
	//     proved in runtime's own TestPermitEmptyAllowlistRejectsEverything
	//     and TestPermitNoAllowedDirsMeansAnyWorkDir;
	//   - runtime_source "gateway" and cert_proxy_routes_mode "fallback" are
	//     the values Load() defaults an empty string to anyway;
	//   - runtime_cache "" still resolves to the next-to-the-binary default,
	//     NOT to the empty string, which would disable the disk cache;
	//   - config_files_dir "" likewise resolves to the next-to-the-binary
	//     default directory, not to the empty string.
	if cfg.RuntimeSource != RuntimeSourceGateway {
		t.Errorf("RuntimeSource = %q, want %q", cfg.RuntimeSource, RuntimeSourceGateway)
	}
	if cfg.RuntimeConfigPath != "" {
		t.Errorf("RuntimeConfigPath = %q, want empty (only read when runtime_source is %q)", cfg.RuntimeConfigPath, RuntimeSourceFile)
	}
	if len(cfg.RuntimeAllowedBinaries) != 0 {
		t.Errorf("RuntimeAllowedBinaries = %v, want empty -- the generated default must stay the hard refusal", cfg.RuntimeAllowedBinaries)
	}
	if len(cfg.RuntimeAllowedDirs) != 0 {
		t.Errorf("RuntimeAllowedDirs = %v, want empty -- the generated default must keep accepting any work_dir", cfg.RuntimeAllowedDirs)
	}
	if cfg.RuntimeAllowBinaryDirs {
		t.Error("RuntimeAllowBinaryDirs = true, want false -- the generated default must leave work_dir handling unchanged")
	}
	if base := filepath.Base(cfg.RuntimeCachePath); base != defaultRuntimeCacheName {
		t.Errorf("RuntimeCachePath = %q, want a path ending in %q (an empty runtime_cache must still get the built-in default)", cfg.RuntimeCachePath, defaultRuntimeCacheName)
	}
	if base := filepath.Base(cfg.ConfigFilesDir); base != defaultConfigFilesDirName {
		t.Errorf("ConfigFilesDir = %q, want a path ending in %q (an empty config_files_dir must still get the built-in default)", cfg.ConfigFilesDir, defaultConfigFilesDirName)
	}
	if len(cfg.CertProxyRoutes) != 0 {
		t.Errorf("CertProxyRoutes = %v, want empty", cfg.CertProxyRoutes)
	}
	if cfg.CertProxyRoutesMode != CertProxyRoutesModeFallback {
		t.Errorf("CertProxyRoutesMode = %q, want %q", cfg.CertProxyRoutesMode, CertProxyRoutesModeFallback)
	}
	if cfg.TLSInsecure {
		t.Error("TLSInsecure = true, want false")
	}
	if cfg.Verbose {
		t.Error("Verbose = true, want false")
	}
	if cfg.InstallAllowScripts || cfg.InstallScriptTimeout != 2*time.Hour {
		t.Errorf("InstallAllowScripts/InstallScriptTimeout = %v/%v, want false/2h", cfg.InstallAllowScripts, cfg.InstallScriptTimeout)
	}
	if cfg.MirrorConfigured() || cfg.MirrorAllowInternet || cfg.MirrorMaxBytes != 0 || cfg.MirrorToolUV != "" ||
		cfg.MirrorClientEnabled() || cfg.MirrorClientPort != DefaultMirrorClientPort {
		t.Errorf("mirror settings = dir %q internet %v max %d uv %q client %v port %d, want the defaults",
			cfg.MirrorDir, cfg.MirrorAllowInternet, cfg.MirrorMaxBytes, cfg.MirrorToolUV, cfg.MirrorClient, cfg.MirrorClientPort)
	}
}

// TestGeneratedAgentConfigFixtureHonoursAnExplicitRouterBind is the other half
// of the runtime_router_bind contract: the key the gateway now emits must
// actually take effect when an operator fills it in, not merely parse. The
// fixture is a byte-for-byte copy of buildAgentConfigJSON's template
// (gateway/backend/internal/gateway/agent_binaries.go), so this is what proves
// the generated document and this module's own loader agree -- the two live in
// separate Go modules and cannot share code.
func TestGeneratedAgentConfigFixtureHonoursAnExplicitRouterBind(t *testing.T) {
	golden := readAgentConfigGolden(t)
	body := strings.Replace(golden,
		`"runtime_router_bind": ""`, `"runtime_router_bind": "100.64.0.7"`, 1)
	if body == golden {
		t.Fatal("the fixture no longer contains a runtime_router_bind key; the generated config template and this fixture have drifted")
	}
	path := writeConfig(t, body)

	cfg, err := Load([]string{"-config", path}, func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load generated fixture: %v", err)
	}
	if cfg.RuntimeRouterBindHost != "100.64.0.7" {
		t.Errorf("RuntimeRouterBindHost = %q, want %q", cfg.RuntimeRouterBindHost, "100.64.0.7")
	}
}

func TestGeneratedAgentConfigFixtureResolvesMeshTrustDefaults(t *testing.T) {
	const bootstrap = "-----BEGIN CERTIFICATE-----\\nbootstrap\\n-----END CERTIFICATE-----"
	body := strings.Replace(readAgentConfigGolden(t),
		`"ca_cache_file": ""`, `"ca_cache_file": "server-agent-ca.pem"`, 1)
	body = strings.Replace(body,
		`"ca_pem": ""`, `"ca_pem": "-----BEGIN CERTIFICATE-----\\nbootstrap\\n-----END CERTIFICATE-----"`, 1)
	path := writeConfig(t, body)

	cfg, err := Load([]string{"-config", path}, func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load generated fixture: %v", err)
	}
	if cfg.CAFile != "" {
		t.Errorf("CAFile = %q, want empty operator override", cfg.CAFile)
	}
	if want := filepath.Join(filepath.Dir(path), "server-agent-ca.pem"); cfg.CACacheFile != want {
		t.Errorf("CACacheFile = %q, want %q", cfg.CACacheFile, want)
	}
	if cfg.CAPEM != bootstrap {
		t.Errorf("CAPEM = %q, want generated inline bootstrap", cfg.CAPEM)
	}
}

// TestVRAMHeadroomMBFromEnv covers OP_AGENT_VRAM_HEADROOM_MB, the MB held back
// from each GPU's auto-detected VRAM budget. It is an env-only knob (no flag,
// no config-file key), default 0 = hold nothing back. 0 is a legal, meaningful
// value; anything that is not a non-negative base-10 integer degrades to the
// default rather than failing the load -- a fat-fingered tuning knob must not
// take the agent, and every model on the host, down with it. A negative value
// is never honoured: it would inflate the budget past the device.
func TestVRAMHeadroomMBFromEnv(t *testing.T) {
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	load := func(env string, set bool) int {
		t.Helper()
		getenv := func(k string) string {
			if set && k == "OP_AGENT_VRAM_HEADROOM_MB" {
				return env
			}
			return ""
		}
		cfg, err := Load(base, getenv)
		if err != nil {
			t.Fatalf("Load(OP_AGENT_VRAM_HEADROOM_MB=%q): %v", env, err)
		}
		return cfg.VRAMHeadroomMB
	}

	for _, tc := range []struct {
		name string
		env  string
		set  bool
		want int
	}{
		{"unset defaults to 0", "", false, 0},
		{"blank defaults to 0", "   ", true, 0},
		{"explicit 0 is allowed", "0", true, 0},
		{"a positive value is taken", "1024", true, 1024},
		{"surrounding space is trimmed", " 512 ", true, 512},
		{"negative is not honoured", "-5", true, 0},
		{"non-numeric falls back to the default", "lots", true, 0},
		{"a fractional value falls back to the default", "1.5", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := load(tc.env, tc.set); got != tc.want {
				t.Errorf("VRAMHeadroomMB for OP_AGENT_VRAM_HEADROOM_MB=%q = %d, want %d", tc.env, got, tc.want)
			}
		})
	}
}

// TestHostRAMReserveMBFromEnv covers OP_AGENT_HOST_RAM_RESERVE_MB, the MB of
// live-available host RAM the agent keeps out of the host-RAM pool it admits
// runtime specs against. It is an env-only knob (no flag, no config-file key)
// with a conservative built-in default of 2048 MB: unlike the VRAM headroom,
// whose zero default holds nothing back, an agent that has not been told
// otherwise must leave the host's other tenants some room. 0 is a legal,
// meaningful value (reserve nothing) and is taken as itself, not as "unset";
// anything that is not a non-negative base-10 integer degrades to the default
// rather than failing the load -- a fat-fingered tuning knob must not take the
// agent, and every model on the host, down with it. A negative value is never
// honoured: it would inflate the budget past what the host has available.
func TestHostRAMReserveMBFromEnv(t *testing.T) {
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	load := func(env string, set bool) int {
		t.Helper()
		getenv := func(k string) string {
			if set && k == "OP_AGENT_HOST_RAM_RESERVE_MB" {
				return env
			}
			return ""
		}
		cfg, err := Load(base, getenv)
		if err != nil {
			t.Fatalf("Load(OP_AGENT_HOST_RAM_RESERVE_MB=%q): %v", env, err)
		}
		return cfg.HostRAMReserveMB
	}

	for _, tc := range []struct {
		name string
		env  string
		set  bool
		want int
	}{
		{"unset defaults to 2048", "", false, 2048},
		{"blank defaults to 2048", "   ", true, 2048},
		{"explicit 0 is allowed", "0", true, 0},
		{"a positive value is taken", "4096", true, 4096},
		{"surrounding space is trimmed", " 512 ", true, 512},
		{"negative is not honoured", "-5", true, 2048},
		{"non-numeric falls back to the default", "lots", true, 2048},
		{"a fractional value falls back to the default", "1.5", true, 2048},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := load(tc.env, tc.set); got != tc.want {
				t.Errorf("HostRAMReserveMB for OP_AGENT_HOST_RAM_RESERVE_MB=%q = %d, want %d", tc.env, got, tc.want)
			}
		})
	}
}

// TestRAMBootstrapGuessMBFromEnv covers OP_AGENT_RAM_BOOTSTRAP_GUESS_MB, the
// conservative first-guess host-RAM footprint the agent charges a spec of unknown
// RAM demand on its FIRST start, until a real measurement replaces it. It is an
// env-only knob (no flag, no config-file key) with a conservative built-in default
// of DefaultRAMBootstrapGuessMB: erring high is the safe direction, because a
// first start that under-estimates and then allocates more than the headroom is
// how a cold start OOMs its neighbours. 0 is a legal, meaningful value (the knob
// off: an unknown-RAM spec starts unconstrained, exactly as before RAM was an
// admission axis) and is taken as itself, not as "unset"; anything that is not a
// non-negative base-10 integer degrades to the default rather than failing the
// load -- a fat-fingered tuning knob must not take the agent, and every model on
// the host, down with it. A negative value is never honoured.
func TestRAMBootstrapGuessMBFromEnv(t *testing.T) {
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	load := func(env string, set bool) int {
		t.Helper()
		getenv := func(k string) string {
			if set && k == "OP_AGENT_RAM_BOOTSTRAP_GUESS_MB" {
				return env
			}
			return ""
		}
		cfg, err := Load(base, getenv)
		if err != nil {
			t.Fatalf("Load(OP_AGENT_RAM_BOOTSTRAP_GUESS_MB=%q): %v", env, err)
		}
		return cfg.RAMBootstrapGuessMB
	}

	for _, tc := range []struct {
		name string
		env  string
		set  bool
		want int
	}{
		{"unset defaults", "", false, DefaultRAMBootstrapGuessMB},
		{"blank defaults", "   ", true, DefaultRAMBootstrapGuessMB},
		{"explicit 0 is allowed (knob off)", "0", true, 0},
		{"a positive value is taken", "8192", true, 8192},
		{"surrounding space is trimmed", " 2048 ", true, 2048},
		{"negative is not honoured", "-5", true, DefaultRAMBootstrapGuessMB},
		{"non-numeric falls back to the default", "lots", true, DefaultRAMBootstrapGuessMB},
		{"a fractional value falls back to the default", "1.5", true, DefaultRAMBootstrapGuessMB},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := load(tc.env, tc.set); got != tc.want {
				t.Errorf("RAMBootstrapGuessMB for OP_AGENT_RAM_BOOTSTRAP_GUESS_MB=%q = %d, want %d", tc.env, got, tc.want)
			}
		})
	}
}

// TestEvictionGraceSecondsFromEnv covers OP_AGENT_EVICTION_GRACE_SECONDS, the
// window after a managed model was last used during which the admission policy
// will not evict it, so a bursty pipeline (a voice chat between turns) is not
// broken by a start that needs room. It is an env-only knob (no flag, no
// config-file key) with a built-in default of DefaultEvictionGraceSeconds. 0 is a
// legal, meaningful value (the protection off: an idle model is evictable at
// once, as before the window existed) and is taken as itself, not as "unset";
// anything that is not a non-negative base-10 integer within
// MaxEvictionGraceSeconds degrades to the default rather than failing the load --
// a fat-fingered tuning knob must not take the agent, and every model on the
// host, down with it. A negative value is never honoured, and neither is one so
// large it would overflow the nanosecond duration it becomes.
func TestEvictionGraceSecondsFromEnv(t *testing.T) {
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	load := func(env string, set bool) int {
		t.Helper()
		getenv := func(k string) string {
			if set && k == "OP_AGENT_EVICTION_GRACE_SECONDS" {
				return env
			}
			return ""
		}
		cfg, err := Load(base, getenv)
		if err != nil {
			t.Fatalf("Load(OP_AGENT_EVICTION_GRACE_SECONDS=%q): %v", env, err)
		}
		return cfg.EvictionGraceSeconds
	}

	if DefaultEvictionGraceSeconds != 30 {
		t.Errorf("DefaultEvictionGraceSeconds = %d, want 30", DefaultEvictionGraceSeconds)
	}
	for _, tc := range []struct {
		name string
		env  string
		set  bool
		want int
	}{
		{"unset defaults", "", false, DefaultEvictionGraceSeconds},
		{"blank defaults", "   ", true, DefaultEvictionGraceSeconds},
		{"explicit 0 is allowed (protection off)", "0", true, 0},
		{"a positive value is taken", "120", true, 120},
		{"surrounding space is trimmed", " 45 ", true, 45},
		{"the maximum is taken", "86400", true, MaxEvictionGraceSeconds},
		{"above the maximum falls back to the default", "86401", true, DefaultEvictionGraceSeconds},
		{"an overflowing value falls back to the default", "9223372036854775807", true, DefaultEvictionGraceSeconds},
		{"negative is not honoured", "-5", true, DefaultEvictionGraceSeconds},
		{"non-numeric falls back to the default", "soon", true, DefaultEvictionGraceSeconds},
		{"a fractional value falls back to the default", "1.5", true, DefaultEvictionGraceSeconds},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := load(tc.env, tc.set); got != tc.want {
				t.Errorf("EvictionGraceSeconds for OP_AGENT_EVICTION_GRACE_SECONDS=%q = %d, want %d", tc.env, got, tc.want)
			}
		})
	}
}

// TestLoadRuntimeWSLSettings pins the two operator-owned WSL launcher keys
// (runtime_wsl_exe, runtime_wsl_user; env wins over the file) and the fate of
// the three removed allowlist settings: an old config still carrying one loads
// without error and yields a warning naming the replacement.
func TestLoadRuntimeWSLSettings(t *testing.T) {
	base := []string{"-gateway-url=https://gw.example", "-token=x"}

	env := map[string]string{
		"OP_AGENT_RUNTIME_WSL_EXE":  `C:\wsl\wsl.exe`,
		"OP_AGENT_RUNTIME_WSL_USER": " ai ",
	}
	cfg, err := Load(base, func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("Load(env): %v", err)
	}
	if cfg.RuntimeWSLExe != `C:\wsl\wsl.exe` || cfg.RuntimeWSLUser != "ai" {
		t.Errorf("exe/user = %q/%q", cfg.RuntimeWSLExe, cfg.RuntimeWSLUser)
	}
	if len(cfg.Warnings) != 0 {
		t.Errorf("Warnings = %v, want none", cfg.Warnings)
	}

	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x",
		"runtime_wsl_exe":"D:\\wsl.exe","runtime_wsl_user":"svc"}`)
	cfg, err = Load([]string{"-config", path}, func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load(file): %v", err)
	}
	if cfg.RuntimeWSLExe != `D:\wsl.exe` || cfg.RuntimeWSLUser != "svc" {
		t.Errorf("file form not honoured: %+v", cfg)
	}

	// Env beats the file.
	cfg, err = Load([]string{"-config", path}, func(k string) string {
		if k == "OP_AGENT_RUNTIME_WSL_USER" {
			return "envuser"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("Load(both): %v", err)
	}
	if cfg.RuntimeWSLUser != "envuser" {
		t.Errorf("RuntimeWSLUser = %q, want env to win", cfg.RuntimeWSLUser)
	}
}

func TestLoadWarnsOnRemovedWSLSettings(t *testing.T) {
	noEnv := func(string) string { return "" }
	for _, key := range []string{"runtime_wsl_allowed_distros", "runtime_wsl_allowed_binaries", "runtime_wsl_allowed_dirs"} {
		// A key that carries a value warns once.
		path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x","`+key+`":["/x"]}`)
		cfg, err := Load([]string{"-config", path}, noEnv)
		if err != nil {
			t.Fatalf("%s: Load must still succeed: %v", key, err)
		}
		if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], key) || !strings.Contains(cfg.Warnings[0], "wsl://") {
			t.Errorf("%s: Warnings = %v, want one naming the key and wsl://", key, cfg.Warnings)
		}
		// An empty or null value configures nothing (generated configs hold [])
		// and stays silent.
		for _, empty := range []string{"[]", "null", "[ ]"} {
			path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x","`+key+`":`+empty+`}`)
			cfg, err := Load([]string{"-config", path}, noEnv)
			if err != nil || len(cfg.Warnings) != 0 {
				t.Errorf("%s=%s: err=%v Warnings=%v, want none", key, empty, err, cfg.Warnings)
			}
		}
	}

	env := map[string]string{"OP_AGENT_RUNTIME_WSL_ALLOWED_DISTROS": "Ubuntu"}
	cfg, err := Load([]string{"-gateway-url=https://gw.example", "-token=x"}, func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("Load(env): %v", err)
	}
	if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], "OP_AGENT_RUNTIME_WSL_ALLOWED_DISTROS") || !strings.Contains(cfg.Warnings[0], "wsl://") {
		t.Errorf("env: Warnings = %v", cfg.Warnings)
	}

	// The file key and the env var of one setting give exactly one warning.
	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x","runtime_wsl_allowed_distros":["Ubuntu"]}`)
	cfg, err = Load([]string{"-config", path}, func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("Load(both): %v", err)
	}
	if len(cfg.Warnings) != 1 {
		t.Errorf("file+env: Warnings = %v, want exactly one", cfg.Warnings)
	}
}

func TestLoadWarnsOnMalformedWSLEntries(t *testing.T) {
	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x",
		"runtime_allowed_binaries":["WSL://Ubuntu/x","/usr/bin/ok","wsl://Ubuntu-24.04/home/ai/vllm"],
		"runtime_allowed_dirs":["wsl://Ubuntu-24.04\\home","wsl://Ubuntu-24.04/srv/*"]}`)
	cfg, err := Load([]string{"-config", path}, func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Warnings) != 2 {
		t.Fatalf("Warnings = %v, want 2", cfg.Warnings)
	}
	if !strings.Contains(cfg.Warnings[0], "runtime_allowed_binaries[0]") || !strings.Contains(cfg.Warnings[1], "runtime_allowed_dirs[0]") {
		t.Errorf("Warnings = %v", cfg.Warnings)
	}
}

// TestWSLRAMReserveDefaultAndOverride: env-only, >= 0, a bad value falls back
// to the default (the resolveHostRAMReserveMB contract).
func TestWSLRAMReserveDefaultAndOverride(t *testing.T) {
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	for _, tc := range []struct {
		name string
		env  string
		want int
	}{
		{"unset", "", DefaultWSLRAMReserveMB},
		{"explicit 0", "0", 0},
		{"override", "2048", 2048},
		{"negative", "-1", DefaultWSLRAMReserveMB},
		{"garbage", "lots", DefaultWSLRAMReserveMB},
		{"fractional", "1.5", DefaultWSLRAMReserveMB},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load(base, func(k string) string {
				if k == "OP_AGENT_WSL_RAM_RESERVE_MB" {
					return tc.env
				}
				return ""
			})
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.WSLRAMReserveMB != tc.want {
				t.Errorf("WSLRAMReserveMB = %d, want %d", cfg.WSLRAMReserveMB, tc.want)
			}
		})
	}
	if DefaultWSLRAMReserveMB != 1024 {
		t.Errorf("DefaultWSLRAMReserveMB = %d, want 1024", DefaultWSLRAMReserveMB)
	}
}

// TestDefaultWSLExe: the default wsl.exe path exists only on Windows; elsewhere
// it is empty, which the local policy reads as "WSL not configured".
func TestDefaultWSLExe(t *testing.T) {
	got := defaultWSLExe()
	if runtime.GOOS == "windows" {
		if got != `C:\Program Files\WSL\wsl.exe` {
			t.Errorf("defaultWSLExe() = %q", got)
		}
		return
	}
	if got != "" {
		t.Errorf("defaultWSLExe() = %q on %s, want empty", got, runtime.GOOS)
	}
}

// A malformed or wrong-case WSL entry in runtime_allowed_dirs warns that WSL
// work_dir containment stays on; the binaries list has no such clause.
func TestRuntimeAllowlistWarningsDirContainment(t *testing.T) {
	noenv := func(string) string { return "" }
	cfg := Config{
		RuntimeAllowedBinaries: []string{`wsl://Ubuntu-24.04\x`, "WSL://Ubuntu-24.04/x"},
		RuntimeAllowedDirs:     []string{`wsl://Ubuntu-24.04\srv`, "WSL://Ubuntu-24.04/srv"},
	}
	w := runtimeAllowlistWarnings(cfg, nil, noenv)
	if len(w) != 4 {
		t.Fatalf("warnings = %v, want 4", w)
	}
	for i, wantContain := range []bool{false, false, true, true} {
		if got := strings.Contains(w[i], "containment stays on"); got != wantContain {
			t.Errorf("warning %d %q: containment clause = %v, want %v", i, w[i], got, wantContain)
		}
	}
}

// A look-alike that is not even a wsl:// prefix (wsl:/ typo, wsl:x, WSL:/...)
// warns exactly like a wrong-case WSL:// entry: it is a native path, and in
// runtime_allowed_dirs it also keeps WSL work_dir containment on.
func TestRuntimeAllowlistWarningsLookAlikes(t *testing.T) {
	noenv := func(string) string { return "" }
	cfg := Config{
		RuntimeAllowedBinaries: []string{"/usr/bin/ok", "wsl:x", "WSL:/Ubuntu-24.04/x"},
		RuntimeAllowedDirs:     []string{"wsl:/Ubuntu-24.04/srv", "/srv/ok"},
	}
	w := runtimeAllowlistWarnings(cfg, nil, noenv)
	if len(w) != 3 {
		t.Fatalf("warnings = %v, want 3", w)
	}
	for i, want := range []string{"runtime_allowed_binaries[1]", "runtime_allowed_binaries[2]", "runtime_allowed_dirs[0]"} {
		if !strings.Contains(w[i], want) {
			t.Errorf("warning %d = %q, want it to name %s", i, w[i], want)
		}
	}
	if strings.Contains(w[0], "containment stays on") || !strings.Contains(w[2], "containment stays on") {
		t.Errorf("containment clause wrong: %v", w)
	}
}

const testAgentKey = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"

func TestAgentKeyPrecedence(t *testing.T) {
	envKey := strings.Repeat("ab", 32)
	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x","agent_key":"  `+testAgentKey+`  "}`)

	cfg, err := Load([]string{"-config", path}, func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load(file): %v", err)
	}
	if cfg.AgentKey != testAgentKey {
		t.Errorf("AgentKey = %q, want the trimmed file value", cfg.AgentKey)
	}

	cfg, err = Load([]string{"-config", path}, func(k string) string {
		if k == "OP_AGENT_AGENT_KEY" {
			return "  " + envKey + "\n"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("Load(env): %v", err)
	}
	if cfg.AgentKey != envKey {
		t.Errorf("AgentKey = %q, want the trimmed env value to win", cfg.AgentKey)
	}
}

func TestAgentKeyValidation(t *testing.T) {
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	for _, bad := range []string{testAgentKey[:63], testAgentKey + "0", strings.Repeat("zz", 32)} {
		_, err := Load(base, func(k string) string {
			if k == "OP_AGENT_AGENT_KEY" {
				return bad
			}
			return ""
		})
		if err == nil || !strings.Contains(err.Error(), "agent_key must be 64 hex characters (32 bytes)") {
			t.Errorf("Load with key %q: err = %v", bad, err)
		}
	}
	if _, err := Load(base, func(string) string { return "" }); err != nil {
		t.Errorf("an absent key must load: %v", err)
	}
}

func TestHostpowerOptionsResolution(t *testing.T) {
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	noenv := func(string) string { return "" }
	env := func(k string) string {
		switch k {
		case "OP_AGENT_HOSTPOWER_URL":
			return " http://192.0.2.1:9873 "
		case "OP_AGENT_HOSTPOWER_TOKEN":
			return " ophp_env "
		}
		return ""
	}

	if cfg, err := Load(base, noenv); err != nil || cfg.HostpowerURL != "" || cfg.HostpowerToken != "" {
		t.Fatalf("defaults = %q/%q (err %v), want empty", cfg.HostpowerURL, cfg.HostpowerToken, err)
	}
	if cfg, err := Load(append([]string{"-hostpower-url=http://flag:1", "-hostpower-token=ophp_flag"}, base...), noenv); err != nil || cfg.HostpowerURL != "http://flag:1" || cfg.HostpowerToken != "ophp_flag" {
		t.Fatalf("flags = %q/%q (err %v)", cfg.HostpowerURL, cfg.HostpowerToken, err)
	}
	if cfg, err := Load(base, env); err != nil || cfg.HostpowerURL != "http://192.0.2.1:9873" || cfg.HostpowerToken != "ophp_env" {
		t.Fatalf("env = %q/%q (err %v), want trimmed values", cfg.HostpowerURL, cfg.HostpowerToken, err)
	}
	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x","hostpower_url":" http://file:2 ","hostpower_token":"ophp_file"}`)
	if cfg, err := Load([]string{"-config", path}, noenv); err != nil || cfg.HostpowerURL != "http://file:2" || cfg.HostpowerToken != "ophp_file" {
		t.Fatalf("file = %q/%q (err %v)", cfg.HostpowerURL, cfg.HostpowerToken, err)
	}
	flags := []string{"-config", path, "-hostpower-url=http://flag:1", "-hostpower-token=ophp_flag"}
	if cfg, err := Load(flags, env); err != nil || cfg.HostpowerURL != "http://flag:1" || cfg.HostpowerToken != "ophp_flag" {
		t.Fatalf("flag over env/file = %q/%q (err %v)", cfg.HostpowerURL, cfg.HostpowerToken, err)
	}
	if cfg, err := Load([]string{"-config", path}, env); err != nil || cfg.HostpowerURL != "http://192.0.2.1:9873" || cfg.HostpowerToken != "ophp_env" {
		t.Fatalf("env over file = %q/%q (err %v)", cfg.HostpowerURL, cfg.HostpowerToken, err)
	}
}

func TestLoadWarnsOnHostpowerOptions(t *testing.T) {
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	for _, tc := range []struct {
		name, url, token string
		want             string // substring of the one warning; "" = no warning
	}{
		{"url only", "http://192.0.2.10:9873", "", ""},
		{"https with token", "https://192.0.2.10:9873/", "ophp_tok", "without hostpower_tls_fingerprint"},
		{"nothing", "", "", ""},
		{"token without url", "", "ophp_tok", "hostpower_url is empty"},
		{"no scheme", "192.0.2.10:9873", "", "http:// or https://"},
		{"host only", "192.0.2.10", "", "http:// or https://"},
		{"other scheme", "ftp://192.0.2.10:9873", "", "http:// or https://"},
		{"no host", "http:///v1", "", "with a host"},
		{"unparsable", "http://[::1", "ophp_tok", "with a host"},
	} {
		env := map[string]string{"OP_AGENT_HOSTPOWER_URL": tc.url, "OP_AGENT_HOSTPOWER_TOKEN": tc.token}
		cfg, err := Load(base, func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("%s: Load must still succeed: %v", tc.name, err)
		}
		if tc.want == "" {
			if len(cfg.Warnings) != 0 {
				t.Errorf("%s: Warnings = %v, want none", tc.name, cfg.Warnings)
			}
			continue
		}
		if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], tc.want) {
			t.Errorf("%s: Warnings = %v, want one containing %q", tc.name, cfg.Warnings, tc.want)
		}
		for _, w := range cfg.Warnings {
			if tc.token != "" && strings.Contains(w, tc.token) {
				t.Errorf("%s: warning leaks the token: %q", tc.name, w)
			}
		}
	}
}

// setConfigGOOS points the helper_socket resolution at goos for one test.
func setConfigGOOS(t *testing.T, goos string) {
	t.Helper()
	orig := configGOOS
	configGOOS = goos
	t.Cleanup(func() { configGOOS = orig })
}

func TestHelperSocketDefaultLinux(t *testing.T) {
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	noenv := func(string) string { return "" }

	// Without injection the default follows the real OS.
	cfg, err := Load(base, noenv)
	if err != nil {
		t.Fatal(err)
	}
	want := ""
	if runtime.GOOS == "linux" {
		want = collector.HelperDefaultSocket
	}
	if cfg.HelperSocket != want {
		t.Fatalf("default on %s = %q, want %q", runtime.GOOS, cfg.HelperSocket, want)
	}

	setConfigGOOS(t, "linux")
	if cfg, err := Load(base, noenv); err != nil || cfg.HelperSocket != collector.HelperDefaultSocket || len(cfg.Warnings) != 0 {
		t.Fatalf("linux default = %q, warnings %v (err %v), want %q", cfg.HelperSocket, cfg.Warnings, err, collector.HelperDefaultSocket)
	}
	env := func(k string) string {
		if k == "OP_AGENT_HELPER_SOCKET" {
			return " /run/env.sock "
		}
		return ""
	}
	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x","helper_socket":"/run/file.sock"}`)
	if cfg, err := Load([]string{"-config", path}, noenv); err != nil || cfg.HelperSocket != "/run/file.sock" {
		t.Fatalf("file = %q (err %v)", cfg.HelperSocket, err)
	}
	if cfg, err := Load([]string{"-config", path}, env); err != nil || cfg.HelperSocket != "/run/env.sock" {
		t.Fatalf("env over file = %q (err %v), want trimmed env value", cfg.HelperSocket, err)
	}
	if cfg, err := Load([]string{"-config", path, "-helper-socket=/run/flag.sock"}, env); err != nil || cfg.HelperSocket != "/run/flag.sock" {
		t.Fatalf("flag over env/file = %q (err %v)", cfg.HelperSocket, err)
	}
}

func TestHelperSocketOff(t *testing.T) {
	setConfigGOOS(t, "linux")
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	noenv := func(string) string { return "" }
	offEnv := func(k string) string {
		if k == "OP_AGENT_HELPER_SOCKET" {
			return "off"
		}
		return ""
	}
	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x","helper_socket":"off"}`)
	for _, tc := range []struct {
		name string
		args []string
		env  func(string) string
	}{
		{"env", base, offEnv},
		{"flag", append([]string{"-helper-socket=off"}, base...), noenv},
		{"file", []string{"-config", path}, noenv},
	} {
		cfg, err := Load(tc.args, tc.env)
		if err != nil || cfg.HelperSocket != "" || len(cfg.Warnings) != 0 {
			t.Errorf("%s: HelperSocket = %q, warnings %v (err %v), want empty, none", tc.name, cfg.HelperSocket, cfg.Warnings, err)
		}
	}
}

func TestHelperSocketRelativeWarns(t *testing.T) {
	setConfigGOOS(t, "linux")
	cfg, err := Load([]string{"-gateway-url=https://gw.example", "-token=x", "-helper-socket=run/agent.sock"}, func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load must still succeed: %v", err)
	}
	if cfg.HelperSocket != "" {
		t.Fatalf("HelperSocket = %q, want empty (a relative path turns the helper off)", cfg.HelperSocket)
	}
	want := []string{"helper_socket must be an absolute path; the helper source stays off"}
	if !reflect.DeepEqual(cfg.Warnings, want) {
		t.Fatalf("Warnings = %v, want %v", cfg.Warnings, want)
	}
}

func TestHelperSocketNonLinuxWarns(t *testing.T) {
	setConfigGOOS(t, "darwin")
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	noenv := func(string) string { return "" }
	cfg, err := Load(append([]string{"-helper-socket=/run/op-agent-helper/agent.sock"}, base...), noenv)
	if err != nil {
		t.Fatalf("Load must still succeed: %v", err)
	}
	want := []string{"helper_socket is set but the helper is only used on Linux; ignored"}
	if cfg.HelperSocket != "" || !reflect.DeepEqual(cfg.Warnings, want) {
		t.Fatalf("HelperSocket = %q, Warnings = %v, want empty and %v", cfg.HelperSocket, cfg.Warnings, want)
	}
	for _, args := range [][]string{base, append([]string{"-helper-socket=off"}, base...)} {
		if cfg, err := Load(args, noenv); err != nil || cfg.HelperSocket != "" || len(cfg.Warnings) != 0 {
			t.Errorf("%v: HelperSocket = %q, warnings %v (err %v), want empty, none", args, cfg.HelperSocket, cfg.Warnings, err)
		}
	}
}

const testFP = "ab12cd34ef56ab12cd34ef56ab12cd34ef56ab12cd34ef56ab12cd34ef56ab12"

func TestHostpowerTLSFingerprintResolution(t *testing.T) {
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	noenv := func(string) string { return "" }
	other := "11" + testFP[2:]
	third := "22" + testFP[2:]
	env := func(k string) string {
		if k == "OP_AGENT_HOSTPOWER_TLS_FINGERPRINT" {
			return " " + strings.ToUpper(testFP) + " "
		}
		return ""
	}
	if cfg, err := Load(base, noenv); err != nil || cfg.HostpowerTLSFingerprint != "" {
		t.Fatalf("default = %q (err %v)", cfg.HostpowerTLSFingerprint, err)
	}
	if cfg, err := Load(base, env); err != nil || cfg.HostpowerTLSFingerprint != testFP {
		t.Fatalf("env = %q (err %v), want normalised", cfg.HostpowerTLSFingerprint, err)
	}
	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x","hostpower_tls_fingerprint":"`+other+`"}`)
	if cfg, err := Load([]string{"-config", path}, noenv); err != nil || cfg.HostpowerTLSFingerprint != other {
		t.Fatalf("file = %q (err %v)", cfg.HostpowerTLSFingerprint, err)
	}
	if cfg, err := Load([]string{"-config", path}, env); err != nil || cfg.HostpowerTLSFingerprint != testFP {
		t.Fatalf("env over file = %q (err %v)", cfg.HostpowerTLSFingerprint, err)
	}
	if cfg, err := Load([]string{"-config", path, "-hostpower-tls-fingerprint=" + third}, env); err != nil || cfg.HostpowerTLSFingerprint != third {
		t.Fatalf("flag over env/file = %q (err %v)", cfg.HostpowerTLSFingerprint, err)
	}
}

// The accept/reject table mirrors collector.ParseHostpowerFingerprint (config
// may not import collector).
func TestNormalizeHostpowerFingerprint(t *testing.T) {
	colon := ""
	for i := 0; i < len(testFP); i += 2 {
		if i > 0 {
			colon += ":"
		}
		colon += testFP[i : i+2]
	}
	for _, tc := range []struct {
		in   string
		want string
		ok   bool
	}{
		{testFP, testFP, true},
		{"  " + strings.ToUpper(testFP) + "\n", testFP, true},
		{colon, testFP, true},
		{strings.ToUpper(colon), testFP, true},
		{"", "", false},
		{testFP[:62], "", false},
		{testFP + "00", "", false},
		{"zz" + testFP[2:], "", false},
		{"ab 12" + testFP[5:], "", false},
	} {
		got, ok := normalizeHostpowerFingerprint(tc.in)
		if ok != tc.ok || (ok && got != tc.want) {
			t.Errorf("normalize(%q) = %q,%v want %q,%v", tc.in, got, ok, tc.want, tc.ok)
		}
		if v := ValidHostpowerFingerprint(tc.in); v != tc.ok {
			t.Errorf("ValidHostpowerFingerprint(%q) = %v, want %v", tc.in, v, tc.ok)
		}
	}
}

func TestNormalizeHostpowerFingerprintMatchesCollector(t *testing.T) {
	colon := func(h string) string {
		var parts []string
		for i := 0; i < len(h); i += 2 {
			parts = append(parts, h[i:i+2])
		}
		return strings.Join(parts, ":")
	}
	mixed := strings.ToUpper(testFP[:32]) + testFP[32:]
	for _, in := range []string{
		testFP,
		"  " + strings.ToUpper(testFP) + "\t\n",
		strings.ToUpper(colon(testFP)),
		colon(testFP),
		mixed,
		colon(mixed),
		"",
		"   ",
		testFP[:63],
		testFP + "0",
		"zz" + testFP[2:],
		testFP[:10] + " " + testFP[10:],
		"sha256:" + testFP,
		"sha256:" + colon(testFP),
		"a:" + testFP[1:],
		":" + testFP,
		testFP + ":",
		strings.Repeat(":", 5) + testFP,
		colon(testFP[:62]),
	} {
		got, ok := normalizeHostpowerFingerprint(in)
		parsed, err := collector.ParseHostpowerFingerprint(in)
		if ok != (err == nil) {
			t.Errorf("%q: config ok=%v, collector err=%v", in, ok, err)
			continue
		}
		if ok && got != hex.EncodeToString(parsed) {
			t.Errorf("%q: config %q, collector %q", in, got, hex.EncodeToString(parsed))
		}
	}
}

func TestLoadWarnsOnHostpowerTLSFingerprint(t *testing.T) {
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	for _, tc := range []struct {
		name, url, fp string
		want          string
	}{
		{"https with pin", "https://192.0.2.10:9873", testFP, ""},
		{"invalid format", "https://192.0.2.10:9873", "nothex", "is not a SHA-256 fingerprint"},
		{"pin with http", "http://192.0.2.10:9873", testFP, "requires an https:// hostpower_url; every hostpower request will fail"},
		{"pin without url", "", testFP, "hostpower_tls_fingerprint is set but hostpower_url is empty: the fingerprint is unused and the hostpower HTTP source stays off"},
		{"https without pin", "https://192.0.2.10:9873", "", "hostpower_url is https:// without hostpower_tls_fingerprint: the certificate must chain to a system CA and match the host name; a self-signed hostpower certificate fails every request"},
	} {
		env := map[string]string{"OP_AGENT_HOSTPOWER_URL": tc.url, "OP_AGENT_HOSTPOWER_TLS_FINGERPRINT": tc.fp}
		cfg, err := Load(base, func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if tc.want == "" {
			if len(cfg.Warnings) != 0 {
				t.Errorf("%s: Warnings = %v, want none", tc.name, cfg.Warnings)
			}
			continue
		}
		if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], tc.want) {
			t.Errorf("%s: Warnings = %v, want one containing %q", tc.name, cfg.Warnings, tc.want)
		}
		for _, w := range cfg.Warnings {
			if strings.Contains(w, "192.0.2.10") {
				t.Errorf("%s: warning leaks the URL: %q", tc.name, w)
			}
		}
	}
}

func TestHostpowerTLSFingerprintWarningCombinations(t *testing.T) {
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	load := func(url, fp string) []string {
		env := map[string]string{"OP_AGENT_HOSTPOWER_URL": url, "OP_AGENT_HOSTPOWER_TLS_FINGERPRINT": fp}
		cfg, err := Load(base, func(k string) string { return env[k] })
		if err != nil {
			t.Fatal(err)
		}
		return cfg.Warnings
	}
	w := load("", "nothex")
	if len(w) != 2 || !strings.Contains(w[0], "is not a SHA-256 fingerprint") || !strings.Contains(w[1], "fingerprint is unused") {
		t.Errorf("malformed pin + empty URL = %v, want the invalid-format and the unused warning", w)
	}
	w = load("https://192.0.2.10:9873", "nothex")
	if len(w) != 1 || strings.Contains(w[0], "without hostpower_tls_fingerprint") {
		t.Errorf("invalid pin + https URL = %v, want only the invalid-format warning", w)
	}
}

// TestLoadRuntimeAllowedLogDirs proves the log-file allowlist follows the
// env > file precedence and the comma-separated env form of
// runtime_allowed_dirs.
func TestLoadRuntimeAllowedLogDirs(t *testing.T) {
	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x",
		"runtime_allowed_log_dirs":["/var/log/models"]}`)
	cfg, err := Load([]string{"-config", path}, func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if want := []string{"/var/log/models"}; !reflect.DeepEqual(cfg.RuntimeAllowedLogDirs, want) {
		t.Errorf("file: RuntimeAllowedLogDirs = %#v, want %#v", cfg.RuntimeAllowedLogDirs, want)
	}

	env := func(k string) string {
		if k == "OP_AGENT_RUNTIME_ALLOWED_LOG_DIRS" {
			return "/a, /b"
		}
		return ""
	}
	cfg, err = Load([]string{"-config", path}, env)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if want := []string{"/a", "/b"}; !reflect.DeepEqual(cfg.RuntimeAllowedLogDirs, want) {
		t.Errorf("env: RuntimeAllowedLogDirs = %#v, want %#v", cfg.RuntimeAllowedLogDirs, want)
	}

	cfg, err = Load([]string{"-gateway-url=https://gw.example", "-token=x"}, func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RuntimeAllowedLogDirs != nil {
		t.Errorf("absent: RuntimeAllowedLogDirs = %#v, want nil", cfg.RuntimeAllowedLogDirs)
	}
}

// TestRuntimeAllowedLogDirsWarnings proves the new list warns, naming
// runtime_allowed_log_dirs[i], on a malformed wsl: entry, a look-alike WSL://
// entry and a relative entry, with log-file wording (not work_dir
// containment), and stays silent for valid entries.
func TestRuntimeAllowedLogDirsWarnings(t *testing.T) {
	cfg := Config{RuntimeAllowedLogDirs: []string{
		`wsl://Ubuntu-24.04\srv`,      // 0 malformed
		"WSL://Ubuntu-24.04/srv",      // 1 look-alike
		"logs/models",                 // 2 relative
		"wsl://Ubuntu-24.04/srv/logs", // 3 valid
		"/var/log",                    // 4 valid
		`C:\logs\*`,                   // 5 valid
	}}
	w := runtimeAllowlistWarnings(cfg, nil, func(string) string { return "" })
	if len(w) != 3 {
		t.Fatalf("Warnings = %v, want 3", w)
	}
	for i, idx := range []int{0, 1, 2} {
		want := fmt.Sprintf("runtime_allowed_log_dirs[%d]", idx)
		if !strings.Contains(w[i], want) {
			t.Errorf("warning %q does not name %s", w[i], want)
		}
		if strings.Contains(w[i], "work_dir containment") {
			t.Errorf("warning %q carries work_dir wording", w[i])
		}
	}
	if !strings.Contains(w[0], "log files of WSL specs") {
		t.Errorf("malformed wsl warning = %q", w[0])
	}
	if !strings.Contains(w[2], "not an absolute path") {
		t.Errorf("relative warning = %q", w[2])
	}
	for _, valid := range []int{3, 4, 5} {
		name := fmt.Sprintf("runtime_allowed_log_dirs[%d]", valid)
		for _, m := range w {
			if strings.Contains(m, name) {
				t.Errorf("valid entry %s produced a warning: %q", name, m)
			}
		}
	}
	// runtime_allowed_dirs behaviour is unchanged: a relative entry is silent.
	if got := runtimeAllowlistWarnings(Config{RuntimeAllowedDirs: []string{"rel/dir"}}, nil, func(string) string { return "" }); len(got) != 0 {
		t.Errorf("runtime_allowed_dirs relative entry warned: %v", got)
	}
}

func TestLoadStorageAndInstallDirs(t *testing.T) {
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	noEnv := func(string) string { return "" }

	cfg, err := Load(base, noEnv)
	if err != nil {
		t.Fatalf("Load(absent): %v", err)
	}
	if dirs := cfg.DiskDirs(); len(dirs) != 0 {
		t.Errorf("DiskDirs() with nothing configured = %v, want none", dirs)
	}

	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x",
		"storage_binaries_dir":"/srv/sb","storage_models_dir":"/srv/sm",
		"install_binaries_dir":"/opt/ib","install_models_dir":"/opt/im"}`)
	cfg, err = Load([]string{"-config", path}, noEnv)
	if err != nil {
		t.Fatalf("Load(file): %v", err)
	}
	want := []DiskDir{
		{Kind: "storage_binaries", Path: "/srv/sb"},
		{Kind: "storage_models", Path: "/srv/sm"},
		{Kind: "install_binaries", Path: "/opt/ib"},
		{Kind: "install_models", Path: "/opt/im"},
	}
	if got := cfg.DiskDirs(); !reflect.DeepEqual(got, want) {
		t.Errorf("DiskDirs() = %v, want %v", got, want)
	}

	// Env beats the file and is trimmed; only configured kinds are listed.
	env := map[string]string{
		"OP_AGENT_STORAGE_MODELS_DIR":   " /env/sm ",
		"OP_AGENT_INSTALL_BINARIES_DIR": "/env/ib",
	}
	cfg, err = Load(base, func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("Load(env): %v", err)
	}
	want = []DiskDir{
		{Kind: "storage_models", Path: "/env/sm"},
		{Kind: "install_binaries", Path: "/env/ib"},
	}
	if got := cfg.DiskDirs(); !reflect.DeepEqual(got, want) {
		t.Errorf("DiskDirs(env) = %v, want %v", got, want)
	}
	cfg, err = Load([]string{"-config", path}, func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("Load(both): %v", err)
	}
	if cfg.StorageModelsDir != "/env/sm" || cfg.StorageBinariesDir != "/srv/sb" {
		t.Errorf("env must win per key: %+v", cfg)
	}
}

func TestValidateRejectsRelativeStorageDir(t *testing.T) {
	abs := t.TempDir()
	for name, set := range map[string]func(*Config){
		"storage_binaries_dir": func(c *Config) { c.StorageBinariesDir = "rel/dir" },
		"storage_models_dir":   func(c *Config) { c.StorageModelsDir = "rel/dir" },
		"install_binaries_dir": func(c *Config) { c.InstallBinariesDir = "rel/dir" },
		"install_models_dir":   func(c *Config) { c.InstallModelsDir = "rel/dir" },
	} {
		c := Config{
			GatewayURL: "https://gw.example", Token: "x", AgentKey: testAgentKey, Interval: time.Second, Transport: TransportWebSocket, CertMode: CertModeOff,
			StorageListenPort: 8700, StorageHFEndpoint: "https://huggingface.co", StorageMaxConcurrentTransfers: 2,
		}
		if err := c.Validate(); err != nil {
			t.Fatalf("%s: baseline Validate: %v", name, err)
		}
		set(&c)
		err := c.Validate()
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: Validate() = %v, want an error naming the setting", name, err)
		}
		st, in := filepath.Join(abs, "storage"), filepath.Join(abs, "install")
		c.StorageBinariesDir, c.StorageModelsDir, c.InstallBinariesDir, c.InstallModelsDir = st, st, in, in
		if err := c.Validate(); err != nil {
			t.Errorf("%s: absolute dirs rejected: %v", name, err)
		}
	}
}

func TestValidateRejectsOverlappingStorageAndInstallDirs(t *testing.T) {
	base := func() Config {
		return Config{
			GatewayURL: "https://gw.example", Token: "x", AgentKey: testAgentKey, Interval: time.Second, Transport: TransportWebSocket, CertMode: CertModeOff,
			StorageListenPort: 8700, StorageHFEndpoint: "https://huggingface.co", StorageMaxConcurrentTransfers: 2,
		}
	}
	root := t.TempDir()
	p := func(parts ...string) string { return filepath.Join(append([]string{root}, parts...)...) }
	refused := map[string]struct {
		set  func(*Config)
		keys [2]string
	}{
		"models equal": {func(c *Config) { c.StorageModelsDir, c.InstallModelsDir = p("m"), p("m") }, [2]string{"storage_models_dir", "install_models_dir"}},
		"binaries equal after Clean": {func(c *Config) {
			c.StorageBinariesDir, c.InstallBinariesDir = p("b"), p("x", "..", "b")+string(filepath.Separator)
		}, [2]string{"storage_binaries_dir", "install_binaries_dir"}},
		"cross kinds equal":         {func(c *Config) { c.StorageModelsDir, c.InstallBinariesDir = p("d"), p("d") }, [2]string{"storage_models_dir", "install_binaries_dir"}},
		"install inside storage":    {func(c *Config) { c.StorageModelsDir, c.InstallModelsDir = p("s"), p("s", "inst") }, [2]string{"storage_models_dir", "install_models_dir"}},
		"storage inside install":    {func(c *Config) { c.StorageBinariesDir, c.InstallModelsDir = p("i", "s"), p("i") }, [2]string{"storage_binaries_dir", "install_models_dir"}},
		"install nested in install": {func(c *Config) { c.InstallModelsDir, c.InstallBinariesDir = p("i"), p("i", ".staging", "b") }, [2]string{"install_binaries_dir", "install_models_dir"}},
		"storage nested in storage": {func(c *Config) { c.StorageModelsDir, c.StorageBinariesDir = p("s"), p("s", "bin") }, [2]string{"storage_binaries_dir", "storage_models_dir"}},
	}
	for name, tc := range refused {
		c := base()
		tc.set(&c)
		err := c.Validate()
		if err == nil || !strings.Contains(err.Error(), tc.keys[0]) || !strings.Contains(err.Error(), tc.keys[1]) {
			t.Errorf("%s: Validate() = %v, want an error naming %v", name, err, tc.keys)
		}
	}
	accepted := map[string]func(*Config){
		"separate":                   func(c *Config) { c.StorageModelsDir, c.InstallModelsDir = p("s"), p("i") },
		"sibling with shared prefix": func(c *Config) { c.StorageModelsDir, c.InstallModelsDir = p("models"), p("models-installed") },
		"install dirs equal":         func(c *Config) { c.InstallModelsDir, c.InstallBinariesDir = p("i"), p("i") },
		"storage dirs equal":         func(c *Config) { c.StorageModelsDir, c.StorageBinariesDir = p("s"), p("s") },
	}
	for name, set := range accepted {
		c := base()
		set(&c)
		if err := c.Validate(); err != nil {
			t.Errorf("%s: Validate() = %v", name, err)
		}
	}
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		c := base()
		c.StorageModelsDir, c.InstallModelsDir = p("Models"), p("models")
		if err := c.Validate(); err == nil {
			t.Error("case-folded equal dirs accepted on a case-insensitive platform")
		}
	}
}

func TestLoadStorageServerSettings(t *testing.T) {
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	noEnv := func(string) string { return "" }

	cfg, err := Load(base, noEnv)
	if err != nil {
		t.Fatalf("Load(defaults): %v", err)
	}
	if cfg.StorageListen != "" || cfg.StorageListenPort != 8700 ||
		cfg.StorageHFTokenEnv != "" || cfg.StorageHFEndpoint != "https://huggingface.co" ||
		cfg.StorageMaxConcurrentTransfers != 2 || cfg.StorageMaxTransferMbps != 0 {
		t.Errorf("defaults = %+v", cfg)
	}
	if cfg.StorageConfigured() {
		t.Errorf("StorageConfigured() with no dir = true")
	}

	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x",
		"storage_models_dir":"/srv/sm",
		"storage_listen":"10.0.0.5","storage_listen_port":9100,
		"storage_hf_token_env":"HF_TOKEN","storage_hf_endpoint":"https://hf.example",
		"storage_max_concurrent_transfers":4,"storage_max_transfer_mbps":250}`)
	cfg, err = Load([]string{"-config", path}, noEnv)
	if err != nil {
		t.Fatalf("Load(file): %v", err)
	}
	if cfg.StorageListen != "10.0.0.5" || cfg.StorageListenPort != 9100 ||
		cfg.StorageHFTokenEnv != "HF_TOKEN" || cfg.StorageHFEndpoint != "https://hf.example" ||
		cfg.StorageMaxConcurrentTransfers != 4 || cfg.StorageMaxTransferMbps != 250 {
		t.Errorf("file = %+v", cfg)
	}
	if !cfg.StorageConfigured() {
		t.Errorf("StorageConfigured() with a models dir = false")
	}
	if got, want := cfg.TransferCachePath(), filepath.Join(filepath.Dir(cfg.RuntimeCachePath), "server-agent-transfers.cache.json"); got != want {
		t.Errorf("TransferCachePath() = %q, want %q", got, want)
	}

	env := map[string]string{
		"OP_AGENT_STORAGE_LISTEN":                   " 127.0.0.1 ",
		"OP_AGENT_STORAGE_LISTEN_PORT":              "9200",
		"OP_AGENT_STORAGE_HF_TOKEN_ENV":             "MY_HF",
		"OP_AGENT_STORAGE_HF_ENDPOINT":              "http://mirror.local",
		"OP_AGENT_STORAGE_MAX_CONCURRENT_TRANSFERS": "8",
		"OP_AGENT_STORAGE_MAX_TRANSFER_MBPS":        "10",
	}
	cfg, err = Load([]string{"-config", path}, func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("Load(env): %v", err)
	}
	if cfg.StorageListen != "127.0.0.1" || cfg.StorageListenPort != 9200 ||
		cfg.StorageHFTokenEnv != "MY_HF" || cfg.StorageHFEndpoint != "http://mirror.local" ||
		cfg.StorageMaxConcurrentTransfers != 8 || cfg.StorageMaxTransferMbps != 10 {
		t.Errorf("env = %+v", cfg)
	}
}

func TestValidateRejectsBadStorageSettings(t *testing.T) {
	good := func() Config {
		return Config{
			GatewayURL: "https://gw.example", Token: "x", AgentKey: testAgentKey, Interval: time.Second,
			Transport: TransportWebSocket, CertMode: CertModeOff, StorageModelsDir: "/srv/sm",
			StorageListenPort: 8700, StorageHFEndpoint: "https://huggingface.co", StorageMaxConcurrentTransfers: 2,
		}
	}
	if err := good().Validate(); err != nil {
		t.Fatalf("baseline Validate: %v", err)
	}
	for name, set := range map[string]func(*Config){
		"storage_listen_port":              func(c *Config) { c.StorageListenPort = 0 },
		"storage_max_concurrent_transfers": func(c *Config) { c.StorageMaxConcurrentTransfers = 17 },
		"storage_max_transfer_mbps":        func(c *Config) { c.StorageMaxTransferMbps = -1 },
		"storage_hf_token_env":             func(c *Config) { c.StorageHFTokenEnv = "1BAD" },
		"storage_hf_endpoint":              func(c *Config) { c.StorageHFEndpoint = "ftp://x" },
	} {
		c := good()
		set(&c)
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: Validate() = %v, want an error naming the setting", name, err)
		}
	}
	for name, set := range map[string]func(*Config){
		"port 65535": func(c *Config) { c.StorageListenPort = 65535 },
		"conc 16":    func(c *Config) { c.StorageMaxConcurrentTransfers = 16 },
		"mbps 100":   func(c *Config) { c.StorageMaxTransferMbps = 100 },
		"token env":  func(c *Config) { c.StorageHFTokenEnv = "_HF_token9" },
		"http endpt": func(c *Config) { c.StorageHFEndpoint = "http://10.0.0.1:8080" },
	} {
		c := good()
		set(&c)
		if err := c.Validate(); err != nil {
			t.Errorf("%s: rejected: %v", name, err)
		}
	}
}

func TestLoadRejectsExplicitZeroStorageSettings(t *testing.T) {
	noEnv := func(string) string { return "" }
	for key, env := range map[string]string{
		"storage_listen_port":              "OP_AGENT_STORAGE_LISTEN_PORT",
		"storage_max_concurrent_transfers": "OP_AGENT_STORAGE_MAX_CONCURRENT_TRANSFERS",
	} {
		path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x","`+key+`":0}`)
		if _, err := Load([]string{"-config", path}, noEnv); err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("file %s=0: err = %v, want an error naming the setting", key, err)
		}
		base := []string{"-gateway-url=https://gw.example", "-token=x"}
		if _, err := Load(base, func(k string) string {
			if k == env {
				return "0"
			}
			return ""
		}); err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("env %s=0: err = %v, want an error naming the setting", key, err)
		}
		// A malformed env value falls through (resolveInt behaviour) to the default.
		cfg, err := Load(base, func(k string) string {
			if k == env {
				return "abc"
			}
			return ""
		})
		if err != nil || (cfg.StorageListenPort != 8700 || cfg.StorageMaxConcurrentTransfers != 2) {
			t.Errorf("env %s=abc: cfg ports %d/%d err %v, want defaults", key, cfg.StorageListenPort, cfg.StorageMaxConcurrentTransfers, err)
		}
	}
}

func TestValidateStorageEndpointNeverEchoesCredentials(t *testing.T) {
	for name, ep := range map[string]string{
		"userinfo": "https://user:s3cr3t@hf.example",
		"query":    "https://hf.example/?token=s3cr3t",
		"fragment": "https://hf.example/#s3cr3t",
	} {
		c := Config{
			GatewayURL: "https://gw.example", Token: "x", AgentKey: testAgentKey, Interval: time.Second,
			Transport: TransportWebSocket, CertMode: CertModeOff, StorageHFEndpoint: ep,
		}
		err := c.Validate()
		if err == nil || !strings.Contains(err.Error(), "storage_hf_endpoint") || strings.Contains(err.Error(), "s3cr3t") {
			t.Errorf("%s: Validate() = %v, want a setting-named error without the secret", name, err)
		}
	}
}

func TestValidateChecksConcurrencyForInstallOnly(t *testing.T) {
	c := Config{GatewayURL: "https://gw.example", Token: "t", Interval: time.Second, InstallBinariesDir: "/x", StorageMaxConcurrentTransfers: 99}
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "storage_max_concurrent_transfers") {
		t.Fatalf("Validate = %v, want the concurrency error for an install-only config", err)
	}
}

func TestLedgerPathInsideInstallDirRejected(t *testing.T) {
	root := t.TempDir()
	p := func(parts ...string) string { return filepath.Join(append([]string{root}, parts...)...) }
	base := func() Config {
		return Config{
			GatewayURL: "https://gw.example", Token: "x", AgentKey: testAgentKey, Interval: time.Second, Transport: TransportWebSocket, CertMode: CertModeOff,
			StorageListenPort: 8700, StorageHFEndpoint: "https://huggingface.co", StorageMaxConcurrentTransfers: 2,
			RuntimeCachePath: p("state", "server-agent-runtime.cache.json"),
		}
	}
	if got, want := base().InstallLedgerPath(), p("state", "server-agent-install-ledger.json"); got != want {
		t.Fatalf("InstallLedgerPath = %q, want %q", got, want)
	}
	refused := map[string]func(*Config){
		"install_binaries_dir": func(c *Config) { c.InstallBinariesDir = p("state") },
		"install_models_dir":   func(c *Config) { c.InstallModelsDir = p("state") },
		"storage_binaries_dir": func(c *Config) { c.StorageBinariesDir = p() },
		"storage_models_dir":   func(c *Config) { c.StorageModelsDir = p("state", "..", "state") },
		"mirror_dir":           func(c *Config) { c.StorageModelsDir, c.MirrorDir = p("store"), p("state") },
	}
	for name, set := range refused {
		c := base()
		set(&c)
		err := c.Validate()
		if err == nil || !strings.Contains(err.Error(), "install ledger path") || !strings.Contains(err.Error(), "lies inside "+name) {
			t.Errorf("%s: Validate() = %v", name, err)
		}
		if err != nil && strings.Contains(err.Error(), root) {
			t.Errorf("%s: error names a path: %v", name, err)
		}
	}
	for name, set := range map[string]func(*Config){
		"sibling dirs":  func(c *Config) { c.InstallBinariesDir, c.StorageModelsDir = p("bins"), p("store") },
		"shared prefix": func(c *Config) { c.InstallBinariesDir = p("state-bins") },
		"none":          func(c *Config) {},
	} {
		c := base()
		set(&c)
		if err := c.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestLedgerPathMustBeAbsoluteWithInstallDir(t *testing.T) {
	root := t.TempDir()
	c := Config{
		GatewayURL: "https://gw.example", Token: "x", AgentKey: testAgentKey, Interval: time.Second, Transport: TransportWebSocket, CertMode: CertModeOff,
		StorageListenPort: 8700, StorageHFEndpoint: "https://huggingface.co", StorageMaxConcurrentTransfers: 2,
		InstallBinariesDir: filepath.Join(root, "bins"), RuntimeCachePath: "relative.cache.json",
	}
	err := c.Validate()
	if err == nil || !strings.Contains(err.Error(), "install ledger path") || strings.Contains(err.Error(), "relative.cache") {
		t.Fatalf("Validate = %v", err)
	}
	// Case-folded containment on case-insensitive platforms.
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		c.RuntimeCachePath = filepath.Join(root, "State", "rt.json")
		c.InstallBinariesDir = filepath.Join(root, "state")
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "lies inside install_binaries_dir") {
			t.Fatalf("case-folded: %v", err)
		}
	}
}

// TestInstallScriptSettings pins install_allow_scripts (env > file >
// default false, no flag form) and install_script_timeout (env > file >
// default 2h, range 1m..24h, an unparsable or out-of-range value fails
// startup).
func TestInstallScriptSettings(t *testing.T) {
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	noenv := func(string) string { return "" }
	envOf := func(kv map[string]string) func(string) string {
		return func(k string) string { return kv[k] }
	}

	cfg, err := Load(base, noenv)
	if err != nil || cfg.InstallAllowScripts || cfg.InstallScriptTimeout != 2*time.Hour {
		t.Fatalf("defaults = %v / %v (err %v), want false / 2h", cfg.InstallAllowScripts, cfg.InstallScriptTimeout, err)
	}
	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x","install_allow_scripts":true,"install_script_timeout":"90m"}`)
	cfg, err = Load([]string{"-config", path}, noenv)
	if err != nil || !cfg.InstallAllowScripts || cfg.InstallScriptTimeout != 90*time.Minute {
		t.Fatalf("file = %v / %v (err %v), want true / 90m", cfg.InstallAllowScripts, cfg.InstallScriptTimeout, err)
	}
	cfg, err = Load([]string{"-config", path}, envOf(map[string]string{
		"OP_AGENT_INSTALL_ALLOW_SCRIPTS":  "false",
		"OP_AGENT_INSTALL_SCRIPT_TIMEOUT": "3h",
	}))
	if err != nil || cfg.InstallAllowScripts || cfg.InstallScriptTimeout != 3*time.Hour {
		t.Fatalf("env over file = %v / %v (err %v), want false / 3h", cfg.InstallAllowScripts, cfg.InstallScriptTimeout, err)
	}
	for _, bad := range []string{"30s", "59s", "24h1s", "48h", "soon", "-1h", "0"} {
		if _, err := Load(base, envOf(map[string]string{"OP_AGENT_INSTALL_SCRIPT_TIMEOUT": bad})); err == nil {
			t.Errorf("install_script_timeout %q was accepted, want a startup error", bad)
		}
	}
	for _, ok := range []string{"1m", "24h"} {
		if _, err := Load(base, envOf(map[string]string{"OP_AGENT_INSTALL_SCRIPT_TIMEOUT": ok})); err != nil {
			t.Errorf("install_script_timeout %q refused: %v", ok, err)
		}
	}
	for _, flagForm := range []string{"-install-allow-scripts", "-install-script-timeout=1h"} {
		if _, err := Load(append(base, flagForm), noenv); err == nil {
			t.Errorf("flag %s was accepted; the settings are file or environment only", flagForm)
		}
	}
}

// TestWSLSettingsValidation pins install_wsl_roots and install_wsl_helpers:
// lists of wsl://<distro>/<path> entries (env > file, no flag form), at most
// one per distro, paired root to helper by distro both ways, with
// runtime_wsl_exe, a non-root runtime_wsl_user and a native install dir
// required. Every violation is a startup error naming the setting.
func TestWSLSettingsValidation(t *testing.T) {
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	dir := t.TempDir()
	good := map[string]string{
		"OP_AGENT_INSTALL_BINARIES_DIR": filepath.Join(dir, "bin"),
		"OP_AGENT_RUNTIME_WSL_EXE":      `C:\Program Files\WSL\wsl.exe`,
		"OP_AGENT_RUNTIME_WSL_USER":     "ai",
		"OP_AGENT_INSTALL_WSL_ROOTS":    "wsl://Ubuntu-24.04/home/ai/op-install, wsl://Debian/srv/op",
		"OP_AGENT_INSTALL_WSL_HELPERS":  "wsl://debian/opt/op/op-ai-server-agent,wsl://Ubuntu-24.04/home/ai/bin/op-ai-server-agent",
	}
	with := func(changes map[string]string) func(string) string {
		env := maps.Clone(good)
		for k, v := range changes {
			if v == "-" {
				delete(env, k)
				continue
			}
			env[k] = v
		}
		return func(k string) string { return env[k] }
	}
	cfg, err := Load(base, with(nil))
	if err != nil {
		t.Fatalf("a valid WSL install config was refused: %v", err)
	}
	want := []WSLInstallTarget{
		{Distro: "Ubuntu-24.04", Root: "/home/ai/op-install", Helper: "/home/ai/bin/op-ai-server-agent"},
		{Distro: "Debian", Root: "/srv/op", Helper: "/opt/op/op-ai-server-agent"},
	}
	if got := cfg.InstallWSLTargets(); !slices.Equal(got, want) {
		t.Fatalf("InstallWSLTargets = %+v, want %+v", got, want)
	}
	if cfg, err := Load(base, with(map[string]string{"OP_AGENT_INSTALL_WSL_ROOTS": "-", "OP_AGENT_INSTALL_WSL_HELPERS": "-", "OP_AGENT_RUNTIME_WSL_USER": "-"})); err != nil || len(cfg.InstallWSLTargets()) != 0 {
		t.Fatalf("no WSL roots: %v, %+v", err, cfg.InstallWSLTargets())
	}

	for name, c := range map[string]struct {
		changes map[string]string
		setting string
	}{
		"malformed root":        {map[string]string{"OP_AGENT_INSTALL_WSL_ROOTS": `wsl://Ubuntu-24.04\home\ai`}, "install_wsl_roots[0]"},
		"wrong-case scheme":     {map[string]string{"OP_AGENT_INSTALL_WSL_ROOTS": "WSL://Ubuntu-24.04/home/ai"}, "install_wsl_roots[0]"},
		"native path":           {map[string]string{"OP_AGENT_INSTALL_WSL_ROOTS": `C:\op`}, "install_wsl_roots[0]"},
		"root is /":             {map[string]string{"OP_AGENT_INSTALL_WSL_ROOTS": "wsl://Ubuntu-24.04/,wsl://Debian/srv/op"}, "install_wsl_roots[0]"},
		"unclean root":          {map[string]string{"OP_AGENT_INSTALL_WSL_ROOTS": "wsl://Ubuntu-24.04/home/ai/../x,wsl://Debian/srv/op"}, "install_wsl_roots[0]"},
		"trailing slash root":   {map[string]string{"OP_AGENT_INSTALL_WSL_ROOTS": "wsl://Ubuntu-24.04/home/ai/,wsl://Debian/srv/op"}, "install_wsl_roots[0]"},
		"bad distro":            {map[string]string{"OP_AGENT_INSTALL_WSL_ROOTS": "wsl://-x/home/ai"}, "install_wsl_roots[0]"},
		"two roots one distro":  {map[string]string{"OP_AGENT_INSTALL_WSL_ROOTS": "wsl://Ubuntu-24.04/a,wsl://ubuntu-24.04/b"}, "install_wsl_roots[1]"},
		"malformed helper":      {map[string]string{"OP_AGENT_INSTALL_WSL_HELPERS": "wsl://Ubuntu-24.04/home/ai/bin/x,/opt/x"}, "install_wsl_helpers[1]"},
		"helper is /":           {map[string]string{"OP_AGENT_INSTALL_WSL_HELPERS": "wsl://Ubuntu-24.04/,wsl://Debian/opt/x"}, "install_wsl_helpers[0]"},
		"two helpers":           {map[string]string{"OP_AGENT_INSTALL_WSL_HELPERS": "wsl://Ubuntu-24.04/a,wsl://Debian/b,wsl://DEBIAN/c"}, "install_wsl_helpers[2]"},
		"root without helper":   {map[string]string{"OP_AGENT_INSTALL_WSL_HELPERS": "wsl://Ubuntu-24.04/home/ai/bin/x"}, "install_wsl_roots[1]"},
		"helper without root":   {map[string]string{"OP_AGENT_INSTALL_WSL_ROOTS": "wsl://Debian/srv/op"}, "install_wsl_helpers[1]"},
		"helpers without roots": {map[string]string{"OP_AGENT_INSTALL_WSL_ROOTS": "-"}, "install_wsl_helpers[0]"},
		"two unpaired roots":    {map[string]string{"OP_AGENT_INSTALL_WSL_ROOTS": "wsl://A/x,wsl://B/y,wsl://Debian/srv/op", "OP_AGENT_INSTALL_WSL_HELPERS": "wsl://Debian/opt/x"}, "install_wsl_roots[0] "},
		"two unpaired helpers":  {map[string]string{"OP_AGENT_INSTALL_WSL_ROOTS": "wsl://Debian/srv/op", "OP_AGENT_INSTALL_WSL_HELPERS": "wsl://A/x,wsl://Debian/opt/x,wsl://B/y"}, "install_wsl_helpers[0] "},
		"no wsl exe":            {map[string]string{"OP_AGENT_RUNTIME_WSL_EXE": "-"}, "runtime_wsl_exe"},
		"no wsl user":           {map[string]string{"OP_AGENT_RUNTIME_WSL_USER": "-"}, "runtime_wsl_user"},
		"root user":             {map[string]string{"OP_AGENT_RUNTIME_WSL_USER": "root"}, "runtime_wsl_user"},
		"uid 0 user":            {map[string]string{"OP_AGENT_RUNTIME_WSL_USER": "00"}, "runtime_wsl_user"},
		"no native install dir": {map[string]string{"OP_AGENT_INSTALL_BINARIES_DIR": "-"}, "install_binaries_dir or install_models_dir"},
	} {
		if c.setting == "runtime_wsl_exe" && defaultWSLExe() != "" {
			// On Windows runtime_wsl_exe has a default; an explicitly empty
			// one cannot be expressed through the environment.
			continue
		}
		_, err := Load(base, with(c.changes))
		if err == nil {
			t.Errorf("%s: accepted, want a startup error naming %s", name, c.setting)
			continue
		}
		if !strings.Contains(err.Error(), c.setting) {
			t.Errorf("%s: error %q does not name %s", name, err, c.setting)
		}
	}
	if _, err := Load(base, with(map[string]string{"OP_AGENT_INSTALL_BINARIES_DIR": "-", "OP_AGENT_INSTALL_MODELS_DIR": filepath.Join(dir, "models")})); err != nil {
		t.Errorf("a models dir alone stages WSL copies too: %v", err)
	}

	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x","install_binaries_dir":`+strconv.Quote(filepath.Join(dir, "b2"))+
		`,"runtime_wsl_exe":"C:\\wsl.exe","runtime_wsl_user":"ai","install_wsl_roots":["wsl://Debian/srv/op"],"install_wsl_helpers":["wsl://Debian/opt/x"]}`)
	cfg, err = Load([]string{"-config", path}, func(string) string { return "" })
	if err != nil || !slices.Equal(cfg.InstallWSLTargets(), []WSLInstallTarget{{Distro: "Debian", Root: "/srv/op", Helper: "/opt/x"}}) {
		t.Fatalf("file form: %+v, %v", cfg.InstallWSLTargets(), err)
	}
	cfg, err = Load([]string{"-config", path}, func(k string) string {
		return map[string]string{"OP_AGENT_INSTALL_WSL_ROOTS": "wsl://Debian/srv/env", "OP_AGENT_INSTALL_WSL_HELPERS": "wsl://Debian/opt/env"}[k]
	})
	if err != nil || !slices.Equal(cfg.InstallWSLTargets(), []WSLInstallTarget{{Distro: "Debian", Root: "/srv/env", Helper: "/opt/env"}}) {
		t.Fatalf("env over file: %+v, %v", cfg.InstallWSLTargets(), err)
	}
	// At most MaxWSLInstallRoots roots: native plus the roots is the
	// gateway's cap of nine copy targets.
	roots := func(n int) (string, string) {
		var r, h []string
		for i := range n {
			r = append(r, fmt.Sprintf("wsl://D%d/srv/op", i))
			h = append(h, fmt.Sprintf("wsl://D%d/opt/x", i))
		}
		return strings.Join(r, ","), strings.Join(h, ",")
	}
	r8, h8 := roots(MaxWSLInstallRoots)
	if cfg, err := Load(base, with(map[string]string{"OP_AGENT_INSTALL_WSL_ROOTS": r8, "OP_AGENT_INSTALL_WSL_HELPERS": h8})); err != nil || len(cfg.InstallWSLTargets()) != MaxWSLInstallRoots {
		t.Errorf("%d roots: %v", MaxWSLInstallRoots, err)
	}
	r9, h9 := roots(MaxWSLInstallRoots + 1)
	if _, err := Load(base, with(map[string]string{"OP_AGENT_INSTALL_WSL_ROOTS": r9, "OP_AGENT_INSTALL_WSL_HELPERS": h9})); err == nil ||
		!strings.Contains(err.Error(), "install_wsl_roots has 9 entries, at most 8") {
		t.Errorf("9 roots: %v, want a startup error naming the cap", err)
	}
	for _, flagForm := range []string{"-install-wsl-roots=wsl://Debian/x", "-install-wsl-helpers=wsl://Debian/x"} {
		if _, err := Load(append(base, flagForm), func(string) string { return "" }); err == nil {
			t.Errorf("flag %s was accepted; the settings are file or environment only", flagForm)
		}
	}
}

// mirrorBase is a valid Config with a storage models dir, the baseline the
// mirror validation tests change one setting of.
func mirrorBase(t *testing.T) Config {
	t.Helper()
	return Config{
		GatewayURL: "https://gw.example", Token: "x", AgentKey: testAgentKey, Interval: time.Second,
		Transport: TransportWebSocket, CertMode: CertModeOff, StorageModelsDir: filepath.Join(t.TempDir(), "models"),
		StorageListenPort: 8700, StorageHFEndpoint: "https://huggingface.co", StorageMaxConcurrentTransfers: 2,
		MirrorClientPort: DefaultMirrorClientPort, MirrorClientOCIBasePort: DefaultMirrorClientOCIBasePort,
	}
}

// TestMirrorSettingsDefaults pins the six mirror settings: their defaults,
// file values, env > file precedence, the two role predicates, the
// storage_mirror disk kind, and that none has a flag form.
func TestMirrorSettingsDefaults(t *testing.T) {
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	noEnv := func(string) string { return "" }

	cfg, err := Load(base, noEnv)
	if err != nil {
		t.Fatalf("Load(defaults): %v", err)
	}
	if cfg.MirrorDir != "" || cfg.MirrorAllowInternet || cfg.MirrorMaxBytes != 0 || cfg.MirrorToolUV != "" ||
		cfg.MirrorClient || cfg.MirrorClientPort != 7480 {
		t.Errorf("defaults = dir %q internet %v max %d uv %q client %v port %d, want \"\" false 0 \"\" false 7480",
			cfg.MirrorDir, cfg.MirrorAllowInternet, cfg.MirrorMaxBytes, cfg.MirrorToolUV, cfg.MirrorClient, cfg.MirrorClientPort)
	}
	if cfg.MirrorConfigured() || cfg.MirrorClientEnabled() {
		t.Errorf("MirrorConfigured/MirrorClientEnabled = %v/%v with nothing set, want false/false", cfg.MirrorConfigured(), cfg.MirrorClientEnabled())
	}

	root := t.TempDir()
	sm, mirror, uv := filepath.Join(root, "sm"), filepath.Join(root, "mirror"), filepath.Join(root, "bin", "uv")
	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x","storage_models_dir":`+strconv.Quote(sm)+
		`,"mirror_dir":`+strconv.Quote(mirror)+`,"mirror_allow_internet":true,"mirror_max_bytes":10737418240`+
		`,"mirror_tool_uv":`+strconv.Quote(uv)+`,"mirror_client":true,"mirror_client_port":7500}`)
	cfg, err = Load([]string{"-config", path}, noEnv)
	if err != nil {
		t.Fatalf("Load(file): %v", err)
	}
	if cfg.MirrorDir != mirror || !cfg.MirrorAllowInternet || cfg.MirrorMaxBytes != 10<<30 || cfg.MirrorToolUV != uv ||
		!cfg.MirrorClient || cfg.MirrorClientPort != 7500 {
		t.Errorf("file = dir %q internet %v max %d uv %q client %v port %d",
			cfg.MirrorDir, cfg.MirrorAllowInternet, cfg.MirrorMaxBytes, cfg.MirrorToolUV, cfg.MirrorClient, cfg.MirrorClientPort)
	}
	if !cfg.MirrorConfigured() || !cfg.MirrorClientEnabled() {
		t.Errorf("MirrorConfigured/MirrorClientEnabled = %v/%v, want true/true", cfg.MirrorConfigured(), cfg.MirrorClientEnabled())
	}
	if dirs := cfg.DiskDirs(); !slices.Contains(dirs, DiskDir{Kind: "storage_mirror", Path: mirror}) {
		t.Errorf("DiskDirs() = %v, want a storage_mirror entry for the mirror dir", dirs)
	}

	envMirror := filepath.Join(root, "env-mirror")
	env := map[string]string{
		"OP_AGENT_MIRROR_DIR":            " " + envMirror + " ",
		"OP_AGENT_MIRROR_ALLOW_INTERNET": "false",
		"OP_AGENT_MIRROR_MAX_BYTES":      "1024",
		"OP_AGENT_MIRROR_TOOL_UV":        "",
		"OP_AGENT_MIRROR_CLIENT":         "0",
		"OP_AGENT_MIRROR_CLIENT_PORT":    "65535",
	}
	cfg, err = Load([]string{"-config", path}, func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("Load(env): %v", err)
	}
	if cfg.MirrorDir != envMirror || cfg.MirrorAllowInternet || cfg.MirrorMaxBytes != 1024 || cfg.MirrorToolUV != uv ||
		cfg.MirrorClient || cfg.MirrorClientPort != 65535 {
		t.Errorf("env over file = dir %q internet %v max %d uv %q client %v port %d",
			cfg.MirrorDir, cfg.MirrorAllowInternet, cfg.MirrorMaxBytes, cfg.MirrorToolUV, cfg.MirrorClient, cfg.MirrorClientPort)
	}
	// A malformed env value falls through to the file (resolveOptInt64).
	env["OP_AGENT_MIRROR_MAX_BYTES"] = "lots"
	if cfg, err = Load([]string{"-config", path}, func(k string) string { return env[k] }); err != nil || cfg.MirrorMaxBytes != 10<<30 {
		t.Errorf("malformed env max bytes = %d (err %v), want the file value", cfg.MirrorMaxBytes, err)
	}
	// A negative cap is refused.
	if _, err := Load(base, func(k string) string {
		return map[string]string{"OP_AGENT_MIRROR_MAX_BYTES": "-1"}[k]
	}); err == nil || !strings.Contains(err.Error(), "mirror_max_bytes") {
		t.Errorf("mirror_max_bytes -1: err = %v, want an error naming the setting", err)
	}
	for _, flagForm := range []string{"-mirror-dir=/x", "-mirror-allow-internet", "-mirror-max-bytes=1", "-mirror-tool-uv=/x", "-mirror-client", "-mirror-client-port=7480"} {
		if _, err := Load(append(base, flagForm), noEnv); err == nil {
			t.Errorf("flag %s was accepted; the mirror settings are file or environment only", flagForm)
		}
	}
}

func TestMirrorDirRequiresStorageDir(t *testing.T) {
	c := mirrorBase(t)
	c.StorageModelsDir = ""
	c.MirrorDir = filepath.Join(t.TempDir(), "mirror")
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "mirror_dir") {
		t.Errorf("mirror_dir without a storage dir: Validate() = %v, want an error naming mirror_dir", err)
	}
	c.StorageBinariesDir = filepath.Join(t.TempDir(), "bin")
	if err := c.Validate(); err != nil {
		t.Errorf("mirror_dir with a storage binaries dir: Validate() = %v", err)
	}
	c = mirrorBase(t)
	c.MirrorDir = "rel/mirror"
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "mirror_dir") {
		t.Errorf("relative mirror_dir: Validate() = %v, want an error naming mirror_dir", err)
	}
}

func TestMirrorDirOverlapRefused(t *testing.T) {
	root := t.TempDir()
	p := func(parts ...string) string { return filepath.Join(append([]string{root}, parts...)...) }
	refused := map[string]struct {
		set func(*Config)
		key string
	}{
		"equals storage models":    {func(c *Config) { c.StorageModelsDir, c.MirrorDir = p("s"), p("s") }, "storage_models_dir"},
		"inside storage models":    {func(c *Config) { c.StorageModelsDir, c.MirrorDir = p("s"), p("s", "mirror") }, "storage_models_dir"},
		"holds storage binaries":   {func(c *Config) { c.StorageBinariesDir, c.MirrorDir = p("m", "bin"), p("m") }, "storage_binaries_dir"},
		"equals install binaries":  {func(c *Config) { c.InstallBinariesDir, c.MirrorDir = p("i"), p("i") }, "install_binaries_dir"},
		"inside install models":    {func(c *Config) { c.InstallModelsDir, c.MirrorDir = p("i"), p("i", "m") }, "install_models_dir"},
		"holds install models dir": {func(c *Config) { c.InstallModelsDir, c.MirrorDir = p("m", "im"), p("m") }, "install_models_dir"},
	}
	for name, tc := range refused {
		c := mirrorBase(t)
		tc.set(&c)
		err := c.Validate()
		if err == nil || !strings.Contains(err.Error(), "mirror_dir") || !strings.Contains(err.Error(), tc.key) {
			t.Errorf("%s: Validate() = %v, want an error naming mirror_dir and %s", name, err, tc.key)
		}
	}
	c := mirrorBase(t)
	c.StorageModelsDir, c.MirrorDir = p("models"), p("models-mirror")
	if err := c.Validate(); err != nil {
		t.Errorf("sibling with a shared prefix: Validate() = %v", err)
	}
}

func TestMirrorClientPortRange(t *testing.T) {
	for port, ok := range map[int]bool{1023: false, 1024: true, 7480: true, 65535: true, 65536: false, -1: false} {
		c := mirrorBase(t)
		c.MirrorClient = true
		c.MirrorClientPort = port
		err := c.Validate()
		if ok && err != nil {
			t.Errorf("port %d: Validate() = %v, want ok", port, err)
		}
		if !ok && (err == nil || !strings.Contains(err.Error(), "mirror_client_port")) {
			t.Errorf("port %d: Validate() = %v, want an error naming mirror_client_port", port, err)
		}
	}
	// The range holds without mirror_client too (Load defaults an absent
	// value), and an explicit 0 is refused like the storage port.
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	for _, v := range []string{"0", "80"} {
		if _, err := Load(base, func(k string) string {
			return map[string]string{"OP_AGENT_MIRROR_CLIENT_PORT": v}[k]
		}); err == nil || !strings.Contains(err.Error(), "mirror_client_port") {
			t.Errorf("env port %s: err = %v, want an error naming mirror_client_port", v, err)
		}
	}
	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x","mirror_client_port":0}`)
	if _, err := Load([]string{"-config", path}, func(string) string { return "" }); err == nil || !strings.Contains(err.Error(), "mirror_client_port") {
		t.Errorf("file port 0: err = %v, want an error naming mirror_client_port", err)
	}
}

func TestMirrorClientOCIBasePort(t *testing.T) {
	base := []string{"-gateway-url=https://gw.example", "-token=x"}
	load := func(env map[string]string) (Config, error) {
		return Load(base, func(k string) string { return env[k] })
	}
	cfg, err := load(nil)
	if err != nil || cfg.MirrorClientOCIBasePort != 7481 {
		t.Fatalf("default: %d, %v; want 7481", cfg.MirrorClientOCIBasePort, err)
	}
	cfg, err = load(map[string]string{"OP_AGENT_MIRROR_CLIENT_OCI_BASE_PORT": "7600"})
	if err != nil || cfg.MirrorClientOCIBasePort != 7600 {
		t.Fatalf("env: %d, %v; want 7600", cfg.MirrorClientOCIBasePort, err)
	}
	for _, env := range []map[string]string{
		{"OP_AGENT_MIRROR_CLIENT_OCI_BASE_PORT": "80"},
		{"OP_AGENT_MIRROR_CLIENT_OCI_BASE_PORT": "0"},
	} {
		if _, err := load(env); err == nil || !strings.Contains(err.Error(), "mirror_client_oci_base_port") {
			t.Errorf("env %v: err = %v, want an error naming mirror_client_oci_base_port", env, err)
		}
	}
	// Equal to the client port is not a startup error: the source goes down.
	cfg, err = load(map[string]string{"OP_AGENT_MIRROR_CLIENT_OCI_BASE_PORT": "7480", "OP_AGENT_MIRROR_CLIENT_PORT": "7480"})
	if err != nil || cfg.MirrorClientOCIBasePort != 7480 {
		t.Fatalf("equal ports: %d, %v; want accepted", cfg.MirrorClientOCIBasePort, err)
	}
	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x","mirror_client_oci_base_port":7650}`)
	if cfg, err := Load([]string{"-config", path}, func(string) string { return "" }); err != nil || cfg.MirrorClientOCIBasePort != 7650 {
		t.Errorf("file: %d, %v; want 7650", cfg.MirrorClientOCIBasePort, err)
	}
}

func TestMirrorToolUVMustBeAbsolute(t *testing.T) {
	c := mirrorBase(t)
	c.MirrorToolUV = "bin/uv"
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "mirror_tool_uv") {
		t.Errorf("relative mirror_tool_uv: Validate() = %v, want an error naming mirror_tool_uv", err)
	}
	c.MirrorToolUV = filepath.Join(t.TempDir(), "uv")
	if err := c.Validate(); err != nil {
		t.Errorf("absolute mirror_tool_uv: Validate() = %v", err)
	}
}

func TestMirrorToolAptGetAbsolute(t *testing.T) {
	c := mirrorBase(t)
	c.MirrorToolAptGet = "apt-get"
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "mirror_tool_apt_get") {
		t.Errorf("relative mirror_tool_apt_get: Validate() = %v, want an error naming mirror_tool_apt_get", err)
	}
	c.MirrorToolAptGet = "/usr/bin/apt-get"
	if err := c.Validate(); err != nil {
		t.Errorf("absolute mirror_tool_apt_get: Validate() = %v", err)
	}
	path := writeConfig(t, `{"gateway_url":"https://gw.example","token":"x","mirror_tool_apt_get":" /usr/bin/apt-get "}`)
	if cfg, err := Load([]string{"-config", path}, func(string) string { return "" }); err != nil || cfg.MirrorToolAptGet != "/usr/bin/apt-get" {
		t.Errorf("file: %q, %v; want /usr/bin/apt-get", cfg.MirrorToolAptGet, err)
	}
	env := func(k string) string {
		if k == "OP_AGENT_MIRROR_TOOL_APT_GET" {
			return "/opt/apt/apt-get"
		}
		return ""
	}
	if cfg, err := Load([]string{"-config", path}, env); err != nil || cfg.MirrorToolAptGet != "/opt/apt/apt-get" {
		t.Errorf("env over file: %q, %v; want /opt/apt/apt-get", cfg.MirrorToolAptGet, err)
	}
}
