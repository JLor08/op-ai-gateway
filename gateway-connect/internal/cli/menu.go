// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package cli

import (
	"context"
	"fmt"
	"op-ai-gateway-connect/internal/prompt"
	"op-ai-gateway-connect/internal/target"
	"strconv"
)

type menuAction struct {
	key    string
	action target.Action
	label  string
}

var menuActions = []menuAction{
	{"1", target.ActionSetup, "Gateway einrichten / URL und Token ändern"},
	{"2", target.ActionOn, "Gespeichertes Gateway aktivieren"},
	{"3", target.ActionOff, "Normalen Account verwenden (Gateway ausschalten)"},
	{"4", target.ActionUpdate, "Modellkatalog aktualisieren"},
}

// runMenu is the interactive flow used when started without arguments (for
// example by double-click). It always pauses before returning so a console
// window stays readable.
func runMenu(ctx context.Context, d Deps) int {
	code := menuOnce(ctx, d)
	_, _ = fmt.Fprintln(d.Env.Out, "Zum Beenden Enter drücken.")
	_, _ = d.Prompt.Line("") // EOF here simply ends the program
	return code
}

func menuOnce(ctx context.Context, d Deps) int {
	if len(d.Targets) == 0 {
		_, _ = fmt.Fprintln(d.Env.Out, noTargetsText)
		return exitOK
	}
	g := globals{timeout: defaultTimeout}
	o := g.options(map[string]string{})

	tOpts := make([]prompt.Option, 0, len(d.Targets))
	for i, t := range d.Targets {
		tOpts = append(tOpts, prompt.Option{Key: strconv.Itoa(i + 1), Label: statusLine(ctx, d, t, o)})
	}
	key, err := d.Prompt.Choose("Anwendung wählen:", tOpts)
	if err != nil {
		return menuChoiceExit(d)
	}
	idx, _ := strconv.Atoi(key)
	t := d.Targets[idx-1]

	var aOpts []prompt.Option
	for _, m := range menuActions {
		if t.Supports(m.action) {
			aOpts = append(aOpts, prompt.Option{Key: m.key, Label: m.label})
		}
	}
	key, err = d.Prompt.Choose(t.Title()+" – Aktion wählen:", aOpts)
	if err != nil {
		return menuChoiceExit(d)
	}
	for _, m := range menuActions {
		if m.key == key {
			return finish(d, execute(ctx, d, t, m.action, g, map[string]string{}))
		}
	}
	return exitOK
}

// menuChoiceExit ends the menu after "0 – Abbrechen" or closed input.
func menuChoiceExit(d Deps) int {
	_, _ = fmt.Fprintln(d.Env.Out, "Abgebrochen.")
	return exitOK
}
