// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package cli

import (
	"bufio"
	"bytes"
	"context"
	"op-ai-gateway-connect/internal/gatewayapi"
	"op-ai-gateway-connect/internal/prompt"
	"op-ai-gateway-connect/internal/target"
	"op-ai-gateway-connect/internal/target/fake"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const secret = "sk-SECRET-TOKEN-123"

type rig struct {
	deps Deps
	out  *bytes.Buffer
	errw *bytes.Buffer
	exe  string
}

func newRig(t *testing.T, input string, targets ...target.Target) *rig {
	t.Helper()
	out, errw := &bytes.Buffer{}, &bytes.Buffer{}
	dir := t.TempDir()
	exe := filepath.Join(dir, "gateway-connect")
	if err := os.WriteFile(exe, []byte("x"), 0o700); err != nil {
		t.Fatal(err)
	}
	r := &rig{out: out, errw: errw, exe: exe}
	r.deps = Deps{
		Targets: targets,
		Prompt: prompt.Prompter{
			In:  bufio.NewReader(strings.NewReader(input)),
			Out: out,
			MakeRaw: func() (func() error, error) {
				return func() error { return nil }, nil
			},
		},
		Env:     target.Env{Out: out, Now: time.Now, GOOS: "linux", Getenv: func(string) string { return "" }},
		ExePath: exe,
		Cwd:     t.TempDir(),
		Err:     errw,
	}
	return r
}

func (r *rig) writeConfig(t *testing.T, url string) {
	t.Helper()
	p := filepath.Join(filepath.Dir(r.exe), "gateway-connect.json")
	body := `{"schema":1,"gateway_url":"` + url + `","auth_scheme":"bearer"}`
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func newFake() *fake.Target {
	return &fake.Target{TargetID: "claude-code", TargetTitle: "Claude Code", NeedsCreds: true}
}

func TestRunVersion(t *testing.T) {
	r := newRig(t, "")
	if code := Run(context.Background(), []string{"--version"}, r.deps); code != 0 {
		t.Fatalf("code %d", code)
	}
	if !strings.HasPrefix(r.out.String(), "gateway-connect ") {
		t.Fatalf("out %q", r.out.String())
	}
}

func TestRunStatusListsEveryTarget(t *testing.T) {
	a := newFake()
	a.StatusVal = target.Status{Configured: true, Active: true, Detail: "Modell X"}
	b := &fake.Target{TargetID: "codex", TargetTitle: "Codex"}
	r := newRig(t, "", a, b)
	if code := Run(context.Background(), []string{"status"}, r.deps); code != 0 {
		t.Fatalf("code %d", code)
	}
	out := r.out.String()
	for _, want := range []string{"Claude Code", "eingerichtet", "aktiv", "Modell X", "Codex", "nicht eingerichtet", "inaktiv"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in %q", want, out)
		}
	}
	for _, want := range []string{"Claude Code — eingerichtet, aktiv, Modell X\n", "Codex — nicht eingerichtet, inaktiv\n"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing exact line %q in %q", want, out)
		}
	}
	if n := strings.Count(strings.TrimSpace(out), "\n") + 1; n != 2 {
		t.Fatalf("want 2 lines, got %d: %q", n, out)
	}
}

func TestRunStatusWithoutTargets(t *testing.T) {
	r := newRig(t, "")
	if code := Run(context.Background(), []string{"status"}, r.deps); code != 0 {
		t.Fatalf("code %d", code)
	}
	if !strings.Contains(r.out.String(), "Keine Anwendungen verfügbar.") {
		t.Fatalf("out %q", r.out.String())
	}
}

func TestRunUnknownTargetIsUsageError(t *testing.T) {
	r := newRig(t, "", newFake())
	for _, args := range [][]string{
		{"nope", "setup"},
		{"claude-code", "explode"},
		{"claude-code"},
		{"claude-code", "setup", "--bogus"},
	} {
		if code := Run(context.Background(), args, r.deps); code != 2 {
			t.Fatalf("%v: code %d", args, code)
		}
	}
	if !strings.Contains(r.errw.String(), "Aufruf") {
		t.Fatalf("usage missing: %q", r.errw.String())
	}
}

func TestRunUnsupportedActionIsUsageError(t *testing.T) {
	f := newFake()
	f.Actions = []target.Action{target.ActionSetup}
	r := newRig(t, "", f)
	if code := Run(context.Background(), []string{"claude-code", "on"}, r.deps); code != 2 {
		t.Fatalf("code %d", code)
	}
	if len(f.Calls) != 0 {
		t.Fatalf("calls %+v", f.Calls)
	}
}

func TestRunURLWithSwitchIsUsageError(t *testing.T) {
	for _, act := range []string{"on", "off", "update"} {
		f := newFake()
		r := newRig(t, "", f)
		if code := Run(context.Background(), []string{"claude-code", act, "--url", "https://gw.example"}, r.deps); code != 2 {
			t.Fatalf("%s: code %d", act, code)
		}
		if len(f.Calls) != 0 {
			t.Fatalf("%s: calls %+v", act, f.Calls)
		}
	}
}

func TestRunSetupUsesConfigFileURLWithoutPrompt(t *testing.T) {
	f := newFake()
	r := newRig(t, secret+"\r", f)
	r.writeConfig(t, "https://cfg.example")
	if code := Run(context.Background(), []string{"claude-code", "setup"}, r.deps); code != 0 {
		t.Fatalf("code %d err %q", code, r.errw.String())
	}
	if len(f.Calls) != 1 {
		t.Fatalf("calls %+v", f.Calls)
	}
	c := f.Calls[0].Conn
	if c.Root != "https://cfg.example" || c.Token != secret || c.Scheme != gatewayapi.Bearer {
		t.Fatalf("conn %+v", c)
	}
	if strings.Contains(r.out.String(), "Gateway-URL:") {
		t.Fatalf("URL was prompted: %q", r.out.String())
	}
	if f.Calls[0].Opts.Timeout != 30*time.Second {
		t.Fatalf("timeout %v", f.Calls[0].Opts.Timeout)
	}
}

func TestRunSetupFlagURLOverridesConfig(t *testing.T) {
	f := newFake()
	r := newRig(t, secret+"\r", f)
	r.writeConfig(t, "https://cfg.example")
	args := []string{"claude-code", "setup", "--url", "https://flag.example", "--timeout", "5", "--dry-run"}
	if code := Run(context.Background(), args, r.deps); code != 0 {
		t.Fatalf("code %d err %q", code, r.errw.String())
	}
	c := f.Calls[0]
	if c.Conn.Root != "https://flag.example" || !c.Opts.DryRun || c.Opts.Timeout != 5*time.Second {
		t.Fatalf("call %+v", c)
	}
}

func TestRunSetupPromptsURLWhenNoConfig(t *testing.T) {
	f := newFake()
	r := newRig(t, "https://typed.example\n"+secret+"\r", f)
	if code := Run(context.Background(), []string{"claude-code", "setup"}, r.deps); code != 0 {
		t.Fatalf("code %d err %q", code, r.errw.String())
	}
	if f.Calls[0].Conn.Root != "https://typed.example" {
		t.Fatalf("conn %+v", f.Calls[0].Conn)
	}
}

func TestRunSetupAuthSchemePrecedence(t *testing.T) {
	f := newFake()
	f.FlagSpecs = []target.FlagSpec{{Name: "auth-scheme", Usage: "x"}, {Name: "no-models", Usage: "y", Bool: true}}
	r := newRig(t, secret+"\r", f)
	r.writeConfig(t, "https://cfg.example")
	args := []string{"claude-code", "setup", "--auth-scheme", "x-api-key", "--no-models"}
	if code := Run(context.Background(), args, r.deps); code != 0 {
		t.Fatalf("code %d err %q", code, r.errw.String())
	}
	c := f.Calls[0]
	if c.Conn.Scheme != gatewayapi.XAPIKey {
		t.Fatalf("scheme %q", c.Conn.Scheme)
	}
	if c.Opts.Extra["auth-scheme"] != "x-api-key" || c.Opts.Extra["no-models"] != "true" {
		t.Fatalf("extra %+v", c.Opts.Extra)
	}

	// Config scheme is used when the flag is absent.
	g := newFake()
	r2 := newRig(t, secret+"\r", g)
	p := filepath.Join(filepath.Dir(r2.exe), "gateway-connect.json")
	_ = os.WriteFile(p, []byte(`{"schema":1,"gateway_url":"https://c.example","auth_scheme":"x-api-key"}`), 0o600)
	if code := Run(context.Background(), []string{"claude-code", "setup"}, r2.deps); code != 0 {
		t.Fatalf("code %d", code)
	}
	if g.Calls[0].Conn.Scheme != gatewayapi.XAPIKey {
		t.Fatalf("scheme %q", g.Calls[0].Conn.Scheme)
	}
}

func TestRunRepromptsTokenOnUnauthorized(t *testing.T) {
	f := newFake()
	f.SetupErrs = []error{gatewayapi.ErrUnauthorized, gatewayapi.ErrUnauthorized, nil}
	r := newRig(t, "aaa\rbbb\r"+secret+"\r", f)
	r.writeConfig(t, "https://cfg.example")
	if code := Run(context.Background(), []string{"claude-code", "setup"}, r.deps); code != 0 {
		t.Fatalf("code %d err %q", code, r.errw.String())
	}
	if len(f.Calls) != 3 || f.Calls[2].Conn.Token != secret {
		t.Fatalf("calls %+v", f.Calls)
	}
	if !strings.Contains(r.errw.String()+r.out.String(), "Token wurde vom Gateway abgelehnt.") {
		t.Fatalf("no rejection message")
	}

	g := newFake()
	g.SetupAlways = gatewayapi.ErrUnauthorized
	r2 := newRig(t, "a\rb\rc\rd\r", g)
	r2.writeConfig(t, "https://cfg.example")
	if code := Run(context.Background(), []string{"claude-code", "setup"}, r2.deps); code != 1 {
		t.Fatalf("code %d", code)
	}
	if len(g.Calls) != 3 {
		t.Fatalf("calls %d", len(g.Calls))
	}
}

func TestRunAbortDuringTokenExitsWith130AndWritesNothing(t *testing.T) {
	f := newFake()
	r := newRig(t, "ab\x03", f)
	r.writeConfig(t, "https://cfg.example")
	if code := Run(context.Background(), []string{"claude-code", "setup"}, r.deps); code != 130 {
		t.Fatalf("code %d", code)
	}
	if len(f.Calls) != 0 {
		t.Fatalf("calls %+v", f.Calls)
	}
}

func TestRunOutputNeverContainsToken(t *testing.T) {
	f := newFake()
	f.SetupErrs = []error{gatewayapi.ErrUnauthorized, nil}
	f.ResultVal = target.Result{Changed: []string{"/x/settings.json"}, BackupDir: "/x/bak", Warnings: []string{"w"}, Message: "Neu starten."}
	r := newRig(t, secret+"\r"+secret+"\r", f)
	r.writeConfig(t, "https://cfg.example")
	if code := Run(context.Background(), []string{"claude-code", "setup"}, r.deps); code != 0 {
		t.Fatalf("code %d", code)
	}
	all := r.out.String() + r.errw.String()
	if strings.Contains(all, secret) {
		t.Fatalf("token leaked: %q", all)
	}
	for _, want := range []string{"/x/settings.json", "/x/bak", "w", "Neu starten."} {
		if !strings.Contains(all, want) {
			t.Fatalf("missing %q in %q", want, all)
		}
	}
}

func TestTokenIsNotAcceptedAsCommandLineArgument(t *testing.T) {
	f := newFake()
	r := newRig(t, "", f)
	if code := Run(context.Background(), []string{"claude-code", "setup", "--token", "x"}, r.deps); code != 2 {
		t.Fatalf("code %d", code)
	}
	if len(f.Calls) != 0 {
		t.Fatal("setup called")
	}
	if strings.Contains(r.errw.String(), "--token x") {
		t.Fatalf("echoed token: %q", r.errw.String())
	}
}

func TestMenuWithoutTargets(t *testing.T) {
	r := newRig(t, "\n")
	if code := Run(context.Background(), nil, r.deps); code != 0 {
		t.Fatalf("code %d", code)
	}
	if !strings.Contains(r.out.String(), "Keine Anwendungen verfügbar.") {
		t.Fatalf("out %q", r.out.String())
	}
}

func TestMenuShowsOnlySupportedActions(t *testing.T) {
	f := newFake()
	f.Actions = []target.Action{target.ActionSetup, target.ActionOff}
	r := newRig(t, "1\n0\n\n", f)
	if code := Run(context.Background(), nil, r.deps); code != 0 {
		t.Fatalf("code %d", code)
	}
	out := r.out.String()
	for _, want := range []string{"Gateway einrichten", "Normalen Account verwenden"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in %q", want, out)
		}
	}
	for _, bad := range []string{"Gespeichertes Gateway aktivieren", "Modellkatalog aktualisieren"} {
		if strings.Contains(out, bad) {
			t.Fatalf("unexpected %q in %q", bad, out)
		}
	}
	if len(f.Calls) != 0 {
		t.Fatalf("calls %+v", f.Calls)
	}
}

func TestMenuSwitchDoesNotAskForCredentials(t *testing.T) {
	f := newFake()
	// "1" target, "3" = off; no token bytes in the input at all.
	r := newRig(t, "1\n3\n\n", f)
	if code := Run(context.Background(), nil, r.deps); code != 0 {
		t.Fatalf("code %d err %q", code, r.errw.String())
	}
	if len(f.Calls) != 1 || f.Calls[0].Method != "Switch" || f.Calls[0].On {
		t.Fatalf("calls %+v", f.Calls)
	}
	if strings.Contains(r.out.String(), "Gateway-Token") {
		t.Fatalf("token prompted: %q", r.out.String())
	}
}

func TestMenuSetupRunsCredentialFlow(t *testing.T) {
	f := newFake()
	r := newRig(t, "1\n1\nhttps://typed.example\n"+secret+"\r\n", f)
	if code := Run(context.Background(), nil, r.deps); code != 0 {
		t.Fatalf("code %d err %q", code, r.errw.String())
	}
	if len(f.Calls) != 1 || f.Calls[0].Conn.Token != secret || f.Calls[0].Conn.Root != "https://typed.example" {
		t.Fatalf("calls %+v", f.Calls)
	}
}

func TestMenuPausesBeforeExit(t *testing.T) {
	f := newFake()
	r := newRig(t, "1\n3\n\n", f)
	Run(context.Background(), nil, r.deps)
	out := r.out.String()
	if !strings.HasSuffix(strings.TrimSpace(out), "Zum Beenden Enter drücken.") {
		t.Fatalf("no pause at end: %q", out)
	}
	// Subcommands never pause.
	r2 := newRig(t, "", f)
	Run(context.Background(), []string{"status"}, r2.deps)
	if strings.Contains(r2.out.String(), "Zum Beenden") {
		t.Fatalf("subcommand paused: %q", r2.out.String())
	}
}

func TestMenuEOFAtPauseEndsWithoutError(t *testing.T) {
	f := newFake()
	r := newRig(t, "1\n3\n", f)
	if code := Run(context.Background(), nil, r.deps); code != 0 {
		t.Fatalf("code %d", code)
	}
}

func TestRunNeverEchoesPositionalArguments(t *testing.T) {
	f := newFake()
	r := newRig(t, "", f)
	cases := [][]string{
		{secret, "setup"},
		{"claude-code", secret},
		{"claude-code", "setup", secret},
		{"status", secret},
		{"claude-code", "setup", "--timeout", secret},
	}
	for _, args := range cases {
		if code := Run(context.Background(), args, r.deps); code != 2 {
			t.Fatalf("%v: code %d", args, code)
		}
	}
	if all := r.out.String() + r.errw.String(); strings.Contains(all, secret) {
		t.Fatalf("argv echoed: %q", all)
	}
}

func TestRunTellsToQuitTheAppBeforeApplying(t *testing.T) {
	const hint = "Claude Code vor dem Anwenden vollständig beenden.\n"
	for _, c := range []struct {
		args  []string
		input string
		want  bool
	}{
		{[]string{"claude-code", "setup"}, "https://typed.example\n" + secret + "\r", true},
		{[]string{"claude-code", "on"}, "", true},
		{[]string{"claude-code", "off"}, "", true},
		{[]string{"claude-code", "update"}, "", false},
		{[]string{"claude-code", "setup", "--dry-run", "--url", "https://flag.example"}, secret + "\r", false},
		{[]string{"claude-code", "off", "--dry-run"}, "", false},
	} {
		r := newRig(t, c.input, newFake())
		if code := Run(context.Background(), c.args, r.deps); code != 0 {
			t.Fatalf("%v: code %d err %q", c.args, code, r.errw.String())
		}
		out := r.out.String()
		if strings.Contains(out, hint) != c.want {
			t.Fatalf("%v: hint shown = %v, want %v: %q", c.args, !c.want, c.want, out)
		}
		// Before setup the hint precedes the URL and token prompts.
		if c.want && c.args[1] == "setup" && strings.Index(out, hint) > strings.Index(out, "Gateway-URL") {
			t.Fatalf("hint after the prompt: %q", out)
		}
	}
}

const tokenLabel = "Gateway-Token (Eingabe wird als * angezeigt): "

func TestRunRejectsUnknownAuthSchemeBeforeAnyPrompt(t *testing.T) {
	f := newFake()
	f.FlagSpecs = []target.FlagSpec{{Name: "auth-scheme", Usage: "x"}}
	r := newRig(t, "https://typed.example\n"+secret+"\r", f)
	if code := Run(context.Background(), []string{"claude-code", "setup", "--auth-scheme", "basic"}, r.deps); code != 1 {
		t.Fatalf("code %d err %q", code, r.errw.String())
	}
	if strings.Contains(r.out.String(), "Gateway-URL: ") || strings.Contains(r.out.String(), tokenLabel) {
		t.Fatalf("prompted before rejecting the scheme: %q", r.out.String())
	}
	if !strings.Contains(r.errw.String(), "Unbekanntes Gateway-Authentifizierungsschema; erwartet bearer oder x-api-key.") {
		t.Fatalf("err %q", r.errw.String())
	}
	if len(f.Calls) != 0 || len(f.Preflights) != 0 {
		t.Fatalf("target ran: %+v %v", f.Calls, f.Preflights)
	}
}

func TestRunPreflightsTheURLBeforeTheTokenPrompt(t *testing.T) {
	f := newFake()
	f.PreflightErr = userError("Ungültige Gateway-URL.")
	r := newRig(t, "ftp://typed.example\n"+secret+"\r", f)
	if code := Run(context.Background(), []string{"claude-code", "setup"}, r.deps); code != 1 {
		t.Fatalf("code %d err %q", code, r.errw.String())
	}
	if strings.Contains(r.out.String(), tokenLabel) {
		t.Fatalf("token prompted before the URL check: %q", r.out.String())
	}
	if !strings.Contains(r.errw.String(), "Ungültige Gateway-URL.") {
		t.Fatalf("err %q", r.errw.String())
	}
	if len(f.Preflights) != 1 || f.Preflights[0] != "ftp://typed.example" || len(f.Calls) != 0 {
		t.Fatalf("preflights %v calls %+v", f.Preflights, f.Calls)
	}

	// A passing preflight leads to the token prompt and Setup.
	g := newFake()
	r2 := newRig(t, secret+"\r", g)
	r2.writeConfig(t, "https://cfg.example")
	if code := Run(context.Background(), []string{"claude-code", "setup"}, r2.deps); code != 0 {
		t.Fatalf("code %d err %q", code, r2.errw.String())
	}
	if len(g.Preflights) != 1 || g.Preflights[0] != "https://cfg.example" || len(g.Calls) != 1 {
		t.Fatalf("preflights %v calls %+v", g.Preflights, g.Calls)
	}
}

// plainTarget hides fake.Target's PreflightSetup: a target without the
// optional interface still goes straight to the token prompt.
type plainTarget struct{ target.Target }

func TestRunSetupWorksWithoutPreflighter(t *testing.T) {
	f := newFake()
	r := newRig(t, secret+"\r", plainTarget{f})
	r.writeConfig(t, "https://cfg.example")
	if code := Run(context.Background(), []string{"claude-code", "setup"}, r.deps); code != 0 {
		t.Fatalf("code %d err %q", code, r.errw.String())
	}
	if len(f.Preflights) != 0 || len(f.Calls) != 1 {
		t.Fatalf("preflights %v calls %+v", f.Preflights, f.Calls)
	}
}
