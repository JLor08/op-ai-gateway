# 10. Quality Requirements

Concrete quality scenarios that the architecture is expected to satisfy. These
refine the quality goals in [1.3](01-introduction-and-goals.md#13-quality-goals).

## 10.1 Quality tree (priorities)

1. Compatibility · 2. Operability (on-prem) · 3. Security & governance ·
4. Observability · 5. Agent portability · 6. Adaptability.

## 10.2 Scenarios

| # | Quality | Scenario | Expected response |
|---|---|---|---|
| Q1 | Compatibility | An unmodified OpenAI/Anthropic/Codex/Claude Code client sends a chat/messages/responses request (streaming, tool-calls, or images). | It works with the same request/response shape and stable error codes as the upstream API. |
| Q2 | Compatibility | A client streams and the upstream stalls. | The stream ends with an in-band idle-timeout frame; the client is not left hanging without bound. |
| Q3 | Operability | A single-node operator deploys with SQLite; a production operator deploys with PostgreSQL. | Same code paths; schema auto-migrates on startup; the conformance suite passes on both. |
| Q4 | Operability | The gateway is deployed air-gapped (no public internet). | It runs; only opt-in integrations (public ACME, SMTP, OTLP, NetBird control plane) are unavailable, and their absence is handled gracefully. |
| Q5 | Security | An attacker inspects the database / disk. | No plaintext passwords, token secrets, or decryptable secrets; captures are encrypted or were never on disk. |
| Q6 | Security | A browser request forges a cross-site state change. | Rejected without the `X-OP-CSRF` header; the session cookie alone is insufficient for state changes. |
| Q7 | Security | An external theme ships a malicious SVG logo. | It is served as `image/svg+xml` via `<img>` (no inline execution) with a hardening CSP; a colliding id cannot shadow a built-in theme. |
| Q8 | Observability | An operator needs to see load and cost. | Live per-server telemetry (SSE), per-request usage with cost and energy attribution, OTel traces, and a live log stream are available. |
| Q9 | Agent portability | The agent runs on Linux/Windows/macOS, unprivileged. | It collects the richest telemetry each platform allows without elevated rights and degrades gracefully where a source needs privileges. |
| Q10 | Availability | A transient dependency error occurs in a reconcile loop (cert/netbird/route). | The healthy resource is kept; only a definitive empty result tears it down. |
| Q11 | Adaptability | A new backend model server or a new brand theme is added. | Model server: a new provider adapter behind the provider interface. Theme: a data-only theme dropped into the themes directory, no rebuild. |
| Q12 | Security | A runtime spec names a log file the agent should not read: outside the instance's `${CONFIG_DIR}` and every `runtime_allowed_log_dirs` entry, or reached through `..`, a symlink, a junction, a hard link, a UNC or device path. | The agent refuses it (`file_not_permitted` on that file's stream) and never reads a byte; the refusal names the setting and a count, never a path; the start of the model is unaffected ([Agent-Managed Model Runtime §3.1.3](cross-cutting/agent-runtime-manager.md#313-runtime_allowed_log_dirs-which-files-the-agent-may-read), [ADR-121](09-architecture-decisions.md#adr-121--the-agent-may-read-files-the-gateway-names-under-these-rules)). |
| Q13 | Security | A file of a package a copy job installed is changed, removed or planted beside its binary (a swapped shared library or DLL), or the gateway asks an AI server whose operator never enabled `runtime_allow_installed_binaries` to start an installed binary. | The next start is refused (`not_permitted`, naming the setting and the reason class, never a path), on Unix also after an in-place rewrite that keeps the size and restores the mtime (the change time is part of the hash-cache key); without the local opt-in an installed binary starts only through a `runtime_allowed_binaries` entry, and an empty allowlist still starts nothing. Precondition: the install directories are writable only by the agent's account (a startup warning on Unix) ([Storage Servers §18](cross-cutting/storage-servers.md#18-installed-binaries-the-local-opt-in), [ADR-137](09-architecture-decisions.md#adr-137--installed-binaries-run-only-under-the-agent-local-opt-in-bound-to-the-ledger-hashes-of-the-whole-package-and-re-verified-before-every-start)). |

## 10.3 How quality is verified

- **Go unit + integration tests** across all backend packages; a **store
  conformance suite** run against SQLite (always) and PostgreSQL (when a DSN is
  set).
- **Frontend unit tests** (Vitest) and a **type-checked build**.
- **Playwright end-to-end suites** driving the real built portal against the real
  gateway (auth, invites, chat, capture, telemetry/agent, certificates, TOTP,
  SMTP, groups/projects/services/resource-groups, logs, and more). Only the
  `e2e:runtime` and `e2e:rpc-cluster` suites are **enforced in CI**; the other
  suites are local-only gates a pull request can pass without running — see
  [Development Tooling & Quality Gates](cross-cutting/development-and-quality.md)
  §6.
- **The storage-server feature's manual gate is the local `e2e:storage` suite**
  (`cd gateway/e2e && npm run e2e:storage`): one memory gateway, a storage agent
  and an AI agent as real server-agent processes, the portal UI and a Hugging Face
  stub, covering upload, import, copy, the install ledger, an installed binary
  started under the opt-in with an empty allowlist, the "already present" refusal,
  the in-use refusal of a delete, a tampered package refused at start and the
  deletion through the ledger. **No CI job runs it**, so a pull request touching the
  feature must run it locally; green CI says nothing about it.
- **Server-Agent** build + tests across target OSes (build-tagged, CGO-free).
- **Architecture tests** (dependency rules in both Go modules and the frontend)
  run inside the normal test suites — see
  [Architecture Tests](cross-cutting/architecture-tests.md).
- **Formatting, linting, CI, and a local SonarQube quality gate** — tooling,
  make targets, and gate semantics are documented in
  [Development Tooling & Quality Gates](cross-cutting/development-and-quality.md).
