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
	"io"
	"op-ai-gateway-connect/internal/jsonobj"
	"op-ai-gateway-connect/internal/targetutil"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"
)

// cliJSONTimeout is a variable so tests can shorten it.
var cliJSONTimeout = 60 * time.Second

// CLIJSON runs the CLI (no shell) and decodes its UTF-8 JSON output. Failure
// texts never contain the CLI's own output, which may hold credentials.
func CLIJSON(ctx context.Context, binary string, args ...string) (any, error) {
	return cliJSON(ctx, binary, nil, args...)
}

// cliJSON is CLIJSON with the child environment env (nil inherits).
func cliJSON(ctx context.Context, binary string, env []string, args ...string) (any, error) {
	data, err := runCLI(ctx, binary, args, env)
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

// codexEnv is the current environment with CODEX_HOME set to home: Codex
// then reads and writes only there (the reference's isolated_home).
func codexEnv(home string) []string {
	env := make([]string, 0, len(os.Environ())+1)
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if name == "CODEX_HOME" || runtime.GOOS == "windows" && strings.EqualFold(name, "CODEX_HOME") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "CODEX_HOME="+home)
}

// workDir is the CODEX_HOME set in env ("" when env sets none). Codex runs
// there, as the reference chdirs into its staging home, so no project
// configuration of the caller's working directory takes part.
func workDir(env []string) string {
	dir := ""
	for _, kv := range env {
		if value, ok := strings.CutPrefix(kv, "CODEX_HOME="); ok {
			dir = value
		}
	}
	return dir
}

// runCLI runs the CLI (no shell) with the child environment env (nil
// inherits) and returns its stdout without a UTF-8 byte order mark.
func runCLI(ctx context.Context, binary string, args, env []string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, cliJSONTimeout)
	defer cancel()
	var stdout bytes.Buffer
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = env
	cmd.Dir = workDir(env)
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

var errNoResult = targetutil.Fail("Codex-App-Server liefert kein Ergebnis.")

// AppServerRequest starts `codex app-server --stdio`, performs the JSON-RPC
// handshake and returns the result of one request. env is the full child
// environment (nil inherits the current one); with CODEX_HOME set, Codex
// runs in that directory. The process is always reaped.
func AppServerRequest(ctx context.Context, binary, bootstrapCatalog, method string, params any,
	timeout time.Duration, env []string,
) (map[string]any, error) {
	raw, err := appServerRaw(ctx, binary, bootstrapCatalog, method, params, timeout, env)
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if json.Unmarshal(raw, &result) != nil || result == nil {
		return nil, errNoResult
	}
	return result, nil
}

// appServer is AppServerRequest with the result decoded in key order (so
// values written back keep Codex's layout); params may hold
// *jsonobj.Object. A variable so tests can change Codex's answers.
var appServer = func(ctx context.Context, binary, bootstrapCatalog, method string, params any,
	timeout time.Duration, env []string,
) (*jsonobj.Object, error) {
	encoded, err := jsonobj.Encode(params)
	if err != nil {
		return nil, targetutil.Fail("Codex-Anfrage konnte nicht kodiert werden.")
	}
	raw, err := appServerRaw(ctx, binary, bootstrapCatalog, method, json.RawMessage(encoded), timeout, env)
	if err != nil {
		return nil, err
	}
	result, err := jsonobj.DecodeObject(raw)
	if err != nil {
		return nil, errNoResult
	}
	return result, nil
}

// errStartAppServer reports that the app-server process could not start.
var errStartAppServer = targetutil.Fail("Codex-App-Server konnte nicht gestartet werden.")

// appServerRaw returns the undecoded result object of one request.
func appServerRaw(ctx context.Context, binary, bootstrapCatalog, method string, params any,
	timeout time.Duration, env []string,
) (json.RawMessage, error) {
	override, err := catalogOverride(bootstrapCatalog)
	if err != nil {
		return nil, err
	}
	s, err := startAppServer(binary, override, env)
	if err != nil {
		return nil, err
	}
	defer s.close()

	if err := s.send(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{
		"clientInfo": map[string]any{"name": "model_catalog_sync", "version": "1.0"},
	}}); err != nil {
		return nil, err
	}
	if _, err := s.receive(ctx, 1, timeout); err != nil {
		return nil, err
	}
	if err := s.send(map[string]any{"method": "initialized", "params": map[string]any{}}); err != nil {
		return nil, err
	}
	if err := s.send(map[string]any{"id": 2, "method": method, "params": params}); err != nil {
		return nil, err
	}
	return s.receive(ctx, 2, timeout)
}

// appServerSession is one running `codex app-server --stdio`.
type appServerSession struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	// lines carries stdout lines; it is closed when stdout ends.
	lines      chan []byte
	readerDone chan struct{}
	stop       chan struct{}
}

// startAppServer starts the app server and its stdout reader.
func startAppServer(binary, override string, env []string) (*appServerSession, error) {
	cmd := exec.Command(binary, "-c", override, "app-server", "--stdio")
	cmd.Env = env
	cmd.Dir = workDir(env)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, errStartAppServer
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, errStartAppServer
	}
	if err := cmd.Start(); err != nil {
		return nil, errStartAppServer
	}
	s := &appServerSession{
		cmd: cmd, stdin: stdin,
		lines: make(chan []byte), readerDone: make(chan struct{}), stop: make(chan struct{}),
	}
	// Pipes are not selectable on Windows: one goroutine owns stdout and the
	// caller applies the timeout on the channel.
	go s.readLines(stdout)
	return s, nil
}

// readLines forwards stdout line by line until it ends or close stops it.
func (s *appServerSession) readLines(stdout io.Reader) {
	defer close(s.readerDone)
	defer close(s.lines)
	r := bufio.NewReader(stdout)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			select {
			case s.lines <- line:
			case <-s.stop:
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// close stops the reader and always reaps the process.
func (s *appServerSession) close() {
	close(s.stop)
	_ = s.stdin.Close()
	_ = s.cmd.Process.Kill()
	select {
	case <-s.readerDone:
	case <-time.After(time.Second): // a descendant may hold the pipe
	}
	_ = s.cmd.Wait()
}

// send writes one JSON-RPC message.
func (s *appServerSession) send(msg map[string]any) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return targetutil.Fail("Codex-Anfrage konnte nicht kodiert werden.")
	}
	if _, err := s.stdin.Write(append(data, '\n')); err != nil {
		return errEarlyExit
	}
	return nil
}

// receive returns the result of the response with id, skipping requests
// and other responses, within timeout.
func (s *appServerSession) receive(ctx context.Context, id float64, timeout time.Duration) (json.RawMessage, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		line, err := s.nextLine(ctx, timer)
		if err != nil {
			return nil, err
		}
		result, matched, err := parseResponse(line, id)
		if err != nil || matched {
			return result, err
		}
	}
}

// nextLine waits for the next stdout line.
func (s *appServerSession) nextLine(ctx context.Context, timer *time.Timer) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, &targetutil.WrappedError{Msg: "Codex-Abfrage wurde abgebrochen.", Err: ctx.Err()}
	case <-timer.C:
		return nil, errTimeout
	case line, ok := <-s.lines:
		if !ok {
			return nil, errEarlyExit
		}
		return line, nil
	}
}

// parseResponse decodes one line; matched is false for requests and for
// responses to another id.
func parseResponse(line []byte, id float64) (json.RawMessage, bool, error) {
	var resp map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(line), &resp); err != nil {
		if json.Valid(bytes.TrimSpace(line)) {
			return nil, true, targetutil.Fail("Codex-App-Server liefert kein JSON-Objekt.")
		}
		return nil, true, targetutil.Fail("Codex-App-Server liefert keine gültige UTF-8-JSON-Antwort.")
	}
	if _, isRequest := resp["method"]; isRequest || resp["id"] != id {
		return nil, false, nil
	}
	if e, has := resp["error"]; has {
		code := any(nil)
		if m, ok := e.(map[string]any); ok {
			code = m["code"]
		}
		return nil, true, targetutil.Fail(fmt.Sprintf("Codex-App-Server lehnt die Anfrage ab (Code %v).", code))
	}
	if _, ok := resp["result"].(map[string]any); !ok {
		return nil, true, errNoResult
	}
	var raw struct{ Result json.RawMessage }
	if err := json.Unmarshal(bytes.TrimSpace(line), &raw); err != nil {
		return nil, true, errNoResult
	}
	return raw.Result, true, nil
}
