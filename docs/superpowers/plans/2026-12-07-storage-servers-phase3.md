# Storage servers — Phase 3 (copy jobs onto AI servers) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** An operator who may see a storage server and manages an AI server copies a catalogued package onto it; the AI server's agent pulls the files directly from the storage agent, verifies every file against the gateway catalog's SHA-256, extracts binary archives safely, and only then renames the result into its own install directory, while the portal shows live progress, lets the job be cancelled and keeps its history.

**Architecture:** A copy job is a persisted `storage_jobs` row of kind `copy`, queued in the gateway until the source's and the target's `storage_max_concurrent_transfers` allow it, then released into two transfer-document entries: the storage agent gets a **grant** (package files with the catalog hashes, the requester's addresses, the SHA-256 of the job secret, an expiry) and the target agent gets a **copy** (the catalog manifest, the source endpoint, the secret itself). The target pulls each file over `GET /v1/copies/{job}/files/{index}` with range resume into `<install_dir>/.staging/<job-id>/`, reserves space first, verifies, extracts through an `os.Root`, renames atomically into `bin/<name>/<version>/` or `models/<category>/<name>/`, and reports progress and its outcome in `transfer_report`. Under NetBird deny-by-default the gateway manages `op-gw-storage-<storage server id>` policies with a 24 h linger.

**Tech Stack:** Go (`gateway/backend`, `server-agent`; stdlib `net/http` range requests, `crypto/aes` GCM for the cache seal, `os.Root`), SQLite + Postgres + memory store, NetBird admin API client (`BE/netbird`), React/TypeScript/MUI, Playwright (local-only suite).

**Spec:** `docs/superpowers/specs/2026-12-07-storage-servers-design.md` (§5.2 "who may copy", §5.5 all steps, transport security, network path, cancel and failure, concurrency; §5.7 copy progress and history; §5.12 copy dialog and job views; §8 bandwidth). Builds on Phase 1 (`authorizeServer`, `StorageVisibleServerIDs`, `Config.InstallBinariesDir/InstallModelsDir`, disk kinds `install_binaries`/`install_models`) and Phase 2 (`docs/superpowers/plans/2026-12-07-storage-servers-phase2.md`: `transfer` package and document plumbing, `storage.Server` and its listener, `pkgfmt`, `resumable`, `diskspace`, `storage_jobs`, `releaseQueuedStorageJobs`, `SweepStorageJobs`, `storageProgressRegistry`, `StorageJobsSection`, `e2e:storage`). All four phases ship in one pull request.

Abbreviations: BE = `gateway/backend/internal`, FE = `gateway/frontend/src`, SA = `server-agent/internal`.

## Global Constraints

- One agent version for the branch (`0.28.0`, set in Phase 1); the new feature `storage_target` is `Since: "0.28.0"`.
- No migration in this phase (copy jobs live in Phase 2's `storage_jobs`; install capabilities in `server_transfer_capabilities.install_json`). ADRs **ADR-135** and **ADR-136** (re-check the highest number before finalizing).
- Authorization on job creation: the source must be catalog-visible to the caller (Phase 2 `authorizeStorageCatalog`, else 404), `authorizeServer(target)` must pass and the target must carry the `ai` role (else that target's result is `server.not_found`), the package must be `ready`. The job records the initiating user. Cancel: the source's storage manager or whoever passes `authorizeServer(target)`.
- The target writes only below its locally configured install dirs: staging `<install_dir>/.staging/<job-id>/`, final `<install_binaries_dir>/<name>/<version>/` (binary) or `<install_models_dir>/<category>/<name>/` (model). The final path is computed by the agent from its config and validated segments; it is never received. An existing final path is never overwritten (`install.target_exists`). A file becomes visible at its final path only after every file's SHA-256 matched the **gateway manifest** in the document — never a value from the storage agent.
- Grant rules at the storage listener, in this order: grant known (404 `copy.grant_unknown`), not expired (410 `copy.grant_expired`), bearer matches `secret_sha256` in constant time (401 `copy.unauthorized`), remote IP is one of `requester_addrs` (403 `copy.source_refused`), file index valid (404), file size and SHA-256 still equal the grant's (409 `copy.source_changed`; the hash is re-checked only when the file's size or mtime differ from the local manifest). `CopyGrantTTL = 24 * time.Hour` from release.
- Network path per job: mesh (both servers NetBird-enabled with a known `netbird_ip`) first, else LAN (source's effective LAN address, requester = the target's `LANResolutionOf(...).IdentityIPs`) only when the storage listener serves TLS or both addresses are loopback; else `copy.no_network_path`. The target independently refuses plaintext to an address that is neither mesh (`100.64.0.0/10`) nor loopback (`copy.plaintext_refused`). TLS is verified against the agent's trust store with `ServerName` = the storage server's certificate domain.
- Concurrency: a copy runs only while the source's running HF imports + copies < its `max_concurrent_transfers` and the target's running copies < its own (both from the agents' capability blocks, default 2). The target also never runs more than its local cap at once (defence in depth; extra entries report `queued`). Bandwidth: the storage agent's `storage_max_transfer_mbps` (Mbit/s, 0 = unlimited) caps the sum of everything it serves.
- Space: the gateway refuses a target whose newest disk sample (≤ 10 min old) for the install-dir kind lacks `size + unpacked + storageSafetyMargin` (unknown → `copy.space_unknown`); the agent re-checks and reserves `diskspace.SafetyMargin`-padded bytes per job before writing (`install.no_space`).
- Restart and cancel: an agent removes only staging directories of jobs no longer in its document (first `Apply` after start); a job leaving the document (cancel, failure recorded, deletion of the package) stops its worker and deletes its staging. A failed or cancelled job leaves nothing outside `.staging`. Retry budget for an unreachable source or an unknown grant (NetBird reconcile, storage agent not yet applied): 5 min of backoff 2 s → 30 s.
- NetBird: family `op-gw-storage-<storage server id>`, one accept/TCP/unidirectional rule per target tracking group → storage tracking group on the storage listen port, for mesh-path copy jobs that are queued, running, or finished less than `StorageCopyPolicyLinger = 24 * time.Hour` ago; prefix deliberately not `op-gw-access-`.
- UI German with English i18n.
- Repo pitfalls: golangci-lint `fmt --diff` + `run` per Go module; `go generate` for `BE/tracing/routingstore_gen.go` and `BE/portal/api_tracing_gen.go` after interface changes; frontend `npm run format:check`, no ES2023 lib calls, no `toBeInstanceOf(Blob)`; typed errors for capitalised German messages; Postgres DSN for store changes (none planned here — if one becomes necessary, provision it like CI); run `go test ./internal/archtest/...` in both modules after new packages/imports; the agent imports nothing from the gateway; Windows code paths testable on Linux (`GOOS=windows go vet ./...`); new agent config keys (none planned) would be file/env only and go into the golden, `buildAgentConfigJSON`, `buildServerAgentConfig` and README.
- Commits in English with substantive bodies, no AI co-author trailer. `docs/implementation-status.md` updated after each task.

## Review Focus

1. **A file changed on the storage disk after ingest, or altered in transit,** never becomes visible on the AI server: the job fails, the final path does not exist, staging is gone once the job leaves the document. Pinned by Task 5 `TestCopyRefusesHashMismatchNothingInstalled` and Task 3 `TestServeRefusesChangedFile`.
2. **Grant misuse** — another job's secret, a guessed job id, an expired grant, a connection from an address that is not the requesting server's, an index outside the package — is refused without serving a byte. Pinned by Task 3 `TestServeRefusesForeignSourceAndExpiredGrant`.
3. **An install path that already exists** (an earlier install, or files an operator put there by hand) is never overwritten or merged into. Pinned by Task 5 `TestInstallRefusesExistingFinalPath`.
4. **Two copies onto one volume that each fit alone but not together** must not both start writing: the second fails with `install.no_space` before writing. Pinned by Task 5 `TestReservationPreventsOvercommit`.
5. **An agent restarted mid-copy** resumes from the staged bytes with a range request instead of starting over, and a cancelled job leaves nothing behind. Pinned by Task 5 `TestCopyResumesAfterRestartWithRange` and `TestCancelRemovesStaging`.

---

### Task 1: Agent — safe extraction and the package digest (`pkgfmt`)

**Files:**
- Create: `SA/pkgfmt/extract.go`, `SA/pkgfmt/extract_test.go`, `SA/pkgfmt/digest.go`, `SA/pkgfmt/digest_test.go`

**Interfaces:**
- Consumes: Phase 2 `pkgfmt.Inspect` rules, `Entry`, `Limits`.
- Produces:
  - `func Extract(archivePath, format string, dst *os.Root, want []Entry, lim Limits) error` — re-applies every `Inspect` rule while writing; directories via `dst.MkdirAll`, files via `dst.OpenFile(path, O_WRONLY|O_CREATE|O_EXCL, 0o755 or 0o644)`; every written file's SHA-256 and size must equal its `want` entry, and the set of paths must equal `want`'s (`archive.listing_mismatch`). Never follows or creates links; an existing path is an error.
  - `type FileDigest struct { RelPath, SHA256 string }` and `func PackageDigest(files []FileDigest) string` — hex SHA-256 over `rel_path + "\x00" + sha256 + "\n"` for every file sorted by `rel_path`. Phase 4's gateway computes the identical value from the catalog.

- [ ] **Step 1:** Write `TestExtractWritesTreeWithModes` (zip and tar.gz: nested dirs, an executable at 0755 and a plain file at 0644 — skip the mode assertion on Windows), `TestExtractRefusesHostileArchive` (Phase 2's hostile fixtures; nothing appears in `dst` outside what was written before the refusal, and a symlink planted in `dst` pointing outside is not followed), `TestExtractListingMismatch` (a `want` missing one entry, and one entry with another hash), `TestExtractNeverOverwrites`, `TestPackageDigestVector` (two files out of order → the fixed expected hex; keep this vector for Phase 4's gateway test).
- [ ] **Step 2:** Run `cd server-agent && go test ./internal/pkgfmt/` — expect FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Run Step 2 and `GOOS=windows go vet ./...` — expect PASS.
- [ ] **Step 5:** Commit `feat(agent): extract package archives through os.Root, package digest`.

### Task 2: Wire contract — `storage_target`, the `install` block, grants and copies, sealed cache

**Files:**
- Modify: `SA/transfer/document.go`, `SA/transfer/source.go` (cache seal), `SA/transfer/source_test.go`, `SA/sample/sample.go`, `SA/sample/sample_test.go`, `SA/agent/features.go`, `SA/agent/features_test.go`, `SA/config/config.go` (`InstallConfigured`), `SA/trust/store.go` (or `transport.go`), `SA/trust/store_test.go`, `server-agent/main.go` (cache key from `agentkey.Key.Subkey`), `BE/portal/service_storage_document.go` (DTO mirrors), `BE/gateway/agent_ingest.go` (`agentTelemetryRequest`), `BE/gateway/agent_transfers.go` (push gate), `BE/portal/service_storage_catalog.go` (target status)

**Interfaces:**
- Produces:
  - Agent: `FeatureStorageTarget = "storage_target"` (`Since: "0.28.0"`); `func (c Config) InstallConfigured() bool`; `sample.InstallCaps { BinariesDir bool `json:"binaries_dir"`; ModelsDir bool `json:"models_dir"`; MaxConcurrentTransfers int `json:"max_concurrent_transfers"` }` and `Sample.Install *InstallCaps `json:"install,omitempty"`` (every sample when `InstallConfigured()`; concurrency = `cfg.StorageMaxConcurrentTransfers`).
  - `transfer.StorageSection.Grants []CopyGrant `json:"grants"``; `type CopyGrant struct { JobID string `json:"job_id"`; PackageID string `json:"package_id"`; Files []FileSpec `json:"files"`; RequesterAddrs []string `json:"requester_addrs"`; SecretSHA256 string `json:"secret_sha256"`; ExpiresAt time.Time `json:"expires_at"` }`.
  - `transfer.TargetSection { Copies []CopyJob `json:"copies"` }`; `type CopyJob struct { JobID string `json:"job_id"`; Package PackageSpec `json:"package"`; Entries json.RawMessage `json:"entries,omitempty"`; UnpackedBytes int64 `json:"unpacked_bytes,omitempty"`; Source SourceEndpoint `json:"source"`; Secret string `json:"secret"`; ExpiresAt time.Time `json:"expires_at"` }`; `type SourceEndpoint struct { Host string `json:"host"`; Port int `json:"port"`; TLS bool `json:"tls"`; ServerName string `json:"server_name,omitempty"` }`.
  - Cache: `GatewaySource` seals every `target.copies[].secret` with AES-256-GCM (`sealed:v1:` prefix, key = `cacheKey` = `agentkey` subkey `op-ai-gateway/transfer-cache/v1`, AAD = job id); an unopenable secret is dropped to empty with a Warn that never carries the value and the cached ETag is cleared so the first gateway fetch is unconditional — `SA/runtime/cache_seal.go` and agent-runtime-manager §8.1 "On-disk cache" line for line. Without an agent key the cache is plaintext 0600.
  - `func (s *trust.Store) ClientTLSConfig(serverName string) *tls.Config` — `RootCAs` = the store's current pool, `ServerName`, `MinVersion: tls.VersionTLS12`.
  - Gateway: portal DTO mirrors `AgentCopyGrantDTO`, `AgentTargetSectionDTO`, `AgentCopyJobDTO`, `AgentSourceEndpointDTO`; `agentTelemetryRequest.Install` validated (concurrency 1..16) into `RecordTransferCapabilities(installJSON)`; portal const `AgentFeatureStorageTarget`; `StorageTargetStatusDTO { Declared, BinariesDir, ModelsDir bool; MaxConcurrentTransfers int }` and `func (s *Service) storageTargetStatus(ctx, srv routing.AIServer) StorageTargetStatusDTO`; `pushTransferDocumentPass` pushes to agents declaring `storage_role` **or** `storage_target`.

- [ ] **Step 1:** Write agent tests: `TestDocumentCopyJSONShape` (exact names, round trip), `TestTransferCacheSealsCopySecret` (cache file never contains the plaintext; reload with the same key restores it), `TestTransferCacheWrongKeyDropsSecretAndClearsETag`, `TestSampleInstallWireShape`, `TestFeaturesDeclareStorageTarget`, `TestClientTLSConfigUsesCurrentPool`.
- [ ] **Step 2:** Write gateway tests: `TestIngestInstallCapsValidated`, `TestPushTransferDocumentToTargetAgent`, `TestStorageTargetStatus`.
- [ ] **Step 3:** Run `cd server-agent && go test ./internal/transfer/ ./internal/sample/ ./internal/agent/ ./internal/trust/` and `cd gateway/backend && go test ./internal/gateway/ ./internal/portal/ -run 'InstallCaps|TransferDocumentToTarget|StorageTargetStatus'` — expect FAIL.
- [ ] **Step 4:** Implement.
- [ ] **Step 5:** Run the Step 3 commands — expect PASS.
- [ ] **Step 6:** Commit `feat: copy grants and copy entries in the transfer document, storage_target`.

### Task 3: Agent — serving copies from the storage listener

**Files:**
- Create: `SA/storage/serve.go`, `SA/storage/serve_test.go`, `SA/storage/ratelimit.go`, `SA/storage/ratelimit_test.go`
- Modify: `SA/storage/listener.go` (route), `SA/storage/server.go` (grants from `Apply`), `SA/storage/catalog.go` (manifest-hash check)

**Interfaces:**
- Consumes: Phase 2 listener, local manifest with `MTimeNS`; Task 2 `CopyGrant`.
- Produces:
  - `GET` (and `HEAD`) `/v1/copies/{job}/files/{index}` — checks per Global Constraints; the file is opened through the storage dir's `os.Root` with the regular-file checks of `openInRoot` (`SA/runtime/logfile_open_other.go`); supports one `Range: bytes=N-` or `bytes=N-M` (206 with `Content-Range`), otherwise 200; `Content-Length` always set; JSON error bodies `{code}`.
  - `func (s *Server) fileMatches(entry catalogEntry, f transfer.FileSpec) (ok bool, err error)` — size equal, and either `(size, mtime)` equal to the manifest's (manifest hash is trusted, compared with the grant's) or a fresh SHA-256 (memoized by `(path, size, mtime)` in memory) equal to the grant's.
  - `type rateLimiter struct` — `newRateLimiter(mbps int, now func() time.Time, sleep func(time.Duration)) *rateLimiter` (nil when 0), `wrap(w io.Writer) io.Writer`; one shared token bucket for every served response, rate `mbps * 125_000` bytes/s, burst 1 MiB.
  - Grants removed from the document stop being served; an in-flight response on a removed grant is aborted.

- [ ] **Step 1:** Write `TestServeRefusesForeignSourceAndExpiredGrant` (table on one grant: unknown job → 404 `copy.grant_unknown`; expired (injected clock) → 410; wrong secret and another grant's secret → 401; remote `127.0.0.1` not in `requester_addrs` → 403; index 7 of 2 files → 404; each response body ≤ 128 bytes and carries no file bytes), `TestServeRangeResume` (bytes 1000- of a 4 KiB file), `TestServeRefusesChangedFile` (same size, new content, new mtime → 409 `copy.source_changed`), `TestServeUsesManifestHashWithoutRehash` (counting hash func: unchanged file → zero hashes), `TestServeAbortsWhenGrantRemoved`, `TestRateLimiterCapsThroughput` (fake clock: 8 Mbit/s, 3 MiB written → total sleep ≥ 2 s; `mbps` 0 → nil limiter).
- [ ] **Step 2:** Run `cd server-agent && go test ./internal/storage/ -run 'Serve|RateLimiter'` — expect FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Run Step 2 and the full storage package — expect PASS.
- [ ] **Step 5:** Commit `feat(agent): serve copy grants from the storage listener`.

### Task 4: Agent — the installer's pull: staged, resumable, verified

**Files:**
- Create: `SA/install/installer.go`, `SA/install/fetch.go`, `SA/install/fetch_test.go`
- Modify: `SA/archtest/arch_test.go` (`"internal/install": {"internal/pkgfmt", "internal/resumable", "internal/diskspace", "internal/transfer", "internal/sample"}`; `main` gains it)

**Interfaces:**
- Consumes: Task 2 `CopyJob`, `ClientTLSConfig`; Phase 2 `resumable`.
- Produces (package `install`):
  - `type Options struct { BinariesDir, ModelsDir string; MaxConcurrent int; TLSConfig func(serverName string) *tls.Config; Free func(string) (uint64, error); VolumeOf func(string) string; OnInstalled func(Record) error; RetryBudget time.Duration; Now func() time.Time }` (`RetryBudget` default 5 min); `func New(opts Options) (*Installer, error)` (an `os.Root` per configured install dir, `.staging` created).
  - `func (j *copyJob) pull(ctx context.Context) error` — for each manifest file in order: staged path `.staging/<job>/files/<rel_path>` (model) or `.staging/<job>/archive<ArchiveExt>` (binary) via `resumable.OpenIn`; request with `Range: bytes=<Offset>-` when `Offset > 0`; a 200 to a range request restarts the file at 0; more bytes than `Size` → `copy.size_mismatch`; checkpoint every 64 MiB and on stop; after the last byte `Sum()` ≠ manifest SHA-256 → remove the file, `copy.hash_mismatch`. Connection errors and 404 `copy.grant_unknown` back off 2 s → 30 s until `RetryBudget` since the last progress (`copy.source_unreachable`); 410 → `copy.grant_expired`; 401/403 → `copy.refused`; 409 → `copy.source_changed`. Plaintext to a non-mesh, non-loopback host → `copy.plaintext_refused` before dialing. Per-job `http.Transport` with `TLSClientConfig: opts.TLSConfig(Source.ServerName)`, dial timeout 10 s, response-header timeout 30 s, and a 60 s no-progress read watchdog.
  - Progress: phase `transferring`, bytes done over the whole package, EWMA rate, current file (`rel_path`), exposed to `Report()` (Task 5).

- [ ] **Step 1:** Write against an `httptest` source: `TestPullResumesWithRange` (a pre-staged half file + checkpoint → the server sees `Range: bytes=<half>-`, final hash ok), `TestPullRetriesUntilGrantKnown` (three 404 `copy.grant_unknown`, then 200), `TestPullGivesUpAfterBudget` (budget 50 ms in the test), `TestPullRestartsOn200ToRange`, `TestPullHashMismatchDeletesFile`, `TestPullRefusesPlaintextLAN` (host `192.168.1.5`, `TLS:false` → no dial), `TestPullVerifiesServerName` (TLS server with a test CA whose leaf is for `storage.test`: `ServerName` `other.test` fails, `storage.test` succeeds).
- [ ] **Step 2:** Run `cd server-agent && go test ./internal/install/` — expect FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Run Step 2, archtest, `GOOS=windows go vet ./...` — expect PASS.
- [ ] **Step 5:** Commit `feat(agent): resumable, verified pull of copy jobs into staging`.

### Task 5: Agent — the installer's lifecycle: reserve, extract, rename, cancel, restart

**Files:**
- Create: `SA/install/finalize.go`, `SA/install/installer_test.go`
- Modify: `SA/install/installer.go`, `SA/agent/agent.go` (`collectOnce`: `Sample.Install`), `server-agent/main.go` (build when `cfg.InstallConfigured()`, register as a transfer consumer; the transfer driver now exists when storage **or** install is configured; when both roles run on one host, the storage server and the installer share one `diskspace.Reservations` so neither overcommits a volume the other writes to)

**Interfaces:**
- Consumes: Task 1 `Extract`, `PackageDigest`; Task 4 `pull`; Phase 2 `diskspace.Reservations`.
- Produces:
  - `(*Installer) Apply(doc transfer.Document)`, `(*Installer) Report() transfer.Report`, `(*Installer) Caps() *sample.InstallCaps`, `(*Installer) Close()`.
  - `func finalPath(kind, category, name, version string) (dirRoot string, rel string, err error)` — binary → binaries root, `<name>/<version>`; model → models root, `<category>/<name>`; segments via `pkgfmt`; the kind's dir unset → `copy.kind_not_configured`.
  - Per new copy entry: validate (package id, segments, rel paths, entries JSON parses for a binary); final path exists → `install.target_exists`; reserve `Σ size − staged + UnpackedBytes` (binary) on the target dir (`install.no_space`); run at most `MaxConcurrent` workers, others report `queued`. Worker: pull (Task 4) → `verifying` → binary: `extracting` with `pkgfmt.Extract` into `.staging/<job>/tree` (want = the document's `Entries`) → `installing`: re-check the final path is absent, `MkdirAll` its parent inside the root, rename `.staging/<job>/tree` (binary) or `.staging/<job>/files` (model) onto it → build `Record` → `OnInstalled(record)`; an error renames the tree back into staging and fails `install.record_failed` → remove the remaining staging, release the reservation, report `done` with `Result{Path: <absolute final path>, Files}`.
  - `type Record struct { JobID, PackageID, Kind, Category, Name, Version, Digest, Path string; Files []RecordFile; InstalledAt time.Time }`, `type RecordFile struct { RelPath string; Size int64; SHA256 string; Executable bool }` (binary: the archive entries; model: the manifest files; `Digest` = `pkgfmt.PackageDigest` of the **manifest** files, i.e. the archive file for a binary). `OnInstalled` is a no-op in this phase; Phase 4's ledger plugs in.
  - Cancel/removal: a job absent from the document cancels its worker, waits for it, removes `.staging/<job>` and releases its reservation. Terminal outcomes are reported until the job leaves the document. First `Apply` after start removes every `.staging/<id>` not in the document, in both install dirs.

- [ ] **Step 1:** Write against a fake source built from Phase 3 Task 3's handler (or a minimal `httptest` server): `TestCopyRefusesHashMismatchNothingInstalled`, `TestInstallRefusesExistingFinalPath` (a pre-existing `models/chat/qwen3/` with a foreign file: job fails, foreign file untouched), `TestReservationPreventsOvercommit` (injected `Free` 100 GiB: 60 GiB job runs, 39 GiB job fails `install.no_space` without writing), `TestCopyResumesAfterRestartWithRange` (close the installer mid-file, a new one on the same dirs with the same document resumes; the source sees one range request), `TestCancelRemovesStaging`, `TestInstallerStartupRemovesOnlyOrphanStaging`, `TestBinaryCopyExtractsAndRenames` (tar.gz package lands under `bin/llama.cpp/b6100/` with its exec bit; the archive is gone), `TestModelCopyRenamesFiles`, `TestQueuedBeyondLocalConcurrency` (cap 1: second job reports `queued` until the first ends), `TestRecordFailureRollsBack` (an `OnInstalled` error leaves no final path).
- [ ] **Step 2:** Run `cd server-agent && go test ./internal/install/` — expect FAIL.
- [ ] **Step 3:** Implement; attach `Sample.Install`.
- [ ] **Step 4:** Run Step 2, `go test ./internal/agent/ ./internal/archtest/...`, `GOOS=windows go vet ./...` — expect PASS.
- [ ] **Step 5:** Commit `feat(agent): reserve, extract and atomically install copied packages`.

### Task 6: Portal — copy targets and copy-job creation

**Files:**
- Create: `BE/portal/service_storage_copies.go`, `BE/portal/service_storage_copies_test.go`
- Modify: `BE/portal/api.go` + `api_tracing_gen.go`, `BE/gateway/error_map.go`

**Interfaces:**
- Consumes: Phase 1 `authorizeServer`, `ListServers`; Phase 2 `authorizeStorageCatalog`, `storageStatus`, `storageSafetyMargin`, `releaseQueuedStorageJobs`, `s.sealSecret`, `LANResolutionOf`, `agentCertRow`; Task 2 `storageTargetStatus`.
- Produces:
  - `type copyPath struct { Host string; Port int; TLS bool; ServerName string; RequesterAddrs []string; Mesh bool }` and `func (s *Service) copyNetworkPath(ctx context.Context, src, dst routing.AIServer) (copyPath, error)` per Global Constraints (`Port` = the source's reported `listen_port`; `ServerName` = the source's certificate domain when `TLS`).
  - `CopyTargetDTO { ServerID, Name string; Eligible bool; Reason string; Fits *bool; FreeBytes, RequiredBytes int64 }` and `func (s *Service) CopyTargets(ctx, principal auth.Token, storageID, packageID string) ([]CopyTargetDTO, error)` — every server `ListServers` returns for the caller; `Reason` one of `copy.target_not_configured` (no `storage_target` declared or no install caps), `copy.kind_not_configured`, `copy.no_network_path`, `copy.space_unknown`, `copy.space_insufficient`, `copy.already_running`.
  - `CreateCopyJobsRequest { TargetServerIDs []string }` (1..32, deduplicated), `CopyJobResultDTO { TargetServerID string; Job *StorageJobDTO; ErrorCode string }`, `func (s *Service) CreateCopyJobs(ctx, principal auth.Token, storageID, packageID string, req CreateCopyJobsRequest) ([]CopyJobResultDTO, error)` — source not visible → `ErrServerNotFound`; package not `ready` (incl. `missing`) → `ErrStoragePackageNotReady` (409, `storage.package_not_ready`); per target: `authorizeServer` failure → `server.not_found`, then the `CopyTargets` reasons; for each accepted target a `copy` job **queued** with `PackageSnapshot`, `BytesTotal`, `InitiatedBy`, a fresh 32-byte secret sealed; then the storage policy pass (Task 8) and `releaseQueuedStorageJobs` for the source and every target.
  - Required bytes: `size + unpacked + storageSafetyMargin(size + unpacked)` against the newest ≤ 10 min disk sample listing `install_binaries`/`install_models`.

- [ ] **Step 1:** Write `TestCreateCopyJobsAuthorizationTriple` (target the caller does not manage → that result `server.not_found` and no job; a storage-only target → `server.not_found`; source invisible → whole call `ErrServerNotFound`; viewer-only on the source + manager of the target → job queued with `InitiatedBy` = caller), `TestCreateCopyJobsRefusesNotReadyAndMissing`, `TestCreateCopyJobsSpaceCheck` (fits exactly with the margin; 1 byte short → `copy.space_insufficient`; no sample → `copy.space_unknown`), `TestCopyNetworkPathPrefersMesh`, `TestCopyNetworkPathLANNeedsTLS` (LAN + no TLS → `copy.no_network_path`; both loopback → ok plaintext), `TestCopyTargetsEligibility`, `TestCreateCopyJobsDedupesRunning`.
- [ ] **Step 2:** Run `cd gateway/backend && go test ./internal/portal/ -run 'CreateCopyJobs|CopyNetworkPath|CopyTargets'` — expect FAIL.
- [ ] **Step 3:** Implement; register the new codes.
- [ ] **Step 4:** Run Step 2 and the full portal package — expect PASS.
- [ ] **Step 5:** Commit `feat(portal): copy targets and copy-job creation`.

### Task 7: Portal — grants and copies in the documents, queue release, outcomes, cancel, expiry

**Files:**
- Modify: `BE/portal/service_storage_document.go`, `BE/portal/service_storage_document_test.go`, `BE/portal/service_storage_jobs.go` (cancel gate, sweeper), `BE/portal/service_storage_catalog.go` (`DeleteStoragePackage` cancels copies), `BE/portal/service_storage_copies.go`

**Interfaces:**
- Produces:
  - `AgentTransferDocument` adds, for running copy jobs: on the **source** a grant (files from `PackageSnapshot`, `RequesterAddrs` from `copyNetworkPath`, `secret_sha256`, `expires_at`); on the **target** a copy (package spec, entries and unpacked bytes from the snapshot, source endpoint, the opened secret, `expires_at`). A job whose path cannot be derived is omitted from both documents (derivation stays read-only); the sweeper fails it.
  - `releaseQueuedStorageJobs` counts running copies and HF imports against the source's cap and running copies against the target's cap; a released copy gets `StartStorageJob(at, expiresAt = at + CopyGrantTTL)`; both documents are pushed.
  - `recordCopyOutcome` — accepted only from the job's **target**; done → job done with `ResultJSON` (installed path, files); failed/cancelled → job finished with the code; both documents pushed; a released slot runs `releaseQueuedStorageJobs` for source and target.
  - `CancelStorageJob` for a copy: allowed for the source's storage manager or a caller passing `authorizeServer(target)`.
  - `DeleteStoragePackage` first cancels the package's queued/running copies (`copy.package_deleted`).
  - `SweepStorageJobs` additionally fails running copies past `expires_at` (`copy.grant_expired`), copies whose path can no longer be derived (`copy.no_network_path`), and any active job whose source or target server no longer exists (`job.server_deleted`).

- [ ] **Step 1:** Write `TestTransferDocumentCarriesGrantAndCopy` (the secret's plaintext only in the target's document, its hash only in the source's; files and hashes from the snapshot, not the current package row), `TestCopyQueueHonorsSourceAndTargetCaps` (source cap 2 with one HF import running: one copy released, one queued; target cap 1), `TestRecordCopyOutcomeOnlyFromTarget`, `TestCancelCopyByTargetManager`, `TestDeletePackageCancelsCopies`, `TestSweepExpiresGrantAndFailsOrphans`.
- [ ] **Step 2:** Run `go test ./internal/portal/ -run 'GrantAndCopy|CopyQueue|CopyOutcome|CancelCopy|DeletePackageCancels|SweepExpires'` — expect FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Run Step 2 and full portal/gateway packages — expect PASS.
- [ ] **Step 5:** Commit `feat(portal): copy grants, queue release, outcomes and cancel`.

### Task 8: Portal — NetBird policy family `op-gw-storage-<id>`

**Files:**
- Create: `BE/portal/service_netbird_storage_policies.go`, `BE/portal/service_netbird_storage_policies_test.go`
- Modify: `BE/portal/service_netbird_policies.go` (call the new pass beside `reconcileRPCPoliciesWith` in the fleet pass; extend the managed-family list so neither family deletes the other's policies), `BE/portal/service_storage_copies.go` (synchronous pass before release)

**Interfaces:**
- Consumes: the pattern of `service_netbird_rpc_policies.go` (`desiredRPCRules` :152, `desiredRPCPolicyRequest` :198, `rpcPolicyMatches` :222, `reconcileRPCPoliciesWith` :269, `existingRPCPolicies` :360, `applyRPCPolicy` :383).
- Produces:
  - `const StoragePolicyPrefix = "op-gw-storage-"`, `const StorageCopyPolicyLinger = 24 * time.Hour`.
  - `type storageRule struct { SourceGroupID string; Port string }`, `func desiredStorageRules(jobs []routing.StorageJob, servers map[string]routing.AIServer, ports map[string]int, now time.Time) map[string][]storageRule` (keyed by storage server id; mesh-path copy jobs only; queued, running, or `FinishedAt` within the linger; deduplicated, sorted).
  - `func desiredStoragePolicyRequest(storage routing.AIServer, rules []storageRule) netbird.PolicyRequest`, `func storagePolicyMatches(p netbird.Policy, rules []storageRule) bool`, `func (s *Service) reconcileStoragePoliciesWith(ctx context.Context, ncfg netbird.Config, servers []routing.AIServer, policies []netbird.Policy)`, `func (s *Service) reconcileStoragePolicies(ctx context.Context)` — only while `manage_policies` is on; a store error skips the pass (never deletes on a failed read); policies of servers without rules are deleted.

- [ ] **Step 1:** Write `TestDesiredStorageRulesLinger` (finished 23 h ago kept, 25 h ago dropped, LAN-path jobs excluded, two jobs from one target → one rule), `TestStoragePolicyRequestShape` (accept, TCP, unidirectional, target group → storage group, the listen port only, managed description), `TestReconcileStoragePoliciesCreatesUpdatesDeletes` (with the fake NetBird client the RPC policy tests use), `TestStorageAndRPCFamiliesDoNotDeleteEachOther`, `TestCreateCopyJobsRunsPolicyPassFirst`.
- [ ] **Step 2:** Run `go test ./internal/portal/ -run 'StorageRules|StoragePolic|FamiliesDoNotDelete|PolicyPassFirst'` — expect FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Run Step 2 and the full portal package — expect PASS.
- [ ] **Step 5:** Commit `feat(portal): managed NetBird policies for storage copies with a 24 h linger`.

### Task 9: Endpoints and portal UI — copy dialog, job views on both server kinds

**Files:**
- Create: `FE/components/CopyPackageDialog.tsx`, `FE/components/CopyPackageDialog.test.tsx`
- Modify: `BE/gateway/portal_storage_endpoints.go`, `BE/gateway/portal_storage_endpoints_test.go`, `BE/gateway/portal_server_endpoints.go` (`handlePortalServerItem` :59 — a `storage-jobs` branch), `BE/portal/service_storage_jobs.go`, `BE/portal/api.go` + `api_tracing_gen.go`, `FE/api/storage.ts`, `FE/api.ts`, `FE/components/StorageCatalogSection.tsx`, `FE/components/StorageJobsSection.tsx`, `FE/components/ServerList.tsx` (AI-section row action `copyJobs`), `FE/i18n.ts`

**Interfaces:**
- Produces:
  - `func (s *Service) ServerStorageJobs(ctx, principal auth.Token, serverID string, active bool, limit int) ([]StorageJobDTO, error)` — `authorizeServer`; jobs whose target is the server.
  - Routes: `GET /api/portal/storage-servers/{id}/packages/{pkg}/copy-targets`, `POST /api/portal/storage-servers/{id}/packages/{pkg}/copies` (200 with the per-target results), `GET /api/portal/servers/{id}/storage-jobs?active=1&limit=N` (progress overlaid from the registry).
  - FE: `listCopyTargets`, `createCopyJobs`, `listServerStorageJobs`; `CopyPackageDialog` props `{ serverId; pkg: StoragePackage; open; onClose(); onDone() }` — target list with checkboxes, a fits / does-not-fit indicator with free vs required bytes, disabled rows with the German reason, per-target result after submit; catalog row action "Auf KI-Server kopieren" for every viewer on `ready` packages; `StorageJobsSection` `scope: 'storage' | 'server'` (the AI server's copy jobs), copy phases `queued`, `transferring`, `verifying`, `extracting`, `installing` with labels.

- [ ] **Step 1:** Write endpoint tests `TestCopyTargetsEndpoint`, `TestCreateCopiesEndpointPerTargetResults`, `TestServerStorageJobsEndpointGate`; FE tests: dialog lists eligible and ineligible targets with reasons, sends selected ids, shows per-target errors; jobs section in `server` scope calls `listServerStorageJobs`.
- [ ] **Step 2:** Run `cd gateway/backend && go test ./internal/gateway/ -run 'CopyTargets|CreateCopies|ServerStorageJobs'` and `cd gateway/frontend && npx vitest run src/components/CopyPackageDialog.test.tsx src/components/StorageJobsSection.test.tsx src/components/StorageCatalogSection.test.tsx` — expect FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Run Step 2, full backend portal/gateway packages, frontend `npm test`, `build`, `lint`, `format:check` — expect PASS.
- [ ] **Step 5:** Commit `feat(portal): copy dialog and copy-job views`.

### Task 10: Extend `e2e:storage` with copies

**Files:**
- Modify: `gateway/e2e/playwright.storage.config.ts` (second agent: install dirs in a temp dir, `storage_max_concurrent_transfers: 1`), `gateway/e2e/e2e-storage/storage.spec.ts`

**Interfaces:**
- Produces scenarios: copy the uploaded model and the `.tar.gz` binary to the AI agent through the dialog; both jobs reach `done`; the files exist under the temp install dirs (binary extracted with its exec bit); a second copy queues behind the first; cancelling a running large copy leaves no `.staging` entry; overwriting a stored file on the storage disk and copying again fails with `copy.source_changed`.

- [ ] **Step 1:** Extend the spec.
- [ ] **Step 2:** Run `cd gateway/e2e && npm run e2e:storage` — expect PASS locally.
- [ ] **Step 3:** Commit `test(e2e): copy packages between two local agents`.

### Task 11: Architecture documentation for Phase 3

**Files:**
- Modify: `docs/architecture/cross-cutting/storage-servers.md` (copy jobs: authorization, grant/copy entries, the pull and verification, staging, extraction, atomic rename, reservation, network path and transport rule, queueing, bandwidth, cancel/restart, progress), `docs/architecture/09-architecture-decisions.md` (**ADR-135** the target pulls under a per-job secret bound to package, requester and expiry, verifies against the gateway catalog, stages inside the install dir and renames atomically; **ADR-136** storage copy reachability is a gateway-managed NetBird family with a 24 h linger), `docs/architecture/cross-cutting/networking-mesh.md` (new section `## 13. Storage copy policies (op-gw-storage)` after §12, with anchor links fixed), `docs/architecture/06-runtime-view.md` (a "copy a package onto an AI server" scenario), `docs/architecture/cross-cutting/security-auth-rbac.md` (copy authorization triple, cancel gate), `docs/architecture/cross-cutting/agent-runtime-manager.md` §7 (`storage_target`, counts), `docs/architecture/cross-cutting/certificates-tls.md` (the storage listener as a second consumer of the server leaf; target verification with the trust store), `docs/architecture/reference/api-surface.md` + `openapi.yaml` (copy routes, document grant/copy fields), `docs/architecture/11-risks-and-technical-debt.md` (spec §6 accepted residuals: storage-computed upload hash, compromised gateway with opt-in), `docs/architecture/cross-cutting/architecture-tests.md` (`internal/install`)

- [ ] **Step 1:** Write the docs.
- [ ] **Step 2:** Run `make lint-docs` — expect PASS.
- [ ] **Step 3:** Commit `docs: copy jobs, storage policies and their security model`.
