// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package claudecode

import (
	"context"
	"fmt"
	"op-ai-gateway-connect/internal/target"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// TestMain doubles as a fake `claude`: with FAKECLAUDE_VERSION set, the test
// binary prints it for `--version` and exits (anything else exits 9).
func TestMain(m *testing.M) {
	if out, ok := os.LookupEnv("FAKECLAUDE_VERSION"); ok {
		if len(os.Args) == 2 && os.Args[1] == "--version" {
			fmt.Println(out)
			os.Exit(0)
		}
		os.Exit(9)
	}
	os.Exit(m.Run())
}

// withFakeClaude puts a fake claude printing output on the rig's PATH.
func (r *rig) withFakeClaude(t *testing.T, output string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	name := "claude"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o755); err != nil {
		t.Fatal(err)
	}
	r.getenv["PATH"] = dir
	t.Setenv("FAKECLAUDE_VERSION", output)
}

const oldClaudeWarning = "Claude Code 2.1.200 ist älter als 2.1.242; die Modellbeschreibungen in /model erscheinen erst ab dieser Version."

func versionWarnings(res target.Result) []string {
	var out []string
	for _, w := range res.Warnings {
		if strings.Contains(w, "ist älter als") {
			out = append(out, w)
		}
	}
	return out
}

func TestSetupWarnsAboutAnOutdatedClaudeCode(t *testing.T) {
	r := newRig(t)
	c := newCatalog(t)
	r.withFakeClaude(t, "2.1.200 (Claude Code)")
	res := r.setupWith(t, c)
	if got := versionWarnings(res); !slices.Equal(got, []string{oldClaudeWarning}) {
		t.Fatalf("warnings %q", res.Warnings)
	}
	// Warn, don't block: the settings were written.
	if len(res.Changed) == 0 {
		t.Fatalf("setup changed nothing: %+v", res)
	}
}

func TestUpdateWarnsAboutAnOutdatedClaudeCode(t *testing.T) {
	r := newRig(t)
	c := newCatalog(t)
	r.writeSettings(t, c.url)
	r.withFakeClaude(t, "2.1.200 (Claude Code)")
	res, err := New().Update(context.Background(), r.env, r.opts())
	if err != nil {
		t.Fatal(err)
	}
	if got := versionWarnings(res); !slices.Equal(got, []string{oldClaudeWarning}) {
		t.Fatalf("warnings %q", res.Warnings)
	}
}

func TestNoVersionWarningForACurrentUnknownOrMissingClaude(t *testing.T) {
	for _, output := range []string{"2.1.242 (Claude Code)", "2.2.0", "3.0.0-beta.1", "Claude Code", ""} {
		r := newRig(t)
		c := newCatalog(t)
		r.withFakeClaude(t, output)
		if res := r.setupWith(t, c); len(versionWarnings(res)) != 0 {
			t.Errorf("%q: warnings %q", output, res.Warnings)
		}
	}
	r := newRig(t) // no claude on PATH
	c := newCatalog(t)
	if res := r.setupWith(t, c); len(versionWarnings(res)) != 0 {
		t.Errorf("no claude: warnings %q", res.Warnings)
	}
}

func TestStatusDetailShowsTheClaudeCodeVersion(t *testing.T) {
	r := newRig(t)
	writeFile(t, r.settings, `{"env": {"ANTHROPIC_BASE_URL": "https://ai.example.com/anthropic/v1"}}`)
	st := New().Status(context.Background(), r.env, r.opts())
	if st.Detail != "ai_example_com" {
		t.Fatalf("without claude: %+v", st)
	}
	r.withFakeClaude(t, "2.1.311 (Claude Code)")
	st = New().Status(context.Background(), r.env, r.opts())
	if st.Detail != "ai_example_com, Claude Code 2.1.311" {
		t.Fatalf("with claude: %+v", st)
	}
	writeFile(t, r.settings, `{}`)
	if st := New().Status(context.Background(), r.env, r.opts()); st.Detail != "Claude Code 2.1.311" || st.Configured {
		t.Fatalf("not configured: %+v", st)
	}
}
