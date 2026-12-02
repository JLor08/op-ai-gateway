// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Command fakecodex is a minimal, deterministic stand-in for the Codex CLI
// used by the package tests. FAKECODEX_MODE selects the behaviour of
// `app-server --stdio`: ok, eof or hang. `-c model_catalog_json=<path>
// debug models` echoes the catalog file (ok) or reports an empty selection
// (reject-catalog). FAKECODEX_PIDFILE receives the pid.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

func main() {
	args := os.Args[1:]
	if p := os.Getenv("FAKECODEX_PIDFILE"); p != "" {
		_ = os.WriteFile(p, []byte(strconv.Itoa(os.Getpid())), 0o600)
	}
	if len(args) >= 3 && args[0] == "debug" && args[1] == "models" {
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
