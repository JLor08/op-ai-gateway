// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { defineConfig } from "@playwright/test";

// e2e:storage -- the storage-server feature end to end: one memory-mode
// gateway, one REAL server-agent process with the storage role, and the portal
// UI (the production build served by `vite preview`). A Hugging Face stub
// started by the spec stands in for huggingface.co.
//
// Covered: a chunked upload of a generated .tar.gz binary and of a two-file
// model through the upload dialog, a Hugging Face import (one LFS and one
// non-LFS file, paginated tree, redirect, Range) through the import dialog,
// the jobs view, deleting a package, and a stored file truncated on disk that
// the next inventory reports as `missing`. A SECOND real agent process (same
// binary, `ai` role, install dirs, storage_max_concurrent_transfers 1) is the
// copy target: a .tar.gz binary and a model are copied to it through the copy
// dialog, a second copy queues behind a running one, cancelling a running copy
// leaves no staging entry, and a stored file replaced on the storage disk fails
// the next copy with copy.source_changed. Both servers use domain/LAN address
// 127.0.0.1, so the gateway's plaintext loopback LAN path applies.
//
// The install ledger and the agent-local opt-in: a Go test binary is uploaded,
// copied to the AI server and installed; the AI agent (runtime_allow_installed_
// binaries on, empty allowlist) runs it from a runtime spec, a repeat copy is
// refused as already present, deleting it while it runs keeps it, a file of the
// installed package changed on disk refuses the next start as not permitted,
// and after a stop the package is deleted through the ledger.
//
// LOCAL ONLY: no CI job runs this suite (it needs a built frontend, a Go
// toolchain for the agent and two free loopback ports). Ports 8091/4173 like
// every other suite; suites never run concurrently.

// The agent's storage listener (the gateway dials server.Domain:port) and the
// Hugging Face stub; distinct from e2e:runtime's 18081 and the rpc-cluster
// suite's 18281/18282.
export const STORAGE_LISTEN_PORT = 18381;
export const HF_STUB_PORT = 18382;
// The AI agent's runtime router (the server_agent application's port). The
// installed test binary itself listens on a port the agent picks (${PORT}).
export const AI_ROUTER_PORT = 18383;

export const STORAGE_AGENT_BIN = "/tmp/op-e2e-storage-agent";
// A tiny Go program (e2e-storage/fixtures/installedtool: answers --version,
// serves /health on -port) the spec builds here, packs into a .tar.gz binary
// package and sends through upload, catalog, copy and install. The agent runs
// it from its install directory under runtime_allow_installed_binaries.
export const INSTALLED_TOOL_BIN = "/tmp/op-e2e-storage-installedtool";

const GATEWAY_BIN = "/tmp/op-ai-gateway-storage-e2e";

export default defineConfig({
  testDir: "./e2e-storage",
  fullyParallel: false,
  workers: 1,
  reporter: "list",
  timeout: 300000,
  globalTimeout: 20 * 60 * 1000,
  use: {
    baseURL: "http://127.0.0.1:4173",
    trace: "on-first-retry",
  },
  webServer: [
    {
      command: `rm -f ${GATEWAY_BIN}; go build -o ${GATEWAY_BIN} ./cmd/gateway && ${GATEWAY_BIN}`,
      cwd: "../backend",
      url: "http://127.0.0.1:8091/healthz",
      reuseExistingServer: false,
      timeout: 120000,
      env: {
        OP_AI_GATEWAY_ADDR: "127.0.0.1:8091",
        OP_AI_GATEWAY_PUBLIC_URL: "http://127.0.0.1:4173/portal",
        GOCACHE:
          process.env.GOCACHE ?? "/private/tmp/op-ai-gateway-go-build-cache",
      },
    },
    {
      command: "npm run build && npm run preview",
      cwd: "../frontend",
      url: "http://127.0.0.1:4173/portal/",
      reuseExistingServer: false,
      timeout: 120000,
    },
  ],
});
