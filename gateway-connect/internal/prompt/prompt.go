// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package prompt implements the interactive prompts of gateway-connect: plain
// lines, numbered choices and a masked token prompt that gives visible
// feedback (one '*' per character) without ever showing the token.
package prompt

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"golang.org/x/term"
)

// userError is a German, user-facing message. A string type keeps the
// capitalised text out of errors.New, which the error-string lint rejects.
type userError string

func (e userError) Error() string { return string(e) }

// ErrAborted means the user cancelled or input ended.
var ErrAborted error = userError("Abgebrochen.")

// ErrNoTerminal means no hidden input is possible; the token is never read
// from a visible fallback.
var ErrNoTerminal error = userError("Das Terminal erlaubt keine verdeckte Eingabe. Bitte in einem interaktiven Terminal starten.")

// Prompter bundles input, output and the raw-mode switch. MakeRaw == nil means
// stdin is not a terminal.
type Prompter struct {
	In      *bufio.Reader
	Out     io.Writer
	MakeRaw func() (restore func() error, err error)
}

// NewStdio returns a Prompter on stdin/stdout.
func NewStdio() Prompter {
	p := Prompter{In: bufio.NewReader(os.Stdin), Out: os.Stdout}
	fd := int(os.Stdin.Fd())
	if term.IsTerminal(fd) {
		p.MakeRaw = func() (func() error, error) {
			state, err := term.MakeRaw(fd)
			if err != nil {
				return nil, err
			}
			return func() error { return term.Restore(fd, state) }, nil
		}
	}
	return p
}

// Token prompts for a secret with masked echo. It reads through p.In so bytes
// already buffered by an earlier Line prompt are not lost.
func (p Prompter) Token(label string) (string, error) {
	if p.MakeRaw == nil {
		return "", ErrNoTerminal
	}
	restore, err := p.MakeRaw()
	if err != nil {
		return "", ErrNoTerminal
	}
	once := activate(restore)
	defer once()
	_, _ = io.WriteString(p.Out, label)
	return ReadMasked(p.In, p.Out)
}

var (
	activeMu      sync.Mutex
	activeRestore func()
)

// activate registers restore as the active prompt's restorer (a raw-mode
// restore, or a no-op for a line prompt) and returns an idempotent wrapper
// that also deregisters it.
func activate(restore func() error) func() {
	var once sync.Once
	fn := func() {
		once.Do(func() {
			activeMu.Lock()
			activeRestore = nil
			activeMu.Unlock()
			_ = restore()
		})
	}
	activeMu.Lock()
	activeRestore = fn
	activeMu.Unlock()
	return fn
}

// RestoreActive restores the terminal if a Token prompt currently holds raw
// mode. It is safe to call from a signal handler goroutine and idempotent with
// Token's own deferred restore. It reports whether a prompt (Token, Line or
// Choose) was waiting for input, that is, no action was running.
func RestoreActive() bool {
	activeMu.Lock()
	fn := activeRestore
	activeMu.Unlock()
	if fn == nil {
		return false
	}
	fn()
	return true
}

// Line prompts for one trimmed line; end of input aborts. While it waits it
// registers as reading input (with nothing to restore), so a signal ends
// the program at once instead of waiting for an action that is not running.
func (p Prompter) Line(label string) (string, error) {
	_, _ = io.WriteString(p.Out, label)
	done := activate(func() error { return nil })
	s, err := p.In.ReadString('\n')
	done()
	if err != nil && strings.TrimSpace(s) == "" {
		return "", ErrAborted
	}
	return strings.TrimSpace(s), nil
}

// Option is one entry of a Choose menu.
type Option struct{ Key, Label string }

// Choose prints a numbered menu and re-asks until a valid key is entered.
// "0" or end of input aborts.
func (p Prompter) Choose(title string, opts []Option) (string, error) {
	_, _ = fmt.Fprintln(p.Out, title)
	for _, o := range opts {
		_, _ = fmt.Fprintf(p.Out, "  %s – %s\n", o.Key, o.Label)
	}
	_, _ = fmt.Fprintln(p.Out, "  0 – Abbrechen")
	for {
		answer, err := p.Line("Auswahl: ")
		if err != nil {
			return "", err
		}
		if answer == "0" {
			return "", ErrAborted
		}
		for _, o := range opts {
			if o.Key == answer {
				return o.Key, nil
			}
		}
		_, _ = fmt.Fprintln(p.Out, "Ungültige Auswahl.")
	}
}
