// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Command fakecodex is a minimal, deterministic stand-in for the Codex CLI
// used by the package tests. FAKECODEX_MODE selects the behaviour of
// `app-server --stdio`: ok, eof, hang or config (see serveConfig). `-c
// model_catalog_json=<path> debug models` echoes the catalog file (ok) or
// reports an empty selection (reject-catalog); FAKECODEX_FAIL_CATALOG makes
// it exit 1 and FAKECODEX_FAIL_BUNDLED makes `debug models --bundled` exit 1,
// as an old Codex does; FAKECODEX_SLEEP_CATALOG delays the catalog load and
// FAKECODEX_WRITE_ERROR makes config/batchWrite answer a JSON-RPC error.
// `--version` prints "codex-cli $FAKECODEX_VERSION"
// (nothing when unset). FAKECODEX_PIDFILE receives
// the pid; FAKECODEX_RECORD, when set, gets one JSON line per invocation
// (argv, working directory, CODEX_HOME, whether CODEX_HOME holds a
// config.toml) and per app-server request.
package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func main() {
	args := os.Args[1:]
	if p := os.Getenv("FAKECODEX_PIDFILE"); p != "" {
		_ = os.WriteFile(p, []byte(strconv.Itoa(os.Getpid())), 0o600)
	}
	cwd, _ := os.Getwd()
	_, cfgErr := os.Stat(filepath.Join(os.Getenv("CODEX_HOME"), "config.toml"))
	record(map[string]any{"args": args, "cwd": cwd, "codex_home": os.Getenv("CODEX_HOME"), "config_present": cfgErr == nil})
	if len(args) == 1 && args[0] == "--version" {
		if v := os.Getenv("FAKECODEX_VERSION"); v != "" {
			fmt.Println("codex-cli " + v)
		}
		return
	}
	if len(args) >= 3 && args[0] == "debug" && args[1] == "models" {
		if os.Getenv("FAKECODEX_FAIL_BUNDLED") != "" {
			os.Exit(1)
		}
		fmt.Println(`{"models":[{"slug":"fake","context_window":272000,"base_instructions":"Fake"}]}`)
		return
	}
	if len(args) == 4 && args[0] == "-c" && args[2] == "debug" && args[3] == "models" {
		loadCatalog(args[1])
		return
	}
	switch os.Getenv("FAKECODEX_MODE") {
	case "args":
		out, _ := json.Marshal(args)
		fmt.Println(string(out))
	case "badutf8":
		fmt.Print("{\"a\":\"SECRET\xff\"}")
	case "fail":
		fmt.Println("SECRET-STDOUT")
		fmt.Fprintln(os.Stderr, "SECRET-STDERR")
		os.Exit(3)
	case "eof":
		_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
	case "hang":
		_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
		time.Sleep(30 * time.Second)
	case "config":
		serveConfig()
	default:
		serve(args)
	}
}

// loadCatalog mimics `debug models` with a catalog override: the loaded
// catalog is the file itself unless the mode rejects it.
func loadCatalog(override string) {
	var path string
	value, ok := strings.CutPrefix(override, "model_catalog_json=")
	if !ok || json.Unmarshal([]byte(value), &path) != nil {
		os.Exit(2)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		os.Exit(4)
	}
	if d, err := time.ParseDuration(os.Getenv("FAKECODEX_SLEEP_CATALOG")); err == nil {
		time.Sleep(d)
	}
	if os.Getenv("FAKECODEX_FAIL_CATALOG") != "" {
		os.Exit(1) // like an old Codex that cannot parse the catalog
	}
	if os.Getenv("FAKECODEX_MODE") == "reject-catalog" {
		data = []byte(`{"models":[]}`)
	}
	fmt.Println(string(data))
}

func serve(args []string) {
	in := bufio.NewReader(os.Stdin)
	for {
		line, err := in.ReadBytes('\n')
		if err != nil {
			return
		}
		var req struct {
			ID     *float64        `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(line, &req) != nil || req.ID == nil {
			continue
		}
		result := map[string]any{}
		if *req.ID == 2 {
			var params any
			_ = json.Unmarshal(req.Params, &params)
			result = map[string]any{"config": map[string]any{
				"label": "Grüße", "method": req.Method, "echo": params, "args": args}}
		}
		out, _ := json.Marshal(map[string]any{"id": *req.ID, "result": result})
		fmt.Println(string(out))
	}
}

// record appends one JSON line to FAKECODEX_RECORD.
func record(v any) {
	p := os.Getenv("FAKECODEX_RECORD")
	if p == "" {
		return
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		os.Exit(5)
	}
	defer f.Close()
	out, _ := json.Marshal(v)
	_, _ = f.Write(append(out, '\n'))
}

// serveConfig simulates Codex's configuration API on a JSON "config.toml":
// config/read returns $CODEX_HOME/config.toml as the user layer (plus the
// layers in FAKECODEX_LAYERS) and as the effective config (overlaid with
// the top-level keys of FAKECODEX_EFFECTIVE); config/batchWrite applies the
// edits to filePath (null deletes) and answers FAKECODEX_WRITE_STATUS
// (default ok).
func serveConfig() {
	in := bufio.NewReader(os.Stdin)
	for {
		line, err := in.ReadBytes('\n')
		if err != nil {
			return
		}
		var req struct {
			ID     *float64       `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if json.Unmarshal(line, &req) != nil || req.ID == nil {
			continue
		}
		var result any = map[string]any{}
		var failure any
		if *req.ID == 2 {
			record(map[string]any{"method": req.Method, "params": req.Params})
			switch req.Method {
			case "config/read":
				result, failure = readConfig()
			case "config/batchWrite":
				result, failure = batchWrite(req.Params)
			default:
				failure = map[string]any{"code": -32601}
			}
		}
		msg := map[string]any{"id": *req.ID, "result": result}
		if failure != nil {
			msg = map[string]any{"id": *req.ID, "error": failure}
		}
		out, _ := json.Marshal(msg)
		fmt.Println(string(out))
	}
}

func loadJSON(path string) (map[string]any, string, error) {
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return nil, "", err
	}
	version := fmt.Sprintf("sha256:%x", sha256.Sum256(data))
	out := map[string]any{}
	if strings.TrimSpace(string(data)) == "" {
		return out, version, nil
	}
	return out, version, json.Unmarshal(data, &out)
}

func readConfig() (any, any) {
	path := filepath.Join(os.Getenv("CODEX_HOME"), "config.toml")
	user, version, err := loadJSON(path)
	if err != nil {
		return nil, map[string]any{"code": -32001}
	}
	effective, _, _ := loadJSON(path)
	if raw := os.Getenv("FAKECODEX_EFFECTIVE"); raw != "" {
		var overlay map[string]any
		if json.Unmarshal([]byte(raw), &overlay) != nil {
			return nil, map[string]any{"code": -32002}
		}
		for k, v := range overlay {
			effective[k] = v
		}
	}
	layers := []any{map[string]any{
		"name": map[string]any{"type": "user", "file": path}, "version": version, "config": user,
	}}
	if raw := os.Getenv("FAKECODEX_LAYERS"); raw != "" {
		var extra []any
		if json.Unmarshal([]byte(raw), &extra) != nil {
			return nil, map[string]any{"code": -32003}
		}
		layers = append(layers, extra...)
	}
	return map[string]any{"config": effective, "origins": map[string]any{}, "layers": layers}, nil
}

func batchWrite(params map[string]any) (any, any) {
	if os.Getenv("FAKECODEX_WRITE_ERROR") != "" {
		return nil, map[string]any{"code": -32600}
	}
	path, _ := params["filePath"].(string)
	current, version, err := loadJSON(path)
	if err != nil {
		return nil, map[string]any{"code": -32004}
	}
	if params["expectedVersion"] != version {
		return nil, map[string]any{"code": -32005}
	}
	edits, _ := params["edits"].([]any)
	for _, e := range edits {
		edit, _ := e.(map[string]any)
		keyPath, _ := edit["keyPath"].(string)
		parts := strings.Split(keyPath, ".")
		table := current
		for _, p := range parts[:len(parts)-1] {
			next, ok := table[p].(map[string]any)
			if !ok {
				next = map[string]any{}
				table[p] = next
			}
			table = next
		}
		if v := edit["value"]; v == nil {
			delete(table, parts[len(parts)-1])
		} else {
			table[parts[len(parts)-1]] = v
		}
	}
	out, _ := json.MarshalIndent(current, "", "  ")
	if err := os.WriteFile(path, append(out, '\n'), 0o600); err != nil {
		return nil, map[string]any{"code": -32006}
	}
	status := os.Getenv("FAKECODEX_WRITE_STATUS")
	if status == "" {
		status = "ok"
	}
	return map[string]any{"status": status}, nil
}
