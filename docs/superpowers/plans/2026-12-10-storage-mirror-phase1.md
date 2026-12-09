# Storage Mirror — Phase 1 (foundation + pypi) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A storage server can mirror Python indexes. Through a local forwarder, an AI server with no
internet then runs `pip install` and `uv pip install` from the mirror. It is configured by its own agent
and by a one-time `sudo … mirror-setup` command. Prefill lists resolve with `uv` for a target profile.

**Architecture:**
- **Shared core.** A new agent package tree `internal/mirror/…` holds:
  - a content-addressed store with retention (`store`);
  - the source-type core: descriptors, a host-allowlisted upstream fetcher, and a single-flight
    fetch-verify-store cache (`mirror`);
  - the `pypi` adapter.
- **Storage-agent side:**
  - the serving service (`serve`), which mounts on the storage listener and runs an internal loopback
    endpoint for prefill;
  - the prefill runner (`prefill`).
- **AI-agent side:** the forwarder and client consumer (`forward`).
- **Shared leaf:** the user/system config writer (`clientcfg`), used by the installer, the
  install-helper, the runtime manager and the new `mirror-setup` subcommand (`internal/mirrorsetup`).
- **Gateway:**
  - stores sources, profiles, storage-server mirror settings, AI-server assignments, keys, prefill runs
    and cache deletes (migration 133);
  - derives two new sections of the existing transfer document (`storage.mirror`, `mirror`);
  - reconciles NetBird family `op-gw-mirror-<id>`;
  - serves the portal API.
- **Portal:** a new admin "Mirror" area, plus per-server sub-views.

**Tech Stack:**
- Go 1.26 for `server-agent` and `gateway/backend`;
- React + TypeScript + vitest for `gateway/frontend`;
- SQLite and Postgres through one migration file;
- Markdown docs.

**Spec:** `docs/superpowers/specs/2026-12-10-storage-mirror-design.md`. Read it fully before any task.
Existing behaviour is documented in:
- `docs/architecture/cross-cutting/storage-servers.md` ("SS"), especially §8 (transfer document), §9
  (listener), §16.6 (NetBird family), §20.4 (WSL helper);
- `agent-runtime-manager.md` ("ARM").

**Scope of this plan:** spec §8 phase 1 only, delivered as **one PR**. Phases 2–5 are planned
separately, each after the previous PR merges, against the code as built (see "Later phases" at the
end).

## Global Constraints

- **Repo rules:**
  - Repo text (code comments, commits, docs, PR) in English.
  - No Claude co-author trailer or AI mention in any commit or PR.
  - Never commit to `main`; all work stays on `feat/storage-mirror`.
  - No local host names or LAN IPs in repo text.
- **Agent version and features:**
  - Agent version: `agent.Version` becomes `"0.30.0"`, with a new const
    `sinceStorageMirror = "0.30.0"` in `features.go`.
  - New agent features, appended to `Features`: `mirror_serve` (a storage agent that can serve the
    mirror) and `mirror_client` (an agent that can run the forwarder).
  - New gateway-declared feature: `storage_mirror`, appended to `gatewayAgentFeatures`.
  - Before finalizing, check that no merged PR took 0.30.0 or ADR-140.
- **Gateway migration:** one migration, **133** `storage_mirror`. One `up` function serves both
  dialects, and the memory store must match.
  - Run the postgres leg with
    `OP_AI_GATEWAY_TEST_POSTGRES_DSN=postgres://postgres:postgres@localhost:55432/op_test?sslmode=disable`.
  - After new store or `portal.API` methods, run `go generate ./internal/tracing/...` in
    `gateway/backend`, then `scripts/add-license-headers.sh` if you ran one directive alone.
- **New ADR:** **ADR-140**. Check the highest ADR number again before writing it.
- **Agent settings** (file or env only, no flag form):

  | Setting | Env | Default / rule |
  |---|---|---|
  | `mirror_dir` | `OP_AGENT_MIRROR_DIR` | `""`. Absolute. Requires at least one storage dir (startup error otherwise). Must not equal or nest with any storage or install dir (`validateDirOverlap`). |
  | `mirror_allow_internet` | `OP_AGENT_MIRROR_ALLOW_INTERNET` | `false` (local hard switch) |
  | `mirror_max_bytes` | `OP_AGENT_MIRROR_MAX_BYTES` | `0` = no local cap; `>= 0` |
  | `mirror_tool_uv` | `OP_AGENT_MIRROR_TOOL_UV` | `""`; absolute path when set |
  | `mirror_client` | `OP_AGENT_MIRROR_CLIENT` | `false` (local opt-in) |
  | `mirror_client_port` | `OP_AGENT_MIRROR_CLIENT_PORT` | `7480`, range 1024..65535 |

  Every new `fileConfig` tag must also appear in:
  - `server-agent/testdata/server-agent.config.jsonc`;
  - `gateway/backend/internal/gateway/agent_binaries.go` `buildAgentConfigJSON` (before `tls_insecure`);
  - `gateway/frontend/src/components/AgentTokenSection.tsx` `buildServerAgentConfig`;
  - `server-agent/README.md`;
  - `docs/architecture/reference/config-env.md`.

  The tests that enforce this are `TestGeneratedAgentConfigCoversEverySettingTheAgentCanRead`,
  `…DocumentsEverySettingInTheREADME`, `…LoadsToDocumentedDefaults`,
  `TestBuildAgentConfigJSONMatchesSharedGolden` and `AgentTokenSection.test.tsx`.
- **Telemetry:** new disk kind `storage_mirror`, in `sample` and in the gateway's accepted
  `agentDiskReport.Dirs` vocabulary.
- **Wire names:**
  - Source names match `^[a-z0-9][a-z0-9-]{0,31}$` and are unique.
  - The reserved names `v1`, `r` and `files` are refused.
- **Storage listener routes:**
  - `GET` and `HEAD` `/v1/mirror/{source}/{path...}`.
  - Auth is a bearer read key. Its SHA-256 is compared in constant time against the document's
    `key_sha256` values.
  - Check order: no or bad key → `401 mirror.unauthorized`; source not served →
    `404 mirror.source_unknown`; key does not open the source → `403 mirror.source_forbidden`.
- **Mirror answers:**
  - A miss with effective internet off: the adapter's native `404` plus the header
    `X-OP-Mirror: miss-offline`.
  - Other failures:

    | Failure | Answer |
    |---|---|
    | upstream unreachable or 5xx | `502 mirror.upstream_failed` |
    | hash mismatch | connection aborted (`panic(http.ErrAbortHandler)`) once bytes were sent, else `502 mirror.integrity_failed` |
    | redirect or file host not allowed | `502 mirror.host_not_allowed` |
    | no published hash for an artifact | `409 mirror.integrity_unknown` |
    | quota hit under `keep` | `507 mirror.space_exhausted` |
- **Effective internet:** document `internet` AND local `mirror_allow_internet`.
- **Upstream HTTP client:**
  - `Proxy: nil`, so environment proxies are never read.
  - https only.
  - Redirects are followed at most 5 times, only to https hosts in {base host} ∪ `redirect_hosts`.
  - `Authorization` is sent only to the base host.
  - Credentials: the token is read from `os.Getenv(credential_env)` per request and never logged.
- **Metadata TTL (pypi):** project pages `10m`, the index root `1h`. Offline, the last good copy is
  served regardless of age.
- **Forwarder:**
  - Listens on `127.0.0.1:<mirror_client_port>`. With container access on, it also listens on the
    `docker0` IPv4 address at the same port.
  - It routes `/<source>/<rest>` → `https://<endpoint>/v1/mirror/<source>/<rest>` (or `http://` when
    the endpoint says `tls:false`).
  - Methods: `GET`/`HEAD` only, else `405`.
  - It fails over on a connection error, a timeout, a 5xx, or `X-OP-Mirror: miss-offline`, and only
    before any byte was sent to the client.
  - Backoff after a failure: `30s`. Timeouts: dial `5s`, response header `120s`.
- **Generated client config:**
  - Marker as the first line of every file the agent or `mirror-setup` writes:
    `# Managed by op-ai-server-agent (mirror). Remove this line to take ownership.`
  - User files: `$HOME/.config/pip/pip.conf` and `$HOME/.config/uv/uv.toml`.
  - System files: `/etc/pip.conf` and `/etc/uv/uv.toml`.
  - Setup state: `/etc/op-ai-mirror/state.json` (mode `0644`), with backups in
    `/etc/op-ai-mirror/backup/`.
- **Environment names**, produced only by `clientcfg.Env`:
  - `OP_MIRROR_URL`, `OP_MIRROR_PYPI_URL`, `OP_MIRROR_PIP_INDEX_URL`, `OP_MIRROR_CA_FILE` (always
    empty);
  - `PIP_INDEX_URL`, `PIP_EXTRA_INDEX_URL`, `UV_DEFAULT_INDEX`, `UV_INDEX`, `UV_INDEX_STRATEGY`.
- **pypi target fields:**
  - `platform`: enum `linux-x86_64`, `linux-aarch64`;
  - `python_version`: `^3\.[0-9]{1,2}$`;
  - `manylinux`: enum `2_17` … `2_40`, default `2_28`.

  The uv triple is `<x86_64|aarch64>-manylinux_<manylinux>`.
- **Messages:**
  - Agent error messages stay fixed English per code.
  - A path never travels in an error message.
  - A read key never appears in a log, error, report or portal response, except the AI agent's own
    document.
- **Verification before the PR:**
  - Go, per module:
    - `golangci-lint fmt --diff` and `golangci-lint run`;
    - `go test ./...`;
    - `GOOS=windows go vet ./...`;
    - archtest `TestAllowlistFrozen`, run yourself after any new package or import.
  - The linux-tagged agent tests in the local `golang:1.26` container (`GOPROXY=off`, module cache
    mounted). Check `docker info` first and never start Docker Desktop yourself.
  - Frontend: `npm run format:check`, `npm run lint`, `npm test`, `npm run build`.
  - `scripts/check-docs.sh`.
  - The local Sonar gate (`make sonar-scan`, then findings and branch-findings), judged by
    branch-attributed findings.

## Rulings against or beyond the spec (made while planning; copy into the ledger)

1. **One plan per phase.** This plan is phase 1. The later phases depend on interfaces this phase
   creates, so they are planned against the merged code.
2. **The mirror travels in the transfer document**, not a sibling document. The transfer document
   (SS §8) already has push, poll, ETag, the disk cache with sealing, held states and the report
   channel.
   - It gains `storage.mirror` (serving) and a top-level `mirror` (client).
   - The gateway's push gate and the agent's driver are extended to agents that declared
     `mirror_client`.
3. **The read key is delivered in every document**, like a copy secret, instead of "once, on issue"
   (spec §5.4).
   - The gateway keeps it sealed with `sealSecret`.
   - The agent seals it in its cache (`cache_seal.go`).
   - An admin can rotate it.
   - Cost if wrong: a sealed key at rest on the gateway, which is the same exposure as copy secrets.
4. **Storage servers hold a peer key too.** The identity kind is `storage`, issued automatically when
   a server serves at least one source.
   - It opens every source of every other mirror server.
   - It is used by the internal endpoint's cross-server routing and by prefill fills.
   - Only a `storage` key may set `X-OP-Mirror-Origin: prefill`.
5. **Source types come from the agents.**
   - `mirror_serve` agents report per-type descriptors in capabilities: config fields, target fields
     and presets.
   - The gateway validates sources and profile targets generically against the union of the reported
     descriptors (highest `adapter_version` wins) and refuses a type no agent reports
     (`mirror.type_unknown`).
   - The portal renders forms from the descriptors.
   - The defaults table of spec §5.1 is the adapters' presets.
6. **Competing indexes** (spec §5.2) are detected generically: a source has an optional
   `variant_group` (the pytorch presets set `pytorch`), and a profile holds at most one source per
   group (`mirror.profile_conflict`).
   - The pypi `default` index is the profile's first pypi source flagged `primary`; exactly one is
     required when the profile has pypi sources.
7. **Rewritten links are page-relative**, so the same stored page works:
   - through the forwarder (`/<source>/…`);
   - on the listener (`/v1/mirror/<source>/…`);
   - on the internal endpoint (`/r/<token>/<source>/…`).

   File links become `../../files/<project>/<host>/<path>`. PEP 691 allows relative URLs. The project
   segment lets the file route find the published hash without parsing file names.
8. **pypi prefill:** one `uv pip compile` per entry (per-entry results), then the agent itself fetches
   the pinned versions' wheels that match the target's tags (`pypi.WheelMatches`, rule in Task 3). An sdist-only package
   fails with `mirror.prefill_no_wheel`.
9. **The WSL helper stays at protocol 1.**
   - `install-helper version` adds `"features":["mirror_env","mirror_config"]`.
   - The Windows agent passes mirror env and calls `mirror-config` only for a helper that lists them;
     otherwise the distro's status is `helper_outdated`.
   - `mirror-config` runs only on the WSL status ticker for a distro already in the running list (the
     VM-boot rule holds).
10. **`mirror-setup` in phase 1** accepts `--port`, `--system-tools`, `--containers` and `--remove`,
    plus `--pypi`/`--pypi-extra`. The system files need the source names, which the spec's command
    line does not carry; the portal prints them from the profile.
    - `--apt`, `--oci`, `--docker`, `--exclusive` and `--apt-ignore-valid-until` fail with "not
      supported by this agent version" until phase 3.
    - `--containers` only checks that `docker0` exists and records the flag. Containers reach the
      forwarder over plain HTTP; Docker daemon config arrives with OCI in phase 3.
11. **Client status and live usage are in memory** on the gateway, refreshed from capability reports.
    Desired state is persisted: sources, profiles, settings, assignments, keys, prefill runs, fills
    and cache deletes.
12. **Prefill fan-out.**
    - The resolver reports artifacts as `{source, holder_server_id, paths[]}`. The holder is the
      server whose store took the artifact, which may be a peer reached through the internal
      endpoint.
    - Every other server serving that source gets a `fills` entry. It takes each path from the holder
      (peer key) and else from upstream when online.
    - A run is capped at 20 000 paths (`mirror.prefill_too_large`).
13. **Prefill rights:** admins, or managers of any storage server that serves a source of the profile.
    One active run per profile (`mirror.prefill_running`).

## Review Focus

1. **Offline miss on the only server.** Pip asks for an uncached wheel while every server's internet
   is off. Expected: the forwarder tries each server, then passes the last native `404` with
   `X-OP-Mirror: miss-offline`, and pip fails at once with "no matching distribution", without
   hanging. → tests in Task 5 (`TestServeMissOffline`) and Task 8 (`TestForwarderAllMissOffline`).
2. **Upstream serves a different file than the index lists.** Expected:
   - the client connection is aborted, never closed as complete;
   - nothing is stored;
   - a later request fetches again.

   → Task 2 (`TestCacheIntegrityAbortsJoiners`).
3. **Two clients request the same uncached 2 GB wheel at once.** Expected: one upstream request, and
   both clients stream bytes while it runs. → Task 2 (`TestCacheSingleFlightStreamsToJoiners`).
4. **The agent crashes mid-fetch, or a blob vanishes from disk.** Expected: at the next start temp
   files are removed, no index entry points at a missing blob, and no blob is adopted without an
   entry. → Task 1 (`TestStoreRecoversAfterCrash`).
5. **The user already has their own `~/.config/pip/pip.conf`.** Expected: the agent leaves it
   untouched, reports `user_owned`, and on disable removes only marker files. → Task 7
   (`TestUserConfigRespectsOwnership`).

---

## Phase A — Agent core (`server-agent`)

### Task 1: Content-addressed store with retention (`internal/mirror/store`)

**Files:**
- Create: `server-agent/internal/mirror/store/{store.go,index.go,retention.go,store_test.go}`
- Modify: `server-agent/internal/archtest/arch_test.go` (`internal/mirror/store: {}`)

**Interfaces:**
- Produces:
  ```go
  type Kind uint8   // KindArtifact (immutable), KindMeta (replaceable)
  type Origin uint8 // OriginOnDemand, OriginPrefill, OriginSync
  type Retention struct{ Mode string /* "keep" | "lru" */; MaxBytes int64 /* 0 = none */ }
  type Entry struct {
      Source, Key, SHA256 string; Size int64; Kind Kind; Origin Origin
      FetchedAt, LastAccess time.Time; Meta map[string]string // e.g. content-type, etag
  }
  type Usage struct{ Entries int; Bytes, PrefillBytes int64 }
  var ErrSpaceExhausted, ErrIntegrity, ErrNotFound error
  func Open(dir string, o Options) (*Store, error) // Options{Retention func() Retention; LocalMax int64; Now func() time.Time}
  func (s *Store) Lookup(source, key string) (Entry, bool)
  func (s *Store) OpenBlob(e Entry) (*os.File, error) // touches LastAccess
  func (s *Store) Begin(source, key string, kind Kind) (*Writer, error)
  func (w *Writer) Write(p []byte) (int, error) // reserves space as it grows; ErrSpaceExhausted under keep
  func (w *Writer) Path() string                // temp file, for tail-following readers
  func (w *Writer) Commit(meta map[string]string, origin Origin, expectSHA256 string) (Entry, error) // ErrIntegrity on mismatch
  func (w *Writer) Abort()
  func (s *Store) Delete(source, keyPrefix string) (entries int, bytes int64, err error)
  func (s *Store) MarkOrigin(source, key string, o Origin) error // prefill upgrade of an existing entry
  func (s *Store) Usage() map[string]Usage
  func (s *Store) Close() error
  ```
- On-disk layout (implementer's format inside these rules):
  - blobs at `<dir>/blobs/sha256/<2 hex>/<hash>`;
  - temp files under `<dir>/tmp/`;
  - a per-source index the store owns (an append-only journal with compaction is fine).
- Invariants:
  - A blob is fsynced and renamed before its index record is written.
  - At `Open`, `tmp/` is emptied and entries whose blob is missing are dropped.
  - Blobs without an entry are deleted, never adopted.
  - `LastAccess` updates may be batched, but are flushed at `Close`.
- Effective limit = `min(Retention().MaxBytes, LocalMax)`, ignoring zeros.
  - `lru` evicts the least recently used `KindArtifact` entries with `OriginOnDemand`/`OriginSync`
    first, `OriginPrefill` last, until the write fits.
  - `KindMeta` entries are never evicted.
  - An entry with an open reader is never evicted.

- [ ] **Step 1: Write the failing tests** in `store_test.go`:
  - `TestStoreCommitAndLookup`: write, commit and look up; the blob bytes are equal and `Usage()`
    counts it.
  - `TestStoreIntegrityMismatch`: a wrong `expectSHA256` gives `ErrIntegrity`, with no entry and no
    temp file.
  - `TestStoreMetaReplace`: a second commit of a `KindMeta` key replaces it; for a `KindArtifact` key
    the second commit keeps the first entry.
  - `TestStoreKeepExhausted`: with `keep` and a 1 KiB limit, a 2 KiB write fails with
    `ErrSpaceExhausted` and the old entries are still served.
  - `TestStoreLRUEvictsPrefillLast`: with three entries (on-demand old, prefill oldest, on-demand new)
    and room for two, the old on-demand entry is evicted.
  - `TestStoreLRUSkipsOpenReaders`.
  - `TestStoreRecoversAfterCrash`: covers a leftover temp file, an index entry whose blob was deleted,
    and a blob without an entry. After reopening: no temp file, the entry is gone and the orphan blob
    is removed.
  - `TestStoreDeletePrefix`.
- [ ] **Step 2: Run** `cd server-agent && go test ./internal/mirror/store/`. Expected: FAIL (package
  missing).
- [ ] **Step 3: Implement** as in Interfaces. Use `os.Root` for all file I/O under `dir`. Paths come
  only from the hash and validated source names.
- [ ] **Step 4: Run** `go test -race ./internal/mirror/store/ && go test ./internal/archtest/`.
  Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): content-addressed mirror store with retention`.

### Task 2: Source-type core — descriptors, upstream fetcher, single-flight cache (`internal/mirror`)

**Files:**
- Create: `server-agent/internal/mirror/{mirror.go,fetch.go,cache.go,serve_util.go,mirror_test.go,fetch_test.go,cache_test.go}`
- Modify: `server-agent/internal/sample/sample.go`: add the descriptor types (`sample` stays free of
  module imports); `archtest` (`internal/mirror: {mirror/store, sample}`)

**Interfaces:**
- Consumes: Task 1 `store`.
- Produces:
  ```go
  // in sample:
  type MirrorField struct{ Name, Kind string /* string|url|host_list|enum|pattern */; Required bool; Enum []string; Pattern, Default string }
  type MirrorPreset struct{ Name string; Config map[string]string; RedirectHosts []string; VariantGroup string }
  type MirrorType struct{ Type string; AdapterVersion int; Tool string /* prefill tool key, "" = agent fetches */; ConfigFields, TargetFields []MirrorField; Presets []MirrorPreset }
  // in mirror:
  type Source struct{ Name, Type string; Config map[string]string; RedirectHosts []string; CredentialEnv string }
  func (s Source) BaseHost() (string, error) // host of the type's base URL field (adapter tells which field via BaseURLField)
  type Adapter interface {
      Type() sample.MirrorType
      BaseURLField() string
      Handler(env Env) http.Handler // serves the path below /<source>/
  }
  type Env struct{ Source Source; Cache *Cache; Origin store.Origin }
  type Fetcher struct{ /* … */ }
  func NewFetcher(o FetcherOptions) *Fetcher // {Internet func() bool; Transport http.RoundTripper /* tests */; Getenv func(string) string}
  func (f *Fetcher) Get(ctx context.Context, src Source, rawURL string, h http.Header) (*http.Response, error)
  var ErrOffline, ErrHostNotAllowed, ErrUpstream error
  type Cache struct{ /* store + fetcher + flights */ }
  func NewCache(st *store.Store, f *Fetcher) *Cache
  func (c *Cache) Artifact(ctx context.Context, src Source, key, upstreamURL, expectSHA256 string, origin store.Origin) (Stream, error)
  type Stream interface{ io.ReadCloser; Size() int64 /* -1 unknown */; ContentType() string }
  func (c *Cache) Meta(ctx context.Context, src Source, key, upstreamURL string, h http.Header, ttl time.Duration, transform func(body []byte, resp *http.Response) ([]byte, map[string]string, error)) (store.Entry, []byte, error)
  var ErrMissOffline error
  func ServeStream(w http.ResponseWriter, r *http.Request, s Stream) // HEAD, Range on complete blobs; panics http.ErrAbortHandler when the stream ends in error after headers were sent
  func WriteError(w http.ResponseWriter, err error)               // the code/status table of Global Constraints; native-404 + header for ErrMissOffline is the adapter's job
  ```
- `Cache.Artifact` rules:
  - A hit opens the blob.
  - On a miss, one leader per `(source,key)` fetches into a `store.Writer`. The leader and joiners
    read the growing temp file (tail-follow until committed or failed).
  - A failed commit makes every open stream's final `Read` return the error.
  - `ErrOffline` on a miss becomes `ErrMissOffline`.
  - The leader's context is its own, cancelled only when no stream remains (the `hashEntry` pattern
    in `storage/serve.go:331`).
- `Cache.Meta` rules:
  - A fresh entry (younger than `ttl`) is served from the store.
  - A stale entry is refetched while online, with `If-None-Match` from `Meta["etag"]`; a `304`
    refreshes `FetchedAt`.
  - Offline, or when the upstream fails, the stale copy is served.
  - A miss while offline gives `ErrMissOffline`.
  - `transform` output is what is stored.

- [ ] **Step 1: Write the failing tests:**
  - `fetch_test.go` (fake `Transport`):
    - `TestFetcherRefusesHTTP`;
    - `TestFetcherRedirectAllowlist`: a redirect to a listed host is followed; to another host →
      `ErrHostNotAllowed`; https→http refused; at most 5 hops;
    - `TestFetcherCredentialOnlyToBaseHost`: `Authorization: Bearer <env value>` reaches the base
      host and is absent after a redirect to a redirect host;
    - `TestFetcherOffline`: `Internet()==false` → `ErrOffline`, and no request is made;
    - `TestFetcherIgnoresEnvProxy`: with `HTTPS_PROXY` set via `t.Setenv`, the default transport's
      `Proxy` is nil.
  - `cache_test.go`:
    - `TestCacheSingleFlightStreamsToJoiners`: the upstream sends slowly; two concurrent `Artifact`
      calls give one upstream request, both read identical bytes, and the second reader receives
      bytes before the upstream finished;
    - `TestCacheIntegrityAbortsJoiners`: a wrong hash makes both readers' final `Read` return an
      error, with no entry, and a later call fetches again;
    - `TestCacheMissOffline`;
    - `TestCacheMetaTTLAndStaleOffline`: fresh served without a request; stale refetched with
      `If-None-Match`, and `304` keeps the body; stale served while offline; a miss while offline →
      `ErrMissOffline`;
    - `TestCacheLeaderSurvivesFirstReaderCancel`.
  - `mirror_test.go`: `TestServeStreamAbortsOnLateError` (an `httptest` server; the client gets an
    unexpected EOF, not a clean end) and `TestWriteErrorCodes` (one row per sentinel, using the
    statuses of Global Constraints).
- [ ] **Step 2: Run** `go test ./internal/mirror/`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces.
  - The production transport is a fresh `http.Transport{Proxy: nil, DialContext (10s),
    TLSHandshakeTimeout 10s, ResponseHeaderTimeout 60s, DisableCompression: true}` with system roots.
  - `CheckRedirect` enforces the allowlist and deletes `Authorization` on a host change.
- [ ] **Step 4: Run** `go test -race ./internal/mirror/... && go test ./internal/archtest/`.
  Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): mirror source-type core with allowlisted fetcher and single-flight cache`.

### Task 3: pypi adapter (`internal/mirror/pypi`)

**Files:**
- Create: `server-agent/internal/mirror/pypi/{pypi.go,rewrite.go,tags.go,pypi_test.go,rewrite_test.go,tags_test.go}` plus `testdata/` (a PyPI JSON page, a PyPI HTML page, a PyTorch HTML page with root-relative links, each trimmed)
- Modify: archtest (`internal/mirror/pypi: {mirror, mirror/store, sample}`)

**Interfaces:**
- Consumes: Task 2.
- Produces:
  - `func New() mirror.Adapter`, which reports:
    - `Type()`:
      ```
      {Type:"pypi", AdapterVersion:1, Tool:"uv",
       ConfigFields:[{index_url, url, required}],
       TargetFields:[platform(enum linux-x86_64,linux-aarch64), python_version(pattern ^3\.[0-9]{1,2}$),
                     manylinux(enum 2_17..2_40, default 2_28)]}
      ```
    - `Presets`, exactly:
      - `pypi` `{index_url: https://pypi.org/simple}`, redirect `[files.pythonhosted.org]`;
      - `pytorch-cu126`, `pytorch-cu128`, `pytorch-cpu`
        `{index_url: https://download.pytorch.org/whl/<cu126|cu128|cpu>}`, redirect
        `[download.pytorch.org]`, `VariantGroup:"pytorch"`;
    - `BaseURLField()` = `index_url`.
  - `func WheelMatches(filename string, t Target) bool` and
    `type Target struct{ Arch string /* x86_64|aarch64 */; PyMinor int /* 3.X → X */; Manylinux [2]int }`,
    both used by Task 7.
  - `func ParseTarget(fields map[string]string) (Target, string /* uv triple */, error)`.
- Routes below `/<source>/`:
  - `simple/` is the index root.
    - It is fetched with `Accept: application/vnd.pypi.simple.v1+json, text/html;q=0.1`.
    - TTL 1h, stored as fetched.
  - `simple/<project>/` is a project page.
    - `<project>` is normalized (PEP 503); a non-normalized request gets `301` to the normalized
      path.
    - Fetched as above, with TTL 10m.
    - `transform` rewrites every file URL to `../../files/<project>/<host>/<path>`, keeping the
      fragment and the `data-*` attributes / JSON fields. It resolves root-relative and relative URLs
      against the upstream page URL first.
    - A file URL whose host is neither the base host nor a redirect host is dropped from the page and
      logged.
  - `files/<project>/<host>/<path...>`:
    - Hash: the `sha256` of that file, from the cached project page (fetched if absent; stale is
      fine). None found → `409 mirror.integrity_unknown`.
    - Upstream URL: `https://<host>/<path>`, with the host checked against the allowlist.
  - Anything else → `404`.
  - `ErrMissOffline` on any route → `404` with `X-OP-Mirror: miss-offline`.
- `WheelMatches` rule (no resolver; it accepts every wheel the target could install):
  - The python tag set contains `cp3<PyMinor>`, `py3`, `py3<PyMinor>` or `py2.py3`, or the ABI tag
    is `abi3` with a `cp3N`, N ≤ PyMinor.
  - **and** the platform tag set contains:
    - `any`;
    - `linux_<arch>`;
    - `manylinux1_<arch>` (=2_5), `manylinux2010_<arch>` (=2_12), `manylinux2014_<arch>` (=2_17);
    - or `manylinux_<a>_<b>_<arch>` with (a,b) ≤ target.

  Compressed tag sets (`.`-separated) are expanded.

- [ ] **Step 1: Write the failing tests:**
  - `rewrite_test.go`:
    - `TestRewritePyPIJSON` and `TestRewritePyPIHTML`: absolute `files.pythonhosted.org` links become
      relative, and `sha256` is kept;
    - `TestRewritePyTorchRootRelative`: `/whl/cu128/torch-…whl#sha256=…` →
      `../../files/torch/download.pytorch.org/whl/cu128/torch-…whl#sha256=…`;
    - `TestRewriteDropsForeignHost`.
  - `pypi_test.go` (`httptest` upstream + a real store in `t.TempDir()`):
    - `TestProjectNormalizeRedirect`;
    - `TestFileServedAndVerified`;
    - `TestFileWithoutPublishedHash` → 409;
    - `TestFileHostNotAllowed`;
    - `TestMissOfflineHeader`;
    - `TestPagesWorkUnderAnyPrefix`: the same stored page resolves through a `/v1/mirror/pypi/` and a
      `/r/tok/pypi/` mount.
  - `tags_test.go`: a table for `TestWheelMatches`:
    - `torch-2.8.0+cu128-cp312-cp312-manylinux_2_28_x86_64.whl` matches {x86_64, 12, 2_28} and not
      {x86_64, 11, 2_28}, nor {aarch64, …}, nor a 2_17 target;
    - `vllm-0.11.0-cp38-abi3-manylinux1_x86_64.whl` matches {x86_64, 12, 2_28};
    - `six-1.17.0-py2.py3-none-any.whl` matches all;
    - `numpy-…-cp312-cp312-musllinux_1_2_x86_64.whl` matches none.
  - `TestParseTarget`: a missing `manylinux` → `2_28`; `python_version` `3.1x` → error.
- [ ] **Step 2: Run** `go test ./internal/mirror/pypi/`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces. Use `golang.org/x/net/html` only if already a direct
  dependency; otherwise use a tokenizer over `<a href=…>` with `html.UnescapeString`. Check `go.mod`
  first and do not add modules.
- [ ] **Step 4: Run** `go test -race ./internal/mirror/... && go test ./internal/archtest/`.
  Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): pypi mirror adapter with relative link rewriting`.

### Task 4: Settings, features, document and report types, capabilities

**Files:**
- Modify:
  - `server-agent/internal/config/config.go`: the six settings of Global Constraints;
    `MirrorConfigured()`; `MirrorClientEnabled()`; validation; `validateDirOverlap`; `DiskDirs()` adds
    `storage_mirror`.
  - `config_test.go`, `testdata/server-agent.config.jsonc`, `server-agent/README.md`.
  - `internal/sample/sample.go`:
    - `DiskKindStorageMirror = "storage_mirror"`;
    - `Sample.Mirror *MirrorCaps` and `Sample.MirrorClient *MirrorClientCaps`;
    - normalisation of the new slices.
  - `internal/agent/features.go`, `agent.go` (`Version`, the version doc block, a `mirrorHook` in
    `Deps`, filling both caps near `agent.go:3353`), `features_test.go`.
  - `internal/transfer/document.go`, `cache_seal.go`, `driver.go` (report merge and the empty check),
    plus tests.
  - `gateway/backend/internal/gateway/agent_binaries.go` (`buildAgentConfigJSON`) and its golden test.
  - `gateway/frontend/src/components/AgentTokenSection.tsx` and its test.
  - `docs/architecture/reference/config-env.md`.

**Interfaces:**
- Produces (agent wire types; the gateway mirrors them byte for byte in Task 14):
  ```go
  // transfer
  const MirrorGatewayFeature = "storage_mirror"
  type Document struct{ ETag string; Storage *StorageSection; Target *TargetSection; Mirror *MirrorClientSection `json:"mirror,omitempty"` }
  // StorageSection gains: Mirror *MirrorServeSection `json:"mirror,omitempty"`
  type MirrorServeSection struct {
      Internet  bool                `json:"internet"`
      Retention MirrorRetention     `json:"retention"`            // {mode, max_bytes}
      Sources   []MirrorSourceSpec  `json:"sources"`              // {name, type, config, redirect_hosts, credential_env?}
      Keys      []MirrorKeyGrant    `json:"keys"`                 // {key_sha256, kind:"ai"|"storage", server_id, sources[]}
      PeerKey   string              `json:"peer_key"`             // this server's own storage key (sealed in cache)
      Prefill   []MirrorPrefillRun  `json:"prefill"`
      Fills     []MirrorFill        `json:"fills"`
      CacheDeletes []MirrorCacheDelete `json:"cache_deletes"`     // {id, source, prefix}
  }
  type MirrorEndpoint struct{ ServerID, Host string; Port int; TLS bool; ServerName string `json:"server_name,omitempty"` }
  type MirrorRouteSource struct{ Name, Type string; Primary bool; Endpoints []MirrorEndpoint } // empty Endpoints = local
  type MirrorPrefillRun struct{ RunID string; Target map[string]string; Sources []MirrorRouteSource; Entries []MirrorPrefillEntry /* {index, type, spec} */ }
  type MirrorFill struct{ RunID, Source string; Paths []string; Holder MirrorEndpoint }
  type MirrorClientSection struct{ ReadKey string; ContainerAccess bool; Sources []MirrorRouteSource }
  // Report gains: Mirror *MirrorReport `json:"mirror,omitempty"`
  type MirrorReport struct {
      Prefill      []MirrorPrefillResult // {run_id, state:"running"|"done"|"failed", code?, entries:[{index, state:"ok"|"failed", code?, message?}], artifacts:[{source, holder_server_id, paths[]}]}
      Fills        []MirrorFillResult    // {run_id, source, state, done, failed, code?}
      CacheDeletes []MirrorCacheDeleteResult // {id, state, entries, bytes}
  }
  // sample
  type MirrorCaps struct{ Types []MirrorType; Internet bool; MaxBytes int64; Tools map[string]bool; Usage []MirrorSourceUsage /* {source, entries, bytes, prefill_bytes} */; Listening bool }
  type MirrorClientCaps struct {
      Port int; Listening, ContainerAccess bool; BridgeAddr string; KeyHeld bool
      Sources []MirrorSourceStatus // {name, state:"ok"|"degraded"|"down", active_server_id?}
      Config  []MirrorConfigStatus // {target:"native"|"wsl:<d>", state:"current"|"user_owned"|"helper_outdated"|"pending"|"failed", files:[{name, state:"written"|"unchanged"|"user_owned"|"removed"}]}
      Setup   []MirrorSetupStatus  // {target, binary, state:"absent"|"current"|"outdated"|"unknown", port, system_tools, containers}
  }
  // agent
  const FeatureMirrorServe = "mirror_serve"; const FeatureMirrorClient = "mirror_client"
  ```
- Rules:
  - JSON names are snake_case versions of the field names.
  - Every slice is normalised to `[]` in `parseDocument`/`orEmpty`.
  - `cache_seal.go` seals `Mirror.ReadKey` (AAD `"mirror-read-key"`) and `Storage.Mirror.PeerKey`
    (AAD `"mirror-peer-key"`). A seal that cannot be opened is dropped to empty, and the ETag is
    cleared, as for copy secrets.
  - `mirror_serve` is declared only when `MirrorConfigured()`. `mirror_client` is declared only when
    `MirrorClientEnabled()`. Both are always in the `Features` registry.

- [ ] **Step 1: Write the failing tests:**
  - `config_test.go`:
    - `TestMirrorSettingsDefaults`;
    - `TestMirrorDirRequiresStorageDir`;
    - `TestMirrorDirOverlapRefused`;
    - `TestMirrorClientPortRange` (1023 → error, 65535 ok);
    - `TestMirrorToolUVMustBeAbsolute`.
    - The four generated-config tests fail until the golden, README and both builders carry the six
      keys.
  - `features_test.go`: `TestMirrorFeaturesRegistered` (`Since == "0.30.0"`, `Version == "0.30.0"`)
    and `TestMirrorFeaturesDeclaredOnlyWhenConfigured`.
  - `transfer/document_test.go`: `TestParseDocumentMirrorSections` (a round trip; nil slices → `[]`).
  - `transfer/cache_seal_test.go`: `TestCacheSealsMirrorKeys` (the plaintext is absent from the file
    bytes and reopens; with the wrong key → empty and ETag cleared).
  - `transfer/driver_test.go`: `TestReportMergesMirror`.
  - `sample` normalisation test for the new slices.
- [ ] **Step 2: Run** `go test ./internal/config/ ./internal/agent/ ./internal/transfer/ ./internal/sample/`.
  Expected: FAIL.
- [ ] **Step 3: Implement.**
  - Settings follow the existing resolvers (`resolveTrimmed`, `resolveBool`, `resolveOptInt`).
    `mirror_max_bytes` needs an int64 resolver; add `resolveOptInt64` next to `resolveOptInt`.
  - The agent fills `Sample.Mirror` from `mirrorHook.MirrorCaps()` and `Sample.MirrorClient` from
    `mirrorHook.MirrorClientCaps()`. Both are nil when unconfigured.
  - Add the golden blocks with comments in the existing style ("File or environment only
    (OP_AGENT_…), no flag").
- [ ] **Step 4: Run** `go test ./...` in `server-agent`; in `gateway/backend`
  `go test ./internal/gateway/ -run AgentConfig`; and in `gateway/frontend`
  `npx vitest run AgentTokenSection`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): mirror settings, features and transfer-document sections`.

### Task 5: Storage-side serving service (`internal/mirror/serve`) and listener mount

**Files:**
- Create: `server-agent/internal/mirror/serve/{service.go,auth.go,internal.go,peer.go,deletes.go,service_test.go,internal_test.go}`
- Modify:
  - `server-agent/internal/storage/server.go` (`Options.Mirror http.Handler`) and `listener.go`
    (`handler()`: `mux.Handle("/v1/mirror/", s.opts.Mirror)` when non-nil), plus a listener test.
  - archtest (`internal/mirror/serve: {mirror, mirror/pypi, mirror/store, sample, transfer, trust}`).

**Interfaces:**
- Consumes: Tasks 1–4.
- Produces:
  ```go
  type Options struct{ Dir string; AllowInternet bool; LocalMax int64; ToolUV string; Adapters []mirror.Adapter; PeerTLS func(serverName string) *tls.Config; Now func() time.Time; Prefill PrefillRunner /* Task 7 */ }
  type PrefillRunner interface{ Run(ctx context.Context, run transfer.MirrorPrefillRun, internalBase string, progress func(transfer.MirrorPrefillResult)) transfer.MirrorPrefillResult }
  func New(o Options) (*Service, error)
  func (s *Service) Apply(doc transfer.Document)        // transfer.Consumer; no-op unless doc.Storage.Mirror != nil
  func (s *Service) Report() transfer.Report
  func (s *Service) Handler() http.Handler               // mounted at /v1/mirror/
  func (s *Service) Caps() *sample.MirrorCaps
  func (s *Service) Close() error
  // internal endpoint (used by Task 7):
  func (s *Service) startInternal(runID string, sources []transfer.MirrorRouteSource) (base string /* http://127.0.0.1:<p>/r/<token>/ */, stop func(), err error)
  ```
- **Listener handler:**
  - Strip `/v1/mirror/`, take `{source}`, and run the auth order of Global Constraints.
  - Dispatch to the adapter handler for that source's type with `Env{Source, Cache, Origin}`.
  - `Origin` is `OriginPrefill` only when the request carries `X-OP-Mirror-Origin: prefill` and its
    key's kind is `storage`.
  - `GET`/`HEAD` only (`405`).
- **Effective internet:** `doc.Storage.Mirror.Internet && opts.AllowInternet`, re-evaluated per
  fetch.
- **Retention** comes from the document. Sources that leave the document stop being served but keep
  their store entries until a cache delete.
- **Internal endpoint:**
  - `127.0.0.1:0`, plain HTTP, with a per-run random 32-byte hex token in the path; a wrong token →
    `404`.
  - A source in this server's set is served locally with origin prefill.
  - Any other source is proxied to its `Endpoints` in order, with `Authorization: Bearer <PeerKey>`,
    `X-OP-Mirror-Origin: prefill` and failover as the forwarder does. The record is
    `holder_server_id = endpoint.ServerID`.
  - It is closed when the run ends.
- **Fills:** per path:
  - already stored → done;
  - else `GET <holder>/v1/mirror/<source>/<path>` with the peer key and `X-OP-Mirror-Origin: prefill`,
    streamed through the source's adapter (so its hash checks apply);
  - else the adapter's upstream when online;
  - else failed.

  Progress goes into `Report()`.
- **Cache deletes** run `store.Delete(source, prefix)` and report `{entries, bytes}`.
- **Terminal results** repeat in `Report()` until the entry leaves the document (SS §8 rule).

- [ ] **Step 1: Write the failing tests:**
  - `service_test.go` (a real store plus a fake pypi upstream behind the fetcher transport):
    - `TestServeAuthOrder` (no key → 401; a valid key for an unserved source → 404; a key without
      scope → 403);
    - `TestServeKeyConstantTimeHash` (only a 64-hex sha256 in the document authorizes);
    - `TestServeMissOffline` (internet off in the document → 404 + header; local switch off and
      document on → the same);
    - `TestServeHeadAndMethods`;
    - `TestPrefillOriginOnlyForStorageKeys`;
    - `TestFillFromHolderThenUpstream`;
    - `TestCacheDeleteReported`;
    - `TestTerminalResultsRepeatUntilDropped`;
    - `TestCapsUsageAndTypes` (`Types` lists pypi v1, `Tools["uv"]` is true only with an absolute
      `ToolUV` that exists).
  - `internal_test.go`: `TestInternalEndpointTokenAndRouting` (a local source is served; a non-local
    source is proxied to a fake peer with the peer key and the origin header; a wrong token → 404;
    after `stop` the port refuses).
  - `storage/listener_test.go`: `TestListenerMountsMirror` (a request to `/v1/mirror/x/y` reaches the
    mounted handler under the same transport rule).
- [ ] **Step 2: Run** `go test ./internal/mirror/serve/ ./internal/storage/`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces. Wire `mirror.NewFetcher` with
  `Internet: s.effectiveInternet` and credential env per source from the document.
- [ ] **Step 4: Run** `go test -race ./internal/mirror/... ./internal/storage/ && go test ./internal/archtest/`.
  Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): serve the mirror on the storage listener with read keys and an internal endpoint`.

### Task 6: Prefill runner for pypi (`internal/mirror/prefill`)

**Files:**
- Create: `server-agent/internal/mirror/prefill/{prefill.go,uv.go,prefill_test.go}` plus
  `testdata/fake-uv.sh`.
- Modify: archtest (`internal/mirror/prefill: {mirror/pypi, transfer}`). `serve` uses it through the
  `PrefillRunner` interface; `main` wires it.

**Interfaces:**
- Consumes: Task 3 `pypi.ParseTarget`, `pypi.WheelMatches`; Task 5 `PrefillRunner`.
- Produces: `func New(o Options) serve.PrefillRunner`, where
  `Options{UV string; Run func(ctx, name string, args, env []string) ([]byte, []byte, error) /* tests */; HTTP *http.Client; Timeout time.Duration /* per entry, default 30m */}`.
- **Per pypi entry:**
  1. Run uv:
     ```
     uv pip compile - --python-platform <triple> --python-version <3.X> --only-binary :all:
        --index-strategy unsafe-best-match --default-index <base><primary>/simple/
        --index <base><extra>/simple/ … --no-header --no-annotate --no-cache --quiet
     ```
     - The entry's `spec` goes on stdin.
     - The environment is `PATH`, `HOME` (a temp dir) and `UV_NO_CONFIG=1`, and nothing else.
     - Stdout is the pinned list, `name==version` lines.
  2. For each pin, `GET <base><source>/simple/<name>/` across the profile's pypi sources in profile
     order, until one lists files of that version.
  3. `GET` every file URL whose name passes `WheelMatches`. The URLs are relative, so resolve them
     against the page URL.
  4. Results:
     - no matching wheel for a pin → entry failed, `mirror.prefill_no_wheel`, message `"no wheel for this platform"`;
     - uv exits non-zero → `mirror.prefill_resolve_failed`, message `"the resolver failed"`, with the
       first 512 bytes of stderr in a debug log only;
     - uv missing → `mirror.prefill_tool_missing`.
- **Artifacts** group the wheel paths per source (path = below `/<source>/`) with the holder taken
  from the internal endpoint's record.
- Entry types other than `pypi` → failed, `mirror.prefill_type_unsupported`.

- [ ] **Step 1: Write the failing tests** in `prefill_test.go`, using a fake `Run` that returns fixed
  pins and an `httptest` "internal endpoint" serving simple pages:
  - `TestPrefillCompileArgs`: exact argv, the triple `x86_64-manylinux_2_28`, stdin = spec, env
    exactly three names;
  - `TestPrefillFetchesMatchingWheelsOnly`;
  - `TestPrefillNoWheel`;
  - `TestPrefillResolveFailed`;
  - `TestPrefillToolMissing`;
  - `TestPrefillArtifactsGroupedBySourceAndHolder`;
  - `TestPrefillUnsupportedType`.
- [ ] **Step 2: Run** `go test ./internal/mirror/prefill/`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces.
- [ ] **Step 4: Run** `go test -race ./internal/mirror/... && go test ./internal/archtest/`.
  Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): pypi prefill through uv against the internal endpoint`.

### Task 7: Client config and environment (`internal/mirror/clientcfg`) and their consumers

**Files:**
- Create: `server-agent/internal/mirror/clientcfg/{clientcfg.go,files.go,clientcfg_test.go}`. This is
  a leaf: stdlib only (add it to `TestForbiddenEdges`'s stdlib-only list).
- Modify:
  - `internal/install/script.go`: `ScriptEnv(dir, name, version, platform string, mirror []string) []string`.
    Replace the two fixed empty lines with `mirror` (validated: only `clientcfg.EnvNames`). When
    `mirror` is empty, emit `OP_MIRROR_PIP_INDEX_URL=` and `OP_MIRROR_CA_FILE=` as today.
  - Callers: `install/finalize.go:514`, `install/finalize_wsl.go` `wslRunScript`.
  - Install options: `MirrorEnv func() []string`.
  - `internal/installhelper/commands.go`:
    - `scriptEnv`/`requiredScriptEnv` accept `clientcfg.EnvNames` as given values;
    - `cmdVersion` adds `"features":["mirror_env","mirror_config"]`;
    - the new command `mirror-config` (`commands` map; no `--root`).
  - `internal/runtime/policy_local.go`:
    - `agentBaseEnv` appends `MirrorEnv()` entries;
    - `expandSpec` drops an agent mirror entry whose name the spec's own `env` sets (the spec wins);
    - mirror names are not added to `baseEnvNames` and are not reserved.
  - Runtime manager options `MirrorEnv func() []string`. Follow the existing WSL env path so WSL specs
    get the same entries.
  - archtest edges: `install`, `installhelper` and `runtime` → `mirror/clientcfg`.

**Interfaces:**
- Produces:
  ```go
  const Marker = "# Managed by op-ai-server-agent (mirror). Remove this line to take ownership."
  type PySource struct{ Name string; Primary bool }
  type Profile struct{ Host string /* 127.0.0.1 */; Port int; PyPI []PySource /* profile order */ }
  var EnvNames = []string{"OP_MIRROR_URL","OP_MIRROR_PYPI_URL","OP_MIRROR_PIP_INDEX_URL","OP_MIRROR_CA_FILE","PIP_INDEX_URL","PIP_EXTRA_INDEX_URL","UV_DEFAULT_INDEX","UV_INDEX","UV_INDEX_STRATEGY"}
  func Env(p Profile) []string
  func PipConf(p Profile) []byte // Marker + "[global]\nindex-url = …\nextra-index-url = …\n" (extra line only when extras exist)
  func UVToml(p Profile) []byte  // Marker + index-strategy = "unsafe-best-match" + one [[index]] per extra (name, url) + the primary with default = true, last
  type FileState string          // "written" | "unchanged" | "user_owned" | "removed"
  type FileStatus struct{ Name string; State FileState }
  func WriteManaged(path string, content []byte) (FileState, error) // writes only if absent or first line == Marker; 0644; atomic temp+rename in the same dir; creates parent dirs 0755
  func RemoveManaged(path string) (FileState, error)                // removes only marker files
  ```
- `Env` values:
  - `OP_MIRROR_URL=http://<host>:<port>/`;
  - `OP_MIRROR_PYPI_URL=http://<host>:<port>/<primary>/`;
  - `OP_MIRROR_PIP_INDEX_URL` = `PIP_INDEX_URL` = `UV_DEFAULT_INDEX` = `http://<host>:<port>/<primary>/simple/`;
  - `PIP_EXTRA_INDEX_URL` = the space-separated extra simple URLs;
  - `UV_INDEX` = the space-separated `<name>=<url>` of the extras;
  - `UV_INDEX_STRATEGY=unsafe-best-match`;
  - `OP_MIRROR_CA_FILE=`.

  No pypi sources → only `OP_MIRROR_URL` and `OP_MIRROR_CA_FILE=`.
- `install-helper mirror-config`:
  - Header `{"pip_conf":"…","uv_toml":"…"}`, or `{"remove":true}`.
  - It writes `$HOME/.config/pip/pip.conf` and `$HOME/.config/uv/uv.toml` with `WriteManaged`, or
    `RemoveManaged` on remove.
  - Answer: `{"files":[{"name":"pip.conf","state":…},{"name":"uv.toml","state":…}],"setup":<state.json contents or null>}`.
  - It refuses euid 0 like every other command.

- [ ] **Step 1: Write the failing tests:**
  - `clientcfg_test.go`:
    - `TestEnvExactValues` (profile `pypi` primary + `pytorch-cu128` extra, port 7480: every variable
      and value exactly as above);
    - `TestEnvNoPyPI`;
    - `TestPipConfExact`;
    - `TestUVTomlExact` (the primary is last with `default = true`);
    - `TestUserConfigRespectsOwnership`:
      - an absent file → written;
      - an own file → unchanged / rewritten on change;
      - a file without the marker → `user_owned` and its bytes untouched;
      - `RemoveManaged` on a user file → `user_owned` and still present.
  - `install/script_test.go`: `TestScriptEnvWithMirror` (the mirror entries replace the empty
    defaults) and `TestScriptEnvDropsForeignNames` (an entry whose name is not in
    `clientcfg.EnvNames` is dropped silently; the list comes from the agent's own `clientcfg.Env`).
  - `installhelper/cli_test.go`: `TestHelperVersionFeatures`, `TestHelperAcceptsMirrorEnv` and
    `TestHelperMirrorConfig` (writes under a `t.Setenv("HOME", tmp)` home; remove; user-owned).
  - `runtime/policy_local_test.go`: `TestMirrorEnvInChildEnv` and `TestSpecEnvOverridesMirrorEnv`
    (the spec sets `PIP_INDEX_URL`, so exactly one entry remains, the spec's).
- [ ] **Step 2: Run** `go test ./internal/mirror/clientcfg/ ./internal/install/ ./internal/installhelper/ ./internal/runtime/`.
  Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces.
- [ ] **Step 4: Run** `go test ./... && GOOS=windows go vet ./... && go test ./internal/archtest/`.
  Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): mirror client config and environment for scripts and runtimes`.

### Task 8: Forwarder and client consumer (`internal/mirror/forward`)

**Files:**
- Create: `server-agent/internal/mirror/forward/{forward.go,client.go,bridge_linux.go,bridge_other.go,wsl.go,forward_test.go,client_test.go}`
- Modify: archtest (`internal/mirror/forward: {mirror/clientcfg, sample, transfer, trust, wslentry}`).
  If the WSL helper calls need `install.WSLTarget`, take a narrow interface instead of importing
  `install`.

**Interfaces:**
- Consumes: Task 4 types, Task 7 `clientcfg`.
- Produces:
  ```go
  type HelperCaller interface{ // satisfied by an adapter over install.WSLTarget in main.go
      Distro() string; Running(ctx context.Context) bool; Features(ctx context.Context) ([]string, error)
      MirrorConfig(ctx context.Context, header any) (files []clientcfg.FileStatus, setup json.RawMessage, err error)
  }
  type Options struct{ Port int; TLS func(serverName string) *tls.Config; BridgeAddr func() (netip.Addr, bool); Home string; WSL []HelperCaller; SetupStatePath string /* /etc/op-ai-mirror/state.json */; Executable string; Now func() time.Time }
  func New(o Options) *Client
  func (c *Client) Apply(doc transfer.Document) // transfer.Consumer: (re)configures from doc.Mirror; nil section = stop forwarder, remove marker files, clear env
  func (c *Client) Report() transfer.Report      // empty
  func (c *Client) Start(ctx context.Context)    // runs listeners and the 1-minute WSL config pass
  func (c *Client) Env() []string                // clientcfg.Env for the current profile; nil when inactive
  func (c *Client) Caps() *sample.MirrorClientCaps
  ```
- **Listeners:**
  - `127.0.0.1:<Port>` always while a section is present.
  - With `ContainerAccess` and `BridgeAddr()` ok, also `<bridge>:<Port>`. `bridge_linux.go` reads
    `docker0`'s IPv4 via `net.InterfaceByName`; `bridge_other.go` returns false.
  - A bind failure is reported as `Listening:false` and retried every 30 s.
- **Routing:** as in Global Constraints. It forwards the request headers `Accept`, `Range`,
  `If-None-Match`, `If-Modified-Since`, `User-Agent`, and the response headers except hop-by-hop
  ones.
  - Per-endpoint backoff state drives the `Sources[].state`:
    - `ok`: the first endpoint is healthy;
    - `degraded`: serving from a later endpoint;
    - `down`: no endpoint is healthy.
- **Config on Apply:**
  - Native: `WriteManaged` of pip.conf/uv.toml under `Home`.
  - WSL distros: from the 1-minute pass.
    - Only when `Running()` and the helper lists `mirror_config` (else state `helper_outdated`).
    - It sends the same file contents.
- **Setup status:**
  - Native: read `SetupStatePath`. Missing → `absent`. `port` ≠ `Port` → `outdated`, else
    `current`.
  - WSL: from the helper answer's `setup`, with the same rule.
  - `Binary` is `Executable` natively and the helper path for WSL.

- [ ] **Step 1: Write the failing tests:**
  - `forward_test.go` (two `httptest` "storage servers"):
    - `TestForwarderRoutesWithKey` (path and query preserved; `Authorization: Bearer <key>` added;
      the client never sees the key in any response header);
    - `TestForwarderFailoverOn5xxAndOffline`;
    - `TestForwarderAllMissOffline` (the last answer is passed with its header);
    - `TestForwarderBackoff30s` (fake clock);
    - `TestForwarderNoFailoverAfterBytes`;
    - `TestForwarderMethods`;
    - `TestForwarderUnknownSource404`.
  - `client_test.go`:
    - `TestClientApplyWritesConfigAndEnv` (`Env()` equals `clientcfg.Env`);
    - `TestClientNilSectionStops` (listener closed, marker files removed, `Env()` nil);
    - `TestClientContainerBind` (fake `BridgeAddr` → two listeners);
    - `TestClientWSLOnlyWhenRunning` (a stopped distro → no helper call);
    - `TestClientWSLHelperOutdated`;
    - `TestClientSetupStatus` (absent / current / outdated).
- [ ] **Step 2: Run** `go test ./internal/mirror/forward/`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces. The transport has `Proxy: nil`, TLS from `Options.TLS`,
  and the timeouts of Global Constraints.
- [ ] **Step 4: Run** `go test -race ./internal/mirror/... && GOOS=windows go vet ./... && go test ./internal/archtest/`.
  Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): local mirror forwarder with failover and client configuration`.

### Task 9: `mirror-setup` subcommand (`internal/mirrorsetup`) and `main.go` wiring

**Files:**
- Create: `server-agent/internal/mirrorsetup/{setup.go,setup_test.go}`
- Modify:
  - `server-agent/main.go`:
    - dispatch `mirror-setup` before `config.Load`, next to `install-helper`;
    - build the serve service when `cfg.MirrorConfigured()` (adapters `[pypi.New()]`, prefill
      runner) and pass `Options.Mirror` to `storage.New`;
    - build `forward.New` when `cfg.MirrorClientEnabled()`;
    - add both to `consumers`, so the transfer driver exists on a mirror-client-only agent;
    - pass `client.Env` to the installer's and the runtime manager's `MirrorEnv`;
    - register the mirror hook in `Deps`.
  - `internal/agent/agent.go`: the transfer push and poll also run when the agent declared
    `mirror_client`, as they do today for `storage_role`/`storage_target`.
  - archtest `mainPkgKey` edges.

**Interfaces:**
- Produces:
  - `func Main(args []string, stdout, stderr io.Writer) int`;
  - `func Run(o Options, args []string, stdout io.Writer) error`, with
    `Options{Root string /* "/" in Main */; Euid func() int; GOOS string; Interface func(name string) bool /* docker0 exists */; Now func() time.Time}`.
- Flags:
  - `--port` (default 7480, 1024..65535);
  - `--system-tools`, `--containers`, `--remove`;
  - `--pypi <name>` (the profile's primary pypi source, default `pypi`) and `--pypi-extra a,b` (its
    extra pypi sources in profile order), both validated against the source-name regex;
  - refused with exit 2 and the message `mirror-setup: --<flag> is not supported by this agent version`:
    `--apt`, `--oci`, `--docker`, `--exclusive`, `--apt-ignore-valid-until`.
- Preconditions:
  - Not root → exit 1, `mirror-setup must run as root (sudo)`.
  - GOOS ≠ linux → exit 1, `mirror-setup runs on Linux only`.
  - `--containers` without `docker0` → exit 1, `docker0 not found; is Docker installed?`.
- **Apply:**
  1. First restore everything a previous state recorded.
  2. Then, for `--system-tools`, write `/etc/pip.conf` and `/etc/uv/uv.toml` with
     `clientcfg.PipConf`/`UVToml` for `Profile{Host:"127.0.0.1", Port, PyPI: --pypi + --pypi-extra}`.
     A non-marker existing file is moved to `backup/` first and recorded.
  3. Write `state.json`:
     `{"version":1,"port":…,"system_tools":…,"containers":…,"pypi":…,"pypi_extra":[…],"files":[{"path","backup"?}],"at":RFC3339}`.
- `--remove` restores the backups, deletes the written files and removes `state.json`.
- The command never contacts the network.

- [ ] **Step 1: Write the failing tests** (`setup_test.go`, `Root: t.TempDir()`):
  - `TestSetupRefusesNonRoot`;
  - `TestSetupRefusesNonLinux`;
  - `TestSetupRefusesLaterPhaseFlags` (all five);
  - `TestSetupSystemToolsWritesFilesAndState` (exact pip.conf/uv.toml via `clientcfg`; state fields);
  - `TestSetupBacksUpUserFileAndRemoveRestores` (byte-identical after `--remove`);
  - `TestSetupRerunIsIdempotent`;
  - `TestSetupContainersNeedsDocker0`.
  - `main_test.go` or an existing dispatch test: `TestMainDispatchesMirrorSetup`, which runs without a
    config file.
- [ ] **Step 2: Run** `go test ./internal/mirrorsetup/ .`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces and the wiring above.
- [ ] **Step 4: Run** the full agent verification:
  - `golangci-lint fmt --diff`, `golangci-lint run`;
  - `go test ./...`;
  - `GOOS=windows go vet ./...`;
  - archtest;
  - the linux-tagged tests in the container.

  Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): mirror-setup subcommand and mirror wiring`.

---

## Phase B — Gateway (`gateway/backend`)

### Task 10: Migration 133 and the mirror store

**Files:**
- Create:
  - `gateway/backend/internal/routing/mirror.go` (types plus the `MirrorStore` interface);
  - `routing/memory_mirror.go`;
  - `store/sqlite_mirror.go`;
  - `store/mirror_conformance_test.go`;
  - `store/migration133_storage_mirror_test.go`.
- Modify:
  - `store/migrate.go` (migration 133);
  - `routing/store.go` (embed `MirrorStore` in `Store`);
  - the server-delete cascades (`memory_storage_catalog.go` `deleteStorageForServerLocked` or a
    sibling, plus the SQL cascades);
  - `routing/storage_catalog.go` (`TransferCapabilities.MirrorJSON`, `.MirrorClientJSON`;
    `UpsertTransferCapabilities` gains two `*string` parameters);
  - `internal/tracing/routingstore_gen.go` (regenerated).

**Interfaces:**
- Produces, as tables (all `create table if not exists`, `dl.timestampType()` timestamps, integer
  booleans):
  - `mirror_sources(id text pk, name text unique not null, type text not null, config_json text not null, redirect_hosts_json text not null, variant_group text not null default '', primary_source integer not null default 0, sync integer not null default 0, created_at, updated_at)`
  - `mirror_profiles(id text pk, name text unique not null, target_json text not null, created_at, updated_at)`
  - `mirror_profile_sources(profile_id → mirror_profiles on delete cascade, source_id text not null, position integer not null, primary key(profile_id, source_id))`
  - `mirror_prefill_entries(profile_id → mirror_profiles on delete cascade, position integer, type text, spec text, primary key(profile_id, position))`
  - `storage_mirror_settings(server_id pk → ai_servers on delete cascade, internet integer not null default 0, retention text not null default 'keep', max_bytes bigint not null default 0, updated_at)`
  - `storage_mirror_sources(server_id → ai_servers on delete cascade, source_id text not null, priority integer not null, credential_env text not null default '', primary key(server_id, source_id))`
  - `mirror_identities(server_id pk → ai_servers on delete cascade, kind text not null /* ai|storage */, profile_id text, container_access integer not null default 0, key_sealed text not null, key_created_at, updated_at)`
  - `mirror_prefill_runs(id text pk, profile_id text not null, resolver_server_id text not null, state text not null, code text not null default '', trigger_kind text not null, created_at, started_at, finished_at)`
  - `mirror_prefill_results(run_id → mirror_prefill_runs on delete cascade, position integer, state text, code text, message text, primary key(run_id, position))`
  - `mirror_prefill_fills(run_id → mirror_prefill_runs on delete cascade, server_id text, source_name text, holder_server_id text, paths_json text, state text, done integer, failed integer, code text, primary key(run_id, server_id, source_name))`
  - `mirror_cache_deletes(id text pk, server_id → ai_servers on delete cascade, source_name text, prefix text, state text, entries bigint, bytes bigint, created_at, finished_at)`
  - `server_transfer_capabilities` gains `mirror_json text`, `mirror_client_json text` (nullable, via
    `addColumnIfMissing`).
- `routing.MirrorStore` methods (Go types `MirrorSource`, `MirrorProfile{…, Sources []MirrorProfileSource, Prefill []MirrorPrefillEntry, Target map[string]string}`, `StorageMirrorSettings{…, Sources []StorageMirrorSource}`, `MirrorIdentity`, `MirrorPrefillRun{…, Results, Fills}`, `MirrorCacheDelete`):
  - `MirrorSources`, `CreateMirrorSource`, `UpdateMirrorSource`, `DeleteMirrorSource`;
  - `MirrorProfiles`, `CreateMirrorProfile`, `UpdateMirrorProfile` (replaces sources and entries in
    one transaction), `DeleteMirrorProfile`;
  - `StorageMirrorSettingsAll`, `PutStorageMirrorSettings` (replaces served sources in one
    transaction);
  - `MirrorIdentities`, `PutMirrorIdentity`, `DeleteMirrorIdentity`;
  - `CreateMirrorPrefillRun`, `UpdateMirrorPrefillRun`, `MirrorPrefillRuns(ctx, profileID, limit)`,
    `ActiveMirrorPrefillRuns`, `PutMirrorPrefillResults`, `PutMirrorPrefillFill`;
  - `CreateMirrorCacheDelete`, `FinishMirrorCacheDelete`, `ActiveMirrorCacheDeletes`.

  Errors: `routing.ErrMirrorNameTaken`, `ErrMirrorNotFound`.
- A source still referenced by a profile or a storage server is refused at the service level
  (Task 11). The store keeps `source_id` without a foreign key, as `storage_jobs` does.

- [ ] **Step 1: Write the failing tests:**
  - `mirror_conformance_test.go` via `forEachRoutingStore` (memory, sqlite, postgres):
    - `TestConformanceMirrorSourcesCRUD` (unique name → `ErrMirrorNameTaken`);
    - `TestConformanceMirrorProfileReplace` (order kept);
    - `TestConformanceStorageMirrorSettings`;
    - `TestConformanceMirrorIdentity`;
    - `TestConformanceMirrorPrefillRunLifecycle`;
    - `TestConformanceMirrorCacheDeletes`;
    - `TestConformanceMirrorServerDeleteCascade` (deleting the server removes its settings, served
      sources, identity and cache deletes);
    - `TestConformanceTransferCapabilitiesMirrorColumns`.
  - `migration133_storage_mirror_test.go`: applies 133 on top of 132 for both dialects.
- [ ] **Step 2: Run** `cd gateway/backend && OP_AI_GATEWAY_TEST_POSTGRES_DSN=… go test ./internal/store/ -run 'Mirror|Migration133|TransferCapabilities'`.
  Expected: FAIL.
- [ ] **Step 3: Implement**, then run `go generate ./internal/tracing/...`.
- [ ] **Step 4: Run** `go test ./...` in `gateway/backend` (DSN set), `golangci-lint fmt --diff`,
  `golangci-lint run`. Expected: PASS. The `schema_column_coverage` and
  `delete_ai_server_cascade` guards must pass, so extend their tables.
- [ ] **Step 5: Commit** `feat(gateway): mirror store and migration 133`.

### Task 11: Portal mirror service — sources, profiles, settings, assignments, keys

**Files:**
- Create: `gateway/backend/internal/portal/{service_mirror.go,service_mirror_types.go,service_mirror_test.go}`
- Modify:
  - `portal/api.go` (hand-edit; then regenerate `api_tracing_gen.go`);
  - `portal/service.go` (sentinels; an in-memory `mirrorRuntime` on `Service` for client caps and
    usage);
  - `portal/service_server_roles.go`: `checkRemovedRolesUnused` refuses removing `storage` while the
    server serves mirror sources (`ErrServerRoleInUse`).

**Interfaces:**
- Consumes: Task 10 store; capability JSON (`MirrorJSON`) for the descriptors.
- Produces (service methods; all config writes need `isSystem` → `ErrPrincipalForbidden`):
  ```go
  func (s *Service) MirrorTypes(ctx, p auth.Token) ([]MirrorTypeDTO, error)   // union of reported descriptors, highest adapter_version per type; system or any storage manager
  func (s *Service) MirrorSources(ctx, p) ([]MirrorSourceDTO, error)          // incl. served_by[{server_id, name, priority}]
  func (s *Service) CreateMirrorSource(ctx, p, req MirrorSourceRequest) (MirrorSourceDTO, error)
  func (s *Service) UpdateMirrorSource(ctx, p, id string, req MirrorSourceRequest) (MirrorSourceDTO, error)
  func (s *Service) DeleteMirrorSource(ctx, p, id string) error               // ErrMirrorSourceInUse when a profile or server references it
  func (s *Service) MirrorProfiles(ctx, p) ([]MirrorProfileDTO, error)
  func (s *Service) CreateMirrorProfile(ctx, p, req MirrorProfileRequest) (MirrorProfileDTO, error)
  func (s *Service) UpdateMirrorProfile(ctx, p, id string, req MirrorProfileRequest) (MirrorProfileDTO, error) // a changed prefill list starts a run when a resolver exists (Task 13)
  func (s *Service) DeleteMirrorProfile(ctx, p, id string) error              // ErrMirrorProfileInUse while assigned
  func (s *Service) StorageMirror(ctx, p, serverID string) (StorageMirrorDTO, error)          // storage viewers (authorizeStorageCatalog); settings + served sources + usage + local internet + tools
  func (s *Service) PutStorageMirror(ctx, p, serverID string, req StorageMirrorRequest) (StorageMirrorDTO, error) // system only; issues the storage identity key on first served source, deletes it when none remain
  func (s *Service) ServerMirror(ctx, p, serverID string) (ServerMirrorDTO, error)            // server viewers; profile, container access, client caps, setup commands
  func (s *Service) PutServerMirror(ctx, p, serverID string, req ServerMirrorRequest) (ServerMirrorDTO, error) // system only; {profile_id|null, container_access}; issues/deletes the ai key
  func (s *Service) RotateServerMirrorKey(ctx, p, serverID string) error       // system only; ai or storage identity
  ```
- **Validation:**
  - The source name follows the Global Constraints regex, minus the reserved names
    (`mirror.name_invalid`); a duplicate → `mirror.name_taken`.
  - The type must be in the union (`mirror.type_unknown`).
  - `config` is checked against the type's `ConfigFields`: required fields, `url` = absolute https
    with no userinfo, query or fragment, `enum`, `pattern`.
  - `redirect_hosts` are bare host names (max 16).
  - `credential_env` matches `^[A-Za-z_][A-Za-z0-9_]*$`.
  - Profile:
    - the sources exist;
    - at most one per `variant_group` (`mirror.profile_conflict`);
    - exactly one `primary` pypi source when any pypi source is present (`mirror.profile_primary`);
    - `target` is checked against the union of the target fields of the profile's source types, with
      defaults filled (`mirror.profile_target_invalid`);
    - prefill entries ≤ 500, each `type` among the profile's types and `spec` ≤ 4 KiB.
  - `PutServerMirror` requires the AI role (`mirror.not_ai_server`). `PutStorageMirror` requires the
    storage role (`mirror.not_storage_server`).
- **Keys:** `compactRandomHexWithError(32)`, stored via `sealSecret`. A disk store without a cipher →
  `ErrMirrorSecretKeyRequired` (`409 mirror.secret_key_required`).
- **Setup commands in `ServerMirrorDTO.SetupCommands[]`:** `{target, command}`, one per native or WSL
  target that the client caps report.
  - Command: `sudo <binary> mirror-setup --port <port> --system-tools --pypi <primary> [--pypi-extra a,b] [--containers]`.
  - Shown only when a profile is assigned.
- **Every write** calls `s.transferDocumentChanged` for each affected server. Writes to sources and
  profiles affect every server with a mirror identity or served sources.

- [ ] **Step 1: Write the failing tests** in `service_mirror_test.go` (memory store, a fake
  `AgentFeatureReader`, and capability JSON with a pypi descriptor):
  - `TestMirrorConfigRequiresSystem`;
  - `TestCreateSourceValidatesAgainstDescriptor` (a missing `index_url`, an http URL, an unknown type);
  - `TestSourceNameRules`;
  - `TestProfileVariantConflict`;
  - `TestProfilePrimaryRequired`;
  - `TestProfileTargetDefaults` (`manylinux` → `2_28`);
  - `TestDeleteSourceInUse`;
  - `TestPutStorageMirrorIssuesStorageKey`;
  - `TestPutServerMirrorIssuesAIKeyAndCommands` (the exact command string for the
    pypi+pytorch-cu128 profile with container access);
  - `TestRotateKeyChangesHash`;
  - `TestMirrorTypesHighestVersionWins`;
  - `TestRemoveStorageRoleBlockedWhileServing`;
  - `TestMirrorWritesNotifyDocuments`.
- [ ] **Step 2: Run** `go test ./internal/portal/ -run Mirror`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test ./internal/portal/ ./internal/tracing/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(gateway): mirror sources, profiles, assignments and read keys`.

### Task 12: Document derivation, feature negotiation and ingestion

**Files:**
- Modify:
  - `portal/service_storage_document.go`:
    - the DTOs mirroring Task 4 byte for byte;
    - the feature consts `AgentFeatureMirrorServe`, `AgentFeatureMirrorClient`;
    - `AgentTransferDocument` adds `Storage.Mirror` and `Mirror`;
    - `RecordTransferCapabilities` takes the mirror blocks;
    - `RecordTransferReport` handles `mirror`.
  - `portal/service_mirror_document.go` (new): derivation helpers.
  - `gateway/agent_transfers.go`:
    - `validMirrorCaps`, `validMirrorClientCaps`;
    - `PushTransferDocument` gate extended to `mirror_client`;
    - `ingestTransferReport` bounds (≤ 64 prefill results, ≤ 256 fills, ≤ 64 deletes, ≤ 20 000
      artifact paths in total).
  - `gateway/agent_ingest.go`:
    - the `Mirror`, `MirrorClient` raw fields on `agentTelemetryRequest`;
    - `hadMirrorServe`/`hadMirrorClient` push on flip;
    - accept the `storage_mirror` disk kind.
  - `gateway/agent_features.go`: append `storage_mirror`.
- Test: `portal/service_mirror_document_test.go`, `gateway/agent_transfers_test.go`,
  `gateway/agent_ingest_test.go`.

**Interfaces:**
- Consumes: Tasks 10 and 11.
- Produces:
  - **`Storage.Mirror`** is derived only when the server has the storage role, declared
    `mirror_serve`, and serves at least one source. It contains:
    - `internet` and `retention` from the settings;
    - `sources` in priority order, with `credential_env`;
    - `keys`, one per identity whose scope intersects this server's sources:
      - an `ai` identity: the scope is its profile's sources ∩ served;
      - every other `storage` identity: the scope is all served sources;
      - `key_sha256 = hex(sha256(plaintext))`, recomputed per derivation;
    - `peer_key`: this server's own storage key;
    - `prefill`, `fills`, `cache_deletes` (Task 13).
  - **`Mirror`** (client) is derived only when the server declared `mirror_client` and has a profile.
    It contains:
    - `read_key`, `container_access`;
    - `sources` in profile order, each with `primary`;
    - `endpoints`: every server serving the source, ordered by priority then server id, derived with
      `copyNetworkPath(ctx, storage, client)`. An endpoint whose derivation fails is omitted. A source
      with no endpoint is still listed with `endpoints: []`, and the portal shows
      `mirror.no_network_path`.
  - `validMirrorCaps`: types ≤ 32, fields ≤ 32 each, presets ≤ 32, usage ≤ 256. A malformed part
    drops only that part, never the whole block, as `validInstallCaps` does.
  - Client caps go to `mirrorRuntime` (in memory) and to `mirror_client_json`.

- [ ] **Step 1: Write the failing tests:**
  - `TestMirrorServeSectionKeysAndScopes` (two AI clients with different profiles and one peer
    storage server: exact key scopes; the plaintext never appears in `Storage.Mirror`);
  - `TestMirrorServeSectionRequiresFeatureAndSources`;
  - `TestMirrorClientSectionEndpointsOrder` (priority, failover order, an unreachable server omitted);
  - `TestMirrorClientSectionRequiresFeature` (no `mirror_client` → no section, and the key is not
    delivered);
  - `TestDocumentHeldUntilFeaturesKnown` (the existing behaviour holds with mirror features);
  - `TestPushGateIncludesMirrorClient`;
  - `TestFeatureFlipPushesDocument`;
  - `TestValidMirrorCapsDropsPartsOnly`;
  - `TestGatewayDeclaresStorageMirror`;
  - `TestDiskKindStorageMirrorAccepted`;
  - `TestTransferReportMirrorBounds`.
- [ ] **Step 2: Run** `go test ./internal/portal/ ./internal/gateway/ -run 'Mirror|PushGate|FeatureFlip|DiskKind|StorageMirror'`.
  Expected: FAIL.
- [ ] **Step 3: Implement.** The ETag covers the new sections automatically.
- [ ] **Step 4: Run** `go test ./...` in `gateway/backend` (DSN set). Expected: PASS.
- [ ] **Step 5: Commit** `feat(gateway): derive mirror document sections and ingest mirror capabilities`.

### Task 13: Prefill runs, fills and cache deletes

**Files:**
- Create: `gateway/backend/internal/portal/{service_mirror_prefill.go,service_mirror_prefill_test.go}`
- Modify: `portal/api.go`, `portal/service_mirror_document.go` (the `prefill`, `fills` and
  `cache_deletes` arrays), `portal/service_storage_document.go` (`RecordTransferReport` → mirror
  handlers).

**Interfaces:**
- Consumes: Tasks 10–12.
- Produces:
  ```go
  func (s *Service) StartMirrorPrefill(ctx, p auth.Token, profileID string) (MirrorPrefillRunDTO, error) // Ruling 13 rights; ErrMirrorPrefillRunning; ErrMirrorNoResolver
  func (s *Service) MirrorPrefillRuns(ctx, p, profileID string) ([]MirrorPrefillRunDTO, error)          // latest 20, with per-entry results and fill progress
  func (s *Service) DeleteMirrorCache(ctx, p, serverID, source, prefix string) (MirrorCacheDeleteDTO, error) // storage managers (authorizeStorageManage)
  ```
- **Resolver choice**, at start. Eligible servers:
  - have the storage role and declared `mirror_serve`;
  - report `tools[type.Tool]` for every entry type in their caps;
  - have effective internet: settings `internet` and caps `Internet`;
  - for every source of the profile they do not serve, have at least one serving server reachable
    via `copyNetworkPath(ctx, serving, resolver)`.

  Order: most served sources of the profile, then server id. None → `mirror.no_resolver`.
- **State machine:** `queued` → `resolving` (first report) → `filling` (the resolver reported done;
  fills created) → `done`.
  - The run is `failed` when the resolver reports `failed`, or the resolver loses eligibility
    (`mirror.resolver_lost`).
  - Results are stored per entry. A run with failed entries still ends `done`, and the DTO counts
    `failed_entries`.
  - Fills: for each artifact group `{source, holder, paths}`, one fill per other server serving the
    source, with `Holder` = the holder's endpoint from `copyNetworkPath(ctx, holder, server)`.
  - More than 20 000 paths in total → `failed`, `mirror.prefill_too_large`.
- **Cache delete:** delivered in `cache_deletes` until reported terminal, then finished with counts.
- Runs started by a changed prefill list use `trigger_kind = "list_changed"`; a missing resolver is
  then recorded as a `failed` run, not an API error.

- [ ] **Step 1: Write the failing tests:**
  - `TestResolverChoice` (eligibility; most-served preference; no internet → skipped; no tool →
    skipped);
  - `TestPrefillRunDeliveredToResolverOnly`;
  - `TestPrefillReportCreatesFillsPerOtherServer`;
  - `TestPrefillRunCompletesAfterFills`;
  - `TestPrefillTooLarge`;
  - `TestPrefillSingleActivePerProfile`;
  - `TestPrefillRights` (a manager of a serving storage server may start one; a manager of an
    unrelated server may not);
  - `TestListChangeStartsRun`;
  - `TestCacheDeleteLifecycle`.
- [ ] **Step 2: Run** `go test ./internal/portal/ -run 'Prefill|Resolver|CacheDelete'`. Expected:
  FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test ./...` in `gateway/backend` (DSN set). Expected: PASS.
- [ ] **Step 5: Commit** `feat(gateway): mirror prefill runs with fan-out fills and cache deletes`.

### Task 14: NetBird family `op-gw-mirror-<id>`

**Files:**
- Create: `gateway/backend/internal/portal/{service_netbird_mirror_policies.go,service_netbird_mirror_policies_test.go}`
- Modify:
  - `service_netbird_policies.go` (`reconcileAllServerPolicies`, near its call to
    `reconcileStoragePoliciesWith`);
  - `service_netbird_peers.go` (the full sync pass, next to `reconcileStoragePoliciesWith`);
  - a hook from mirror writes and capability digests: `reconcileMirrorPoliciesAsync()`.

**Interfaces:**
- Produces:
  - `MirrorPolicyPrefix = "op-gw-mirror-"`;
  - `desiredMirrorRules(...) map[string][]storageRule` (reuse `storageRule`);
  - `reconcileMirrorPoliciesWith(ctx, ncfg, servers, policies)`, which runs under
    `s.netbird.policyMu`;
  - `reconcileMirrorPoliciesAsync()`.
- **Rules per storage server S** (port = S's reported listen port, only when `netbirdMeshReady` on
  both ends):
  - from each AI server whose profile includes a source S serves;
  - from each other storage server with mirror served sources (peer routing and fills).
- No linger. Same structure as the storage family: duplicates deleted, drift updated, empty families
  deleted. It never touches `op-gw-access-`, `op-gw-rpc-` or `op-gw-storage-`, nor they it.

- [ ] **Step 1: Write the failing tests:**
  - `TestDesiredMirrorRules` (AI with a matching profile → a rule; non-matching → none; peer storage
    → a rule; not mesh-ready → none);
  - `TestReconcileMirrorPoliciesCreatesUpdatesDeletes` (fake NetBird);
  - `TestMirrorFamilyIgnoresOtherFamilies`;
  - `TestMirrorPolicyPrefixDistinct`.
- [ ] **Step 2: Run** `go test ./internal/portal/ -run MirrorPolic`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test ./...` in `gateway/backend`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(gateway): NetBird policy family for mirror access`.

### Task 15: HTTP endpoints

**Files:**
- Create: `gateway/backend/internal/gateway/{portal_mirror_endpoints.go,portal_mirror_endpoints_test.go}`
- Modify:
  - `gateway/server.go` (mux);
  - `portal_storage_endpoints.go` (`/storage-servers/{id}/mirror` and `/mirror/cache`);
  - `portal_server_endpoints.go` (`/servers/{id}/mirror`, `/mirror/rotate-key`);
  - `error_map.go` or a new `portalMirrorErrRows`.

**Interfaces:**
- Routes (`requireWebScope(scopeGatewayUse)`; the service enforces rights):

  | Method and path | Service |
  |---|---|
  | `GET /api/portal/mirror/types` | `MirrorTypes` |
  | `GET` and `POST /api/portal/mirror/sources`, `PUT` and `DELETE /api/portal/mirror/sources/{id}` | sources |
  | `GET` and `POST /api/portal/mirror/profiles`, `PUT` and `DELETE /api/portal/mirror/profiles/{id}` | profiles |
  | `GET` and `POST /api/portal/mirror/profiles/{id}/prefill-runs` | runs |
  | `GET` and `PUT /api/portal/storage-servers/{id}/mirror` | storage settings |
  | `POST /api/portal/storage-servers/{id}/mirror/cache-deletes` (body `{source, prefix}`) | `DeleteMirrorCache` |
  | `GET` and `PUT /api/portal/servers/{id}/mirror` | AI assignment |
  | `POST /api/portal/servers/{id}/mirror/rotate-key` | `RotateServerMirrorKey` |

  Lists answer `{"data":[…]}`.
- Error rows:

  | Error | Status | Code |
  |---|---|---|
  | `ErrPrincipalForbidden` | 403 | (shared row) |
  | `ErrMirrorNotFound` | 404 | `mirror.not_found` |
  | name taken | 409 | `mirror.name_taken` |
  | name invalid | 400 | `mirror.name_invalid` |
  | unknown type | 400 | `mirror.type_unknown` |
  | invalid config | 400 | `mirror.config_invalid` |
  | profile conflict | 400 | `mirror.profile_conflict` |
  | primary missing | 400 | `mirror.profile_primary` |
  | invalid target | 400 | `mirror.profile_target_invalid` |
  | source in use | 409 | `mirror.source_in_use` |
  | profile in use | 409 | `mirror.profile_in_use` |
  | prefill running | 409 | `mirror.prefill_running` |
  | no resolver | 409 | `mirror.no_resolver` |
  | secret key required | 409 | `mirror.secret_key_required` |
  | not an AI server | 409 | `mirror.not_ai_server` |
  | not a storage server | 409 | `mirror.not_storage_server` |

- [ ] **Step 1: Write the failing tests:**
  - `TestPortalMirrorRoutes` (a table: method, path → status, using a fake `portal.API` that records
    the call);
  - `TestPortalMirrorErrorRows` (each sentinel → status + code);
  - `TestPortalMirrorMethodNotAllowed`.
- [ ] **Step 2: Run** `go test ./internal/gateway/ -run PortalMirror`. Expected: FAIL.
- [ ] **Step 3: Implement**, following the handler pattern of `portal_storage_endpoints.go`.
- [ ] **Step 4: Run** `go test ./...`, `golangci-lint fmt --diff`, `golangci-lint run` in
  `gateway/backend`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(gateway): portal endpoints for the storage mirror`.

---

## Phase C — Portal (`gateway/frontend`)

### Task 16: Mirror area and server sub-views

**Files:**
- Create:
  - `gateway/frontend/src/api/mirror.ts` (+ `mirror.test.ts`);
  - `src/components/MirrorView.tsx`, `MirrorSourcesSection.tsx`, `MirrorProfilesSection.tsx`,
    `MirrorPrefillPanel.tsx`, `StorageMirrorSection.tsx`, `ServerMirrorSection.tsx`, and each one's
    `*.test.tsx`;
  - `src/components/mirror/DescriptorForm.tsx`, which renders `config_fields`/`target_fields`
    generically.
- Modify:
  - `src/api.ts` (`...mirrorApi(fetcher)`, `export * from './api/mirror'`);
  - `src/components/shared/types.ts` (`View` += `'mirror'`);
  - `src/components/views.tsx` (entry `mirror`, `href: '/mirror'`, a lucide icon,
    `gate: (ctx) => ctx.isAdmin`);
  - `src/components/ServerList.tsx` (`mode` kinds `storageMirror` and `serverMirror`; row actions:
    storage-role servers → "Mirror", AI-role servers → "Mirror"; the API `Pick` list);
  - `src/components/shared/format.ts` (`errorLabelByCode` for every `mirror.*` code of Task 15);
  - `src/i18n.ts` (`de` and `en`, keys prefixed `mirror…`);
  - `NavSidebar.test.tsx` and `App.test.tsx` if they enumerate nav items.

**Interfaces:**
- Consumes: the Task 15 routes and DTOs. The TS interfaces mirror the Go DTOs in snake_case, with
  open enums as `string`.
- **MirrorView** has three sections:
  - Sources:
    - a table: name, type, upstream, served by, sync flag shown read-only;
    - "Add from preset" lists `types[].presets` and fills the form;
    - add, edit and delete dialogs.
  - Profiles:
    - ordered sources (up/down buttons), a primary toggle for pypi, the target form from the
      descriptors, and the prefill list (rows of type + spec);
    - a prefill panel per profile showing runs with per-entry state and fill progress, plus a "Run
      prefill" button.
- **StorageMirrorSection** (per storage server):
  - the served sources with priority and credential env;
  - internet on/off, showing "local switch off" when caps `internet` is false;
  - retention mode and limit;
  - per-source usage (entries, bytes, prefill bytes);
  - "Delete cache" per source or prefix through `ConfirmDialog`.
  - Edit controls are shown only to admins; managers see the cache delete.
- **ServerMirrorSection** (per AI server):
  - profile select and container-access switch (admin only);
  - key held yes/no and "Rotate key" (admin);
  - per-source state;
  - per-target config state;
  - setup state with `outdated` highlighted;
  - one `CurlRow` per setup command;
  - the container env values `PIP_INDEX_URL=http://<bridge>:<port>/<primary>/simple/` when container
    access is on.

- [ ] **Step 1: Write the failing tests:**
  - `mirror.test.ts`: every method hits the right path and method, and lists unwrap `data`.
  - `MirrorSourcesSection.test.tsx`: a preset fills the form; the submit body is exact; a
    `mirror.name_taken` error shows its label.
  - `MirrorProfilesSection.test.tsx`: reorder changes `sources` order in the body; the primary toggle
    is single-select; target fields render from the descriptor with the default `2_28`.
  - `MirrorPrefillPanel.test.tsx`: shows `failed_entries` and fill progress; "Run prefill" posts.
  - `StorageMirrorSection.test.tsx`: a viewer sees usage only; a manager sees "Delete cache"; an admin
    sees edit controls; "local switch off" when caps `internet:false`.
  - `ServerMirrorSection.test.tsx`: shows the setup command text exactly as the DTO gives it; the
    copy button calls `navigator.clipboard.writeText` with it; `outdated` is highlighted; the
    container env line appears only with container access.
  - The `views`/nav test: the Mirror entry is visible for admins only.
- [ ] **Step 2: Run** `cd gateway/frontend && npx vitest run mirror Mirror StorageMirror ServerMirror NavSidebar`.
  Expected: FAIL.
- [ ] **Step 3: Implement.** Reuse `Panel`, `ListTable`/`DataTable`, `ConfirmDialog`, `Field`,
  `SelectField`, `StatusChip`, `CurlRow`, `Breadcrumbs` and `useToast`. Import the API only via
  `../api` (`arch.test.ts`). Use loops instead of `findLast` and other ES2023 methods.
- [ ] **Step 4: Run** `npm run format:check && npm run lint && npm test && npm run build`. Expected:
  PASS.
- [ ] **Step 5: Commit** `feat(portal): mirror area, storage mirror settings and AI server mirror status`.

---

## Phase D — Documentation

### Task 17: Architecture docs and ADR-140

**Files:**
- Create: `docs/architecture/cross-cutting/storage-mirror.md`, linked from
  `docs/architecture/README.md` and from `storage-servers.md` (intent and a new short §24 pointer).
- Modify:
  - `networking-mesh.md` (new section for `op-gw-mirror`; the families list);
  - `agent-runtime-manager.md` (§7 features `mirror_serve`/`mirror_client` 0.30.0, §15 settings,
    §3.8 the WSL `mirror-config` helper command and the VM-boot rule);
  - `09-architecture-decisions.md` (ADR-140);
  - `reference/data-model.md` (migration 133; update every link to the migration-count anchor);
  - `reference/api-surface.md` and `reference/openapi.yaml` (Task 15 routes; agent document sections
    and report fields);
  - `reference/config-env.md`, `cross-cutting/configuration.md`, `security-auth-rbac.md` (mirror
    rights), `server-agent/README.md` (the `mirror-setup` subcommand).

- [ ] **Step 1: Write `storage-mirror.md`** from the spec and this plan's rulings. It must state
  plainly:
  - the trust model (spec §5.9);
  - the local hard switches (`mirror_allow_internet`, `mirror_client`);
  - the host allowlist and the "no open proxy" rule;
  - signed metadata is never rewritten;
  - the read-key and peer-key scopes;
  - the forwarder failover;
  - the `mirror-setup` contract, including what `--remove` restores;
  - phase-1 limits (pypi only; later flags refused).

  Then write **ADR-140**: "The storage mirror is a pull-through cache inside the storage agent,
  reached through a local forwarder with per-AI-server read keys; source types are agent adapters;
  system setup is a one-time manual `sudo` command".
- [ ] **Step 2: Run** `scripts/check-docs.sh`, and `go test ./...` in both Go modules (the README
  and config tests). Expected: PASS.
- [ ] **Step 3: Commit** `docs: storage mirror architecture and ADR-140`.

---

## Self-review notes

- **Spec coverage:**

  | Spec | Tasks |
  |---|---|
  | §5.1 | T2, T3, T11 (generic types via descriptors, Ruling 5) |
  | §5.2 | T11 (profiles, Ruling 6), T7 (pip/uv alike) |
  | §5.3 | T1, T2, T5, T4 (settings), T12 (documents), T13 (deletes) |
  | §5.4 | T10–T15, T16 |
  | §5.5 | T7, T8 |
  | §5.6 | T9 (phase-1 subset, Ruling 10) |
  | §5.7 | T6, T13 |
  | §5.9 | T17 |

  G1–G7, G8 (pypi) and G10 are covered.
- **Not in this phase by design:** §5.8 sync (phase 5) and the other source types (phases 2–4).
- **Type names** shared across tasks are defined once in Task 4's Interfaces (wire) and Task 10's
  (store).

## Later phases (each gets its own plan after the previous PR merges)

- **Phase 2 — `huggingface` and `files`:**
  - adapters with Xet header stripping, `HF_HUB_DISABLE_XET=1` and `HF_ENDPOINT` in
    `clientcfg.Env`;
  - LFS sha256 from the API;
  - prefill fetched by the agent itself;
  - `mirror-setup --system-tools` adds `/etc/environment` lines.
- **Phase 3 — `apt` and `oci`:**
  - adapters, with signed metadata passthrough and Packages-hash checks;
  - per-OCI-source forwarder ports from `mirror_client_oci_base_port` (7481);
  - the rest of `mirror-setup` (`--apt`, `--oci`, `--docker`, `--exclusive`,
    `--apt-ignore-valid-until`, `insecure-registries` for `--containers`);
  - apt prefill on a Debian-family storage server (`mirror_tool_apt_get`).
- **Phase 4 — `conda`, `npm`, `maven`:**
  - adapters plus their tool settings and client files (`.condarc`, `.npmrc`, `settings.xml`);
  - npm needs absolute tarball URLs, so the forwarder adds an `X-OP-Mirror-Base` header that the npm
    adapter uses instead of relative links.
- **Phase 5 — optional sync:**
  - the per-source `sync` flag (the column exists from migration 133);
  - per-pair peer keys;
  - index comparison and pulls of immutable artifacts.
