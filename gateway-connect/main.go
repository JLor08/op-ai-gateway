// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Command gateway-connect configures client applications to use the gateway.
package main

import (
	"fmt"
	"op-ai-gateway-connect/internal/version"
	"os"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 1 && args[0] == "--version" {
		fmt.Println("gateway-connect " + version.Version)
		return 0
	}
	fmt.Fprintln(os.Stderr, "usage: gateway-connect --version")
	return 2
}
