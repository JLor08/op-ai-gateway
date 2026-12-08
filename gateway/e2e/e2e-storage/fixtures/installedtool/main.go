// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Command installedtool is the smallest stand-in for a model server that the
// e2e:storage suite installs through the storage-server copy flow and then
// runs under the agent's runtime_allow_installed_binaries opt-in. Stdlib only,
// so one `go build` yields a portable executable.
//
//	installedtool --version        prints one version line and exits 0
//	installedtool -port N          serves GET /health (200) on 127.0.0.1:N
//
// A SIGTERM or SIGINT shuts the listener down and exits promptly. Not for
// production.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	for _, a := range os.Args[1:] {
		if a == "--version" || a == "-version" {
			fmt.Println("version: 0.1.0 (e2e installedtool)")
			return
		}
	}
	port := flag.Int("port", 0, "TCP port to listen on (loopback only)")
	flag.Parse()
	if *port <= 0 {
		log.Fatal("installedtool: -port is required")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		log.Fatalf("installedtool: listen: %v", err)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		log.Fatalf("installedtool: serve: %v", err)
	}
}
