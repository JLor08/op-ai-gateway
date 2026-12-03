// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package codex

import (
	"context"
	"errors"
	"net/http"
	"op-ai-gateway-connect/internal/gatewayapi"
	"op-ai-gateway-connect/internal/target"
	"os"
	"strings"
	"testing"
)

func versionHint(version string) string {
	return " Gefundene Codex-CLI: " + fakeBinary + " (Version " + version + "). Ältere Versionen lehnen den " +
		"Gateway-Katalog ab; die aktuelle Codex-App installieren oder mit --codex eine neuere CLI angeben."
}

// TestCLIFailuresNameTheCodexVersion: a failed catalog validation, `debug
// models` or config/batchWrite is what an outdated Codex CLI produces, so the
// error names the CLI that was used and its version.
func TestCLIFailuresNameTheCodexVersion(t *testing.T) {
	for name, env := range map[string][2]string{
		"catalog validation": {"FAKECODEX_FAIL_CATALOG", "1"},
		"debug models":       {"FAKECODEX_FAIL_BUNDLED", "1"},
		"config/batchWrite":  {"FAKECODEX_WRITE_STATUS", "error"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newFakeRig(t)
			r.write("config.toml", []byte(`{}`))
			t.Setenv("FAKECODEX_VERSION", "0.137.0")
			t.Setenv(env[0], env[1])
			_, err := r.setup(false)
			if err == nil || !strings.HasSuffix(err.Error(), versionHint("0.137.0")) {
				t.Fatalf("err %v", err)
			}
			if strings.Contains(err.Error(), testToken) {
				t.Fatalf("token in error: %v", err)
			}
		})
	}
}

func TestCLIFailureWithUnknownVersion(t *testing.T) {
	r := newFakeRig(t)
	t.Setenv("FAKECODEX_FAIL_CATALOG", "1") // FAKECODEX_VERSION unset: no version output
	_, err := r.setup(false)
	if err == nil || !strings.HasSuffix(err.Error(), versionHint("unbekannt")) {
		t.Fatalf("err %v", err)
	}
}

func TestUpdateAndSwitchFailuresNameTheCodexVersion(t *testing.T) {
	r := newFakeRig(t)
	r.mustSetup()
	t.Setenv("FAKECODEX_VERSION", "0.137.0")
	t.Setenv("FAKECODEX_FAIL_CATALOG", "1")
	if _, err := r.update(false); err == nil || !strings.HasSuffix(err.Error(), versionHint("0.137.0")) {
		t.Fatalf("update: %v", err)
	}
	r.mustSwitch(false) // off does not need the gateway catalog
	if _, err := r.switchTo(true, false); err == nil || !strings.HasSuffix(err.Error(), versionHint("0.137.0")) {
		t.Fatalf("on: %v", err)
	}
}

func TestOtherFailuresCarryNoVersionHint(t *testing.T) {
	r := newFakeRig(t)
	t.Setenv("FAKECODEX_VERSION", "0.137.0")
	r.gw.setStatus(http.StatusUnauthorized)
	_, err := r.setup(false)
	if !errors.Is(err, gatewayapi.ErrUnauthorized) || strings.Contains(err.Error(), "Gefundene Codex-CLI") {
		t.Fatalf("401: %v", err)
	}
	r.gw.setStatus(0)
	_, err = r.setup(false, "model", "not-offered")
	if err == nil || strings.Contains(err.Error(), "Gefundene Codex-CLI") {
		t.Fatalf("unknown model: %v", err)
	}
}

func TestStatusDetailShowsTheCodexVersion(t *testing.T) {
	r := newFakeRig(t)
	t.Setenv("FAKECODEX_VERSION", "0.130.0")
	cx := New()
	if st := cx.Status(context.Background(), r.env, r.opts(false)); st != (target.Status{Installed: true, Detail: "Codex-CLI 0.130.0"}) {
		t.Fatalf("fresh %+v", st)
	}
	r.mustSetup()
	want := target.Status{Installed: true, Configured: true, Active: true, Detail: "gateway_127_0_0_1, Codex-CLI 0.130.0"}
	if st := cx.Status(context.Background(), r.env, r.opts(false)); st != want {
		t.Fatalf("after setup %+v", st)
	}
}

// TestVersionReadRunsInAPrivateCodexHome: even `codex --version` creates
// CODEX_HOME/tmp/arg0…, so it must not run in the user's (or target) home.
func TestVersionReadRunsInAPrivateCodexHome(t *testing.T) {
	r := newFakeRig(t)
	rec := recordFile(t)
	t.Setenv("FAKECODEX_VERSION", "0.130.0")
	t.Setenv("CODEX_HOME", r.home)
	if st := New().Status(context.Background(), r.env, r.opts(false)); st.Detail != "Codex-CLI 0.130.0" {
		t.Fatalf("status %+v", st)
	}
	var homes []string
	for _, line := range recorded(t, rec) {
		if args, _ := line["args"].([]any); len(args) == 1 && args[0] == "--version" {
			home, _ := line["codex_home"].(string)
			homes = append(homes, home)
			cwd, _ := line["cwd"].(string) // symlinks resolved (macOS /private/var)
			if home == "" || home == r.home || !strings.HasSuffix(cwd, home) {
				t.Errorf("--version ran with CODEX_HOME %q in %v", home, line["cwd"])
			}
			if _, err := os.Stat(home); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("version home %q left behind: %v", home, err)
			}
		}
	}
	if len(homes) != 1 {
		t.Fatalf("--version runs: %v", homes)
	}
}
