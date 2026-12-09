# Install Packages Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Binary packages that carry `op-package.json` (platform, optional `sh` install
script, entry points). They install natively on Linux and macOS agents and into WSL distros of
Windows agents. A scripted install is verified, run, sealed and snapshotted, and every start is
checked against the snapshot. The gateway keeps the snapshot digest as a display-only witness.

**Architecture:**
- `pkgfmt` reads and validates the descriptor while inspecting an archive, on the storage agent
  and again on the target.
- `install` gains:
  - a snapshot store and walker (`snapshot.go`);
  - a scripted phase between rename and commit;
  - a ledger v2 that writes v1 whenever no record uses the new fields;
  - a WSL target driven by the stateless `op-ai-server-agent install-helper` in the distro.
- The runtime manager verifies installed binaries **off** its event loop in a new pre-admission
  wait. `Permit` only does a warm, stat-only check.
- The gateway stores:
  - descriptor and platform per package;
  - the install target per copy job, plus script log and snapshot digest;
  - target, digest and verification per installed package.
- The portal shows these, and its copy dialog offers per-target rows.

**Tech Stack:** Go 1.26 (server-agent, gateway/backend), React + TypeScript + vitest
(gateway/frontend), SQLite and Postgres (one migration file), Markdown docs.

**Spec:** `docs/superpowers/specs/2026-12-09-install-packages-design.md`. Read it fully before
any task. Existing behaviour is described in `docs/architecture/cross-cutting/storage-servers.md`
("SS") and `agent-runtime-manager.md` ("ARM").

## Global Constraints

- Repo text (code comments, commits, docs) in English. No Claude co-author trailer in any commit.
- Never commit to `main`. All work stays on `feat/install-packages`.
- New agent feature names: `install_scripts` and `install_wsl_targets`, both `Since: "0.29.0"`
  (new const `sinceInstallPackages = "0.29.0"` in `features.go`). `agent.Version` becomes
  `"0.29.0"`.
- Gateway migrations: 130 (descriptor), 131 (copy target, script log, snapshot digest on jobs),
  132 (installed-package witness). One Go file, `store/migrate.go`, serves both dialects. The
  memory store must match. Run the postgres leg with
  `OP_AI_GATEWAY_TEST_POSTGRES_DSN=postgres://postgres:postgres@localhost:55432/op_test?sslmode=disable`
  (container `op-test-pg`).
- The new ADR is **ADR-139**. Check the highest ADR number again before writing it.
- Descriptor file name `op-package.json` at the archive root, at most 64 KiB, JSON with unknown
  fields refused.
- Platforms, exactly: `linux-x86_64`, `linux-aarch64`, `darwin-arm64`, `windows-x86_64`. Agent
  mapping: linux/amd64, linux/arm64, darwin/arm64, windows/amd64. Any other host is `""`
  (unknown).
- Script runs as `sh <install_script>` with cwd = final path. It never runs as uid 0: natively
  the agent refuses scripts while `os.Geteuid()==0`, and in WSL the existing
  `WSLUserRefused`/`id -u` rule applies.
- Script env, exactly these names:
  - `PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin`;
  - `HOME` (the running user's), `LANG=C.UTF-8`, `TMPDIR` (inherited or `/tmp`);
  - `OP_INSTALL_DIR`, `OP_PACKAGE_NAME`, `OP_PACKAGE_VERSION`, `OP_PLATFORM`;
  - `OP_MIRROR_PIP_INDEX_URL=""`, `OP_MIRROR_CA_FILE=""` (reserved, always empty in this
    project).
- New agent settings, file or env only, no flag form:

  | Setting | Env | Default |
  |---|---|---|
  | `install_allow_scripts` | `OP_AGENT_INSTALL_ALLOW_SCRIPTS` | `false` |
  | `install_script_timeout` | `OP_AGENT_INSTALL_SCRIPT_TIMEOUT` | `2h`, range 1m..24h |
  | `install_wsl_roots` | `OP_AGENT_INSTALL_WSL_ROOTS` | list of `wsl://<distro>/<abs>`, at most one per distro |
  | `install_wsl_helpers` | `OP_AGENT_INSTALL_WSL_HELPERS` | list of `wsl://<distro>/<abs>`, one per root's distro |

  Every new `fileConfig` tag must also appear in:
  - `server-agent/testdata/server-agent.config.jsonc`;
  - `gateway/backend/internal/gateway/agent_binaries.go` `buildAgentConfigJSON`;
  - `gateway/frontend/src/components/AgentTokenSection.tsx` `buildServerAgentConfig`;
  - `server-agent/README.md`;
  - `docs/architecture/reference/config-env.md`.

  This is enforced by `TestGeneratedAgentConfigCoversEverySettingTheAgentCanRead`.
- New transfer phase: `scripting` (after `installing`, before `done`).
- Snapshot limit: `MaxSnapshotEntries = 200000`.
- Script log tail: at most 16 KiB of UTF-8 (invalid bytes replaced), last bytes kept.
- WSL freshness: a successful off-loop WSL verification counts as warm for 30 s
  (`wslVerifyFreshness`).
- Helper protocol version: `installhelper.Protocol = 1`. An exact match is required.
- Report messages stay fixed English per code; a path never travels in `ErrorMessage`. The
  script log is the one free-text field, shown only to users who can manage the server.
- Verification before every PR:
  - Go, per module: `golangci-lint fmt --diff` and `golangci-lint run`, `go test ./...`,
    `GOOS=windows go vet ./...`, and archtest `TestAllowlistFrozen`;
  - linux-tagged agent tests in the local `golang:1.26` container (GOPROXY=off, module cache
    mounted; check `docker info` first and never start Docker Desktop yourself);
  - frontend: `npm run format:check`, `npm run lint`, `npm test`, `npm run build`;
  - `scripts/check-docs.sh`.

## Rulings against the spec (made while planning; record in the ledger)

1. **Seal before snapshot.** The order is script → seal → snapshot → commit. Sealing changes
   ctime, so a snapshot taken before it would miss the hash cache at the first start. The spec's
   §5.3 lists the steps in a different order; the code follows this one.
2. **Snapshots live beside the ledger, not in it.** Each is stored at
   `<ledger dir>/server-agent-install-snapshots/<job_id>.json`. The ledger record holds
   `SnapshotDigest`; a snapshot file whose recomputed digest differs makes the record dormant.
   This keeps the ledger small, since each mutate rewrites it whole.
3. **The ledger writes `version: 1`** while no record uses a new field, and `version: 2`
   otherwise. A downgraded agent without the feature keeps its records.
4. **WSL copies stage on the native side.** A WSL target of a kind requires the native install
   directory of that kind (staging, pull and reservation reuse today's code), then streams into
   the distro. `install_wsl_roots` without any native install dir is a startup error.
5. **The target reads its own descriptor.** It reads `op-package.json` from the archive it
   extracts (covered by the entry hashes). The gateway's copy is for display and platform
   matching only.
6. **A crash mid-script is a failure, not a retry.** Reconcile removes the tree and the job
   reports `install.script_interrupted`.
7. **A running copy no longer needs its source once it is past its pull.** Its entry is kept in
   the document (phase `installing` or `scripting`) even when the network path cannot be
   derived, and it is exempt from the derivation grace. The target ignores source changes,
   including an invalid source, for a job past its pull.
8. **WSL run-script cancel.** Killing `wsl.exe` does not signal the Linux process (ARM §3.8).
   The helper therefore treats EOF on its stdin as cancel, enforces the timeout itself, and kills
   the script's process group.

## Review Focus

1. The agent restarts while a script runs. Expected: at the next start the tree at the final
   path is removed, the record dropped, and the still-listed job reports
   `install.script_interrupted`. It never reports `install.target_exists`, and nothing is left
   behind. → tests in Task 4 and Task 5.
2. The script leaves symlinks, including absolute ones outside the tree
   (`bin/python -> /usr/bin/python3`). Expected: recorded with their target, and verification
   passes. A link retargeted later fails with class `link changed`. → Task 3.
3. A venv with tens of thousands of files, or one past 200 000 entries. Expected: the first
   install and a warm start work; past the limit the job fails `install.snapshot_too_large` and
   the tree is removed. → Task 3 and Task 5.
4. A started Python engine writes `__pycache__` into its sealed tree. Expected: the write fails
   (EACCES) and the engine carries on. The next start still verifies. Root bypasses chmod, so the
   test skips under euid 0. → Task 3.
5. The user cancels a copy mid-script, natively or in WSL. Expected: the script's process group
   is killed, the tree removed, the job `cancelled`, and no pending record left. → Task 5 and
   Task 10.

---

## Phase 1 — Descriptor and platform

### Task 1: `pkgfmt` descriptor

**Files:**
- Create: `server-agent/internal/pkgfmt/descriptor.go`, `descriptor_test.go`
- Modify: `server-agent/internal/pkgfmt/archive.go` (`Listing`, `addFileEntry`, `result`),
  `names.go` (platform constants)

**Interfaces:**
- Produces:
  ```go
  const DescriptorName = "op-package.json"
  const maxDescriptorBytes = 64 << 10
  const (PlatformLinuxX8664 = "linux-x86_64"; PlatformLinuxAarch64 = "linux-aarch64";
         PlatformDarwinArm64 = "darwin-arm64"; PlatformWindowsX8664 = "windows-x86_64")
  const CodeDescriptorInvalid = "archive.descriptor_invalid"
  type Descriptor struct {
      Platform      string   `json:"platform"`
      InstallScript string   `json:"install_script,omitempty"`
      Entrypoints   []string `json:"entrypoints,omitempty"`
      Network       bool     `json:"network,omitempty"`
  }
  func ParseDescriptor(b []byte) (Descriptor, error)                  // shape rules only
  func (d Descriptor) CheckAgainst(entries []Entry) error             // archive-relative rules
  func HostPlatform(goos, goarch string) string                       // "" when unknown
  // Listing gains: Descriptor *Descriptor `json:"descriptor,omitempty"`
  ```

**Steps:**
- [ ] **Step 1: Write the failing tests** in `descriptor_test.go`:
  - `TestParseDescriptorValid`: `{"platform":"linux-x86_64","install_script":"install.sh","entrypoints":["venv/bin/vllm"],"network":true}` parses to the same struct.
  - `TestParseDescriptorRefuses`: each refuses with an `*ArchiveError` whose `Code ==
    CodeDescriptorInvalid`:
    - an unknown field;
    - a missing platform;
    - platform `linux-riscv`;
    - `install_script` with platform `windows-x86_64`;
    - a script with zero entry points;
    - 17 entry points;
    - an entry point `../x`, `/abs`, `a\b` or `a//b`;
    - trailing data after the object;
    - 64 KiB + 1 bytes.
  - `TestDescriptorCheckAgainst`:
    - `install_script` must be a regular non-dir file entry, else `CodeDescriptorInvalid`;
    - without a script, every entry point must be an executable file entry;
    - with a script, entry points are not checked against the archive.
  - `TestHostPlatform`: `(linux,amd64)→linux-x86_64`, `(linux,arm64)→linux-aarch64`,
    `(darwin,arm64)→darwin-arm64`, `(windows,amd64)→windows-x86_64`, `(darwin,amd64)→""`.
  - `TestInspectCapturesDescriptor`:
    - a tar.gz and a zip with `op-package.json` at the root yield
      `Listing.Descriptor != nil` with the parsed values;
    - one nested at `sub/op-package.json` leaves it nil;
    - an invalid one fails `Inspect` with `CodeDescriptorInvalid`;
    - `Extract` with the same listing still passes.
- [ ] **Step 2: Run them**: `cd server-agent && go test ./internal/pkgfmt/ -run 'Descriptor|HostPlatform|CapturesDescriptor'`. Expected: FAIL, undefined symbols.
- [ ] **Step 3: Implement.**
  - Paths in the descriptor use the archive name rules (`cleanName`), plus: relative, no `..`,
    no empty segment, no backslash.
  - Capture in `addFileEntry`: when `p == DescriptorName`, add a bounded buffer
    (`maxDescriptorBytes+1`) to the existing `io.MultiWriter`.
  - After the walk, `result` parses the buffer, runs `CheckAgainst` with the full entry list and
    sets `Listing.Descriptor`.
- [ ] **Step 4: Run** the step 2 command plus `go test ./internal/pkgfmt/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(pkgfmt): read and validate op-package.json descriptors`.

### Task 2: Storage reports the descriptor; gateway stores and shows it (migration 130)

**Files:**
- Modify (agent): `internal/storage/upload.go` (`inspectStaged`, `finalizeListing`),
  `internal/storage/install.go` (`installIntent`, `finalizePackage`, `matchingManifest`),
  `internal/storage/catalog.go` (`catalogEntry`), `internal/transfer/document.go`
  (`JobResult.Descriptor`)
- Modify (gateway):
  - `portal/service_storage_document.go` (`AgentTransferJobResult.Descriptor`);
  - `portal/service_storage_uploads.go` (`settleIngestPackageLocked`);
  - `routing/storage_catalog.go` (`StoragePackage.DescriptorJSON`, `.Platform`;
    `SetStoragePackageReady` gains `descriptorJSON, platform string`);
  - `store/migrate.go` (migration 130);
  - `store/sqlite_storage_catalog.go`, `routing/memory_storage_catalog.go`;
  - `portal/service_storage_catalog.go` (`StoragePackageDTO`);
  - regenerate `internal/tracing/routingstore_gen.go` and `internal/portal/api_tracing_gen.go`.
- Modify (frontend): `src/api/storage.ts` (`StoragePackage`),
  `src/components/StorageCatalogSection.tsx`, `src/i18n.ts`
- Test: `internal/storage/*_test.go`, `store/storage_catalog_conformance_test.go`,
  `portal/service_storage_uploads_test.go`, `StorageCatalogSection.test.tsx`

**Interfaces:**
- Consumes: `pkgfmt.Descriptor`, `Listing.Descriptor` (Task 1).
- Produces:
  - `transfer.JobResult.Descriptor *pkgfmt.Descriptor \`json:"descriptor,omitempty"\``;
  - gateway `AgentTransferJobResult.Descriptor json.RawMessage \`json:"descriptor,omitempty"\``;
  - `StoragePackageDTO` adds `Platform string \`json:"platform"\`` (empty = legacy),
    `InstallScript bool \`json:"install_script"\``, `Entrypoints []string
    \`json:"entrypoints"\``, `Network bool \`json:"network"\``;
  - migration 130 `storage_package_descriptor`: `storage_packages.descriptor_json text not null
    default ''`, `storage_packages.platform text not null default ''`.

**Steps:**
- [ ] **Step 1: Failing tests:**
  - agent: an upload of an archive with a descriptor reports `Result.Descriptor` equal to the
    parsed one, and a re-report through `matchingManifest` carries it again;
  - gateway conformance (sqlite, postgres, memory): `SetStoragePackageReady(...,
    descriptorJSON, "linux-x86_64")` round-trips both fields;
  - portal: settling a done ingest with a descriptor stores it, and the DTO shows `platform`,
    `install_script: true`, `entrypoints`;
  - a malformed descriptor in the result (unknown field, invalid platform) is dropped to legacy
    (empty platform) with a Warn, and never fails the ingest;
  - frontend: a package with `install_script: true` shows the platform and a "Script" badge, and
    a legacy package shows "Platform unknown".
- [ ] **Step 2: Run** `go test ./internal/storage/` (agent), `go test ./internal/store/ ./internal/portal/ -run 'StorageCatalog|Ingest'` (gateway, with the postgres DSN), `npx vitest run StorageCatalogSection`. Expected: FAIL.
- [ ] **Step 3: Implement.**
  - The gateway re-validates the received descriptor by decoding into a local mirror struct with
    the same rules as `pkgfmt.ParseDescriptor`. The gateway module cannot import the agent
    module: copy the rules and pin them with the same test vectors.
  - Store the re-marshalled JSON.
  - Add i18n keys `storagePlatformUnknown`, `storageScriptBadge`.
- [ ] **Step 4: Run** the step 2 commands plus `go generate ./internal/tracing/... ./internal/portal/...` (check that the diff is only the new method shapes). Expected: PASS.
- [ ] **Step 5: Commit** `feat(storage): carry package descriptors from ingest to the catalog`.

## Phase 2 — Native scripted installs

### Task 3: Snapshot walker, seal and verify (`install/snapshot.go`)

**Files:**
- Create: `server-agent/internal/install/snapshot.go`, `snapshot_test.go`,
  `snapshot_unix_test.go` (`//go:build !windows`)

**Interfaces:**
- Produces:
  ```go
  const MaxSnapshotEntries = 200000
  const (EntryFile = "file"; EntryDir = "dir"; EntrySymlink = "symlink")
  type SnapshotEntry struct {
      Path   string `json:"path"`   // slash-separated, relative to the package root
      Type   string `json:"type"`
      Mode   uint32 `json:"mode"`   // permission bits after sealing
      Size   int64  `json:"size,omitempty"`
      SHA256 string `json:"sha256,omitempty"`
      Link   string `json:"link,omitempty"`
  }
  var ErrSnapshotTooLarge = errors.New("install: snapshot exceeds MaxSnapshotEntries")
  var ErrInstalledLinkChanged = &verifyError{"link changed"} // joins the existing classes
  func Seal(root string) error                     // post-order: files then dirs, clears 0222; links untouched
  func Unseal(root string) error                   // pre-order: dirs regain owner w (0200)
  func TakeSnapshot(root string) ([]SnapshotEntry, error) // sorted by Path; no link following
  func SnapshotDigest(entries []SnapshotEntry) string
  func VerifySnapshot(root string, entries []SnapshotEntry, cache *hashCache) error
  ```
  - `SnapshotDigest` is SHA-256 over the entries sorted by `Path`, one line each:
    `type\x00path\x00%o(mode)\x00size\x00(sha256|link)\n`, lowercase hex.
  - `hashCache` is the existing ledger cache type, extracted if needed so `checkFile` and
    `VerifySnapshot` share `sameCachedFile`.

**Steps:**
- [ ] **Step 1: Failing tests:**
  - `TestSnapshotRoundTrip`: build a tree with files, nested dirs, an absolute symlink
    `bin/python -> /usr/bin/python3` and a relative one `lib64 -> lib`. Then
    `Seal`, `TakeSnapshot`, and `VerifySnapshot` succeeds;
  - the digest is stable over two calls and changes when one byte changes.
  - `TestVerifySnapshotClasses`. Each case reports its class via `installedReason`:
    - a changed byte (after `Unseal` plus write) → `file changed`;
    - a removed file → `file missing`;
    - an added file → `unexpected file`;
    - a retargeted symlink → `link changed`;
    - a FIFO → `unexpected file`;
    - a mode change → `file changed`.
  - `TestTakeSnapshotLimit`: with the limit lowered through a package var for the test,
    `MaxSnapshotEntries+1` entries return `ErrSnapshotTooLarge`.
  - `TestSealBlocksWrites` (unix, skip when `os.Geteuid()==0`): after `Seal`, creating
    `pkg/__pycache__/x.pyc` and writing an existing file both fail with `EACCES`, and `Unseal`
    allows removal.
  - `TestVerifySnapshotUsesCache`: a second verify of an unchanged tree hashes nothing (count via
    a test hook on the hash function).
- [ ] **Step 2: Run** `go test ./internal/install/ -run 'Snapshot|Seal'`. Expected: FAIL.
- [ ] **Step 3: Implement** with `filepath.WalkDir` (never follows links) and `os.Lstat`/
  `os.Readlink`. A special file refuses with `ErrInstalledUnexpectedFile`. Paths are stored with
  `filepath.ToSlash`.
- [ ] **Step 4: Run** the step 2 command and the linux container run of the same package (ctime
  path). Expected: PASS.
- [ ] **Step 5: Commit** `feat(install): snapshot, seal and verify installed trees`.

### Task 4: Ledger v2: descriptor, snapshot records, scripting phase, reconcile

**Files:**
- Modify: `server-agent/internal/install/ledger.go`, `installer.go` (`Record`), `inventory.go`,
  `server-agent/main.go` (OpenLedger call)
- Create: `server-agent/internal/install/snapshot_store.go`
- Test: `ledger_test.go`, `snapshot_store_test.go`

**Interfaces:**
- Consumes: Task 3 (`SnapshotEntry`, `SnapshotDigest`, `VerifySnapshot`), Task 1 (`Descriptor`).
- Produces:
  ```go
  // Record gains (all omitempty in JSON; JSON names = Go names as today):
  //   Target string             // "" native, "wsl:<distro>"
  //   Descriptor *pkgfmt.Descriptor
  //   Phase string              // pending only: "" or PhaseScripting
  //   SnapshotDigest string     // set on committed scripted records
  const PhaseScripting = "scripting"
  type LedgerDirs struct{ Binaries, Models string; WSLRoots map[string]string } // distro -> Linux root
  func OpenLedger(path string, dirs LedgerDirs, logf func(string, ...any)) *Ledger
  func (l *Ledger) SetSnapshot(jobID string, entries []SnapshotEntry) error // pending record only; writes the snapshot file, sets SnapshotDigest
  func (l *Ledger) Snapshot(jobID string) ([]SnapshotEntry, bool)
  func (l *Ledger) Entrypoints() []string // replaces ExecutablePaths for the inventory
  ```
  - `ExecutablePaths` stays as a deprecated alias of `Entrypoints`.
  - `Entrypoints` rule: a record with a `Descriptor` with entry points lists exactly
    `Path/<entrypoint>`. A record without a descriptor lists every executable file, as today.
  - Native records only; WSL records are listed by Task 11.

**Steps:**
- [ ] **Step 1: Failing tests:**
  - `TestLedgerWritesV1WithoutNewFields`: a plain binary record persists with `"version":1`,
    and a record with `Descriptor` persists `"version":2`.
  - `TestLedgerLoadsV2` (v2 loads); `TestLedgerV3MovesAside`.
  - `TestLedgerSnapshotRecordVerifies`:
    - Begin with `Phase: PhaseScripting`, `SetSnapshot`, Commit;
    - `VerifyInstalledBinary(<path>/venv/bin/vllm)` returns `(true, nil)` for an entry point;
    - a non-entry-point executable in the same tree returns `(false, nil)`.
  - `TestLedgerSnapshotFileTamper`: rewriting the snapshot file on disk makes the record dormant
    at the next open (it permits nothing and is listed nowhere).
  - `TestReconcileRemovesScriptingTree`:
    - a pending record with `Phase: PhaseScripting` and its tree on disk;
    - after `OpenLedger`, the tree is gone (an `Unseal` first, then `RemoveAll`), the record
      dropped, and `ReconciledAtOpen` reports the job as `interrupted`;
    - a pending record without the phase reconciles as today.
  - `TestEntrypointsIndex`: the descriptor-limited and legacy cases above.
- [ ] **Step 2: Run** `go test ./internal/install/ -run 'Ledger|Reconcile|Entrypoints'`. Expected: FAIL.
- [ ] **Step 3: Implement.**
  - `validate` keeps the native rule for `Target==""`. A WSL target requires a Linux-abs-clean
    `Path` strictly inside `WSLRoots[distro]` + `/binaries` or `/models`, with the
    `binaries/<name>/<version>` or `models/<category>/<name>` shape.
  - `SetSnapshot` does its file I/O outside the ledger lock (it stays a leaf). Snapshot files are
    written 0600 with an atomic replace, like the ledger.
  - `ReconciledAtOpen` returns `map[jobID]ReconcileOutcome` with values `committed`, `dropped`
    or `interrupted`.
  - WSL pending records are not reconciled at open: they wait for Task 10's helper call.
- [ ] **Step 4: Run** the step 2 command plus `go test ./internal/install/ ./internal/agent/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(install): ledger v2 with descriptors, snapshots and the scripting phase`.

### Task 5: Scripted install flow (native) and agent settings

**Files:**
- Create: `server-agent/internal/install/script.go`, `script_unix.go`, `script_windows.go`
  (stub that refuses), `script_test.go`
- Modify:
  - `server-agent/internal/install/{finalize.go,lifecycle.go,installer.go,fetch.go}`;
  - `server-agent/internal/transfer/document.go` (`PhaseScripting`, `JobReport.ScriptLog`,
    `JobResult.SnapshotDigest`);
  - `server-agent/internal/config/config.go` (+ golden config, README, gateway
    `buildAgentConfigJSON`, frontend `buildServerAgentConfig`, `config-env.md`);
  - `server-agent/internal/sample/sample.go` (`InstallCaps.Platform`, `.AllowScripts`);
  - `server-agent/internal/agent/{features.go,agent.go}` (feature `install_scripts`, Version
    0.29.0);
  - `server-agent/main.go`.

**Interfaces:**
- Consumes: Tasks 1, 3 and 4.
- Produces:
  - `transfer.PhaseScripting = "scripting"`;
  - `JobReport.ScriptLog string \`json:"script_log,omitempty"\``;
  - `JobResult.SnapshotDigest string \`json:"snapshot_digest,omitempty"\``;
  - `install.Options` adds `AllowScripts bool`, `ScriptTimeout time.Duration`,
    `Platform string`, `IsRoot func() bool`;
  - codes: `install.scripts_not_allowed`, `install.platform_mismatch`,
    `install.script_failed`, `install.script_timeout`, `install.script_interrupted`,
    `install.entrypoint_missing`, `install.snapshot_too_large`,
    `install.script_root_refused`, each with a fixed English `codeMessages` entry;
  - `sample.InstallCaps` adds `Platform string \`json:"platform,omitempty"\``,
    `AllowScripts bool \`json:"allow_scripts,omitempty"\``;
  - script runner:
    ```go
    type scriptRun struct{ Dir, Script string; Env []string; Timeout time.Duration; Log *tailBuffer }
    func runScript(ctx context.Context, r scriptRun) error // process group killed on ctx done or timeout
    type tailBuffer struct{ /* keeps last 16 KiB */ }
    func (t *tailBuffer) String() string                   // UTF-8 sanitized
    ```

**Steps:**
- [ ] **Step 1: Failing tests** (unix):
  - `TestScriptedInstallHappyPath`: a package whose script creates `venv/bin/vllm` (0755), a
    symlink and `log.txt`. Expected:
    - phases go `installing → scripting → done`;
    - the result carries `SnapshotDigest` and the archive `Files` unchanged (so
      `copyResultMismatch` still holds);
    - the tree is sealed;
    - the ledger record is committed with the digest;
    - the env seen by the script (dumped to a file) is exactly the Global Constraints set.
  - `TestScriptedInstallRefusals`:
    - scripts off → `install.scripts_not_allowed`, nothing moved;
    - platform mismatch → `install.platform_mismatch`;
    - `IsRoot()==true` → `install.script_root_refused`;
    - all three are refused before `Begin` (no pending record).
  - `TestScriptFailures`. In each case the tree is removed, there is no record, and `ScriptLog`
    holds the tail:
    - exit 3 → `install.script_failed`;
    - `sleep` past a 100 ms timeout → `install.script_timeout`;
    - entry point not created → `install.entrypoint_missing`;
    - more than the (lowered) snapshot limit → `install.snapshot_too_large`.
  - `TestScriptCancel`: the job leaves the document mid-script. The script and its child `sleep`
    are killed (checked by pid), the tree is removed, the job is `cancelled`, and no pending
    record is left.
  - `TestScriptInterruptedReport`: `ReconciledAtOpen` reports `interrupted` for a listed job,
    which then reports `install.script_interrupted`, not `install.target_exists`.
  - `TestRunningJobIgnoresSourcePastPull`: a document that changes the source to port 0 for a
    job in `scripting` does not fail or restart it.
  - `TestTailBuffer`: 40 KiB in, the last 16 KiB out, and invalid UTF-8 replaced.
  - config: `TestInstallScriptSettings` (defaults, env override, timeout range errors), plus the
    golden and generator tests updated.
- [ ] **Step 2: Run** `go test ./internal/install/ ./internal/config/ ./internal/transfer/ ./internal/agent/ -run 'Script|InstallScript|TailBuffer|Feature|GeneratedAgentConfig'`. Expected: FAIL.
- [ ] **Step 3: Implement.**
  - `finalize.go install` for a scripted package:
    1. `Begin` with `Phase: PhaseScripting` and `Descriptor`;
    2. rename;
    3. `setPhase(scripting)`;
    4. `runScript`;
    5. `Seal`;
    6. `TakeSnapshot`, then check every entry point exists as a regular file with an exec bit;
    7. `SetSnapshot`;
    8. `Commit`.
  - Any error in steps 4 to 8: `Unseal` + `RemoveAll(final)` + `Abort`.
  - Script-less packages keep today's path, except that the record carries `Descriptor`.
  - Report `ScriptLog` with every report while scripting and on the terminal report.
  - `script_unix.go` sets `Setpgid` and kills `-pgid` with SIGKILL after SIGTERM plus 5 s.
  - main: `AllowScripts: cfg.InstallAllowScripts && os.Geteuid()!=0` (unix). Caps report the
    effective value and `pkgfmt.HostPlatform(runtime.GOOS, runtime.GOARCH)`.
- [ ] **Step 4: Run** the step 2 command, the linux container run of `./internal/install/`, and `GOOS=windows go vet ./...`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(install): run install scripts at the final path, seal and snapshot`.

### Task 6: Off-loop verification and entry-point permit (native)

**Files:**
- Modify:
  - `server-agent/internal/runtime/policy_local.go` (`InstalledBinaryVerifier`,
    `permitInstalled`);
  - `server-agent/internal/runtime/manager.go` (`specState.waitingOnVerify`, `cmdInstalledVerified`,
    `admitAndStartWith`, `handle`);
  - `server-agent/internal/runtime/proc_control.go` (`requestInstalledVerify`,
    `handleInstalledVerified`);
  - `server-agent/internal/install/ledger.go` (`CheckInstalledBinaryWarm`, `Prewarm` covering
    snapshot records);
  - `server-agent/internal/agent/binaries.go` (`InstalledBinarySource` uses `Entrypoints`).
- Test: `policy_local_test.go`, `manager_installed_verify_test.go`, `ledger_test.go`,
  `binaries_test.go`

**Interfaces:**
- Consumes: Task 4 (`Entrypoints`, snapshot records).
- Produces:
  ```go
  var ErrVerificationCold = errors.New("runtime: installed binary needs verification")
  type InstalledBinaryVerifier interface {
      VerifyInstalledBinary(path string) (installed bool, err error)      // may hash; never on the loop
      CheckInstalledBinaryWarm(path string) (installed bool, err error)   // stats only; ErrVerificationCold on any cache miss
  }
  type cmdInstalledVerified struct{ key string; err error } // key = native path
  ```
  - `Permit` calls only `CheckInstalledBinaryWarm`.
  - On `ErrVerificationCold`, `admitAndStartWith` sets `st.waitingOnVerify=true` and
    `decidedTurn=0`, calls `o.requestInstalledVerify(key)` (one in flight per key, like
    `requestWSLUID`), and returns.
  - `handleInstalledVerified`:
    - on success: `o.wakeAdmission(st.waitingOnVerify && key matches)`;
    - on error: `setNotPermitted` with the installed reason class.
  - The deleting mark is still honoured, because `CheckInstalledBinaryWarm` → `Lookup` refuses a
    marked record in the same loop step as the start.

**Steps:**
- [ ] **Step 1: Failing tests:**
  - `TestPermitNeverHashesOnLoop`: with a verifier stub whose `VerifyInstalledBinary` panics if
    called from the loop goroutine (record the goroutine via a test hook), a cold start ends in
    `running`, and the stub's off-loop call count is 1.
  - `TestColdVerifyFailureNotPermitted`: an off-loop `file changed` → state `not_permitted` with
    reason `runtime: installed binary failed verification (runtime_allow_installed_binaries):
    file changed`.
  - `TestDeleteDuringVerifyRefusesStart`: the mark is set while verifying, so after a successful
    verify the start is refused as not in the allowlist.
  - `TestLoopStaysResponsiveDuringColdVerify`: a 2 s blocking verify stub does not delay
    `ResolveAddress` beyond 100 ms.
  - `TestCheckInstalledBinaryWarm` (ledger):
    - a hit returns `(true, nil)` with zero hashes;
    - a touched file returns `ErrVerificationCold`;
    - a non-entry point returns `(false, nil)`.
  - `TestPrewarmCoversSnapshotRecords`.
  - `TestInventoryListsEntrypointsOnly`.
- [ ] **Step 2: Run** `go test ./internal/runtime/ ./internal/install/ ./internal/agent/ -run 'Verify|Warm|Prewarm|Entrypoints|Permit'`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces. Update the doc comments that describe hashing on
  the loop.
- [ ] **Step 4: Run** `go test ./internal/runtime/ ./internal/install/ ./internal/agent/` plus `-race` on `./internal/runtime/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(runtime): verify installed binaries off the event loop`.

### Task 7: Native deletion and re-verification of snapshot packages

**Files:**
- Modify: `server-agent/internal/install/delete.go`, `ledger.go` (`Reverify`), `inventory.go`,
  `server-agent/internal/sample/sample.go` (`InstalledPackage`), `server-agent/main.go` (prewarm
  loop calls `Reverify`)
- Test: `delete_test.go`, `ledger_test.go`, `inventory_test.go`

**Interfaces:**
- Consumes: Tasks 3 and 4.
- Produces:
  - `sample.InstalledPackage` adds:
    - `Target string \`json:"target,omitempty"\``;
    - `SnapshotDigest string \`json:"snapshot_digest,omitempty"\`` (recomputed from disk);
    - `Verification *sample.Verification \`json:"verification,omitempty"\``.
  - `type Verification struct{ State string \`json:"state"\` /* ok|failed */; Class string
    \`json:"class,omitempty"\`; At time.Time \`json:"at"\` }`.
  - `func (l *Ledger) Reverify(ctx context.Context)` re-checks every committed snapshot record
    through the cache and stores the per-record state and recomputed digest. It notifies
    subscribers when a state changes.

**Steps:**
- [ ] **Step 1: Failing tests:**
  - `TestDeleteSnapshotPackage`: a sealed tree with symlinks and nested dirs is removed
    completely, following the snapshot (Unseal first). The final path is gone and a reinstall is
    admitted (no `target_exists`).
  - `TestDeleteSnapshotRefusesForeignFile`: an unexpected regular file stays, the delete fails
    `install.package_changed` (new code) and the record is kept.
  - `TestReverifyReportsChange`: after an on-disk edit, `Reverify` makes the inventory entry carry
    `verification.state=failed`, `class=file changed` and a recomputed digest that differs from
    the record's.
  - `TestInventoryV2Fields`: a plain record carries no snapshot digest and no verification.
- [ ] **Step 2: Run** `go test ./internal/install/ -run 'Delete|Reverify|InventoryV2'`. Expected: FAIL.
- [ ] **Step 3: Implement.**
  - The snapshot delete walks entries in reverse path order and removes symlinks as links.
  - `Reverify` runs on the existing prewarm cadence (start, ledger change, 10 min) in main.
- [ ] **Step 4: Run** `go test ./internal/install/ ./internal/agent/` and the linux container run. Expected: PASS.
- [ ] **Step 5: Commit** `feat(install): delete and re-verify snapshot packages`.

## Phase 3 — WSL targets

### Task 8: `install-helper` subcommand (Linux side)

**Files:**
- Create: `server-agent/internal/installhelper/{cli.go,protocol.go,commands.go,cli_test.go}`
- Modify: `server-agent/main.go` (dispatch `install-helper` before `config.Load`, next to
  `helper`/`hostpower`)

**Interfaces:**
- Consumes: `pkgfmt.Extract`, `install.Seal/Unseal/TakeSnapshot/SnapshotDigest/VerifySnapshot`,
  `install.runScript` (export the needed ones as `install.RunScript`, `install.TailBuffer`).
- Produces:
  ```go
  const Protocol = 1
  func Main(args []string, stdin io.Reader, stdout, stderr io.Writer) int
  // stdin framing for extract and model-put: 4-byte big-endian header length, JSON header, then payload bytes.
  // stdout: exactly one JSON object {"ok":true,...} or {"ok":false,"code":"...","message":"..."}; exit 0 or 1.
  type StatKey struct{ Path string; Dev, Ino uint64; Size int64; MtimeNs, CtimeNs int64 }
  ```
  Commands. `--root` is always required: Linux abs, clean, not `/`. Every computed path must stay
  strictly inside it.

  | Command | Arguments | Answer |
  |---|---|---|
  | `version` | | `{"protocol":1,"platform":"<pkgfmt.HostPlatform>"}` |
  | `statfs` | `--root` | `{total,free}` |
  | `extract` | `--root --job`; header `{entries, limits}`; payload is the archive | builds `<root>/.staging/<job>/tree` |
  | `model-put` | `--root --job --index --size --sha256`; payload is the bytes | writes `<root>/.staging/<job>/files/<i>`, checks size and hash |
  | `assemble` | `--root --job`; header `{files:[{index,rel_path}]}` | |
  | `rename` | `--root --job --rel <binaries/..|models/..>` | |
  | `run-script` | `--root --rel --script --timeout`; env passed as `--env K=V` (repeatable, only the Global Constraints names); stdin EOF = cancel | `{exit, log}` |
  | `seal-snapshot` | `--root --rel` | `{entries, digest}` |
  | `verify` | `--root --rel`; header `{entries, cache:[]StatKey}` | `{ok, class, rehashed, stats:[]StatKey}` |
  | `remove` | `--root --rel` (`--staging` for a job) | |

**Steps:**
- [ ] **Step 1: Failing tests** (`cli_test.go`, unix):
  - `TestHelperVersion`;
  - `TestHelperRefusesPathEscape`: `--rel ../x`, `--root /`, or a `--root` with `..` → `{ok:false,
    code:"helper.bad_path"}`, exit 1;
  - `TestHelperExtractMatchesListing`: a valid archive gives a tree; a mismatched listing gives
    `archive.listing_mismatch`;
  - `TestHelperRunScriptCancelOnEOF`: closing stdin kills the script group within 2 s;
  - `TestHelperSealSnapshotVerify`: the digest equals `install.SnapshotDigest` of the same tree;
  - `verify` with the returned stats as cache rehashes 0 files.
- [ ] **Step 2: Run** `go test ./internal/installhelper/`. Expected: FAIL.
- [ ] **Step 3: Implement.** No state on disk beyond the given root. Refuse when `os.Geteuid()==0`
  (`helper.root_refused`).
- [ ] **Step 4: Run** the same tests plus the linux container run, and `go build` with `GOOS=linux GOARCH=amd64` and `GOARCH=arm64`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): install-helper subcommand for WSL targets`.

### Task 9: Windows side: WSL settings, streaming runner, helper client, targets in caps

**Files:**
- Create: `server-agent/internal/install/wsltarget.go`, `wsltarget_test.go`
- Modify:
  - `server-agent/internal/runtime/proc_control.go` (a streaming `wslStreamRunner` beside
    `wslRunner`);
  - `server-agent/internal/config/config.go` (+ golden, README, both config generators,
    `config-env.md`);
  - `server-agent/internal/sample/sample.go` (`InstallCaps.Targets`);
  - `server-agent/internal/agent/{agent.go,features.go}` (feature `install_wsl_targets`; the
    install block is sent when a native install dir is configured, unchanged by Ruling 4);
  - `server-agent/main.go`.

**Interfaces:**
- Consumes: Task 8 protocol.
- Produces:
  ```go
  type wslStreamRunner func(ctx context.Context, exe string, args, env []string, stdin io.Reader) ([]byte, error) // no fixed timeout; ctx bounds it; 1 MiB stdout cap
  type WSLTarget struct{ Distro, Root, Helper, Exe, User string /* + runner, running-check */ }
  func (t *WSLTarget) Status(ctx context.Context) HelperStatus // ok|missing|version_mismatch|unavailable|stopped; never boots a stopped distro
  func (t *WSLTarget) Call(ctx context.Context, cmd string, args []string, header any, payload io.Reader, out any) error // may boot; only for jobs, deletes, starts
  type HelperStatus string
  // sample.InstallCaps adds Targets []InstallTarget `json:"targets,omitempty"`
  type InstallTarget struct{ Target string `json:"target"`; Platform string `json:"platform"`; Helper string `json:"helper,omitempty"`; TotalBytes, FreeBytes *uint64 `json:"total_bytes,omitempty"/"free_bytes,omitempty"` }
  ```
  - The first `Targets` entry is always `{target:"native", platform: HostPlatform}`.
  - Each WSL root adds `{target:"wsl:<distro>", platform: linux-<arch of helper version answer>,
    helper:<status>}`.
  - The `statfs` values are kept from the last running sample. `version` returns
    `{"protocol":1,"platform":"linux-x86_64"}`, and Task 8's `version` must include `platform`.
- Settings:
  - `install_wsl_roots` and `install_wsl_helpers` are parsed with `wslentry.Parse`;
  - distinct distros; every root needs a helper for its distro and vice versa;
  - `runtime_wsl_exe` must be set and `runtime_wsl_user` not refused;
  - the root must not be `/`;
  - at least one native install dir is required (Ruling 4).
  - Every violation is a startup error naming the setting.

**Steps:**
- [ ] **Step 1: Failing tests:**
  - `TestWSLTargetStatusNeverBootsStoppedDistro`: a runner stub records calls; with
    `--list --running` not listing the distro, no `-d <distro>` call is made and the status is
    `stopped`.
  - `TestWSLTargetStatusVersionMismatch` (`{"protocol":2}` → `version_mismatch`);
    `TestWSLTargetStatusMissing` (exit 127 / not found → `missing`).
  - `TestWSLTargetCallStreamsStdin`: the framing bytes reach the stub unchanged.
  - `TestWSLSettingsValidation`: each rule above, plus the golden and generator tests.
  - `TestInstallCapsTargets`: native plus one WSL row, with stale `statfs` values kept while the
    distro is stopped.
- [ ] **Step 2: Run** `go test ./internal/install/ ./internal/config/ ./internal/agent/ ./internal/runtime/ -run 'WSLTarget|WSLSettings|InstallCapsTargets|StreamRunner|Feature|GeneratedAgentConfig'`. Expected: FAIL.
- [ ] **Step 3: Implement.** The args come from the existing `WSLHelperArgs(user, distro, helper,
  "install-helper", cmd, ...)`. The env is `wslHelperEnv` without a UID.
- [ ] **Step 4: Run** the step 2 command plus `GOOS=windows go vet ./...`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(install): WSL install roots, helper client and targets in the install block`.

### Task 10: Installer WSL path (plain and scripted)

**Files:**
- Modify: `server-agent/internal/install/{installer.go,lifecycle.go,finalize.go,ledger.go}`,
  `server-agent/internal/transfer/document.go` (`CopyJob.Target`)
- Create: `server-agent/internal/install/finalize_wsl.go`, `finalize_wsl_test.go`

**Interfaces:**
- Consumes: Tasks 4, 5 and 9 (`WSLTarget.Call`), Task 8 commands.
- Produces:
  - `transfer.CopyJob.Target string \`json:"target,omitempty"\`` ("" or "native", or
    "wsl:<distro>");
  - `install.Options.WSLTargets map[string]*WSLTarget` (distro → target);
  - new code `install.wsl_target_unknown`, plus `install.wsl_helper_unavailable` when the helper
    status is not `ok` at admission;
  - a WSL record has `Target:"wsl:<distro>"` and a Linux `Path` (`<root>/binaries/<name>/<version>`
    or `<root>/models/<category>/<name>`).

**Steps:**
- [ ] **Step 1: Failing tests** (helper stubbed through the runner, running the real
  `installhelper.Main` in-process on a temp dir on unix):
  - `TestWSLBinaryCopyPlain`: the pull lands in native staging, `extract` and `rename` go through
    the helper, the record commits with the WSL target, and native staging is removed.
  - `TestWSLBinaryCopyScripted`: phases `installing → scripting → done`, a digest equal to the
    in-process snapshot, and a script log present.
  - `TestWSLModelCopy`: `model-put` × n, then `assemble` and `rename`.
  - `TestWSLSpaceCheck`: `statfs` free below the padded need → `install.no_space`; a failing
    `statfs` → `install.space_unknown`.
  - `TestWSLTargetUnknown`; `TestWSLHelperUnavailable`.
  - `TestWSLCancelMidScript`: the job leaves the document, the stub sees stdin closed, the helper
    `remove` is called, and no pending record is left.
  - `TestWSLPendingReconciledOnFirstCall`:
    - a pending WSL `scripting` record survives `OpenLedger`;
    - the first boot-allowed call removes the tree through the helper and drops the record;
    - the job reports `install.script_interrupted`.
- [ ] **Step 2: Run** `go test ./internal/install/ -run 'WSL'`. Expected: FAIL.
- [ ] **Step 3: Implement.**
  - `finalPath` branches on `Target`.
  - Admission requires the native dir of the kind for staging (`copy.kind_not_configured`
    otherwise).
  - The WSL finalize mirrors Task 5's order through helper calls.
  - Scripts in WSL need `install_allow_scripts` too. The uid-0 check is the WSL user rule, not
    `Geteuid`.
- [ ] **Step 4: Run** `go test ./internal/install/` and `GOOS=windows go vet ./...`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(install): install copies into WSL distros through the helper`.

### Task 11: WSL permit, in-use, inventory, delete and re-verify

**Files:**
- Modify:
  - `server-agent/internal/runtime/{policy_local.go,manager.go,proc_control.go}`
    (`permitWSL` consults the ledger; `binariesInUse` includes WSL specs);
  - `server-agent/internal/install/{ledger.go,delete.go,inventory.go}`;
  - `server-agent/internal/agent/binaries.go` (WSL entry points listed as
    `wsl://<distro><path>`).
- Test: `policy_local_test.go`, `manager_installed_verify_test.go`, `delete_test.go`,
  `binaries_test.go`

**Interfaces:**
- Consumes: Tasks 6, 9 and 10.
- Produces:
  - `InstalledBinaryVerifier` adds:
    - `VerifyInstalledWSL(distro, path string) (installed bool, err error)`, off-loop, through
      `WSLTarget.Call("verify")`, storing the returned `StatKey` cache and a success time;
    - `CheckInstalledWSLWarm(distro, path string) (installed bool, err error)`: true when a
      successful verify for that record is younger than `wslVerifyFreshness = 30*time.Second`
      and the record is not marked deleting; otherwise `ErrVerificationCold`.
  - `cmdInstalledVerified.key` for WSL is `"wsl://"+distro+path`.
  - `BinariesInUse()` adds `"wsl://"+distro+binary` for running WSL specs. The delete compares
    that form for WSL records.
  - `Reverify` covers WSL records only while `WSLTarget.Status` reports `ok` (a running distro).

**Steps:**
- [ ] **Step 1: Failing tests:**
  - `TestPermitWSLInstalledEntrypoint`:
    - under `runtime_allow_installed_binaries`, a WSL spec whose distro and binary equal a
      committed WSL record's entry point starts without a `wsl://` allowlist entry, after one
      off-loop verify;
    - a non-entry-point binary is refused as today;
    - all other `permitWSL` rules (user, work dir) still apply.
  - `TestPermitWSLStaleVerifyGoesCold`: 31 s after a success (fake clock) → cold → off-loop verify
    again.
  - `TestDeleteWSLPackageInUse` → `install.package_in_use`.
  - `TestDeleteWSLPackage`: helper `remove`, then the record is removed.
  - `TestInventoryListsWSLEntrypoints`: the `wsl://Ubuntu-24.04/<root>/binaries/vllm/0.33/venv/bin/vllm`
    entry is probed only through the WSL prober of a running distro.
  - `TestReverifyWSLOnlyWhenRunning`.
- [ ] **Step 2: Run** `go test ./internal/runtime/ ./internal/install/ ./internal/agent/ -run 'WSL'`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces.
- [ ] **Step 4: Run** `go test ./...` in `server-agent` and the linux container run, `GOOS=windows go vet ./...`, `golangci-lint fmt --diff`, `golangci-lint run`, and archtest. Expected: PASS.
- [ ] **Step 5: Commit** `feat(runtime): start WSL entry points of installed packages under the opt-in`.

## Phase 4 — Gateway and portal

### Task 12: Copy targets, platform matching, job target, script log (migration 131)

**Files:**
- Modify (gateway backend):
  - `portal/service_storage_document.go` (`InstallCaps.Platform/AllowScripts/Targets`,
    `AgentCopyJobDTO.Target`, `AgentTransferJobReport.ScriptLog`,
    `AgentTransferJobResult.SnapshotDigest`, `ValidTransferPhase` + `scripting`);
  - `gateway/agent_transfers.go` (`validInstallCaps`: the targets list is at most 9 entries, each
    `native` or `wsl:<distro-rule>`, platform from the list or empty, helper status from the
    list);
  - `portal/service_storage_copies.go` (`CopyTargetDTO.Target`, `.Platform`,
    `.PlatformWarning`; `CreateCopyJobsRequest.Targets []CopyTargetRef`; `copyVerdict` per
    target; WSL space from the reported `statfs` or skipped; `installedCopyVerdict` and
    `hasActiveCopy` per target; `recordCopyOutcome` keeps `SnapshotDigest`; Ruling 7 in
    `targetSection`/`deriveCopy` and the grace sweeper);
  - `routing/storage_catalog.go` (`StorageJob.InstallTarget`, `.ScriptLog`, `.SnapshotDigest`);
  - `store/migrate.go` (migration 131 `storage_job_install_target`: `storage_jobs.install_target
    text not null default 'native'`, `script_log text not null default ''`,
    `snapshot_digest text not null default ''`);
  - store and memory implementations; tracing regeneration;
  - `portal/service_storage_jobs.go` (job DTO `script_log`, only when `can_manage`);
  - `gateway/storage_progress.go`.
- Test: `portal/service_storage_copies_test.go`, `gateway/agent_transfers_test.go`,
  `store/storage_catalog_conformance_test.go`

**Interfaces:**
- Consumes: agent wire fields from Tasks 5, 9 and 10.
- Produces:
  - `type CopyTargetRef struct{ ServerID string \`json:"server_id"\`; Target string
    \`json:"target"\` }`;
  - `CopyTargetDTO` adds `Target string \`json:"target"\``, `TargetLabel string
    \`json:"target_label"\`` ("native" or the distro name), `Platform string
    \`json:"platform"\``, `PlatformWarning bool \`json:"platform_warning"\``;
  - new reason codes `copy.platform_mismatch`, `copy.helper_unavailable`,
    `copy.scripts_not_allowed` (the target's `allow_scripts` is false for a script package);
  - `CreateCopyJobsRequest` accepts `targets` or the legacy `target_server_ids` (= native); both
    at once is a 400;
  - `GET .../copy-targets` returns one row per (server, target).

**Steps:**
- [ ] **Step 1: Failing tests:**
  - `TestCopyTargetsPerTarget`: a Windows server with caps `targets:[native(windows-x86_64),
    wsl:Ubuntu-24.04(linux-x86_64, ok)]`, and a `linux-x86_64` script package. Expected:
    - the native row is `copy.platform_mismatch`;
    - the WSL row is eligible;
    - with `allow_scripts:false` → `copy.scripts_not_allowed`;
    - helper `stopped` → still eligible, space unknown accepted;
    - helper `missing` → `copy.helper_unavailable`.
  - `TestLegacyPackageWarning`: an empty platform gives `platform_warning:true` on native rows
    and is not offered to WSL rows.
  - `TestCreateCopyJobsTargets`:
    - the `install_target` column is stored and the copy entry carries `target`;
    - an already-present check is per target, so a native install does not block a WSL copy.
  - `TestScriptingCopySurvivesLostPath`: with the phase `scripting` and the path derivation
    failing beyond `CopyDerivationGrace`, the entry is still delivered and the job is not
    failed.
  - `TestScriptLogStoredAndGated`: a failed report with `script_log` is stored, a manager sees
    it, a viewer does not.
  - `TestValidTransferPhaseScripting`.
  - `TestValidInstallCapsTargets`: malformed targets drop the targets list only, never the
    whole block.
  - Conformance for migration 131 (sqlite, postgres, memory).
- [ ] **Step 2: Run** `cd gateway/backend && go test ./internal/portal/ ./internal/gateway/ ./internal/store/ -run 'CopyTarget|LegacyPackage|CreateCopyJobs|Scripting|ScriptLog|TransferPhase|InstallCaps|StorageCatalog'` with the postgres DSN. Expected: FAIL.
- [ ] **Step 3: Implement** as in Files and Interfaces.
- [ ] **Step 4: Run** `go test ./...` in `gateway/backend` (postgres DSN set), `golangci-lint fmt --diff`, `golangci-lint run`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(gateway): per-target copies with platform matching and script logs`.

### Task 13: Installed-package witness (migration 132)

**Files:**
- Modify: `gateway/agent_ingest_installed.go`, `routing/installed_packages.go`,
  `store/migrate.go`, `store/sqlite_installed_packages.go`, `routing/memory_storage_catalog.go`,
  `portal/service_installed_packages.go`, tracing regeneration
- Test: `gateway/agent_ingest_installed_test.go`, `store/installed_packages_conformance_test.go`,
  `portal/service_installed_packages_test.go`

**Interfaces:**
- Consumes: Task 7/11 agent fields, Task 12 `storage_jobs.snapshot_digest`.
- Produces:
  - migration 132 `installed_package_witness` adds to `server_installed_packages`:
    - `target text not null default 'native'`;
    - `snapshot_digest text not null default ''`;
    - `verification_state text not null default ''`;
    - `verification_class text not null default ''`;
    - `verified_at` (`dl.timestampType()`, nullable).
  - `InstalledPackageDTO` adds:
    - `Target string \`json:"target"\``;
    - `SnapshotDigest string \`json:"snapshot_digest"\``;
    - `InstallSnapshotDigest string \`json:"install_snapshot_digest"\`` (from the install job);
    - `StateChanged bool \`json:"state_changed"\`` (digests differ while both are non-empty, or
      the verification failed);
    - `Verification *VerificationDTO \`json:"verification,omitempty"\``.
  - `absoluteReportedPath` accepts a POSIX path for a `wsl:` target only. A native entry keeps
    today's rule.

**Steps:**
- [ ] **Step 1: Failing tests:**
  - `TestIngestInstalledWitnessFields`: round trip; a malformed target drops the entry; a digest
    that is not 64 hex characters drops the entry.
  - `TestInstalledStateChanged`:
    - equal digests → false;
    - different → true;
    - verification failed → true;
    - legacy (no digests) → false.
  - Conformance for migration 132.
- [ ] **Step 2: Run** `go test ./internal/gateway/ ./internal/portal/ ./internal/store/ -run 'Installed'` with the postgres DSN. Expected: FAIL.
- [ ] **Step 3: Implement.** The witness never affects any permit, copy verdict or delete.
- [ ] **Step 4: Run** `go test ./...` in `gateway/backend` (postgres DSN set). Expected: PASS.
- [ ] **Step 5: Commit** `feat(gateway): keep installed-package snapshot digests as a witness`.

### Task 14: Portal UI

**Files:**
- Modify:
  - `src/api/storage.ts` (`CopyTarget`, `createCopyJobs(serverId, packageId, targets:
    CopyTargetRef[])`, `InstalledPackage`, `StorageJob.script_log`);
  - `src/components/CopyPackageDialog.tsx`, `InstalledPackagesSection.tsx`,
    `StorageJobsSection.tsx`, `StorageCatalogSection.tsx`;
  - `src/components/shared/format.ts` (new error codes), `src/i18n.ts`.
- Test: the components' `*.test.tsx`

**Interfaces:**
- Consumes: Tasks 12 and 13 DTOs.
- Produces: no new API.

**Steps:**
- [ ] **Step 1: Failing tests:**
  - `CopyPackageDialog`:
    - one checkbox row per (server, target), labelled `"<server> · WSL Ubuntu-24.04"`;
    - an ineligible row shows its reason text;
    - a `platform_warning` row shows the warning;
    - submit sends `targets:[{server_id,target}]`.
  - `StorageJobsSection`: phase `scripting` shows its label, and a job with `script_log` shows a
    collapsible monospace log (managers only).
  - `InstalledPackagesSection`: the target column; a "State changed" marker when
    `state_changed`; a verification class tooltip.
  - `format.ts` maps every new `install.*` and `copy.*` code.
- [ ] **Step 2: Run** `cd gateway/frontend && npx vitest run CopyPackageDialog StorageJobsSection InstalledPackagesSection format`. Expected: FAIL.
- [ ] **Step 3: Implement.** Add the i18n keys (`de` and `en`) next to the existing storage keys.
- [ ] **Step 4: Run** `npm run format:check && npm run lint && npm test && npm run build`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(portal): copy targets per WSL distro, script logs and installed-package state`.

### Task 15: Architecture docs and ADR-139

**Files:**
- Modify:
  - `docs/architecture/cross-cutting/storage-servers.md`: intent, §4, §7, §8, §14, §16.1, §16.4,
    §16.5, §17, §18, §19, §20, §21, §22, plus a new section "Install packages: descriptor,
    scripts and snapshots";
  - `agent-runtime-manager.md`: §3.1.4, §3.8 (WSL install targets, helper, VM-boot rule), §5.5
    (off-loop verification), §7 (features), §15 (settings);
  - `docs/architecture/09-architecture-decisions.md` (ADR-139);
  - `reference/data-model.md` (migrations 130 to 132; the migration-count anchor changes, so
    update every link to it);
  - `reference/api-surface.md`, `reference/openapi.yaml`, `reference/config-env.md`,
    `cross-cutting/configuration.md`, `server-agent/README.md`.

**Steps:**
- [ ] **Step 1:** Write the sections from the spec and the rulings above. They must state:
  - the trust model of spec §5.8 plainly;
  - the VM-boot rule;
  - the staging requirement (Ruling 4);
  - that the witness never permits;
  - the 0.29.0 features.
  - Then ADR-139: "Install packages run an `sh` script at the final path under a local opt-in,
    are sealed and snapshotted, and are verified off the event loop; WSL targets use the Linux
    agent binary as a stateless helper".
- [ ] **Step 2: Run** `scripts/check-docs.sh` and `go test ./...` in both Go modules (the README
  and config tests). Expected: PASS.
- [ ] **Step 3: Commit** `docs: install packages, WSL install targets and ADR-139`.

---

## Self-review notes

- Spec coverage:
  - §5.1 → T1, T2; §5.2 → T5, T9, T12, T14; §5.3 → T4, T5; §5.4 → T8, T9, T10;
  - §5.5 → T6, T11; §5.6 → T7, T11, T13, T14; §5.7 → T7, T11; §5.8 → T15;
  - G7 (mirror hook) → T5 env, T8 `--env`.
- The non-goals (mirror, PowerShell, in-place update, helper self-update) have no task by design.
