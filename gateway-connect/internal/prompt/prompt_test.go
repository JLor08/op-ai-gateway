// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package prompt

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func masked(t *testing.T, in string) (string, string, error) {
	t.Helper()
	var out bytes.Buffer
	got, err := ReadMasked(bufio.NewReader(strings.NewReader(in)), &out)
	return got, out.String(), err
}

func TestReadMaskedEchoesOneStarPerCharacter(t *testing.T) {
	got, out, err := masked(t, "abc\r")
	if err != nil || got != "abc" || out != "***\r\n" {
		t.Fatalf("got %q out %q err %v", got, out, err)
	}
}

func TestReadMaskedBackspaceRemovesLastAndErasesStar(t *testing.T) {
	got, out, err := masked(t, "ab\x7fc\r")
	if err != nil || got != "ac" || out != "**\b \b*\r\n" {
		t.Fatalf("got %q out %q err %v", got, out, err)
	}
}

func TestReadMaskedBackspaceOnEmptyWritesNothing(t *testing.T) {
	got, out, err := masked(t, "\x7f\x08a\r")
	if err != nil || got != "a" || out != "*\r\n" {
		t.Fatalf("got %q out %q err %v", got, out, err)
	}
}

func TestReadMaskedCtrlCAborts(t *testing.T) {
	got, out, err := masked(t, "ab\x03")
	if !errors.Is(err, ErrAborted) || got != "" || out != "**\r\n" {
		t.Fatalf("got %q out %q err %v", got, out, err)
	}
}

func TestReadMaskedCtrlDOnEmptyAborts(t *testing.T) {
	_, out, err := masked(t, "\x04")
	if !errors.Is(err, ErrAborted) || out != "\r\n" {
		t.Fatalf("out %q err %v", out, err)
	}
}

func TestReadMaskedCtrlDWithInputIsIgnored(t *testing.T) {
	got, _, err := masked(t, "a\x04b\r")
	if err != nil || got != "ab" {
		t.Fatalf("got %q err %v", got, err)
	}
}

func TestReadMaskedEOFAborts(t *testing.T) {
	_, out, err := masked(t, "ab")
	if !errors.Is(err, ErrAborted) || out != "**\r\n" {
		t.Fatalf("out %q err %v", out, err)
	}
}

func TestReadMaskedBracketedPasteIgnoresNewlinesAndMarkers(t *testing.T) {
	got, out, err := masked(t, "\x1b[200~to\nken\x1b[201~\r")
	if err != nil || got != "token" || out != "*****\r\n" {
		t.Fatalf("got %q out %q err %v", got, out, err)
	}
}

func TestReadMaskedIgnoresArrowKeys(t *testing.T) {
	got, out, err := masked(t, "a\x1b[Db\x1bOA\r")
	if err != nil || got != "ab" || out != "**\r\n" {
		t.Fatalf("got %q out %q err %v", got, out, err)
	}
}

func TestReadMaskedIgnoresOtherControlBytes(t *testing.T) {
	got, _, err := masked(t, "a\x01\x09b\r")
	if err != nil || got != "ab" {
		t.Fatalf("got %q err %v", got, err)
	}
}

func prompter(in string, out *bytes.Buffer) Prompter {
	return Prompter{In: bufio.NewReader(strings.NewReader(in)), Out: out}
}

func TestTokenWithoutTerminalFailsBeforePrompt(t *testing.T) {
	var out bytes.Buffer
	_, err := prompter("secret-token\r", &out).Token("API-Token: ")
	if !errors.Is(err, ErrNoTerminal) {
		t.Fatalf("err = %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("output before refusal: %q", out.String())
	}
}

func TestTokenRestoresTerminalOnAbort(t *testing.T) {
	var out bytes.Buffer
	p := prompter("ab\x03", &out)
	raw, restored := 0, 0
	p.MakeRaw = func() (func() error, error) {
		raw++
		return func() error { restored++; return nil }, nil
	}
	_, err := p.Token("API-Token: ")
	if !errors.Is(err, ErrAborted) || raw != 1 || restored != 1 {
		t.Fatalf("err %v raw %d restored %d", err, raw, restored)
	}
}

func TestTokenRestoresTerminalOnPanic(t *testing.T) {
	p := Prompter{In: bufio.NewReader(panicReader{}), Out: &bytes.Buffer{}}
	restored := 0
	p.MakeRaw = func() (func() error, error) {
		return func() error { restored++; return nil }, nil
	}
	func() {
		defer func() { _ = recover() }()
		_, _ = p.Token("x: ")
	}()
	if restored != 1 {
		t.Fatalf("restored %d", restored)
	}
}

type panicReader struct{}

func (panicReader) Read([]byte) (int, error) { panic("boom") }

func TestTokenNeverEchoesSecret(t *testing.T) {
	const secret = "s3cr3t-T0ken"
	var out bytes.Buffer
	p := prompter(secret+"\r", &out)
	p.MakeRaw = func() (func() error, error) { return func() error { return nil }, nil }
	got, err := p.Token("API-Token: ")
	if err != nil || got != secret {
		t.Fatalf("got %q err %v", got, err)
	}
	for _, c := range secret {
		if c != '*' && strings.ContainsRune(strings.TrimPrefix(out.String(), "API-Token: "), c) {
			t.Fatalf("output leaks %q: %q", c, out.String())
		}
	}
	if strings.Count(out.String(), "*") != len(secret) {
		t.Fatalf("output %q", out.String())
	}
}

func TestTokenConsumesBytesBufferedAfterLine(t *testing.T) {
	var out bytes.Buffer
	p := prompter("name\ntok\r", &out)
	p.MakeRaw = func() (func() error, error) { return func() error { return nil }, nil }
	if line, err := p.Line("Name: "); err != nil || line != "name" {
		t.Fatalf("line %q err %v", line, err)
	}
	if tok, err := p.Token("Token: "); err != nil || tok != "tok" {
		t.Fatalf("token %q err %v", tok, err)
	}
}

func TestLineTrimsAndEOFAborts(t *testing.T) {
	var out bytes.Buffer
	p := prompter("  hello  \n", &out)
	if got, err := p.Line("> "); err != nil || got != "hello" {
		t.Fatalf("got %q err %v", got, err)
	}
	if _, err := p.Line("> "); !errors.Is(err, ErrAborted) {
		t.Fatalf("err %v", err)
	}
}

func TestChooseReasksOnInvalidAndZeroAborts(t *testing.T) {
	opts := []Option{{"1", "Claude Desktop"}, {"2", "Codex"}}
	var out bytes.Buffer
	got, err := prompter("x\n\n2\n", &out).Choose("Ziel", opts)
	if err != nil || got != "2" {
		t.Fatalf("got %q err %v", got, err)
	}
	for _, want := range []string{"Ziel", "1 – Claude Desktop", "2 – Codex", "0 – Abbrechen"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q: %q", want, out.String())
		}
	}
	if _, err := prompter("0\n", &bytes.Buffer{}).Choose("Ziel", opts); !errors.Is(err, ErrAborted) {
		t.Fatalf("zero: %v", err)
	}
	if _, err := prompter("", &bytes.Buffer{}).Choose("Ziel", opts); !errors.Is(err, ErrAborted) {
		t.Fatalf("eof: %v", err)
	}
}

func TestRestoreActiveRestoresOnceDuringToken(t *testing.T) {
	var restores atomic.Int32
	pr, pw := io.Pipe()
	var out bytes.Buffer
	p := Prompter{
		In:  bufio.NewReader(pr),
		Out: &out,
		MakeRaw: func() (func() error, error) {
			return func() error { restores.Add(1); return nil }, nil
		},
	}
	done := make(chan error, 1)
	go func() { _, err := p.Token("T: "); done <- err }()

	deadline := time.Now().Add(5 * time.Second)
	for {
		RestoreActive()
		if restores.Load() > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	RestoreActive() // idempotent
	if got := restores.Load(); got != 1 {
		t.Fatalf("restores after RestoreActive = %d, want 1", got)
	}
	_, _ = pw.Write([]byte("\r"))
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := restores.Load(); got != 1 {
		t.Fatalf("restores after Token = %d, want 1", got)
	}
	RestoreActive() // nothing active: no-op
	if got := restores.Load(); got != 1 {
		t.Fatalf("restores after idle RestoreActive = %d, want 1", got)
	}
}

// waitActive polls RestoreActive until a prompt reports it is reading input.
func waitActive(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !RestoreActive() {
		if time.Now().After(deadline) {
			t.Fatal("prompt never registered as reading input")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestLineAndChooseRegisterAsReadingInput(t *testing.T) {
	// A signal while Line or Choose waits for input must exit at once: no
	// action is running, so there is nothing to roll back.
	for name, run := range map[string]func(p Prompter) (string, error){
		"line":   func(p Prompter) (string, error) { return p.Line("URL: ") },
		"choose": func(p Prompter) (string, error) { return p.Choose("T", []Option{{"1", "a"}}) },
	} {
		pr, pw := io.Pipe()
		p := Prompter{In: bufio.NewReader(pr), Out: io.Discard}
		done := make(chan string, 1)
		go func() { s, _ := run(p); done <- s }()
		waitActive(t)
		_, _ = pw.Write([]byte("1\n"))
		if got := <-done; got != "1" {
			t.Fatalf("%s: got %q", name, got)
		}
		if RestoreActive() {
			t.Fatalf("%s: still registered after returning", name)
		}
	}
}
