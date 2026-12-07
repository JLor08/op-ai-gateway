# Storage servers — Phase 4 (install ledger, installed-binary opt-in, installed inventory, delete) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Every package an AI server's agent installs is recorded in a ledger in the agent's own state directory; with the agent-local opt-in `runtime_allow_installed_binaries` an installed binary may start without a manual allowlist entry, but only while every file of its package still matches its ledger hash; the portal shows each AI server's installed packages with their absolute paths, refuses copies that are already present or collide, and lets the server's manager delete an installed package — only what the ledger lists, never while it is running.

**Architecture:** The installer's `OnInstalled` hook (Phase 3) writes an `install.Ledger` (JSON, atomic replace, next to the runtime cache — never inside an install dir). `runtime.LocalPolicy` gains an `InstalledBinaries` verifier consulted only when the opt-in is on and only for a path the exact allowlist did not match; the verifier hashes the whole package with a `(path, size, mtime)` cache that is prewarmed off the manager's event loop. The installed packages ride the telemetry sample as a delta (`binaries` convention) and are persisted by the gateway in `server_installed_packages` (migration 129); the gateway compares package digests to answer "already present" / "collision" on copy creation. Deletion is a transfer-document entry on the target.

**Tech Stack:** Go (`gateway/backend`, `server-agent`), SQLite + Postgres + memory store, React/TypeScript/MUI, Playwright (local-only suite).

**Spec:** `docs/superpowers/specs/2026-12-07-storage-servers-design.md` (§4.4 option B, §5.5 step 2 "already present"/collision, §5.6 entirely, §5.10 AI-server deletion, §5.11 `runtime_installed_binaries`, §5.12 AI server detail, §6). Builds on Phases 1–3 (`docs/superpowers/plans/2026-12-07-storage-servers-phase{1,2,3}.md`): `install.Installer` with `Options.OnInstalled`, `install.Record`, `pkgfmt.PackageDigest`, `transfer.TargetSection`, `CreateCopyJobs`, `CopyTargets`, `StorageJobsSection` (scope `server`), `e2e:storage`. All four phases ship in one pull request; this phase ends with the consolidated architecture documentation for the whole feature.

Abbreviations: BE = `gateway/backend/internal`, FE = `gateway/frontend/src`, SA = `server-agent/internal`.

## Global Constraints

- One agent version for the branch (`0.28.0`); the new feature `runtime_installed_binaries` is `Since: "0.28.0"`.
- Migration **129** `server_installed_packages` (re-check the highest number on `origin/main` before finalizing; serial PRs collide). ADR **ADR-137** (re-check likewise).
- ADR-024 stays intact: whether an installed binary may run is decided only by the agent-local `runtime_allow_installed_binaries` (`OP_AGENT_RUNTIME_ALLOW_INSTALLED_BINARIES`, bool, **file or environment, no flag form**, default off). Nothing the gateway sends can turn it on or change the ledger. With the opt-in off, `Permit` behaves byte-identically to today — including refusing everything on an empty allowlist.
- The ledger lives at `Config.InstallLedgerPath()` = `filepath.Join(filepath.Dir(cfg.RuntimeCachePath), "server-agent-install-ledger.json")`, file mode 0600, written via the atomic temp+rename of `SA/runtime/config_client.go` `writeFileAtomic` (:96). `Validate` refuses a configuration where that path lies inside either install dir or either storage dir (a file dropped there could forge it). An unreadable or corrupt ledger is treated as **empty** (nothing permitted through it, nothing deletable through it) and logged once; it is never auto-repaired from the disk contents.
- A ledger entry permits a binary only when: the opt-in is on, `spec.Binary` is exactly a ledger file path marked executable, it lies under `Config.InstallBinariesDir`, and **every** file of its package (the binary and its shared libraries/DLLs) exists as a regular file whose SHA-256 equals the ledger's. Hashing is cached by `(path, size, mtime)`; a cache miss inside `Permit` hashes (correctness first), and `Prewarm` keeps the cache warm off the event loop. A refusal is `StateNotPermitted` with a message naming the setting `runtime_allow_installed_binaries` and the reason class, **never a path**.
- R2/R3 work-dir rules apply to an installed binary as to an allowlisted one: its parent directory is trusted by construction; `runtime_allow_binary_dirs` adds it to the allowed work-dir set.
- Deleting an installed package: whoever passes `authorizeServer(target)`; the agent removes only the files and (then empty) directories its ledger lists for that package, refuses while any runtime instance's binary is a file of the package (`install.package_in_use`), leaves foreign files and their directories untouched, and drops the ledger entry last.
- Copy creation (Phase 3 `CreateCopyJobs`/`CopyTargets`) adds: an installed package with the same kind, category, name (and version) and the same digest → `copy.already_present`; same coordinates, different digest → `copy.collision`. Both only for targets declaring `runtime_installed_binaries` (the installed inventory comes with it); for others the agent's own `install.target_exists` remains the guard.
- UI German with English i18n.
- Repo pitfalls: golangci-lint `fmt --diff` + `run` per Go module; `go generate` for `BE/tracing/routingstore_gen.go` and `BE/portal/api_tracing_gen.go` after interface changes; frontend `npm run format:check`, no ES2023 lib calls (`findLast` & co.), no `toBeInstanceOf(Blob)`; typed errors for capitalised German messages; Postgres store subtests need `OP_AI_GATEWAY_TEST_POSTGRES_DSN` (provision like CI for Task 4); run `go test ./internal/archtest/...` in both modules after new imports; the agent imports nothing from the gateway; Windows paths testable on Linux (`GOOS=windows go vet ./...`, case-insensitive path compare on Windows via the helpers `withinDir` already uses); the new agent key goes into the golden `server-agent/testdata/server-agent.config.jsonc`, gateway `buildAgentConfigJSON`, frontend `buildServerAgentConfig` and the README table so the three drift guards stay green.
- Commits in English with substantive bodies, no AI co-author trailer. `docs/implementation-status.md` updated after each task.

## Review Focus

1. **A shared library or DLL swapped next to an installed binary** (the binary itself untouched) refuses the next start. Pinned by Task 2 `TestPermitRefusesInstalledPackageWithSwappedLibrary`.
2. **With the opt-in off,** an installed binary with a perfect ledger entry is refused exactly as today, and an empty allowlist still refuses everything. Pinned by Task 2 `TestPermitIgnoresLedgerWhenOptInOff`.
3. **A corrupt or forged ledger** permits nothing: unparsable → empty; a ledger path inside an install dir is a config error; a binary under the install dir that is not in the ledger is refused. Pinned by Task 1 `TestLedgerCorruptAllowsNothing`, `TestLedgerPathInsideInstallDirRejected` and Task 2 `TestPermitNonLedgerBinaryUnderInstallDirRefused`.
4. **Deleting an installed package** refuses while an instance runs a binary from it, and otherwise removes exactly the ledger's files — a foreign file in the package directory and the directory holding it survive. Pinned by Task 3 `TestDeleteInstalledRefusesInUse` and `TestDeleteInstalledKeepsForeignFiles`.
5. **The gateway's digest comparison** answers "already present" for an identical package and "collision" for a different package at the same name/version, and creates no job for either. Pinned by Task 4 `TestCreateCopyJobsAlreadyPresentAndCollision`.

---

### Task 1: Agent — the install ledger

**Files:**
- Create: `SA/install/ledger.go`, `SA/install/ledger_test.go`
- Modify: `SA/config/config.go` (`InstallLedgerPath`, `Validate` rule), `SA/config/config_test.go`, `server-agent/main.go` (open the ledger, pass `ledger.Add` as `Options.OnInstalled`)

**Interfaces:**
- Consumes: Phase 3 `install.Record`, `RecordFile`.
- Produces:
  - `func (c Config) InstallLedgerPath() string`; `Validate` error `install ledger path ... lies inside <setting>` naming the setting (no path) when it is within `InstallBinariesDir`, `InstallModelsDir`, `StorageBinariesDir` or `StorageModelsDir`.
  - `type Ledger struct` — `func OpenLedger(path, binariesDir, modelsDir string, logf func(string, ...any)) *Ledger` (corrupt/unreadable → empty, logged once), `Add(r Record) error` (persist before returning; refuses a record whose `Path` is not under the matching install dir), `Remove(jobID string) error`, `Records() []Record` (copy, sorted by `InstalledAt`), `Lookup(binaryPath string) (Record, RecordFile, bool)` (exact path, case-insensitive on Windows), `Changed() <-chan struct{}` (latest-wins buffered(1), for the inventory delta).
  - `func (l *Ledger) VerifyInstalledBinary(path string) (installed bool, err error)` — `installed=false` when the path is no executable ledger file under the binaries dir; otherwise every file of the record is checked (regular file via `os.Lstat`, size, SHA-256 through the cache); `err` is one of `ErrInstalledFileMissing`, `ErrInstalledFileChanged` (typed, path-free messages).
  - `func (l *Ledger) Prewarm(ctx context.Context)` — hashes every record's files into the cache; run once after open, after every `Add`, and from a 10-minute ticker in `main.go`.
  - Hash cache keyed by `(path, size, mtime)`, bounded to the ledger's files.

- [ ] **Step 1:** Write `TestLedgerAddPersistsAndReloads` (file mode 0600 on Unix), `TestLedgerCorruptAllowsNothing` (garbage file → `Records()` empty, `VerifyInstalledBinary` → `installed=false`), `TestLedgerRefusesRecordOutsideInstallDir`, `TestVerifyInstalledBinaryDetectsMissingAndChanged`, `TestVerifyUsesCacheWithoutRehash` (counting hasher), `TestLedgerLookupCaseInsensitiveOnWindows` (table driven through the path helper, runs on Linux), `TestLedgerPathInsideInstallDirRejected` (config test).
- [ ] **Step 2:** Run `cd server-agent && go test ./internal/install/ ./internal/config/ -run 'Ledger|VerifyInstalled|VerifyUses'` — expect FAIL.
- [ ] **Step 3:** Implement; wire `OnInstalled` and the prewarm ticker in `main.go`.
- [ ] **Step 4:** Run Step 2, the full install package, `GOOS=windows go vet ./...` — expect PASS.
- [ ] **Step 5:** Commit `feat(agent): install ledger outside the install dirs`.

### Task 2: Agent — `runtime_allow_installed_binaries` and `Permit`

**Files:**
- Modify: `SA/config/config.go` (`Config` beside `RuntimeAllowBinaryDirs` :261, `fileConfig` beside :513, `Load` beside :652), `SA/config/config_test.go`, `server-agent/testdata/server-agent.config.jsonc`, `server-agent/README.md`, `gateway/backend/internal/gateway/agent_binaries.go` (`buildAgentConfigJSON` :401), `gateway/frontend/src/components/AgentTokenSection.tsx` (`buildServerAgentConfig` :77), `SA/runtime/policy_local.go` (`LocalPolicy` :365, `Permit` :457), `SA/runtime/policy_local_test.go`, `SA/agent/features.go`, `SA/agent/features_test.go`, `SA/sample/sample.go` (`InstallCaps.AllowInstalledBinaries`), `server-agent/main.go` (`localPolicy` :177)

**Interfaces:**
- Produces:
  - `Config.RuntimeAllowInstalledBinaries bool` (file `runtime_allow_installed_binaries` as `*bool`, env `OP_AGENT_RUNTIME_ALLOW_INSTALLED_BINARIES`, via `resolveBool`).
  - `type InstalledBinaryVerifier interface { VerifyInstalledBinary(path string) (installed bool, err error) }` in `SA/runtime` (implemented by `*install.Ledger`; `runtime` does not import `install`).
  - `LocalPolicy.InstalledBinaries InstalledBinaryVerifier` — set in `main.go` only when the opt-in is on **and** `InstallBinariesDir` is set; nil otherwise.
  - `Permit` order for a native spec: absolute path → exact allowlist match → else, when `InstalledBinaries != nil`, `VerifyInstalledBinary` (`installed && err == nil` permits; `installed && err != nil` → `runtime: installed binary failed verification (runtime_allow_installed_binaries): <file missing|file changed>`; `!installed` → the existing "not in the allowed-binaries list" message) → the empty-allowlist message only when the allowlist is empty and no verifier is set. R2 unchanged; R3's auto-added dirs include the verified installed binary's parent.
  - `FeatureRuntimeInstalledBinaries = "runtime_installed_binaries"` (`Since: "0.28.0"`, static like every feature); `InstallCaps.AllowInstalledBinaries bool `json:"allow_installed_binaries"`` (the effective opt-in, for the portal banner).
  - The manager's `Permit` call (`SA/runtime/manager.go` :3525) stays on the event loop; the prewarm keeps it cache-hot. Document the bound (a cold cache hashes the package once) in the policy's doc comment.

- [ ] **Step 1:** Write config tests (`TestLoadRuntimeAllowInstalledBinaries` file/env/default) and update the golden, README, `buildAgentConfigJSON`, `buildServerAgentConfig` (drift guards).
- [ ] **Step 2:** Write policy tests with a fake verifier and with a real `install.Ledger` (the ledger-backed cases live in `server-agent/installed_policy_test.go`, package `main`, which already imports both `internal/runtime` and `internal/install` — no new archtest edge, no import cycle): `TestPermitInstalledBinaryWithEmptyAllowlist`, `TestPermitIgnoresLedgerWhenOptInOff` (verifier nil → today's empty-allowlist error, byte-equal message), `TestPermitRefusesInstalledPackageWithSwappedLibrary` (replace `libggml.so` beside the binary → refused, message contains the setting name and no path), `TestPermitNonLedgerBinaryUnderInstallDirRefused`, `TestPermitUsesCacheWithoutRehash`, `TestPermitInstalledBinaryWorkDirRules` (empty work_dir ok; R3 adds its parent), `TestFeaturesDeclareRuntimeInstalledBinaries`, `TestSampleInstallCapsAllowInstalled`.
- [ ] **Step 3:** Run `cd server-agent && go test ./internal/config/ ./internal/runtime/ ./internal/install/ ./internal/agent/ ./internal/sample/` and `cd gateway/backend && go test ./internal/gateway/ -run AgentConfig` — expect FAIL.
- [ ] **Step 4:** Implement.
- [ ] **Step 5:** Run Step 3, `go test ./internal/archtest/...`, `GOOS=windows go vet ./...`, frontend `AgentTokenSection.test.tsx` — expect PASS.
- [ ] **Step 6:** Commit `feat(agent): run installed binaries under the local opt-in, verified per start`.

### Task 3: Agent — installed inventory, binary inventory, deleting installed packages

**Files:**
- Modify: `SA/sample/sample.go`, `SA/sample/sample_test.go`, `SA/transfer/document.go`, `SA/install/installer.go`, `SA/install/installer_test.go`, `SA/agent/binaries.go` (`newBinaryInventory` :816, `rescan` :829), `SA/agent/agent.go` (`collectOnce` :2799 beside `a.binaries.pending()` :3077; resend on reconnect beside `resendBinaries` :1461), `SA/runtime/manager.go` (`BinariesInUse`)

**Interfaces:**
- Produces:
  - `sample.InstalledPackage { JobID string `json:"job_id"`; PackageID string `json:"package_id"`; Kind string `json:"kind"`; Category string `json:"category,omitempty"`; Name string `json:"name"`; Version string `json:"version,omitempty"`; Digest string `json:"digest"`; Path string `json:"path"`; Files int `json:"files"`; Bytes int64 `json:"bytes"`; InstalledAt time.Time `json:"installed_at"` }` and `Sample.InstalledPackages *[]InstalledPackage `json:"installed_packages,omitempty"`` (nil = unchanged, `[]` = none; delta on `Ledger.Changed()`, resent after reconnect — the `binaries` contract).
  - Binary inventory: when the opt-in is on, the inventory's entry list is the allowlist ∪ the ledger's executable files under the binaries dir; an installed entry is version/protocol-probed **only when** `VerifyInstalledBinary` passes (a failed one is listed with `allowed: false` and not executed); rescans on `Ledger.Changed()`.
  - `func (m *Manager) BinariesInUse() []string` — binaries of instances not in a stopped/failed state, read through a posted command on the event loop (like `Status`).
  - `transfer.TargetSection.Deletes []InstalledDelete `json:"deletes"``; `type InstalledDelete struct { JobID string `json:"job_id"`; InstallJobID string `json:"install_job_id"` }`.
  - Installer delete: record unknown → done (idempotent); any record file in `BinariesInUse()` → failed `install.package_in_use`; otherwise remove each record file through the install dir's `os.Root` (only regular files whose path is the record's), then remove directories bottom-up only when empty, then `Ledger.Remove`; report done.

- [ ] **Step 1:** Write `TestSampleInstalledPackagesDelta`, `TestBinaryInventoryListsVerifiedInstalledBinaries` (opt-in on: verified entry probed and `allowed:true`; tampered entry listed `allowed:false`, probe never runs; opt-in off: not listed), `TestManagerBinariesInUse`, `TestDeleteInstalledRefusesInUse`, `TestDeleteInstalledKeepsForeignFiles`, `TestDeleteInstalledIdempotent`.
- [ ] **Step 2:** Run `cd server-agent && go test ./internal/sample/ ./internal/agent/ ./internal/runtime/ ./internal/install/ -run 'InstalledPackages|InstalledBinaries|BinariesInUse|DeleteInstalled'` — expect FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Run Step 2 and the four full packages — expect PASS.
- [ ] **Step 5:** Commit `feat(agent): installed-package inventory and ledger-only deletion`.

### Task 4: Gateway — installed packages (migration 129), digest checks, delete

**Files:**
- Create: `BE/store/sqlite_installed_packages.go`, `BE/portal/service_installed_packages.go`, `BE/portal/service_installed_packages_test.go`
- Modify: `BE/store/migrate.go` (migration 129), `BE/routing/store.go` (`InstalledPackageStore` embedded in `routing.Store`), `BE/routing/memory_store.go`, `BE/tracing/routingstore_gen.go` (regenerated), `BE/gateway/agent_ingest.go` (`agentTelemetryRequest`), `BE/portal/service_storage_copies.go` (`CopyTargets`, `CreateCopyJobs`), `BE/portal/service_storage_document.go` (target deletes), `BE/portal/service_storage_jobs.go` (job kind `delete_installed`, outcome), `BE/portal/api.go` + `api_tracing_gen.go`, `BE/gateway/portal_server_endpoints.go` (`handlePortalServerItem` — `installed-packages` branch), `BE/gateway/error_map.go`
- Test: `BE/store/conformance_test.go`, `BE/store/sqlite_migration_test.go`, `BE/gateway/agent_ingest_installed_test.go`, `BE/gateway/portal_installed_packages_endpoints_test.go`

**Interfaces:**
- Produces:
  - Migration 129 `server_installed_packages`: `(server_id text not null references ai_servers(id) on delete cascade, install_job_id text not null, package_id text not null default '', kind text not null, category text not null default '', name text not null, version text not null default '', digest text not null, path text not null, files integer not null, bytes bigint not null, installed_at timestamp not null, primary key (server_id, install_job_id))`, index `(server_id, kind, category, name, version)`.
  - `routing.InstalledPackage` (same fields), `type InstalledPackageStore interface { ReplaceInstalledPackages(ctx context.Context, serverID string, pkgs []InstalledPackage) error; InstalledPackages(ctx context.Context, serverID string) ([]InstalledPackage, error) }`.
  - Ingest: `agentTelemetryRequest.InstalledPackages *[]agentInstalledPackage` (≤ 4 096 entries, segments validated as in Phase 2, absolute `path`, 64-hex digest; invalid entries dropped) → `ReplaceInstalledPackages` only when non-nil.
  - `func catalogPackageDigest(files []routing.StoragePackageFile) string` — identical to `pkgfmt.PackageDigest` (Phase 3 Task 1's test vector is asserted here too).
  - `CopyTargets`/`CreateCopyJobs`: for targets declaring `runtime_installed_binaries`, match by coordinates → `copy.already_present` (digest equal) or `copy.collision`.
  - `InstalledPackageDTO` (fields above + `DeleteJob *StorageJobDTO` when one is active), `func (s *Service) InstalledPackages(ctx, principal auth.Token, serverID string) (InstalledPackagesDTO, error)` (`authorizeServer`; `InstalledPackagesDTO { Supported bool; AllowInstalledBinaries bool; Packages []InstalledPackageDTO }` — `Supported` = declares `runtime_installed_binaries`), `func (s *Service) DeleteInstalledPackage(ctx, principal auth.Token, serverID, installJobID string) (StorageJobDTO, error)` (`authorizeServer`; unsupported agent → `ErrInstalledPackagesUnsupported` 409; unknown → 404; creates a running `delete_installed` job (`source_server_id` empty, `target_server_id` = the server) delivered as a target delete; outcome from the target only).
  - Routes: `GET /api/portal/servers/{id}/installed-packages`, `DELETE /api/portal/servers/{id}/installed-packages/{installJobId}` (202 with the job).

- [ ] **Step 1:** Write conformance `TestConformanceInstalledPackagesReplaceAndCascade` (every driver), migration test, `TestIngestInstalledPackagesDelta` (nil keeps, `[]` clears, invalid entries dropped), `TestCatalogDigestMatchesAgentVector`, `TestCreateCopyJobsAlreadyPresentAndCollision`, `TestDeleteInstalledPackageGateAndUnsupported`, `TestDeleteInstalledOutcomeOnlyFromTarget`, endpoint `TestInstalledPackagesEndpoints` (200/202/404/409).
- [ ] **Step 2:** Run `cd gateway/backend && go test ./internal/store/ ./internal/portal/ ./internal/gateway/ -run 'InstalledPackages|CatalogDigest|AlreadyPresent|DeleteInstalled'` — expect FAIL.
- [ ] **Step 3:** Implement; regenerate tracing wrappers; register the codes.
- [ ] **Step 4:** Run Step 2 with `OP_AI_GATEWAY_TEST_POSTGRES_DSN` set, the full backend `go test ./...`, golangci-lint per module — expect PASS on SQLite, Postgres and memory.
- [ ] **Step 5:** Commit `feat(gateway): installed packages, already-present/collision checks, delete`.

### Task 5: Portal UI — installed packages on the AI server

**Files:**
- Create: `FE/components/InstalledPackagesSection.tsx`, `FE/components/InstalledPackagesSection.test.tsx`
- Modify: `FE/api/storage.ts` (`listInstalledPackages`, `deleteInstalledPackage`), `FE/api.ts`, `FE/components/ServerList.tsx` (AI-section row action `installedPackages` beside Phase 3's `copyJobs`), `FE/components/CopyPackageDialog.tsx` (labels for `copy.already_present`, `copy.collision`), `FE/i18n.ts`

**Interfaces:**
- Produces: `InstalledPackagesSection` props `{ serverId: string }` — table of packages (kind, category, name, version, size, installed at, absolute path with a copy-to-clipboard button for pasting into a runtime spec), delete with a confirmation naming the package and stating that only files the agent installed are removed, the running delete job's state, the `install.package_in_use` message inline; a banner when `allowInstalledBinaries` is false ("Installierte Binaries laufen erst, wenn `runtime_allow_installed_binaries` auf dem Agent aktiviert ist" / English); an "agent too old" note when `supported` is false; disk usage from the Phase 1 performance data.

- [ ] **Step 1:** Write tests: lists packages with absolute paths, copy button writes the path to the clipboard, delete confirms and calls the API, in-use error shown, banner shown only when the opt-in is off, unsupported note.
- [ ] **Step 2:** Run `cd gateway/frontend && npx vitest run src/components/InstalledPackagesSection.test.tsx src/components/CopyPackageDialog.test.tsx` — expect FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Run Step 2, `npm test`, `npm run build`, `npm run lint`, `npm run format:check` — expect PASS.
- [ ] **Step 5:** Commit `feat(portal-ui): installed packages on the AI server`.

### Task 6: Extend `e2e:storage` with the ledger, the opt-in and deletion

**Files:**
- Modify: `gateway/e2e/playwright.storage.config.ts` (AI agent with `runtime_allow_installed_binaries: true`; a tiny test binary package built by the suite's setup: a shell script / `.cmd` that answers `--version` and serves `/health`), `gateway/e2e/e2e-storage/storage.spec.ts`

**Interfaces:**
- Produces scenarios: after copying the binary package, the installed-packages view lists it with its absolute path; a runtime spec using that path (empty allowlist on the agent) reaches `running`; copying the same package again is refused as "bereits vorhanden"; deleting while running shows the in-use message; after stopping, delete removes the package directory; tampering a file of the package before a start yields `not_permitted` naming the setting.

- [ ] **Step 1:** Extend the spec.
- [ ] **Step 2:** Run `cd gateway/e2e && npm run e2e:storage` — expect PASS locally.
- [ ] **Step 3:** Commit `test(e2e): installed binaries run under the opt-in and are deleted via the ledger`.

### Task 7: Consolidated architecture documentation for the feature

**Files:**
- Modify: `docs/architecture/cross-cutting/storage-servers.md` (final pass over all four phases: one coherent chapter — roles and rights, visibility, catalog, transfer document, uploads, HF import, copy jobs, install ledger and opt-in, installed inventory and delete, disk telemetry, jobs and history, failure and restart behaviour; remove every "planned" marker), `docs/architecture/09-architecture-decisions.md` (**ADR-137** installed binaries may run only under the agent-local opt-in, bound to ledger hashes of the whole package and re-verified before every start; cross-link ADR-024, ADR-131…136), `docs/architecture/cross-cutting/agent-runtime-manager.md` (§ local policy: the installed-binary path in `Permit`, the event-loop hashing bound; §7 features `storage_role`, `storage_target`, `disk_telemetry`, `runtime_installed_binaries` with counts; binary inventory), `docs/architecture/cross-cutting/security-auth-rbac.md` (spec §6 threat table as the feature's security summary, the delete gate), `docs/architecture/reference/data-model.md` (`server_installed_packages`, migration 129 and the heading `## 4. Migration history (129 migrations)` **with every link to its anchor updated**), `docs/architecture/reference/api-surface.md` + `openapi.yaml` (installed-package routes, `installed_packages` sample field, target deletes), `docs/architecture/reference/config-env.md` + `docs/architecture/cross-cutting/configuration.md` (every new agent key of the branch: storage listen/port/HF/concurrency/mbps, `runtime_allow_installed_binaries`), `docs/architecture/11-risks-and-technical-debt.md` (residuals: storage-computed upload hash, compromised gateway with the opt-in, cold-cache hashing on the manager loop, NetBird reconcile delay on the first copy), `docs/architecture/12-glossary.md` (package, catalog, transfer document, copy grant, install ledger), `docs/architecture/06-runtime-view.md` (installed binary start), `docs/architecture/10-quality-requirements.md` (the local `e2e:storage` suite as a manual gate outside CI)

- [ ] **Step 1:** Write the docs; check every ADR and section number against `origin/main` once more.
- [ ] **Step 2:** Run `make lint-docs` — expect PASS (anchors, index, openapi).
- [ ] **Step 3:** Commit `docs: storage servers — install ledger, opt-in and consolidated chapter`.
