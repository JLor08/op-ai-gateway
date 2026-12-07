# Storage servers — Phase 2 (catalog, storage role, upload, Hugging Face import) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** An operator who manages a storage server can fill it — chunked, resumable multi-file upload through the portal and Hugging Face import executed by the storage agent — into a gateway-held catalog whose SHA-256s are the trust anchor, see live progress and the persisted job history, delete packages, and see catalog drift as `missing`.

**Architecture:** The gateway derives one **transfer document** per agent (desired state: upload sessions, HF list requests, HF imports, deletes), delivered exactly like the runtime-config document (WS push frame `transfer_config` with ETag, `GET /api/agent/v1/transfers` as the authoritative poll backstop, on-disk cache); the agent reports progress, results and HF listings upward in `transfer_report` (WS frame or `POST /api/agent/v1/transfer-report`), and its package inventory and storage capabilities ride the telemetry sample. Upload bytes are the only gateway→agent data path: the browser PUTs sequential chunks to the gateway, which streams each one to the storage agent's new **storage listener**, authenticated by the session's secret whose hash alone is in the document. New agent packages: `pkgfmt` (names, archive inspection), `resumable` (append-only file with persisted SHA-256 state), `diskspace` (free space, reservations), `transfer` (document source, driver, report), `storage` (storage role).

**Tech Stack:** Go (`gateway/backend` module `op-ai-gateway`, `server-agent` module `op-ai-server-agent`; stdlib `archive/zip`, `archive/tar`, `compress/gzip`, `crypto/sha256` + `encoding.BinaryMarshaler` state, `os.Root`; gopsutil v4 `disk`), SQLite + Postgres + memory store, React/TypeScript/MUI, Playwright (local-only suite).

**Spec:** `docs/superpowers/specs/2026-12-07-storage-servers-design.md` (§5.1 effective role, §5.3, §5.4, §5.5 "gateway as a caller" and transport security, §5.7 for ingest jobs, §5.9 storage keys, §5.10 storage half, §8 archives / name prefill / history / drift). Builds on Phase 1 (`docs/superpowers/plans/2026-12-07-storage-servers-phase1.md`): `authorizeStorageServer`, `StorageVisibleServerIDs`, `AIServer.HasRole`, `Config.StorageBinariesDir/StorageModelsDir`, `sample.Disk` / `routing.DiskSample` with kinds `storage_binaries`/`storage_models`. All four phases ship in one pull request.

Abbreviations: BE = `gateway/backend/internal`, FE = `gateway/frontend/src`, SA = `server-agent/internal`.

## Global Constraints

- One agent version for the branch: Phase 1 set `Version = "0.28.0"`; every feature added here is `Since: "0.28.0"`; no further bump.
- Migration **128** (re-check the highest number on `origin/main` before finalizing). ADRs **ADR-133** and **ADR-134** (re-check likewise; serial PRs collide).
- Jobs are desired state in the transfer document, never commands; a job stays in its agent's document until the gateway records its terminal outcome, and the agent keeps reporting a terminal outcome until the job leaves the document. No bad answer may tear anything down: every non-200 transfer-document answer keeps the last known-good document (the runtime-config rule, agent-runtime-manager §8.1); the gateway never serves a document it did not derive (derivation failure = 500 / no push).
- The gateway stores no upload bytes: one chunk at a time, `StorageUploadChunkBytes = 8 << 20`, body capped at that size, streamed, never buffered whole. Chunks are sequential per file (`offset` must equal the bytes already received; an exact re-send of the last chunk is a no-op 200).
- Names: kind `binary`|`model`; category exactly `chat`, `embedding`, `reranker`, `image`, `asr`, `tts`, `other` (mirrors `routing.ModelRole`, `BE/routing/model_role.go:21-43`); `name`, `version` and every `rel_path` segment are safe segments: `[A-Za-z0-9._-]{1,128}`, no leading dot, not `.`/`..`, no trailing dot, not a Windows reserved device name (`CON`, `PRN`, `AUX`, `NUL`, `COM1`–`COM9`, `LPT1`–`LPT9`, any case, with or without extension); `rel_path` ≤ 8 segments joined by `/`, ≤ 512 bytes. Validated at the gateway **and** in the agent with identical test vectors.
- Archives: `zip` and `tar.gz` only (file suffix `.zip` / `.tar.gz`). Accepted entries: regular files and directories; refused: symlinks, hard links, devices, FIFOs, sparse entries, absolute or non-`filepath.IsLocal` paths, duplicates and file/directory conflicts compared case-insensitively; limits 10 000 entries and 32 GiB uncompressed (counted while decompressing, never trusted from headers). Owner-execute bit → mode 0755, else 0644.
- Storage layout (agent-computed, never received): `<storage_binaries_dir>/<name>/<version>.zip|.tar.gz`, `<storage_models_dir>/<category>/<name>/<rel_path>`, staging `<dir>/.staging/<job-id>/`, local manifests `<dir>/.catalog/<package-id>.json`. All file operations go through an `os.Root` anchored at the storage dir (the `SA/runtime/logfile_open_other.go` discipline).
- Transport rule (§5.5): the storage listener serves TLS with the agent's gateway-issued leaf when `cert_dir` holds one; otherwise it serves plaintext and accepts a connection only when both its local and remote address are NetBird mesh (`100.64.0.0/10`) or both are loopback. The gateway dials plaintext only to a mesh or loopback address; a LAN address requires TLS (`storage.no_secure_path`).
- The Hugging Face token is read from the environment variable named by `storage_hf_token_env` at each use; it never appears in a document, report, sample, log line or error; `Authorization` is dropped on any redirect that changes host.
- New agent config keys are file/env only (no flag form), added to the golden `server-agent/testdata/server-agent.config.jsonc`, `buildAgentConfigJSON` (`BE/gateway/agent_binaries.go:401`), `buildServerAgentConfig` (`FE/components/AgentTokenSection.tsx:77`) and `server-agent/README.md`.
- Job history is never pruned. Safety margin for every space check: `max(1 GiB, size/50)` (gateway `storageSafetyMargin`, agent `diskspace.SafetyMargin`).
- UI German with English i18n (both in `FE/i18n.ts`).
- Repo pitfalls: golangci-lint `fmt --diff` + `run` per Go module (gofumpt, gocritic); `go generate` for `BE/tracing/routingstore_gen.go` and `BE/portal/api_tracing_gen.go` after interface changes; frontend `npm run format:check`, no ES2023 lib calls (`findLast`, `toSorted`, …), no `toBeInstanceOf(Blob)`; typed errors for capitalised German messages; Postgres store subtests need `OP_AI_GATEWAY_TEST_POSTGRES_DSN` (Task 1); run `go test ./internal/archtest/...` in both modules yourself after new packages/imports; the agent imports nothing from the gateway; Windows code paths testable on Linux (`GOOS=windows go vet ./...`).
- Commits in English with substantive bodies, no AI co-author trailer. `docs/implementation-status.md` updated after each task.

## Review Focus

1. **A browser that loses the response to a chunk and re-sends it, or an agent restarted mid-upload,** must end with exactly the uploaded bytes and the SHA-256 of a single pass — no duplicated or missing chunk. Pinned by Task 8 `TestUploadResendOfLastChunkIsIdempotent` and `TestUploadResumesAfterAgentRestart`.
2. **A hostile archive** (symlink, `../x`, `/etc/x`, `A.dll` + `a.dll`, `lib` file + `lib/x`, a zip bomb whose headers lie) never enters the catalog and leaves no file outside staging. Pinned by Task 2 `TestInspectRefusesHostileArchives` and Task 8 `TestUploadInvalidArchiveFailsJobAndCleansStaging`.
3. **A principal who may see a storage server through a storage-access provision** can list its catalog but cannot upload, import, delete or cancel (they see the server, so they get `ErrStorageManageForbidden`, 403, not a 404), and a stranger gets 404 on every route. Pinned by Task 10 `TestCatalogVisibleButNotManageable`.
4. **A catalogued file deleted or truncated on the storage disk** turns the package `missing` and back to `ready` when the file returns; an agent that has not reported an inventory since the gateway started flips nothing. Pinned by Task 10 `TestDriftMarksMissingAndRestores` and `TestDriftWaitsForFirstInventory`.
5. **The Hugging Face token never leaves the storage server**, also not across a redirect to a CDN host. Pinned by Task 9 `TestHFRedirectDropsAuthorization` and `TestHFTokenNeverInReport`.

---

### Task 1: Store — catalog, jobs, transfer capabilities (migration 128)

**Files:**
- Create: `BE/routing/storage_catalog.go`, `BE/routing/storage_catalog_test.go`, `BE/routing/memory_storage_catalog.go`, `BE/store/sqlite_storage_catalog.go`
- Modify: `BE/store/migrate.go` (append 128), `BE/routing/store.go` (embed the new interface in `Store` beside Phase 1's `ServerRolesStore`), `BE/routing/memory_store.go` (server delete cascade), `BE/tracing/routingstore_gen.go` (regenerated)
- Test: `BE/store/storage_catalog_conformance_test.go`, `BE/store/sqlite_migration_test.go`

**Interfaces:**
- Produces (package `routing`):
  - Consts `StorageKindBinary = "binary"`, `StorageKindModel = "model"`; `StorageArchiveZip = "zip"`, `StorageArchiveTarGz = "tar.gz"`; package states `StoragePackageIngesting|Ready|Failed|Deleting|Missing` (`"ingesting"`, `"ready"`, `"failed"`, `"deleting"`, `"missing"`); job kinds `StorageJobUpload = "upload"`, `StorageJobHFImport = "hf_import"`, `StorageJobStorageDelete = "storage_delete"`, `StorageJobCopy = "copy"`, `StorageJobInstalledDelete = "installed_delete"` (the last two are used from Phases 3/4); job states `StorageJobQueued|Running|Done|Failed|Cancelled`.
  - `var StorageModelCategories = []string{"chat", "embedding", "reranker", "image", "asr", "tts", "other"}`; `func ValidStorageSegment(s string) bool`; `func ValidStorageRelPath(p string) bool`; `func ValidStorageCategory(c string) bool`.
  - `type StoragePackage struct { ID, ServerID, Kind, Category, Name, Version, ArchiveFormat, Source, HFRepo, HFRevision, State, Error, EntriesJSON, CreatedBy string; SizeBytes, UnpackedBytes int64; Files []StoragePackageFile; CreatedAt, UpdatedAt time.Time }` (`Source`: `upload`|`huggingface`).
  - `type StoragePackageFile struct { RelPath string; Size int64; SHA256, HFPath string }`.
  - `type StorageJob struct { ID, Kind, State, InitiatedBy, SourceServerID, TargetServerID, PackageID, PackageSnapshot, SecretSealed, ErrorCode, ErrorMessage, ResultJSON string; BytesTotal int64; CreatedAt time.Time; StartedAt, FinishedAt, ExpiresAt *time.Time }` — `PackageSnapshot` is the package's JSON at job creation (kind/category/name/version/files with hashes) so history survives package deletion; no FK on `package_id`.
  - `type TransferCapabilities struct { ServerID, StorageJSON, InstallJSON string; UpdatedAt time.Time }`.
  - `type StorageCatalogStore interface` with: `CreateStoragePackage(ctx, StoragePackage) error` (`ErrStoragePackageExists` on the unique key `(server_id, kind, category, name, version)`), `StoragePackage(ctx, id string) (StoragePackage, error)`, `StoragePackagesByServer(ctx, serverID string) ([]StoragePackage, error)`, `SetStoragePackageReady(ctx, id string, files []StoragePackageFile, entriesJSON string, sizeBytes, unpackedBytes int64) error` (replaces files), `SetStoragePackageState(ctx, id, state, errMsg string) error`, `DeleteStoragePackage(ctx, id string) error`, `CreateStorageJob(ctx, StorageJob) error`, `StorageJob(ctx, id string) (StorageJob, error)`, `StartStorageJob(ctx, id string, at time.Time, expiresAt *time.Time) error` (queued → running only), `FinishStorageJob(ctx, id, state string, at time.Time, errCode, errMsg, resultJSON string) error` (non-terminal → terminal only, clears `secret_sealed`; `ErrStorageJobFinished` otherwise), `SetStorageJobSecret(ctx, id, sealed string) error`, `StorageJobsByServer(ctx, serverID string, active bool, limit int) ([]StorageJob, error)` (source **or** target, newest first; `active` = queued+running), `ActiveStorageJobs(ctx) ([]StorageJob, error)`, `UpsertTransferCapabilities(ctx, serverID string, storageJSON, installJSON *string, at time.Time) error` (nil leaves a column), `TransferCapabilities(ctx, serverID string) (TransferCapabilities, bool, error)`.
  - Sentinels `ErrStoragePackageNotFound`, `ErrStoragePackageExists`, `ErrStorageJobNotFound`, `ErrStorageJobFinished`.

- [ ] **Step 1:** Write `TestValidStorageSegmentVectors` (accept `llama.cpp`, `b6100-cuda`, `Q4_K_M`; refuse ``, `.`, `..`, `.hidden`, `a/b`, `a\b`, `con`, `NUL.txt`, `com7`, `trailing.`, 129×`a`, `ä`), `TestValidStorageRelPathVectors` (accept `a/b/c.gguf`; refuse `a//b`, `/a`, `a/../b`, 9 segments, 513 bytes) and `TestValidStorageCategory`. Keep these vectors byte-identical to Task 2's agent table.
- [ ] **Step 2:** Write conformance tests (all drivers): `TestConformanceStoragePackageLifecycle` (create ingesting → duplicate key `ErrStoragePackageExists` → ready with files round-trip ordered by `rel_path` → state missing → delete removes files), `TestConformanceStorageJobTransitions` (start only from queued; finish only once, second → `ErrStorageJobFinished`; finish clears the secret; `StorageJobsByServer` matches source and target, active filter, newest first, limit), `TestConformanceTransferCapabilities` (nil column untouched), `TestConformanceStorageCascadeOnServerDelete` (packages and capabilities go, jobs stay), and the 64-bit round trip of `SizeBytes = 200 << 30` on Postgres (ADR-005).
- [ ] **Step 3:** Run `cd gateway/backend && go test ./internal/routing/ ./internal/store/ -run 'Storage|TransferCapabilities'` — expect FAIL (undefined).
- [ ] **Step 4:** Implement migration 128 `storage_catalog`: tables `storage_packages` (FK `server_id` → `ai_servers` cascade, unique key above, `size_bytes`/`unpacked_bytes` bigint), `storage_package_files` (FK cascade, unique `(package_id, rel_path)`), `storage_jobs` (no FKs; index `(source_server_id, created_at)`, `(target_server_id, created_at)`, `(state)`), `server_transfer_capabilities` (`server_id` PK, FK cascade, `storage_json`/`install_json text not null default ''`). SQL via the dialect seam, memory implementation, embed in `routing.Store`, regenerate tracing wrappers.
- [ ] **Step 5:** Run the Step 3 command with `OP_AI_GATEWAY_TEST_POSTGRES_DSN` set, plus `go test ./internal/store/...` — expect PASS on SQLite, Postgres, memory.
- [ ] **Step 6:** Commit `feat(store): storage catalog, storage jobs and transfer capabilities`.

### Task 2: Agent — `pkgfmt`: package names and archive inspection

**Files:**
- Create: `SA/pkgfmt/names.go`, `SA/pkgfmt/names_test.go`, `SA/pkgfmt/archive.go`, `SA/pkgfmt/archive_test.go`
- Modify: `SA/archtest/arch_test.go` (allowlist map :45-106: `"internal/pkgfmt": {}`)

**Interfaces:**
- Produces (package `pkgfmt`, stdlib only):
  - `KindBinary`, `KindModel`, `FormatZip = "zip"`, `FormatTarGz = "tar.gz"`, `Categories`, `func ValidSegment(string) bool`, `func ValidRelPath(string) bool`, `func ValidCategory(string) bool`, `func ValidPackageID(string) bool` (`^[a-z0-9-]{1,64}$`), `func ArchiveExt(format string) string` (`.zip`/`.tar.gz`, "" otherwise).
  - `type Limits struct { MaxEntries int; MaxUnpackedBytes int64 }`, `var DefaultLimits = Limits{MaxEntries: 10000, MaxUnpackedBytes: 32 << 30}`.
  - `type Entry struct { Path string `json:"path"`; Size int64 `json:"size"`; CRC32 uint32 `json:"crc32,omitempty"`; SHA256 string `json:"sha256,omitempty"`; Executable bool `json:"executable,omitempty"`; Dir bool `json:"dir,omitempty"` }`, `type Listing struct { Format string; Entries []Entry; UnpackedBytes int64 }`.
  - `func Inspect(path, format string, lim Limits) (Listing, error)` — streams every entry through a size-capped reader, computing SHA-256 per file; `*ArchiveError{Code string}` with codes `archive.format`, `archive.corrupt`, `archive.symlink`, `archive.special_file`, `archive.unsafe_path`, `archive.duplicate`, `archive.too_many_entries`, `archive.too_large`. Entry paths are returned slash-separated and cleaned; directories carry `Dir`.

- [ ] **Step 1:** Write `TestSegmentVectorsMatchGateway` with Task 1's vectors, `TestValidPackageID`, `TestArchiveExt`.
- [ ] **Step 2:** Write `TestInspectRefusesHostileArchives` — table building zip and tar.gz fixtures in `t.TempDir()`: symlink → `archive.symlink`; tar hard link, char device, FIFO → `archive.special_file`; `../x`, `/x`, `C:\x`, `a/../../b` → `archive.unsafe_path`; `A.dll`+`a.dll`, and `lib` (file) + `lib/x` → `archive.duplicate`; 10 001 entries → `archive.too_many_entries`; a zip whose header claims 1 KiB but inflates to `MaxUnpackedBytes+1` (use a small `Limits` in the test) → `archive.too_large`; truncated gzip → `archive.corrupt`. Plus `TestInspectListsEntriesWithHashesAndExecBit` (zip and tar.gz with an executable and a plain file: SHA-256s equal `sha256.Sum256` of the contents, `Executable` set only for mode 0755, `UnpackedBytes` = sum of file sizes).
- [ ] **Step 3:** Run `cd server-agent && go test ./internal/pkgfmt/` — expect FAIL.
- [ ] **Step 4:** Implement. Zip: `zip.OpenReader`, refuse `f.Mode()&fs.ModeSymlink` and any non-regular non-dir mode; tar: `tar.NewReader(gzip.NewReader)`, accept `TypeReg`, `TypeRegA` (legacy) and `TypeDir` only. Duplicate detection on `strings.ToLower(cleaned)` plus every parent prefix of every file.
- [ ] **Step 5:** Run Step 3 and `go test ./internal/archtest/...` — expect PASS.
- [ ] **Step 6:** Commit `feat(agent): package name rules and archive inspection`.

### Task 3: Agent — `resumable` file and `diskspace` reservations

**Files:**
- Create: `SA/resumable/file.go`, `SA/resumable/file_test.go`, `SA/diskspace/diskspace.go`, `SA/diskspace/diskspace_test.go`
- Modify: `SA/archtest/arch_test.go` (`"internal/resumable": {}`, `"internal/diskspace": {}`)

**Interfaces:**
- Produces:
  - `resumable.OpenIn(root *os.Root, rel string) (*File, error)` — opens or creates `rel` for append; when `rel + ".state"` exists (JSON `{offset, sha256}` with the marshalled `sha256` digest state, base64), truncates the data to that offset and restores the digest; otherwise starts at 0. Methods `Offset() int64`, `Write(p []byte) (int, error)`, `Checkpoint() error` (fsync data, then atomic write of the state file via a dot-temp in the same directory + rename), `Sum() string` (hex SHA-256 of bytes 0..Offset), `Close() error`; `resumable.RemoveIn(root *os.Root, rel string) error` (data + state).
  - `diskspace.Free(path string) (uint64, error)` (gopsutil `disk.Usage(path).Free`), `diskspace.VolumeOf(path string) string` (longest matching mount point of `disk.Partitions(false)`, cached 5 min — the rule Phase 1's disk collector uses; if Phase 1 left that helper unexported in `SA/collector/disk.go`, move it here and have the collector call it, adding `internal/collector → internal/diskspace` to the allowlist), `diskspace.SafetyMargin(size int64) int64` = `max(1<<30, size/50)`.
  - `type Reservations struct` with `NewReservations(free func(string) (uint64, error), volumeOf func(string) string) *Reservations`, `Reserve(jobID, dir string, bytes int64) error` (fails with `ErrInsufficientSpace` when `free(dir) - Σ other reservations on VolumeOf(dir) < bytes + SafetyMargin(bytes)`), `Update(jobID string, remaining int64)`, `Release(jobID string)`.

- [ ] **Step 1:** Write `TestResumableResumeTruncatesToCheckpoint` (write 3 MiB, checkpoint at 2 MiB, write 1 MiB more, close without checkpoint, reopen → `Offset()==2 MiB`, append the rest, `Sum()` equals the one-pass hash), `TestResumableStateWriteIsAtomic` (a stale `.state.tmp*` left in the dir is ignored), `TestResumableRejectsStateBeyondFile` (state offset > file size → starts over at 0), `TestResumableStaysInsideRoot` (`rel` with `..` fails).
- [ ] **Step 2:** Write `TestReservationsPreventOvercommit` (free 100 GiB on one volume: job A reserves 60 GiB ok, job B 39 GiB refused with `ErrInsufficientSpace` because of the margin, B on another volume ok; `Release(A)` then B ok), `TestSafetyMargin` (1 GiB floor, 2 % above 50 GiB), `TestFreeAndVolumeOfReal` against `t.TempDir()`.
- [ ] **Step 3:** Run `cd server-agent && go test ./internal/resumable/ ./internal/diskspace/` — expect FAIL.
- [ ] **Step 4:** Implement (digest state via `encoding.BinaryMarshaler` on `sha256.New()`).
- [ ] **Step 5:** Run Step 3, `GOOS=windows go vet ./...`, archtest — expect PASS.
- [ ] **Step 6:** Commit `feat(agent): resumable hashed files and disk-space reservations`.

### Task 4: Agent — storage settings, `storage_role`, the `storage` sample block, an exported leaf holder

**Files:**
- Modify: `SA/config/config.go` (`Config` :123, `fileConfig` :477-524, `Load` :623-670, `Validate` :1240), `SA/config/config_test.go`, `server-agent/testdata/server-agent.config.jsonc`, `server-agent/README.md` (table :43-86), `BE/gateway/agent_binaries.go` (`buildAgentConfigJSON` :401), `FE/components/AgentTokenSection.tsx` (`buildServerAgentConfig` :77), `SA/sample/sample.go` (`Sample` :18-102), `SA/sample/sample_test.go`, `SA/agent/features.go` (registry + const), `SA/agent/features_test.go`, `SA/proxy/proxy.go` (beside `certHolder` :123)

**Interfaces:**
- Produces:
  - `Config.StorageListen string` (`storage_listen` / `OP_AGENT_STORAGE_LISTEN`, bind host), `StorageListenPort int` (`storage_listen_port` / `OP_AGENT_STORAGE_LISTEN_PORT`, default **8700**, 1..65535), `StorageHFTokenEnv string` (`storage_hf_token_env` / `OP_AGENT_STORAGE_HF_TOKEN_ENV`, an env var **name**, validated `^[A-Za-z_][A-Za-z0-9_]*$`), `StorageHFEndpoint string` (`storage_hf_endpoint` / `OP_AGENT_STORAGE_HF_ENDPOINT`, default `https://huggingface.co`, must be absolute http(s)), `StorageMaxConcurrentTransfers int` (`storage_max_concurrent_transfers` / `OP_AGENT_STORAGE_MAX_CONCURRENT_TRANSFERS`, default 2, 1..16), `StorageMaxTransferMbps int` (`storage_max_transfer_mbps` / `OP_AGENT_STORAGE_MAX_TRANSFER_MBPS`, Mbit/s, default 0 = unlimited, ≥ 0). `func (c Config) StorageConfigured() bool` (either storage dir set). `func (c Config) TransferCachePath() string` = `filepath.Join(filepath.Dir(c.RuntimeCachePath), "server-agent-transfers.cache.json")`.
  - `sample.StorageCaps { BinariesDir bool `json:"binaries_dir"`; ModelsDir bool `json:"models_dir"`; ListenPort int `json:"listen_port"`; Listening bool `json:"listening"`; TLS bool `json:"tls"`; HFTokenConfigured bool `json:"hf_token_configured"`; MaxConcurrentTransfers int `json:"max_concurrent_transfers"`; MaxTransferMbps int `json:"max_transfer_mbps"` }`, `sample.StoragePackageInventory { PackageID string `json:"package_id"`; Files []StorageFileInventory `json:"files"` }`, `sample.StorageFileInventory { RelPath string `json:"rel_path"`; Size int64 `json:"size"` }` (−1 = missing); `Sample.Storage *StorageCaps `json:"storage,omitempty"``, `Sample.StorageInventory *[]StoragePackageInventory `json:"storage_inventory,omitempty"`` (nil = unchanged since the last delivery, `[]` = none — the `Binaries` convention, sample.go:94-98).
  - `FeatureStorageRole = "storage_role"`, registry entry `Since: "0.28.0"` (static, like every feature: the registry is marshalled once, `features.go` `capabilitiesTemplate`; whether a storage dir is configured travels in `Sample.Storage`).
  - `proxy.LeafHolder` with `func NewLeafHolder(certDir string) *LeafHolder`, `Reload() error`, `GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error)`, `Loaded() bool` — a thin exported wrapper over `certHolder` so `main.go` can hand a `GetCertificate` func to `internal/storage` without that package importing `internal/proxy`.

- [ ] **Step 1:** Write `TestLoadStorageServerSettings` (file, env, defaults: port 8700, endpoint `https://huggingface.co`, concurrency 2, mbps 0) and `TestValidateRejectsBadStorageSettings` (port 0, concurrency 17, mbps −1, token env `1BAD`, endpoint `ftp://x` — each error names its setting); add all six keys to the golden, README, `buildAgentConfigJSON` and `buildServerAgentConfig` so the three drift guards stay green.
- [ ] **Step 2:** Write `TestSampleStorageWireShape` (exact field names, `storage_inventory` omitted when nil, `[]` when empty) and extend `TestSampleMarshalMatchesWireContract`'s mirror structs; `TestFeaturesDeclareStorageRole`; `TestLeafHolderReloadAndGetCertificate` (no leaf → `Loaded()==false`, error from `GetCertificate`; after writing a self-signed pair into the dir and `Reload()` → loaded).
- [ ] **Step 3:** Run `cd server-agent && go test ./internal/config/ ./internal/sample/ ./internal/agent/ ./internal/proxy/` and `cd gateway/backend && go test ./internal/gateway/ -run AgentConfig` and the frontend `AgentTokenSection.test.tsx` — expect FAIL.
- [ ] **Step 4:** Implement (no flag form; `resolveTrimmed`/`resolveInt`, config.go :890-948).
- [ ] **Step 5:** Run the Step 3 commands — expect PASS.
- [ ] **Step 6:** Commit `feat(agent): storage-server settings, storage_role and the storage sample block`.

### Task 5: Agent — the transfer document: source, frames, driver, report path

**Files:**
- Create: `SA/transfer/document.go`, `SA/transfer/source.go`, `SA/transfer/source_test.go`, `SA/transfer/driver.go`, `SA/transfer/driver_test.go`
- Modify: `SA/client/ws.go` (field block :39-133, `readLoop` :608-640, connect hook in `maybeDial` ~:529-600), `SA/client/ws_test.go`, `SA/client/client.go` (beside `PostRuntimeReport` :99), `SA/client/client_test.go`, `SA/agent/agent.go` (interfaces :553-760, `Deps` :1139, `NewFromDeps` :1221, `Run` :1317-1460), `SA/agent/agent_test.go`, `SA/archtest/arch_test.go` (`"internal/transfer": {"internal/gwapi"}`; `internal/agent` gains `internal/transfer`)

**Interfaces:**
- Produces (package `transfer`):
  - `const GatewayFeature = "storage_transfers"`. Phase consts `PhaseQueued`, `PhaseTransferring`, `PhaseVerifying`, `PhaseExtracting`, `PhaseInstalling`, `PhaseDone`, `PhaseFailed`, `PhaseCancelled` (spec §5.7 strings).
  - `type Document struct { ETag string `json:"etag"`; Storage *StorageSection `json:"storage,omitempty"`; Target *TargetSection `json:"target,omitempty"` }`; `type StorageSection struct { Uploads []UploadSession `json:"uploads"`; HFLists []HFListRequest `json:"hf_lists"`; HFImports []HFImport `json:"hf_imports"`; Deletes []PackageDelete `json:"deletes"` }` (Phase 3 adds `Grants`); `type TargetSection struct{}` (Phase 3 fills it).
  - `type PackageSpec struct { ID, Kind, Category, Name, Version, ArchiveFormat string; Files []FileSpec }` (JSON snake_case: `id`, `kind`, `category`, `name`, `version`, `archive_format`, `files`); `type FileSpec struct { RelPath string `json:"rel_path"`; Size int64 `json:"size"`; SHA256 string `json:"sha256,omitempty"` }`.
  - `type UploadSession struct { JobID string `json:"job_id"`; SecretSHA256 string `json:"secret_sha256"`; Package PackageSpec `json:"package"`; ExpectedSHA256 map[string]string `json:"expected_sha256,omitempty"` }` (keyed by `rel_path`).
  - `type HFListRequest struct { RequestID, Repo, Revision string }`, `type HFImport struct { JobID string; Package PackageSpec; Repo, Commit string; Files []HFFileSpec }`, `type HFFileSpec struct { Path, RelPath string; Size int64; LFSSHA256, BlobID string }`, `type PackageDelete struct { JobID, PackageID string }` (snake_case JSON).
  - `type Report struct { Jobs []JobReport `json:"jobs"`; HFLists []HFListResult `json:"hf_lists,omitempty"` }`; `type JobReport struct { JobID, Phase string; BytesDone, BytesTotal, RateBPS int64; CurrentFile, ErrorCode, ErrorMessage string; Result *JobResult }`; `type JobResult struct { Files []FileSpec `json:"files,omitempty"`; Entries json.RawMessage `json:"entries,omitempty"`; UnpackedBytes int64 `json:"unpacked_bytes,omitempty"`; Path string `json:"path,omitempty"` }` (`Entries` is the marshalled `[]pkgfmt.Entry`, so `transfer` stays independent of `pkgfmt`; `Path` is used from Phase 3). `type HFListResult struct { RequestID, Commit, ErrorCode, ErrorMessage string; Files []HFFileSpec; Truncated bool }`. Error messages are short English diagnostics, never a path, URL or token.
  - `type GatewaySource struct` — `NewGatewaySource(gatewayURL, token string, client *http.Client, cachePath string, cacheKey []byte) *GatewaySource`, `Load(ctx) (Document, bool, error)`, `ApplyPushed(raw []byte) (Document, bool, error)`; modelled line by line on `runtime.GatewaySource` (`SA/runtime/config_client.go:169-430`): body-field ETag as `If-None-Match`, every non-200 returns last-known-good with `changed=false` and nil error, cache loaded at construction before any gateway contact, atomic 0600 cache write (`writeFileAtomic` pattern :96), 404 latch logged once per streak. `cacheKey` is unused until Phase 3 seals copy secrets.
  - `type Consumer interface { Apply(doc Document); Report() Report }`; `type Driver struct` — `NewDriver(src *GatewaySource, gate func(context.Context) bool, consumers ...Consumer) *Driver`, `Sync(ctx context.Context, pushed json.RawMessage)` (nil = fetch over HTTP; applies to every consumer when `changed || !applied`, the runtime driver's rule), `Report() (json.RawMessage, bool)` (merged, marshalled, `false` when empty), `Applied() bool`.
- Transport: `client.WSSender.TransferUpdates() <-chan json.RawMessage` (latest-wins buffered(1) with its own drain-then-send mutex, a `nil` wake on every (re)connect — exactly `wakeRuntimeConfig` :256), `case "transfer_config"` in `readLoop`; `(*WSSender).PostTransferReport(ctx, raw json.RawMessage) error` (frame `transfer_report`, no dial, not cached — modelled on `PostRuntimeLog` :458); `(*client.Client).PostTransferReport` → `POST /api/agent/v1/transfer-report`.
- Agent: `Deps.Transfers transferDriver` (`interface { Sync(ctx context.Context, pushed json.RawMessage); Report() (json.RawMessage, bool) }`); `Run` gains a `transferWake` case and a 60 s poll ticker driving `triggerTransferSync` (single-flight with one owed trailing sync carrying the last wake's payload — copy `triggerRuntimeSync`/`runRuntimeSyncs` :1608-1680), and a 1 s report ticker posting `Report()` when non-empty through whichever poster implements `PostTransferReport`. The gate passed to `NewDriver` is `a.gatewayDeclares(ctx, transfer.GatewayFeature)` (:2285).

- [ ] **Step 1:** Write source tests against `httptest`: `TestTransferSourceConditionalGet` (304 keeps the doc, `If-None-Match` carries the body etag), `TestTransferSourceNon200KeepsLastKnownGood` (404, 500, garbage body, transport error: unchanged doc, nil error), `TestTransferSourceCacheLoadedBeforeContact`, `TestTransferSourceApplyPushedMalformedKeepsDoc`, `TestTransferSourceUnknownFieldsTolerated`.
- [ ] **Step 2:** Write driver tests: `TestTransferDriverGateOffDoesNothing`, `TestTransferDriverAppliesAfterRestartWithSameETag` (cached doc, same etag from gateway → consumers still applied once), `TestTransferDriverMergesReports`.
- [ ] **Step 3:** Write transport tests: `TestWSTransferConfigLatestWins`, `TestWSTransferNilWakeOnConnect`, `TestWSUnknownFrameStillIgnored`, `TestClientPostTransferReportPath`; agent test `TestRunTriggersTransferSyncOnWakeAndPostsReport` with fakes.
- [ ] **Step 4:** Run `cd server-agent && go test ./internal/transfer/ ./internal/client/ ./internal/agent/` — expect FAIL.
- [ ] **Step 5:** Implement; archtest entries.
- [ ] **Step 6:** Run Step 4 plus `go test ./internal/archtest/...` and `GOOS=windows go vet ./...` — expect PASS.
- [ ] **Step 7:** Commit `feat(agent): transfer document delivery and transfer reports`.

### Task 6: Gateway — transfer document endpoint and push, report ingest, capabilities ingest

**Files:**
- Create: `BE/portal/service_storage_document.go`, `BE/portal/service_storage_document_test.go`, `BE/gateway/agent_transfers.go`, `BE/gateway/agent_transfers_test.go`, `BE/gateway/storage_progress.go`, `BE/gateway/storage_progress_test.go`
- Modify: `BE/gateway/agent_features.go` (:88 `gatewayAgentFeatures`), `BE/gateway/agent_stream.go` (read loop :149-235), `BE/gateway/agent_stream_registry.go` (beside `NotifyRuntimeConfig` :301), `BE/gateway/server.go` (agent route table :1954-1965; `Server` fields beside `runtimePush` :917; start the sweeper with the other background loops), `BE/gateway/agent_ingest.go` (`agentTelemetryRequest` :44-132, `ingestTelemetrySample` :2255 near `writeBackBinaries` :2486), `BE/portal/service.go` (hook setter beside `SetRuntimeConfigChangedHook` ~:709), `BE/portal/api.go` + `api_tracing_gen.go`

**Interfaces:**
- Consumes: Task 1 store; Task 5 wire names (must match byte for byte).
- Produces:
  - `const storageTransfersFeature = "storage_transfers"` on the gateway list; portal consts `AgentFeatureStorageRole = "storage_role"`.
  - Portal DTOs mirroring Task 5's JSON: `AgentTransferDocumentDTO`, `AgentStorageSectionDTO`, `AgentPackageSpecDTO`, `AgentFileSpecDTO`, `AgentUploadSessionDTO`, `AgentHFListRequestDTO`, `AgentHFImportDTO`, `AgentHFFileSpecDTO`, `AgentPackageDeleteDTO`; report types `AgentTransferReport`, `AgentTransferJobReport`, `AgentTransferJobResult`, `AgentHFListResult`.
  - `func (s *Service) AgentTransferDocument(ctx context.Context, serverID string) (AgentTransferDocumentDTO, error)` — derives from `ActiveStorageJobs` whose **source** is `serverID` (running uploads → `uploads` with `secret_sha256` = hex SHA-256 of the opened secret; running HF imports → `hf_imports`; running storage deletes → `deletes`) plus the volatile HF list requests (Task 12); `storage` present only when the server has the storage role; ETag = digest over the canonical JSON with `etag` empty (model `agentRuntimeConfigETag`, `BE/portal/service_runtime.go:4581`). A store error is returned, never an empty document.
  - `func (s *Service) SetTransferDocumentChangedHook(fn func(serverID string))`; `func (s *Service) transferDocumentChanged(serverID string)` called by every portal write that changes a document.
  - `func (s *Service) RecordTransferReport(ctx context.Context, serverID string, rep AgentTransferReport) error` — drops entries whose job is unknown, finished, or does not name `serverID` in the role that reports it (source for upload/hf_import/storage_delete); dispatches terminal results per kind to the handlers Tasks 10–12 add (`recordUploadOutcome`, `recordHFImportOutcome`, `recordStorageDeleteOutcome`), each finishing the job and calling `transferDocumentChanged`.
  - `func (s *Service) RecordTransferCapabilities(ctx context.Context, serverID string, storageJSON, installJSON *string) error` (writes only on change, keeps an in-memory last-written digest per server).
  - `type StorageAgentStatusDTO struct { Effective bool; Declared bool; BinariesDir, ModelsDir, Listening, TLS, HFTokenConfigured bool; ListenPort, MaxConcurrentTransfers, MaxTransferMbps int }` and `func (s *Service) storageStatus(ctx, srv routing.AIServer) StorageAgentStatusDTO` — `Effective` = role carried ∧ agent declared `storage_role` ∧ caps present ∧ (BinariesDir ∨ ModelsDir).
  - Gateway: `handleAgentTransfers` (`GET /api/agent/v1/transfers`, `Cache-Control: no-store`, `ETag`, 304, 500 `transfers.read_failed` on derivation error — copy `handleAgentRuntimeConfig` :35-130), `handleAgentTransferReport` (`POST /api/agent/v1/transfer-report`, body ≤ `maxAgentFrameBytes`), both in the agent route table on both muxes; `case "transfer_report"` in the stream read loop (malformed → skip, keep streaming); `func (s *Server) PushTransferDocument(serverID string)` + `pushTransferDocumentPass` on a second `runtimeConfigPusher` instance `transferPush` (gate: agent declared `storage_role`; Phase 3 adds `storage_target`); `func (r *AgentStreamRegistry) NotifyTransferDocument(serverID string, payload json.RawMessage) int` (frame `transfer_config`); `func (s *Server) ingestTransferReport(ctx context.Context, serverID string, raw json.RawMessage) error`.
  - `agentTelemetryRequest.Storage *json.RawMessage `json:"storage"`` validated into `agentStorageCaps` (port 1..65535, concurrency 1..16, mbps ≥ 0; invalid → ignored, sample kept) and `StorageInventory *[]agentStoragePackageInventory `json:"storage_inventory"`` (≤ 10 000 packages, ≤ 4 096 files each; handed to Task 10's `RecordStorageInventory`).
  - `storageProgressRegistry` — `Set(serverID string, rep portal.AgentTransferJobReport, now time.Time)` (clamps rates and sizes ≥ 0, `CurrentFile` ≤ 512 bytes, computes `ETASeconds` from rate), `Get(jobID string) (StorageJobProgressDTO, bool)`, `LastReport(jobID string) (time.Time, bool)`, `Forget(jobID string)`; `StorageJobProgressDTO { Phase string; BytesDone, BytesTotal, RateBPS int64; ETASeconds *int64; CurrentFile string; UpdatedAt time.Time }` (JSON snake_case).
  - Sweeper: `func (s *Server) runStorageSweeper(ctx context.Context)` every 30 s calling `s.Portal.SweepStorageJobs(ctx, now, s.storageProgress.LastReport)`; `func (s *Service) SweepStorageJobs(ctx context.Context, now time.Time, lastReport func(jobID string) (time.Time, bool))` fails running agent-driven jobs silent for `StorageJobSilentTimeout = 10 * time.Minute` (measured from `max(started_at, last report)`) with `job.agent_silent`; uploads use `StorageUploadIdleTimeout = 24 * time.Hour` since the last relayed chunk (Task 11 records it) with `upload.expired`.

- [ ] **Step 1:** Write portal tests: `TestAgentTransferDocumentDerivesStorageEntries` (rows for a running upload, a queued HF import, a running HF import, a running delete on server S and one running upload on server T: S's document holds exactly its running entries, no secret plaintext, the hash matches), `TestAgentTransferDocumentETagStable` (same rows → same etag; one changed row → different), `TestAgentTransferDocumentStoreErrorIsError`, `TestRecordTransferReportIgnoresForeignAndFinishedJobs`, `TestSweepFailsSilentJob` (`StorageJobSilentTimeout` boundary ±1 s), `TestSweepExpiresIdleUpload`.
- [ ] **Step 2:** Write gateway tests: `TestAgentTransfersEndpointConditional` (200 + ETag, 304, 500 static body on derivation error, no-store), `TestAgentTransferReportPostAndFrame` (both paths reach `RecordTransferReport` and the progress registry), `TestPushTransferDocumentOnlyToDeclaringAgent`, `TestGatewayDeclaresStorageTransfers`, `TestIngestStorageCapsValidated`, `TestProgressRegistryClampsAndETA`.
- [ ] **Step 3:** Run `cd gateway/backend && go test ./internal/portal/ ./internal/gateway/ -run 'TransferDocument|TransferReport|Sweep|AgentTransfers|PushTransfer|StorageTransfers|StorageCaps|ProgressRegistry'` — expect FAIL.
- [ ] **Step 4:** Implement; wire the hook in the same place `SetRuntimeConfigChangedHook` is wired to `PushRuntimeConfig`; regenerate `api_tracing_gen.go`.
- [ ] **Step 5:** Run Step 3, then full `./internal/portal/ ./internal/gateway/` — expect PASS.
- [ ] **Step 6:** Commit `feat(gateway): transfer document, transfer reports and storage capabilities`.

### Task 7: Agent — storage core: layout, manifests, inventory, deletes, staging hygiene

**Files:**
- Create: `SA/storage/server.go`, `SA/storage/layout.go`, `SA/storage/layout_test.go`, `SA/storage/catalog.go`, `SA/storage/catalog_test.go`, `SA/storage/server_test.go`
- Modify: `SA/agent/agent.go` (`Deps` + `collectOnce` :2799 beside `a.binaries.pending()` :3077), `server-agent/main.go` (build after the runtime driver ~:323, before `agent.NewFromDeps` :351), `SA/archtest/arch_test.go` (`"internal/storage": {"internal/pkgfmt", "internal/resumable", "internal/diskspace", "internal/transfer", "internal/sample"}`; `main` gains it)

**Interfaces:**
- Consumes: Tasks 2, 3, 5.
- Produces (package `storage`):
  - `type Options struct { BinariesDir, ModelsDir, ListenHost string; ListenPort int; HFTokenEnv, HFEndpoint string; MaxConcurrent, MaxTransferMbps int; GetCertificate func(*tls.ClientHelloInfo) (*tls.Certificate, error); LeafLoaded func() bool; Now func() time.Time }`.
  - `func New(opts Options) (*Server, error)` (opens an `os.Root` per configured dir, creates `.staging` and `.catalog`), `(*Server) Apply(doc transfer.Document)` (implements `transfer.Consumer`), `(*Server) Report() transfer.Report`, `(*Server) Caps() *sample.StorageCaps`, `(*Server) PendingInventory() (*[]sample.StoragePackageInventory, func())` (delta-on-change with a delivered callback — the `binaryInventory.pending` contract, `SA/agent/binaries.go:901`), `(*Server) ResendInventory()`, `(*Server) Close()`.
  - `func packageDir(kind, category, name, version string) (root string, rel string, err error)` in `layout.go` — validates every segment with `pkgfmt` and returns the root (`binaries`/`models`) and the relative path; never accepts a path from the document.
  - Local manifest `catalogEntry { ID, Kind, Category, Name, Version, ArchiveFormat string; Files []catalogFile; Entries json.RawMessage; UnpackedBytes int64 }` with `catalogFile { RelPath string; Size int64; SHA256 string; MTimeNS int64 }` (size and mtime recorded at finalize — Phase 3 serves without re-hashing while both still match) at `.catalog/<id>.json` (atomic write inside the root).
  - Deletes: a `PackageDelete` removes only the manifest's files, then empty directories up to `<category>/<name>` (models) or `<name>` (binaries), then the manifest; an unknown package id reports done (idempotent). Reports `PhaseDone` / `PhaseFailed` (`storage.delete_failed`).
  - Inventory: rescan every 5 min and after every finalize/delete; reports every manifest with each file's current size (−1 missing).
  - Staging hygiene: on the **first** `Apply` after start (the cached document counts) remove every `.staging/<job-id>` whose job is not in the document; later, a job leaving the document removes its staging.

- [ ] **Step 1:** Write `TestPackageDirRefusesUnsafeSegments` and `TestPackageDirLayout` (binary → `binaries`, `llama.cpp/b6100.zip` via `pkgfmt.ArchiveExt`; model → `models`, `chat/qwen3`).
- [ ] **Step 2:** Write `TestInventoryReportsMissingAndTruncated` (two manifests, one file deleted, one truncated: sizes −1 and the new size; `PendingInventory` returns nil after delivery until something changes), `TestDeleteRemovesOnlyManifestFiles` (a foreign file in the package dir survives, the dir stays), `TestDeleteUnknownPackageIsDone`, `TestStorageStartupRemovesOnlyOrphanStaging` (staging of a job in the document survives the first Apply; an orphan goes), `TestCapsReflectConfig`.
- [ ] **Step 3:** Run `cd server-agent && go test ./internal/storage/` — expect FAIL.
- [ ] **Step 4:** Implement; attach `Sample.Storage` (every sample when `StorageConfigured()`) and `Sample.StorageInventory` in `collectOnce`; resend inventory on reconnect and on the report ticker like `resendBinaries` (:1461); in `main.go` build the Task 5 `transfer.Driver` (cache at `cfg.TransferCachePath()`) when at least one consumer exists — in this phase only when `cfg.StorageConfigured()` — and pass it as `Deps.Transfers`.
- [ ] **Step 5:** Run Step 3, `go test ./internal/agent/ ./internal/archtest/...`, `GOOS=windows go vet ./...` — expect PASS.
- [ ] **Step 6:** Commit `feat(agent): storage layout, local catalog, inventory and deletes`.

### Task 8: Agent — the storage listener and upload sessions

**Files:**
- Create: `SA/storage/listener.go`, `SA/storage/listener_test.go`, `SA/storage/upload.go`, `SA/storage/upload_test.go`
- Modify: `SA/storage/server.go` (start/stop the listener, `ReloadCert`), `SA/agent/agent.go` (call registered cert reloaders after a changed cert sync, `syncCert` :1728), `server-agent/main.go`

**Interfaces:**
- Consumes: Task 3 `resumable`, `diskspace`; Task 2 `Inspect`; Task 4 `LeafHolder`.
- Produces:
  - `(*Server) Start(ctx context.Context) error` — binds `ListenHost:ListenPort`; host resolution like the router (§4.6): explicit `storage_listen`, else `proxy.DeriveBindHost(cert_dir)` (resolved in `main.go`), else all interfaces with a Warn naming `storage_listen`. TLS (min 1.2, `GetCertificate`) when `LeafLoaded()`; else plaintext behind `meshOrLoopbackOnly(net.Listener)`, which closes any accepted connection whose local and remote IPs are not both in `100.64.0.0/10` or both loopback. `(*Server) ReloadCert()` restarts a plaintext listener as TLS once a leaf loads. Caps report `Listening`, `TLS`.
  - Upload API (bearer = the session secret, compared as SHA-256 against `secret_sha256` in constant time): `GET /v1/uploads/{job}` → `{"files":[{"rel_path","received_bytes","complete"}],"state":"receiving|finalizing|done|failed","error_code"}`; `PUT /v1/uploads/{job}/files/{index}?offset=N` with body ≤ `8 << 20` → `{"received_bytes","complete"}`. Errors (JSON `{code}`): 404 `upload.session_unknown`, 401 `upload.unauthorized`, 409 `upload.offset_mismatch` (body carries `received_bytes`), 413 `upload.chunk_too_large`, 409 `upload.size_exceeded`, 507 `upload.no_space`.
  - Session lifecycle: on Apply of a new session reserve `Σ sizes` on the target dir (`Reservations`, failure → job failed `upload.no_space`); each file streams into `.staging/<job>/files/<rel_path>` through `resumable.OpenIn`, checkpointing after every chunk; a complete file is checked against `ExpectedSHA256[rel_path]` (mismatch → `upload.hash_mismatch`); a binary archive is `pkgfmt.Inspect`ed (failure → the archive error code); when all files are complete: rename into the layout (refuse an existing destination, `storage.package_path_exists`), write the manifest, release the reservation, report `PhaseDone` with `Result{Files, Entries, UnpackedBytes}`. Progress (`PhaseTransferring`, received/total) in every report while receiving. A failed session deletes its staging and keeps reporting `PhaseFailed` until it leaves the document.

- [ ] **Step 1:** Write `TestUploadResendOfLastChunkIsIdempotent` (send chunk 0, re-send chunk 0 → 200 same `received_bytes`; send a different-length chunk at offset 0 → 409 with `received_bytes`), `TestUploadResumesAfterAgentRestart` (new `Server` on the same dirs with the same document continues at the checkpoint; final SHA-256 equals one pass), `TestUploadRejectsWrongSecretAndUnknownSession`, `TestUploadMultiFileModelPackage` (two files; ready only after both; layout under `models/<cat>/<name>/`), `TestUploadExpectedHashMismatchFails`, `TestUploadInvalidArchiveFailsJobAndCleansStaging` (a zip with `../x` → `archive.unsafe_path`, nothing under `binaries/`, staging gone), `TestUploadNoSpaceFailsAtSessionStart` (injected `free`).
- [ ] **Step 2:** Write `TestPlaintextListenerRefusesLANPeer` (wrap a listener whose accepted conns report `192.168.1.5` → closed; `127.0.0.1` pair → served; `100.64.1.2` pair → served) and `TestTLSListenerServesWithLeaf`.
- [ ] **Step 3:** Run `cd server-agent && go test ./internal/storage/` — expect FAIL.
- [ ] **Step 4:** Implement (bounded `http.MaxBytesReader`, server timeouts: read header 10 s, idle 60 s, no global write timeout).
- [ ] **Step 5:** Run Step 3, `go test ./internal/agent/`, `GOOS=windows go vet ./...` — expect PASS.
- [ ] **Step 6:** Commit `feat(agent): storage listener and resumable upload sessions`.

### Task 9: Agent — Hugging Face listing and import

**Files:**
- Create: `SA/storage/hf.go`, `SA/storage/hf_test.go`, `SA/storage/hfimport.go`, `SA/storage/hfimport_test.go`
- Modify: `SA/storage/server.go` (Apply/Report wiring, a worker per running import, at most `MaxConcurrent` concurrently — the gateway queues, this is defence in depth)

**Interfaces:**
- Produces:
  - `type hfClient struct { endpoint, tokenEnv string; http *http.Client }` with `List(ctx, repo, revision string) (commit string, files []transfer.HFFileSpec, truncated bool, err error)` — `GET {endpoint}/api/models/{repo}/revision/{revision}` for the commit `sha`, then `GET {endpoint}/api/models/{repo}/tree/{commit}?recursive=true&expand=true` following `Link: <…>; rel="next"` pagination, files only, capped at 2 000 (`truncated`); `lfs.oid` → `LFSSHA256`, `oid` → `BlobID`; and `download(ctx, repo, commit string, f transfer.HFFileSpec, dst *resumable.File, progress func(int64)) error` — `GET {endpoint}/{repo}/resolve/{commit}/{path}` with `Range: bytes=<offset>-` for LFS files (206 resumes; 200 restarts from 0), non-LFS files always from 0 with a SHA-1 git-blob check (`"blob <size>\x00" + content`).
  - Token: `os.Getenv(tokenEnv)` per request, `Authorization: Bearer` only when non-empty; `CheckRedirect` deletes `Authorization` whenever the redirect host differs from the original request's host; error messages and reports never contain the URL or the token. HTTP status → error codes `hf.not_found`, `hf.unauthorized` (401/403, gated repo or missing token), `hf.rate_limited`, `hf.unavailable`.
  - Repo/revision validation: repo `^([A-Za-z0-9][A-Za-z0-9._-]{0,95}/)?[A-Za-z0-9][A-Za-z0-9._-]{0,95}$`, revision `^[A-Za-z0-9._/-]{1,128}$` without `..` (invalid → `hf.invalid_repo`).
  - Import: verifies every file — LFS against `LFSSHA256` (mismatch `hf.hash_mismatch`), non-LFS against `BlobID` — and that each `RelPath` passes `pkgfmt.ValidRelPath`; reserves space; checkpoints every 64 MiB; finalizes like an upload (shared `finalizePackage`); reports progress ~1/s and `Result{Files}` with the computed SHA-256s.
  - HF list requests: run once per request id, result kept and reported until the request leaves the document.

- [ ] **Step 1:** Write against an `httptest` HF stub: `TestHFListResolvesCommitAndPaginates`, `TestHFListTruncatesAt2000`, `TestHFImportVerifiesLFSAndBlob` (one LFS, one non-LFS file; wrong blob id → `hf.hash_mismatch`), `TestHFImportResumesWithRange` (stub drops the connection mid-file; second attempt sends `Range` from the checkpoint; final hash correct), `TestHFRedirectDropsAuthorization` (stub on host A redirects to stub on host B; B sees no `Authorization`, A did), `TestHFTokenNeverInReport` (token `hf_SECRET`, stub answers 401 and 500 with the token echoed in the body: no report, error or log line captured via a test `slog` handler contains `hf_SECRET`), `TestHFInvalidRepoRefused`.
- [ ] **Step 2:** Run `cd server-agent && go test ./internal/storage/ -run HF` — expect FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Run Step 2 and the full `./internal/storage/` — expect PASS.
- [ ] **Step 5:** Commit `feat(agent): Hugging Face listing and verified, resumable import`.

### Task 10: Portal — catalog view, visibility, delete, drift, job list and cancel

**Files:**
- Create: `BE/portal/service_storage_catalog.go`, `BE/portal/service_storage_catalog_test.go`, `BE/portal/service_storage_jobs.go`, `BE/portal/service_storage_jobs_test.go`, `BE/gateway/portal_storage_endpoints.go`, `BE/gateway/portal_storage_endpoints_test.go`
- Modify: `BE/gateway/server.go` (register `/api/portal/storage-servers/` item handler beside Phase 1's list route), `BE/gateway/error_map.go`, `BE/portal/api.go` + `api_tracing_gen.go`

**Interfaces:**
- Consumes: Phase 1 `authorizeStorageServer`, `StorageVisibleServerIDs`; Task 6 hook, `storageStatus`, `RecordTransferReport` dispatch.
- Produces:
  - `func (s *Service) authorizeStorageCatalog(ctx, principal auth.Token, serverID string) (srv routing.AIServer, canManage bool, err error)` — storage role and visible (`StorageVisibleServerIDs`) else `ErrServerNotFound`; `canManage` from `authorizeStorageServer`.
  - `ErrStorageManageForbidden` (403, code `storage.manage_forbidden`) for a viewer attempting a manage action.
  - `StoragePackageDTO { ID, Kind, Category, Name, Version, ArchiveFormat, Source, HFRepo, HFRevision, State, Error string; SizeBytes, UnpackedBytes int64; Files []StoragePackageFileDTO; EntryCount int; CreatedAt time.Time }`, `StorageCatalogDTO { Packages []StoragePackageDTO; CanManage bool; Status StorageAgentStatusDTO }` (`HFTokenConfigured` zeroed for non-managers).
  - `func (s *Service) StorageCatalog(ctx, principal, serverID string) (StorageCatalogDTO, error)`.
  - `func (s *Service) DeleteStoragePackage(ctx, principal, serverID, packageID string) (StorageJobDTO, error)` — manage; package `ready`, `missing` or `failed` (else `ErrStoragePackageBusy`, 409); `failed` rows are deleted at once (nothing on disk); others → state `deleting`, job `storage_delete` running, document push; `recordStorageDeleteOutcome` deletes the row on done, restores the previous state on failure.
  - `func (s *Service) RecordStorageInventory(ctx, serverID string, inv []StorageInventoryEntry) error` — only `ready`/`missing` packages of that server are judged; all files present with catalog sizes → `ready`, else `missing`; unknown reported ids ignored; first call per server per gateway process marks the inventory as known (before that nothing flips).
  - `StorageJobDTO { ID, Kind, State, InitiatedBy, InitiatedByName, SourceServerID, TargetServerID, PackageID, ErrorCode, ErrorMessage string; Package json.RawMessage; BytesTotal int64; CreatedAt time.Time; StartedAt, FinishedAt *time.Time; Progress *StorageJobProgressDTO }` (`Progress` filled by the gateway endpoint from the registry).
  - `func (s *Service) StorageJobs(ctx, principal, serverID string, active bool, limit int) ([]StorageJobDTO, error)` — manage gate (limit default 50, max 500); `func (s *Service) CancelStorageJob(ctx, principal, jobID string) error` — manage gate on the job's source; queued/running → `cancelled`, document push; finished → `ErrStorageJobFinished` (409).
  - Routes (all under `requireWebScope(scopeGatewayUse)`): `GET /api/portal/storage-servers/{id}/packages`, `DELETE /api/portal/storage-servers/{id}/packages/{pkg}`, `GET /api/portal/storage-servers/{id}/jobs?active=1&limit=N`, `POST /api/portal/storage-jobs/{job}/cancel`.

- [ ] **Step 1:** Write service tests: `TestCatalogVisibleButNotManageable` (storage-provisioned viewer: catalog ok with `CanManage=false` and `HFTokenConfigured=false`; delete/cancel → `ErrStorageManageForbidden`; stranger: every call `ErrServerNotFound`; manager: all ok), `TestDeleteStoragePackageLifecycle` (ready → deleting + job; done outcome removes the row and keeps the job with its snapshot; failed outcome restores `ready`), `TestDeleteFailedPackageIsImmediate`, `TestDriftMarksMissingAndRestores`, `TestDriftWaitsForFirstInventory`, `TestDriftIgnoresIngestingAndDeleting`, `TestCancelStorageJob`.
- [ ] **Step 2:** Write endpoint tests `TestStorageCatalogEndpoint`, `TestStorageJobsEndpointOverlaysProgress`, `TestStorageCancelEndpointErrors` (403/404/409 mapping).
- [ ] **Step 3:** Run `cd gateway/backend && go test ./internal/portal/ ./internal/gateway/ -run 'Catalog|DeleteStoragePackage|DeleteFailedPackage|Drift|CancelStorageJob|StorageJobs|StorageCancel'` — expect FAIL.
- [ ] **Step 4:** Implement; register error codes.
- [ ] **Step 5:** Run Step 3 and the full portal/gateway packages — expect PASS.
- [ ] **Step 6:** Commit `feat(portal): storage catalog, package deletion, drift and job history`.

### Task 11: Portal + gateway — uploads (create, chunk relay, outcome), gateway reach, nginx

**Files:**
- Create: `BE/portal/service_storage_uploads.go`, `BE/portal/service_storage_uploads_test.go`, `BE/gateway/storage_listener_client.go`, `BE/gateway/storage_listener_client_test.go`
- Modify: `BE/gateway/portal_storage_endpoints.go`, `BE/portal/service_netbird_policies.go` (`activePortStrings` :218 / `activeAppPorts` :254), `gateway/deploy/nginx/locations.conf` (beside `/api/portal/chats` :216), `gateway/deploy/k8s/nginx-configmap.yaml` (:349), `gateway/deploy/nginx-config.test.sh`, `BE/portal/api.go` + `api_tracing_gen.go`

**Interfaces:**
- Consumes: Task 6 document/report plumbing; Task 8 listener API.
- Produces:
  - `CreateStorageUploadRequest { Kind, Category, Name, Version, ArchiveFormat string; Files []UploadFileRequest }`, `UploadFileRequest { RelPath string; Size int64; ExpectedSHA256 string }`; `StorageUploadDTO { JobID, PackageID string; ChunkBytes int64; Files []UploadFileRequest }`.
  - `func (s *Service) CreateStorageUpload(ctx, principal, serverID string, req CreateStorageUploadRequest) (StorageUploadDTO, error)` — manage; status `Effective` and the kind's dir configured (`storage.dir_not_configured`); binary: exactly one file whose `RelPath` is `<version>` + `ArchiveExt(format)` (the server sets it), model: 1..64 files, case-insensitively unique valid rel paths; sizes 1 B..1 TiB; expected hashes 64 lowercase hex or empty; free space from the newest telemetry sample within 10 min whose disk entry lists the dir kind (none → `storage.space_unknown`; short → `storage.space_insufficient`, both 409); a secure dial path exists (`storage.no_secure_path`); name collision with a non-failed package → `ErrStoragePackageExists` (409), a `failed` one is replaced. Creates package `ingesting` + job `upload` **running** with a 32-byte random secret sealed by `s.sealSecret` (`service_system_settings.go:2711`), pushes the document.
  - `StorageListenerTarget { BaseURL, ServerName, Secret string; TLS bool }` and `func (s *Service) StorageUploadTarget(ctx, principal, serverID, jobID string) (StorageListenerTarget, error)` — manage; job running upload on that server; `func (s *Service) storageDialAddress(srv routing.AIServer, caps StorageAgentStatusDTO) (host string, tls bool, err error)`: the server's `netbird_ip` when it is NetBird-enabled and known, else `LANResolutionOf(srv).Address` (`service_lan_address.go:90`); plaintext only to a mesh (`100.64.0.0/10`) or loopback address, else `storage.no_secure_path`; `ServerName` = the domain of the server's certificate row (`agentCertRow`, `service_agent_cert.go`).
  - `func (s *Service) NoteUploadChunk(jobID string, at time.Time)` (feeds the idle timeout) and `recordUploadOutcome` (done → `SetStoragePackageReady` with the reported files/entries, job done; failed → package `failed` with the error, job failed).
  - Gateway: `type storageListenerClient struct` — per `(ServerName, CA-bundle digest)` cached `*http.Transport` whose roots are the system pool plus `CertificateCABundlePEM`; `PutChunk(ctx, t StorageListenerTarget, jobID string, index int, offset int64, body io.Reader, n int64) (uploadChunkResult, error)` and `Status(ctx, t, jobID) (json.RawMessage, error)`.
  - Routes: `POST /api/portal/storage-servers/{id}/uploads` → create; `GET …/uploads/{job}` → listener status relayed; `PUT …/uploads/{job}/files/{index}?offset=N` → body wrapped in `http.MaxBytesReader(StorageUploadChunkBytes)`, streamed to the listener with `Content-Length`; listener 404 `upload.session_unknown` → 409 `storage.upload_pending` + `Retry-After: 1`; listener 409/413/507 relayed with their codes; dial failure → 502 `storage.agent_unreachable`.
  - NetBird: for a server with an effective storage role the `op-gw-access-<id>` policy also opens its reported `listen_port` (gateway → storage, needed for uploads under deny-by-default).
  - nginx: `location ~ ^/api/portal/storage-servers/[^/]+/uploads/ { client_max_body_size 9m; proxy_request_buffering off; proxy_pass $backend; }` in both configs (k8s with its static upstream).

- [ ] **Step 1:** Write service tests: `TestCreateStorageUploadValidates` (table: wrong kind dir, two files for a binary, duplicate `A.gguf`/`a.gguf`, bad hash, unknown space, insufficient space with margin, name exists vs failed replaced, LAN without TLS → `storage.no_secure_path`, loopback without TLS ok), `TestCreateStorageUploadPersistsAndPushes` (package ingesting, job running, secret sealed and not in the DTO, hook called), `TestStorageUploadTargetMeshThenLAN`, `TestRecordUploadOutcome` (done and failed), `TestUploadIdleExpiryUsesLastChunk`, `TestAccessPolicyIncludesStoragePort`.
- [ ] **Step 2:** Write gateway tests with a fake listener (`httptest.NewTLSServer` with a CA the test injects as the bundle): `TestUploadChunkStreamsWithoutBuffering` (an 8 MiB body reaches the listener with the right `offset` and bearer; peak heap growth well under the chunk size is not assertable — assert instead that the handler passes the request body reader through unbuffered via a counting reader), `TestUploadChunkTooLarge` (8 MiB + 1 → 413), `TestUploadPendingMapsToRetry`, `TestUploadServerNameVerified` (wrong `ServerName` → 502), and `nginx-config.test.sh` asserting the new location in both configs.
- [ ] **Step 3:** Run `cd gateway/backend && go test ./internal/portal/ ./internal/gateway/ -run 'StorageUpload|UploadChunk|UploadPending|UploadServerName|UploadOutcome|UploadIdle|AccessPolicyIncludesStoragePort'` and `bash gateway/deploy/nginx-config.test.sh` — expect FAIL.
- [ ] **Step 4:** Implement.
- [ ] **Step 5:** Run Step 3 and full portal/gateway packages — expect PASS.
- [ ] **Step 6:** Commit `feat(portal): chunked uploads relayed to the storage listener`.

### Task 12: Portal — Hugging Face listing and import, queued against the storage cap

**Files:**
- Create: `BE/portal/service_storage_hf.go`, `BE/portal/service_storage_hf_test.go`
- Modify: `BE/portal/service_storage_document.go` (list requests, queue release), `BE/gateway/portal_storage_endpoints.go`, `BE/portal/api.go` + `api_tracing_gen.go`

**Interfaces:**
- Produces:
  - Volatile list requests in a `ttlcache` (`BE/ttlcache`) on the `Service`, TTL 5 min: `HFListingRequest { Repo, Revision string }` (revision default `main`, same validation as Task 9), `HFListingDTO { RequestID, State, Repo, Revision, Commit, ErrorCode string; Files []HFFileDTO; Truncated bool }` (`State`: `pending|ready|failed`), `HFFileDTO { Path string; Size int64; LFS bool }`.
  - `func (s *Service) RequestHFListing(ctx, principal, serverID string, req HFListingRequest) (HFListingDTO, error)` (manage; `Effective` and models dir configured; adds to the document and pushes), `func (s *Service) HFListing(ctx, principal, serverID, requestID string) (HFListingDTO, error)`; report results land via `RecordTransferReport` and remove the request from the document.
  - `CreateHFImportRequest { RequestID, Category, Name string; Paths []string }`, `func (s *Service) CreateHFImport(ctx, principal, serverID string, req CreateHFImportRequest) (StorageJobDTO, error)` — manage; the listing must still be cached and `ready` (`storage.hf_listing_expired`); every path in it; `RelPath` = the HF path, validated; space check as uploads; package `ingesting` (`Source=huggingface`, `HFRepo`, `HFRevision`=commit), job `hf_import` **queued**.
  - `func (s *Service) releaseQueuedStorageJobs(ctx context.Context, serverID string) error` — runs on every outcome, on job creation and in the sweeper: starts queued agent-driven jobs of a storage server oldest first while its running HF imports are below `MaxConcurrentTransfers` from its caps (default 2 when unknown); uploads never count and never queue. Phase 3 extends the count to copies.
  - `recordHFImportOutcome` (done → package ready with reported SHA-256s; failed → package failed).
  - Routes: `POST /api/portal/storage-servers/{id}/hf/listings`, `GET …/hf/listings/{rid}`, `POST …/hf/imports`.

- [ ] **Step 1:** Write `TestHFListingRoundTrip` (request → document carries it → report result → DTO ready → request gone from the document), `TestHFListingExpires`, `TestCreateHFImportRequiresCachedListingAndKnownPaths`, `TestHFImportQueuedBeyondCap` (cap 2: third import stays queued; one outcome releases it; uploads unaffected), `TestRecordHFImportOutcome`, endpoint `TestHFEndpoints`.
- [ ] **Step 2:** Run `go test ./internal/portal/ ./internal/gateway/ -run 'HFListing|HFImport|HFEndpoints'` — expect FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Run Step 2 and full packages — expect PASS.
- [ ] **Step 5:** Commit `feat(portal): Hugging Face listing and queued import`.

### Task 13: Portal UI — storage API, chunked upload engine, upload dialog

**Files:**
- Create: `FE/api/storage.ts`, `FE/api/storage.test.ts`, `FE/api/storageUpload.ts`, `FE/api/storageUpload.test.ts`, `FE/components/storagePackageName.ts`, `FE/components/storagePackageName.test.ts`, `FE/components/StorageUploadDialog.tsx`, `FE/components/StorageUploadDialog.test.tsx`
- Modify: `FE/api.ts` (barrel re-exports — `arch.test.ts` forbids deep imports of `api/<module>`), `FE/api/transport.ts` (a raw-body PUT carrying the CSRF header if `request` cannot send a `Blob`), `FE/i18n.ts`

**Interfaces:**
- Consumes: Tasks 10–12 routes and JSON names.
- Produces:
  - `api/storage.ts`: types `StoragePackage`, `StorageCatalog`, `StorageAgentStatus`, `StorageJob`, `StorageJobProgress`, `HFListing`, `HFFile`; functions `getStorageCatalog`, `deleteStoragePackage`, `createStorageUpload`, `getStorageUploadStatus`, `putStorageUploadChunk`, `requestHFListing`, `getHFListing`, `createHFImport`, `listStorageJobs`, `cancelStorageJob`.
  - `api/storageUpload.ts`: `uploadStorageFiles(fetcher, serverId: string, upload: StorageUpload, files: File[], opts: { onProgress(p: { fileIndex: number; sent: number; total: number }): void; signal?: AbortSignal }): Promise<void>` — files in order; each starts at the status's `received_bytes`; sends `file.slice(offset, offset + chunk_bytes)`; on 409 `storage.upload_pending`, 502 or a network error retries with backoff 1 s doubling to 30 s, at most 10 attempts per chunk; on `storage.upload_offset_mismatch` re-reads the status and continues from it.
  - `storagePackageName.ts`: `packageNameFromArchive(fileName: string): { name: string; version: string; format: 'zip' | 'tar.gz' } | null` — `null` unless the name ends in `.zip`/`.tar.gz`; the stem splits at the first `-` or `_` followed by a digit or by `v`/`b` and a digit: `llama-b6100-bin-ubuntu-x64.zip` → `llama` / `b6100-bin-ubuntu-x64`; `sd-server-1.2.3.tar.gz` → `sd-server` / `1.2.3`; `audio.cpp.zip` → `audio.cpp` / `""`; `x.tgz` → `null`.
  - `StorageUploadDialog` props `{ serverId; status: StorageAgentStatus; open; onClose(); onDone() }`: kind toggle (Binary disabled without binaries dir, Model without models dir); binary: one archive file, name/version prefilled and editable; model: multiple files, category select (the seven categories, German labels), name; optional expected SHA-256 per file; per-file progress bars with rate; cancel calls `cancelStorageJob`.

- [ ] **Step 1:** Write `storagePackageName.test.ts` (the four cases above plus `.ZIP` upper case → `zip`), `storageUpload.test.ts` with a fake fetcher (resume from a non-zero `received_bytes`; retry after one 409 pending; offset mismatch resync; abort stops), `storage.test.ts` (paths and methods), `StorageUploadDialog.test.tsx` (binary prefill from `llama-b6100-bin-ubuntu-x64.zip`, model multi-file sends `files` with sizes, disabled kind with tooltip).
- [ ] **Step 2:** Run `cd gateway/frontend && npx vitest run src/api/storage.test.ts src/api/storageUpload.test.ts src/components/storagePackageName.test.ts src/components/StorageUploadDialog.test.tsx` — expect FAIL.
- [ ] **Step 3:** Implement (no `findLast`/`toSorted`; assert blobs by `type` + `size`, never `toBeInstanceOf(Blob)`).
- [ ] **Step 4:** Run Step 2, then `npm test`, `npm run build`, `npm run lint`, `npm run format:check` — expect PASS.
- [ ] **Step 5:** Commit `feat(portal-ui): chunked, resumable package upload`.

### Task 14: Portal UI — catalog, Hugging Face import, jobs, role state

**Files:**
- Create: `FE/components/StorageCatalogSection.tsx`, `FE/components/StorageCatalogSection.test.tsx`, `FE/components/HFImportDialog.tsx`, `FE/components/HFImportDialog.test.tsx`, `FE/components/StorageJobsSection.tsx`, `FE/components/StorageJobsSection.test.tsx`
- Modify: `FE/components/ServerList.tsx` (storage-section row actions ~:1075: `catalog`, `storageJobs`; `mode` union), `FE/i18n.ts`

**Interfaces:**
- Produces:
  - `StorageCatalogSection` props `{ server: PortalServer }`: banner "Auf dem Agent nicht konfiguriert" / "Not configured on the agent" when `!status.effective` (with which of declared/dirs is missing); binaries table and models grouped by category with size, source (`Upload` / `Hugging Face <repo>@<commit[:12]>`), state chips (`missing` → warning colour, tooltip "Dateien auf dem Storage-Server fehlen oder wurden verändert"), expandable SHA-256s; *Upload* and *Von Hugging Face importieren* only when `can_manage`; delete with confirm; HF token chip "HF-Token konfiguriert: ja/nein" for managers.
  - `HFImportDialog` props `{ serverId; status; open; onClose(); onDone() }`: repo + revision → `requestHFListing` then polls `getHFListing` every 1 s up to 60 s; file checkboxes with sizes; category + name (prefilled from the repo's last segment); import.
  - `StorageJobsSection` props `{ serverId: string; scope: 'storage' }` (Phase 3 adds `'server'`): active jobs polled every 1 s while any is active (phase, bytes, rate, ETA, current file, cancel), history (kind, package, user, result, error, timestamps) with "Mehr laden".

- [ ] **Step 1:** Write tests: catalog renders groups and the missing chip, hides manage actions for a viewer, shows the not-configured banner; HF dialog lists files after a pending→ready poll and sends the chosen paths; jobs section renders progress and stops polling when nothing is active.
- [ ] **Step 2:** Run `npx vitest run src/components/StorageCatalogSection.test.tsx src/components/HFImportDialog.test.tsx src/components/StorageJobsSection.test.tsx src/components/ServerList.test.tsx` — expect FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Run Step 2, `npm test`, `build`, `lint`, `format:check` — expect PASS.
- [ ] **Step 5:** Commit `feat(portal-ui): storage catalog, Hugging Face import and job views`.

### Task 15: Local end-to-end suite `e2e:storage` (upload and HF import)

**Files:**
- Create: `gateway/e2e/playwright.storage.config.ts`, `gateway/e2e/e2e-storage/storage.spec.ts`, `gateway/e2e/e2e-storage/hf-stub.ts`
- Modify: `gateway/e2e/package.json` (`"e2e:storage"`), `docs/architecture/cross-cutting/development-and-quality.md` (suite catalog: local-only, not in CI)

**Interfaces:**
- Consumes: everything above. Modelled on `playwright.rpc-cluster.config.ts` (memory gateway binary in `/tmp`, agent binary built to `/tmp/op-e2e-storage-agent`, ports fixed in the config).
- Produces: one gateway, one storage agent (storage dirs in a temp dir, `storage_listen` `127.0.0.1`, `storage_hf_endpoint` → the stub, `storage_hf_token_env` set), server `Domain` `127.0.0.1` so the LAN dial is loopback plaintext. Scenarios: upload a generated `.tar.gz` binary and a two-file model through the UI, see both `ready` with hashes; import a stub repo with one LFS and one non-LFS file; delete the model; truncate a stored file on disk and see `missing`.

- [ ] **Step 1:** Write the spec and stub.
- [ ] **Step 2:** Run `cd gateway/e2e && npm run e2e:storage` — expect PASS locally (state in the PR that this suite is local-only).
- [ ] **Step 3:** Commit `test(e2e): local storage-server suite for upload and Hugging Face import`.

### Task 16: Architecture documentation for Phase 2

**Files:**
- Modify: `docs/architecture/cross-cutting/storage-servers.md` (catalog, transfer document and report, storage listener and transport rule, upload protocol, HF import, ingest jobs/progress/history, drift), `docs/architecture/09-architecture-decisions.md` (**ADR-133** storage jobs are desired-state entries of a per-agent transfer document with results reported upward, never commands; **ADR-134** upload bytes stream chunk by chunk through the gateway to a per-session-secret storage listener, sequential offsets, hash state persisted, nothing stored in the gateway), `docs/architecture/cross-cutting/agent-runtime-manager.md` (§7 feature lists and counts: `storage_role` agent-only, `storage_transfers` gateway-only; §8 a pointer that the transfer document reuses §8.1 delivery), `docs/architecture/reference/data-model.md` (four tables, migration 128, `## 4. Migration history (128 migrations)` with every link to that anchor updated), `docs/architecture/reference/api-surface.md` + `openapi.yaml` (agent `/transfers`, `/transfer-report`; portal storage routes), `docs/architecture/reference/config-env.md` and `cross-cutting/configuration.md` (six agent keys), `docs/architecture/cross-cutting/networking-mesh.md` (§4 access policy opens the storage port), `docs/architecture/cross-cutting/security-auth-rbac.md` (catalog view vs manage), `docs/architecture/07-deployment-view.md` (nginx upload location), `docs/architecture/05-building-block-view.md` (new agent packages), `docs/architecture/cross-cutting/architecture-tests.md` (agent allowlist entries)

- [ ] **Step 1:** Write the docs (describe only what is built; copy jobs are Phase 3).
- [ ] **Step 2:** Run `make lint-docs` — expect PASS.
- [ ] **Step 3:** Commit `docs: storage catalog, transfer document, uploads and Hugging Face import`.
