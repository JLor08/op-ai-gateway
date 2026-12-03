// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package cli implements the gateway-connect command surface: subcommands and
// the interactive menu, both driving target.Target implementations.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"op-ai-gateway-connect/internal/connectcfg"
	"op-ai-gateway-connect/internal/gatewayapi"
	"op-ai-gateway-connect/internal/prompt"
	"op-ai-gateway-connect/internal/target"
	"op-ai-gateway-connect/internal/version"
	"strings"
	"time"
)

// Exit codes.
const (
	exitOK      = 0
	exitError   = 1
	exitUsage   = 2
	exitAborted = 130
)

const (
	defaultTimeout = 30 * time.Second
	maxTokenTries  = 3
	noTargetsText  = "Keine Anwendungen verfügbar."
)

// Deps are the injected collaborators of Run.
type Deps struct {
	Targets []target.Target
	Prompt  prompt.Prompter
	Env     target.Env
	// ExePath and Cwd locate gateway-connect.json.
	ExePath, Cwd string
	Err          io.Writer
}

// globals are the flags shared by all subcommands.
type globals struct {
	url, config string
	timeout     time.Duration
	dryRun      bool
}

func (g globals) options(extra map[string]string) target.Options {
	return target.Options{DryRun: g.dryRun, Timeout: g.timeout, Extra: extra}
}

// userError is a German, user-facing message (capitalised, so not errors.New).
type userError string

func (e userError) Error() string { return string(e) }

var (
	errBadFlags      error = userError("Ungültige Option oder ungültiger Wert.")
	errUnexpectedArg error = userError("Unerwartetes Argument.")
	errUnknownScheme error = userError("Unbekanntes Gateway-Authentifizierungsschema; erwartet bearer oder x-api-key.")
)

// Run executes one invocation and returns the process exit code: 0 ok,
// 1 error, 2 usage, 130 aborted.
func Run(ctx context.Context, args []string, d Deps) int {
	if d.Err == nil {
		d.Err = io.Discard
	}
	if d.Env.Out == nil {
		d.Env.Out = io.Discard
	}
	if len(args) == 0 {
		return runMenu(ctx, d)
	}
	switch args[0] {
	case "--version", "-version":
		_, _ = fmt.Fprintln(d.Env.Out, "gateway-connect "+version.Version)
		return exitOK
	case "--help", "-h", "-help", "help":
		usage(d.Env.Out, d.Targets)
		return exitOK
	case "status":
		return runStatus(ctx, args[1:], d)
	}
	return runTarget(ctx, args, d)
}

func targetIDs(ts []target.Target) string {
	ids := make([]string, len(ts))
	for i, t := range ts {
		ids[i] = t.ID()
	}
	return "Verfügbar: " + strings.Join(ids, ", ") + "."
}

func findTarget(ts []target.Target, id string) target.Target {
	for _, t := range ts {
		if t.ID() == id {
			return t
		}
	}
	return nil
}

func usageError(d Deps, msg string) int {
	if msg != "" {
		_, _ = fmt.Fprintln(d.Err, msg)
	}
	usage(d.Err, d.Targets)
	return exitUsage
}

func usage(w io.Writer, ts []target.Target) {
	var b strings.Builder
	b.WriteString("Aufruf:\n")
	b.WriteString("  gateway-connect                         Menü\n")
	b.WriteString("  gateway-connect status\n")
	b.WriteString("  gateway-connect <anwendung> <setup|on|off|update> [Optionen]\n")
	b.WriteString("  gateway-connect --version | --help\n")
	b.WriteString("Optionen: --url URL  --config PFAD  --timeout SEKUNDEN (Standard 30)  --dry-run\n")
	if len(ts) > 0 {
		b.WriteString("Anwendungen:\n")
		for _, t := range ts {
			fmt.Fprintf(&b, "  %s  %s", t.ID(), t.Title())
			for _, f := range t.Flags() {
				fmt.Fprintf(&b, "\n      --%s  %s", f.Name, f.Usage)
			}
			b.WriteString("\n")
		}
	}
	_, _ = io.WriteString(w, b.String())
}

// parseFlags parses the global flags plus the target's flags. Target flag
// values are returned as strings (bool flags as "true" when present).
func parseFlags(args []string, specs []target.FlagSpec) (globals, map[string]string, error) {
	g := globals{}
	fs := flag.NewFlagSet("gateway-connect", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&g.url, "url", "", "")
	fs.StringVar(&g.config, "config", "", "")
	secs := fs.Int("timeout", int(defaultTimeout/time.Second), "")
	fs.BoolVar(&g.dryRun, "dry-run", false, "")
	for _, s := range specs {
		if s.Bool {
			fs.Bool(s.Name, false, s.Usage)
		} else {
			fs.String(s.Name, "", s.Usage)
		}
	}
	if err := fs.Parse(args); err != nil {
		// flag's messages quote values; keep argv out of the output.
		return g, nil, errBadFlags
	}
	if fs.NArg() > 0 {
		// Never echo argv values: a positional argument could be a token.
		return g, nil, errUnexpectedArg
	}
	if *secs <= 0 {
		return g, nil, errors.New("--timeout muss größer als 0 sein")
	}
	g.timeout = time.Duration(*secs) * time.Second
	extra := map[string]string{}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "url", "config", "timeout", "dry-run":
		default:
			extra[f.Name] = f.Value.String()
		}
	})
	return g, extra, nil
}

func runStatus(ctx context.Context, args []string, d Deps) int {
	g, extra, err := parseFlags(args, nil)
	if err != nil {
		return usageError(d, err.Error())
	}
	if len(d.Targets) == 0 {
		_, _ = fmt.Fprintln(d.Env.Out, noTargetsText)
		return exitOK
	}
	for _, t := range d.Targets {
		_, _ = fmt.Fprintln(d.Env.Out, statusLine(ctx, d, t, g.options(extra)))
	}
	return exitOK
}

func statusLine(ctx context.Context, d Deps, t target.Target, o target.Options) string {
	st := t.Status(ctx, d.Env, o)
	conf, act := "nicht eingerichtet", "inaktiv"
	if st.Configured {
		conf = "eingerichtet"
	}
	if st.Active {
		act = "aktiv"
	}
	line := fmt.Sprintf("%s — %s, %s", t.Title(), conf, act)
	if st.Detail != "" {
		line += ", " + st.Detail
	}
	return line
}

func runTarget(ctx context.Context, args []string, d Deps) int {
	t := findTarget(d.Targets, args[0])
	if t == nil {
		return usageError(d, "Unbekannte Anwendung. "+targetIDs(d.Targets))
	}
	if len(args) < 2 {
		return usageError(d, "Aktion fehlt.")
	}
	action := target.Action(args[1])
	switch action {
	case target.ActionSetup, target.ActionOn, target.ActionOff, target.ActionUpdate:
	default:
		return usageError(d, "Unbekannte Aktion. Erlaubt: setup, on, off, update.")
	}
	if !t.Supports(action) {
		return usageError(d, fmt.Sprintf("%s unterstützt die Aktion %s nicht.", t.Title(), action))
	}
	g, extra, err := parseFlags(args[2:], t.Flags())
	if err != nil {
		return usageError(d, err.Error())
	}
	if g.url != "" && action != target.ActionSetup {
		return usageError(d, "--url ist nur bei setup erlaubt.")
	}
	return finish(d, execute(ctx, d, t, action, g, extra))
}

// finish maps an execution error to an exit code and reports it.
func finish(d Deps, err error) int {
	switch {
	case err == nil:
		return exitOK
	case errors.Is(err, prompt.ErrAborted), errors.Is(err, context.Canceled):
		_, _ = fmt.Fprintln(d.Err, prompt.ErrAborted.Error())
		return exitAborted
	default:
		_, _ = fmt.Fprintln(d.Err, err.Error())
		return exitError
	}
}

// execute runs one action on one target and prints its result.
func execute(ctx context.Context, d Deps, t target.Target, a target.Action, g globals, extra map[string]string) error {
	o := g.options(extra)
	if a != target.ActionUpdate && !o.DryRun {
		// As the reference scripts: before setup this precedes the prompts.
		_, _ = fmt.Fprintln(d.Env.Out, t.Title()+" vor dem Anwenden vollständig beenden.")
	}
	var (
		res target.Result
		err error
	)
	switch a {
	case target.ActionSetup:
		res, err = runSetup(ctx, d, t, g, o)
	case target.ActionOn:
		res, err = t.Switch(ctx, d.Env, true, o)
	case target.ActionOff:
		res, err = t.Switch(ctx, d.Env, false, o)
	case target.ActionUpdate:
		res, err = t.Update(ctx, d.Env, o)
	}
	if err != nil {
		return err
	}
	printResult(d.Env.Out, res, o.DryRun)
	return nil
}

func runSetup(ctx context.Context, d Deps, t target.Target, g globals, o target.Options) (target.Result, error) {
	if !t.NeedsCredentials(target.ActionSetup, o) {
		return t.Setup(ctx, d.Env, target.Connection{}, o)
	}
	if s := o.Extra[target.FlagAuthScheme]; s != "" && s != string(gatewayapi.Bearer) && s != string(gatewayapi.XAPIKey) {
		return target.Result{}, errUnknownScheme
	}
	cfg, err := loadConfig(g, d)
	if err != nil {
		return target.Result{}, err
	}
	root, err := connectcfg.ResolveURL(g.url, cfg, func() (string, error) {
		return d.Prompt.Line("Gateway-URL: ")
	})
	if err != nil {
		return target.Result{}, err
	}
	// Reject a bad URL or a missing application before the token prompt.
	if p, ok := t.(target.Preflighter); ok {
		if err := p.PreflightSetup(ctx, d.Env, root, o); err != nil {
			return target.Result{}, err
		}
	}
	return setupWithTokenRetries(ctx, d, t, root, setupScheme(o, cfg), o)
}

// loadConfig returns the located gateway-connect.json, nil when none exists.
func loadConfig(g globals, d Deps) (*connectcfg.File, error) {
	path, found, err := connectcfg.Locate(g.config, d.ExePath, d.Cwd)
	if err != nil || !found {
		return nil, err
	}
	f, err := connectcfg.Load(path)
	if err != nil {
		return nil, err
	}
	return &f, nil
}

// setupScheme picks the auth scheme: flag, then config file, then bearer.
func setupScheme(o target.Options, cfg *connectcfg.File) gatewayapi.AuthScheme {
	switch {
	case o.Extra[target.FlagAuthScheme] != "":
		return gatewayapi.AuthScheme(o.Extra[target.FlagAuthScheme])
	case cfg != nil && cfg.AuthScheme != "":
		return gatewayapi.AuthScheme(cfg.AuthScheme)
	}
	return gatewayapi.Bearer
}

// setupWithTokenRetries prompts for the token and runs setup, asking again
// on a rejected token up to maxTokenTries times.
func setupWithTokenRetries(ctx context.Context, d Deps, t target.Target, root string, scheme gatewayapi.AuthScheme, o target.Options) (target.Result, error) {
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return target.Result{}, err
		}
		token, err := d.Prompt.Token("Gateway-Token (Eingabe wird als * angezeigt): ")
		if err != nil {
			return target.Result{}, err
		}
		res, err := t.Setup(ctx, d.Env, target.Connection{Root: root, Token: token, Scheme: scheme}, o)
		if !errors.Is(err, gatewayapi.ErrUnauthorized) || attempt >= maxTokenTries {
			return res, err
		}
		_, _ = fmt.Fprintln(d.Err, gatewayapi.ErrUnauthorized.Error()+" Bitte erneut eingeben.")
	}
}

func printResult(w io.Writer, r target.Result, dryRun bool) {
	if dryRun {
		_, _ = fmt.Fprintln(w, "Testlauf: es wurde nichts geschrieben.")
	}
	for _, c := range r.Changed {
		_, _ = fmt.Fprintln(w, "Geändert: "+c)
	}
	if r.BackupDir != "" {
		_, _ = fmt.Fprintln(w, "Sicherung: "+r.BackupDir)
	}
	for _, warn := range r.Warnings {
		_, _ = fmt.Fprintln(w, "Warnung: "+warn)
	}
	if r.Message != "" {
		_, _ = fmt.Fprintln(w, r.Message)
	}
}
