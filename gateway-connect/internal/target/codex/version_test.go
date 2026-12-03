// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package codex

import (
	"context"
	"errors"
	"net/http"
	"op-ai-gateway-connect/internal/gatewayapi"
	"op-ai-gateway-connect/internal/target"
	"op-ai-gateway-connect/internal/targetutil"
	"os"
	"strings"
	"testing"
	"time"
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
		"config/batchWrite":  {"FAKECODEX_WRITE_ERROR", "1"},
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

// TestManagedOverrideRefusalHasNoVersionHint: a batchWrite that Codex answers
// with a non-ok status was refused by managed settings, not by an old CLI.
func TestManagedOverrideRefusalHasNoVersionHint(t *testing.T) {
	for _, status := range []string{"okOverridden", "error"} {
		r := newFakeRig(t)
		r.write("config.toml", []byte(`{}`))
		rec := recordFile(t)
		t.Setenv("FAKECODEX_VERSION", "0.137.0")
		t.Setenv("FAKECODEX_WRITE_STATUS", status)
		_, err := r.setup(false)
		if err == nil || !strings.Contains(err.Error(), "verwaltete Vorgaben") || strings.Contains(err.Error(), "Gefundene Codex-CLI") {
			t.Fatalf("%s: %v", status, err)
		}
		if versionRuns(t, rec) != 0 {
			t.Fatalf("%s: --version was run", status)
		}
	}
}

// versionRuns counts the recorded `--version` invocations.
func versionRuns(t *testing.T, rec string) int {
	t.Helper()
	if _, err := os.Stat(rec); errors.Is(err, os.ErrNotExist) {
		return 0 // the fake never ran
	}
	n := 0
	for _, line := range recorded(t, rec) {
		if args, _ := line["args"].([]any); len(args) == 1 && args[0] == "--version" {
			n++
		}
	}
	return n
}

// TestTimeoutsCarryNoVersionHint: a timeout or cancellation says nothing
// about the CLI's age, and its context may already be spent.
func TestTimeoutsCarryNoVersionHint(t *testing.T) {
	rec := recordFile(t)
	t.Setenv("FAKECODEX_VERSION", "0.137.0")
	ctx := context.Background()
	deadline := &targetutil.WrappedError{Msg: "Zeitlimit beim Aufruf von Codex erreicht.", Err: context.DeadlineExceeded}
	canceled := &targetutil.WrappedError{Msg: "Codex-Abfrage wurde abgebrochen.", Err: context.Canceled}
	for _, err := range []error{rejected(deadline), rejected(canceled), rejected(errTimeout), redact(rejected(errTimeout), "tok-123")} {
		if got := withCLIHint(ctx, err, fakeBinary); got != err {
			t.Errorf("%v: got %v", err, got)
		}
	}
	spent, cancel := context.WithCancel(ctx)
	cancel()
	err := rejected(targetutil.Fail("Codex-Aufruf fehlgeschlagen (Exit 1): debug models"))
	if got := withCLIHint(spent, err, fakeBinary); got != err {
		t.Errorf("spent context: got %v", got)
	}
	if n := versionRuns(t, rec); n != 0 {
		t.Fatalf("--version ran %d times", n)
	}
	// Sanity: a live context and a plain rejection do get the hint.
	if got := withCLIHint(ctx, err, fakeBinary); !strings.HasSuffix(got.Error(), versionHint("0.137.0")) {
		t.Fatalf("plain rejection: %v", got)
	}
}

func TestCatalogLoadTimeoutCarriesNoVersionHint(t *testing.T) {
	r := newFakeRig(t)
	old := cliJSONTimeout
	cliJSONTimeout = 300 * time.Millisecond
	t.Cleanup(func() { cliJSONTimeout = old })
	t.Setenv("FAKECODEX_VERSION", "0.137.0")
	t.Setenv("FAKECODEX_SLEEP_CATALOG", "3s")
	_, err := r.setup(false)
	if err == nil || !strings.Contains(err.Error(), "Zeitlimit") || strings.Contains(err.Error(), "Gefundene Codex-CLI") {
		t.Fatalf("err %v", err)
	}
}
