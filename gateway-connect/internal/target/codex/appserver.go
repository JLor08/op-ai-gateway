// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"op-ai-gateway-connect/internal/targetutil"
	"os/exec"
	"strings"
	"time"
	"unicode/utf8"
)

// cliJSONTimeout is a variable so tests can shorten it.
var cliJSONTimeout = 60 * time.Second

// CLIJSON runs the CLI (no shell) and decodes its UTF-8 JSON output. Failure
// texts never contain the CLI's own output, which may hold credentials.
func CLIJSON(ctx context.Context, binary string, args ...string) (any, error) {
	data, err := runCLI(ctx, binary, args)
	if err != nil {
		return nil, err
	}
	var v any
	if !utf8.Valid(data) || json.Unmarshal(data, &v) != nil {
		return nil, errInvalidJSON
	}
	return v, nil
}

var errInvalidJSON = targetutil.Fail("Codex liefert keine gültige JSON-Antwort.")

// runCLI runs the CLI (no shell) and returns its stdout without a UTF-8
// byte order mark.
func runCLI(ctx context.Context, binary string, args []string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, cliJSONTimeout)
	defer cancel()
	var stdout bytes.Buffer
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Stdout = &stdout
	cmd.WaitDelay = time.Second // a descendant holding the pipe must not outlive the deadline
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, &targetutil.WrappedError{Msg: "Zeitlimit beim Aufruf von Codex erreicht.", Err: ctx.Err()}
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return nil, targetutil.Fail(fmt.Sprintf("Codex-Aufruf fehlgeschlagen (Exit %d): %s",
				exit.ExitCode(), strings.Join(args[:min(2, len(args))], " ")))
		}
		return nil, targetutil.Fail("Codex konnte nicht gestartet werden.")
	}
	return bytes.TrimPrefix(stdout.Bytes(), []byte("\xef\xbb\xbf")), nil
}

// catalogOverride is the `-c` argument pointing Codex at a catalog file; the
// path is a JSON string, which is also a valid TOML basic string.
func catalogOverride(path string) (string, error) {
	var arg bytes.Buffer
	enc := json.NewEncoder(&arg)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(path); err != nil {
		return "", targetutil.Fail("Codex-Katalogpfad ist ungültig.")
	}
	return "model_catalog_json=" + strings.TrimSpace(arg.String()), nil
}

var (
	errEarlyExit = targetutil.Fail("Codex-App-Server wurde vor seiner Antwort beendet.")
	errTimeout   = targetutil.Fail("Zeitlimit beim Lesen der Codex-Einstellungen erreicht.")
)

// AppServerRequest starts `codex app-server --stdio`, performs the JSON-RPC
// handshake and returns the result of one request. env is the full child
// environment (nil inherits the current one). The process is always reaped.
func AppServerRequest(ctx context.Context, binary, bootstrapCatalog, method string, params any,
	timeout time.Duration, env []string,
) (map[string]any, error) {
	override, err := catalogOverride(bootstrapCatalog)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(binary, "-c", override, "app-server", "--stdio")
	cmd.Env = env
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, targetutil.Fail("Codex-App-Server konnte nicht gestartet werden.")
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, targetutil.Fail("Codex-App-Server konnte nicht gestartet werden.")
	}
	if err := cmd.Start(); err != nil {
		return nil, targetutil.Fail("Codex-App-Server konnte nicht gestartet werden.")
	}

	// Pipes are not selectable on Windows: one goroutine owns stdout and the
	// caller applies the timeout on the channel.
	lines := make(chan []byte)
	readerDone := make(chan struct{})
	stop := make(chan struct{})
	go func() {
		defer close(readerDone)
		defer close(lines)
		r := bufio.NewReader(stdout)
		for {
			line, err := r.ReadBytes('\n')
			if len(line) > 0 {
				select {
				case lines <- line:
				case <-stop:
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	defer func() {
		close(stop)
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		select {
		case <-readerDone:
		case <-time.After(time.Second): // a descendant may hold the pipe
		}
		_ = cmd.Wait()
	}()

	send := func(msg map[string]any) error {
		data, err := json.Marshal(msg)
		if err != nil {
			return targetutil.Fail("Codex-Anfrage konnte nicht kodiert werden.")
		}
		if _, err := stdin.Write(append(data, '\n')); err != nil {
			return errEarlyExit
		}
		return nil
	}
	receive := func(id float64) (map[string]any, error) {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		for {
			var line []byte
			var ok bool
			select {
			case <-ctx.Done():
				return nil, &targetutil.WrappedError{Msg: "Codex-Abfrage wurde abgebrochen.", Err: ctx.Err()}
			case <-timer.C:
				return nil, errTimeout
			case line, ok = <-lines:
				if !ok {
					return nil, errEarlyExit
				}
			}
			var resp map[string]any
			if err := json.Unmarshal(bytes.TrimSpace(line), &resp); err != nil {
				if json.Valid(bytes.TrimSpace(line)) {
					return nil, targetutil.Fail("Codex-App-Server liefert kein JSON-Objekt.")
				}
				return nil, targetutil.Fail("Codex-App-Server liefert keine gültige UTF-8-JSON-Antwort.")
			}
			if _, isRequest := resp["method"]; isRequest || resp["id"] != id {
				continue
			}
			if e, has := resp["error"]; has {
				code := any(nil)
				if m, ok := e.(map[string]any); ok {
					code = m["code"]
				}
				return nil, targetutil.Fail(fmt.Sprintf("Codex-App-Server lehnt die Anfrage ab (Code %v).", code))
			}
			result, ok := resp["result"].(map[string]any)
			if !ok {
				return nil, targetutil.Fail("Codex-App-Server liefert kein Ergebnis.")
			}
			return result, nil
		}
	}

	if err := send(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{
		"clientInfo": map[string]any{"name": "model_catalog_sync", "version": "1.0"},
	}}); err != nil {
		return nil, err
	}
	if _, err := receive(1); err != nil {
		return nil, err
	}
	if err := send(map[string]any{"method": "initialized", "params": map[string]any{}}); err != nil {
		return nil, err
	}
	if err := send(map[string]any{"id": 2, "method": method, "params": params}); err != nil {
		return nil, err
	}
	return receive(2)
}
