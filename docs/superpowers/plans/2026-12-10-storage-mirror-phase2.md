# Storage Mirror — Phase 2 (huggingface, files, cache browser) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** `huggingface_hub`/`transformers` and plain-file downloads (GitHub releases) work offline
through the storage mirror, with every Hugging Face artifact verified, every unverified file marked,
and a portal cache browser per storage server.

**Architecture:**
- **Agent core** (`internal/mirror`, `.../store`) gains a git-blob-SHA-1 check, an explicit
  unverified-artifact path that only a type whose descriptor says `unverified` can reach, upstream
  error headers, a kept `Link` header and wildcard redirect hosts.
- **Two new adapters**, `internal/mirror/huggingface` and `internal/mirror/files`, plus agent-side
  prefill for both in `internal/mirror/prefill`. The mirror never redirects a Hugging Face client: it
  answers `resolve` itself from its store, with the headers the hub client reads.
- **AI side**: `clientcfg.Env` adds `HF_ENDPOINT`, `HF_HUB_DISABLE_XET=1`,
  `OP_MIRROR_HUGGINGFACE_URL`, `OP_MIRROR_FILES_URL`; the forwarder passes its own base URL
  (`X-OP-Mirror-Base`) so tree pagination links point back at it; `mirror-setup` gains `--hf` and
  `--no-pypi` and a marked block in `/etc/environment`.
- **Gateway**: types stay generic (a descriptor `primary` flag replaces the hard-coded `pypi`),
  per-type prefill spec checks, and an in-memory cache listing that travels as request/result in the
  existing transfer document (the Hugging Face listing pattern of `service_storage_hf.go`).
- **Portal**: Hugging Face and files prefill row editors, descriptor-driven primary flags, the cache
  browser.

**Tech Stack:** Go 1.26 (`server-agent`, `gateway/backend`), React + TypeScript + vitest
(`gateway/frontend`), Markdown docs. No migration.

**Spec:** `docs/superpowers/specs/2026-12-10-storage-mirror-design.md` (§8 item 2). Read §5.1–§5.7
wherever huggingface, files or HF appear, §5.4 Portal, §5.9 and §7. What Phase 1 built is
`docs/architecture/cross-cutting/storage-mirror.md` and ADR-140; read both before any task.

**Scope:** spec §8 phase 2, one PR. Phase 1 rulings stand unless this plan says otherwise.

## Global Constraints

- **Repo rules:** English repo text; no local host names or LAN IPs; no co-author trailer and no AI
  mention in commits; never commit to `main`; all work on `feat/storage-mirror-phase2`.
- **Agent version:** `agent.Version = "0.31.0"` (bumped once, in Task 1). New const
  `sinceMirrorPhase2 = "0.31.0"` in `features.go`; new agent feature `mirror_cache_list` (Task 8).
  Before finalizing, check that no merged PR took 0.31.0 or ADR-141.
- **ADR:** **ADR-141** (highest today is ADR-140). **No migration** (highest is 133; nothing in this
  phase is persisted on the gateway).
- **Go, per module** (`server-agent`, `gateway/backend`): `golangci-lint fmt --diff`,
  `golangci-lint run` (gofumpt, gocritic), `go test ./...`, `GOOS=windows go vet ./...`, and
  `go test ./internal/archtest/` after any new package or import (exact edges; new packages need
  allowlist entries). Linux-tagged agent tests (`mirrorsetup`, `forward` bridge) run in the local
  `golang:1.26` container with the module cache mounted and `GOPROXY=off`; check `docker info` first
  and never start Docker Desktop.
- **Gateway:** after new `portal.API` methods run `go generate ./internal/tracing/...` in
  `gateway/backend`, then `scripts/add-license-headers.sh`. Store-touching tests would need the
  postgres DSN `OP_AI_GATEWAY_TEST_POSTGRES_DSN=postgres://postgres:postgres@localhost:55432/op_test?sslmode=disable`
  and `forEachRoutingStore`; this phase adds no store method, so none should be needed — if a task
  finds it must touch the store, stop and report.
- **Frontend:** `npm run format:check`, `npm run lint`, `npm test`, `npm run build`; no ES2023 lib
  methods (`findLast`, `toSorted`, …: use loops); every new i18n key in `de` and `en`.
- **Complexity:** Sonar cognitive complexity ≤ 15 per function (Go and TS), ≤ 7 parameters.
- **Secrets:** a key, token or credential value is never logged, never in a URL, never in an error
  message or report. The run token of the internal endpoint appears only in loopback URLs the agent
  itself uses.
- **Wire names:** source names `^[a-z0-9][a-z0-9-]{0,31}$`, reserved `v1`, `r`, `files` (so the
  files preset is named `github`, the Hugging Face preset `hf`).
- **Agent messages:** fixed English per code; never a path, URL or upstream body in a message.
- **Verification before the PR:** all of the above, `scripts/check-docs.sh`, and the local Sonar
  gate (`make sonar-scan`, then `make sonar-findings && make sonar-branch-findings`), judged by
  branch-attributed findings.

## Rulings made while planning (beyond R2-1..R2-8; copy into the ledger)

1. **The mirror never redirects a Hugging Face client.** `resolve` HEAD and GET are answered by the
   mirror with `200`, `X-Repo-Commit`, `ETag`, `X-Linked-Etag`, `X-Linked-Size`, never a `Location`;
   the mirror follows upstream redirects itself (huggingface.co answers non-LFS files with a
   relative `307` to `/api/resolve-cache/…` and LFS files with a `302` to a CDN host). So "rewrite
   every redirect" holds vacuously. HEAD never fetches the artifact.
2. **Per-file hashes come from the tree API**, from the listing of the file's parent directory at
   the commit (`lfs.oid` for LFS, `oid` = git blob id otherwise). The tree API answers a file path
   with `404`, and `paths-info` is a POST the mirror cannot carry.
3. **`paths-info` is out of scope** (POST with a form body; forwarder, listener and internal
   endpoint are GET/HEAD only by Phase 1 design). `hf_hub_download`, `snapshot_download` and
   transformers' `cached_file`/`has_file`/`list_repo_templates` do not use it; `HfFileSystem.info`
   on an unlisted path does. Documented limit.
4. **`X-OP-Mirror-Base`.** The hub client follows `Link: <url>; rel="next"` verbatim, so the URL
   must be absolute and point at whatever the client used. The forwarder sets
   `X-OP-Mirror-Base: http://<Host>/<source>/` (its `Host` is already restricted), the internal
   endpoint sets its own `/r/<token>/<source>/` base and passes it to peers. The adapter validates it
   (`mirror.ValidBase`) and without a valid one writes a query-only relative reference. Pages are
   stored with the upstream `Link`; the rewrite happens per answer. (Phase 1's plan foresaw this
   header for npm in phase 4.)
5. **Wildcard redirect hosts** `*.<domain>` (at least two labels after `*.`, never matching the
   bare domain), in the agent fetcher and the gateway's redirect-host validation. huggingface.co
   redirects to region CDN hosts (`us.aws.cdn.hf.co` observed on 2026-12-10, plus `cdn-lfs*.hf.co`,
   `cas-bridge.xethub.hf.co`), so a fixed list would break downloads by region.
6. **`xetHash` is stripped from stored tree pages** (huggingface_hub skips the HEAD and downloads
   over Xet from a cached tree entry carrying it). The Xet `Accept` the client sends is ignored.
7. **A descriptor flag `primary`** replaces `mirrorPrimaryType = "pypi"` (gateway) and
   `PRIMARY_TYPES = ['pypi']` (portal): a type that sets it needs exactly one primary source per
   profile that holds it. pypi (adapter version 2), huggingface and files set it. A pypi descriptor
   of version 1 (0.30.0 agents) is normalized to `primary: true`.
8. **A descriptor flag `unverified`** marks a type that may store artifacts without a published
   hash (files only). `serve` copies it into `mirror.Source.AllowUnverified`;
   `Cache.ArtifactUnverified` refuses any source without it, and `Cache.Artifact` now refuses an
   empty hash on every cache, not only peer caches. pypi and huggingface can therefore not reach the
   unverified path, by construction and by test.
9. **Files entries:** a stored entry whose hash differs from a prefill entry's hash is removed and
   refetched under that hash (the admin's hash is the authority). The expected hash travels as
   `X-OP-Mirror-Expect-SHA256`, honored only with prefill origin. Every stored files answer carries
   `X-OP-Mirror-SHA256` and, when unverified, `X-OP-Mirror-Unverified: 1`; a peer fill verifies
   against the holder's header and copies the mark (trusting the holder, as pypi fills trust its
   page). A files request with a query, or whose decoded path contains `?`, is `400
   mirror.bad_request`; a moving pointer is `409 mirror.mutable_path`, configured per source in
   `mutable_paths` (comma-separated `path.Match` patterns matched against every segment prefix).
10. **Prefill spec format:** huggingface and files specs are JSON objects in the existing `spec`
    string, canonicalized by the gateway (fixed key order, defaults filled). The portal renders
    structured fields for them.
11. **Prefill run documents carry each source's `config`** (`MirrorRouteSource.Config`, prefill runs
    only), so the resolver can match a files URL to a source it does not serve itself.
12. **Fills replicate Hugging Face metadata:** a fill path may carry `?query` (split at the first
    `?`); the HF prefill reports the revision key (for revisions without `/`) and the tree page keys
    with the artifacts; a fill path whose stored entry is meta is refreshed from the holder.
13. **Prefill progress:** a running report whose artifact path count grew counts as progress
    (in-memory per run on the gateway), so a long HF entry does not stall after 6 h; HF entries
    report progress after each file.
14. **WSL helper feature `mirror_env_hf`:** an older helper refuses unknown `--env` names, so the
    new names go only to helpers that list it (others get the Phase 1 names). Setup rows report
    `flags` (`hf`, `no-pypi`) the target's binary supports; the portal emits `--hf`/`--no-pypi`
    only for those.
15. **`mirror-setup --no-pypi`** for profiles without pypi (`--pypi` keeps its default `pypi` for
    Phase 1 commands). `/etc/environment` gets a marked block; operator-set `HF_ENDPOINT` /
    `HF_HUB_DISABLE_XET` lines or a symlinked file leave it untouched with a warning; `--remove`
    deletes exactly the block.
16. **Cache browser channel:** request/result in the transfer document (`storage.mirror.cache_lists`
    ↔ report `mirror.cache_lists`), gateway in memory, the portal polls — the Hugging Face listing
    pattern (`RequestHFListing`/`HFListing`). Rejected: a new WebSocket frame pair (a second
    channel, what R2-7 forbids); the runtime-log watch frame (a stream, not request/response); the
    full index in capabilities (unbounded); the gateway reading the storage listener (the gateway is
    not on the data path and has no mesh path or key for it). A list result is ≤ 64 KiB; the
    report's prefill budget shrinks by the lists' encoded size, so the mirror part stays ≤ 640 KiB.
17. **No per-AI-server usage view** (R2-8): store entries do not record which key fetched them;
    deriving it needs access-log aggregation, not the cache browser.
18. **Phase 1 per-run bounds stay** (20 000 paths, 512 KiB encoded artifacts). An HF artifact path
    is about 100 bytes encoded, so one run carries about 5 000 HF files; larger repos need several
    entries in several profiles or fail with `mirror.prefill_too_large`. No byte cap per run (the
    store cap applies).

## Review Focus

1. **An HF file missing offline.** The answer must not tell the hub client the file does not exist:
   a miss offline is `404` + `X-OP-Mirror: miss-offline` **without** `X-Error-Code`, else
   huggingface_hub writes a `.no_exist` marker and remembers the absence. → Task 3
   `TestResolveMissOfflineHasNoErrorCode`.
2. **`main` moves upstream.** Online, after the 10 min TTL `main` resolves to the new commit; files
   of the old commit stay served; offline the last good mapping is used. → Task 3
   `TestRevisionTTLAndOfflineLastGood`.
3. **pypi or huggingface reaching the unverified path.** Expected: refused (`409
   mirror.integrity_unknown`), nothing stored. → Task 1 `TestArtifactUnverifiedNeedsAllow`,
   `TestArtifactRefusesEmptyHash`; Task 2 `TestOnlyUnverifiedTypesAllowUnverified`.
4. **`/releases/latest/download/x` through the files source.** Expected: `409 mirror.mutable_path`,
   no upstream request, nothing stored. → Task 2 `TestMutablePathRefused`.
5. **A forged `X-OP-Mirror-Base`** (CR/LF, quotes, `javascript:`, another source's path). Expected:
   ignored, the `Link` is a query-only relative reference, no header injection. → Task 1
   `TestValidBase`, Task 3 `TestTreeLinkUsesValidatedBase`.

---

## Phase A — Agent (`server-agent`)

### Task 1: Core integrity paths, store marks, fetcher wildcards, version

**Files:**
- Modify: `server-agent/internal/mirror/store/{store.go,index.go}`, `store_test.go`
- Modify: `server-agent/internal/mirror/{mirror.go,fetch.go,cache.go,serve_util.go}`, `cache_test.go`, `fetch_test.go`, `mirror_test.go`
- Modify: `server-agent/internal/sample/sample.go` (`MirrorType`), `server-agent/internal/mirror/pypi/pypi.go` (descriptor), `server-agent/internal/mirror/serve/service.go` (`buildConfigLocked`), `server-agent/internal/agent/{agent.go,features.go}` (version only)

**Interfaces:**
- Produces:
  ```go
  // store
  type Entry struct{ /* existing */ ; Unverified bool } // journal field "unverified", omitempty; old journals read false
  func (w *Writer) CommitUnverified(meta map[string]string, origin Origin) (Entry, error)
  func (s *Store) MarkVerified(source, key string) error // ErrNotFound when absent
  func (s *Store) Remove(source, key string) (removed bool, err error) // exactly one key
  // sample
  type MirrorType struct{ /* existing */ ; Primary bool `json:"primary,omitempty"`; Unverified bool `json:"unverified,omitempty"` }
  // mirror
  type Source struct{ /* existing */ ; AllowUnverified bool }
  type Check struct{ SHA256, GitBlobSHA1 string; Size int64 } // GitBlobSHA1 needs Size >= 0
  func (c *Cache) ArtifactChecked(ctx context.Context, src Source, key, upstreamURL string, chk Check, origin store.Origin) (Stream, error)
  func (c *Cache) ArtifactUnverified(ctx context.Context, src Source, key, upstreamURL string, origin store.Origin) (Stream, error)
  func (c *Cache) Remove(src Source, key string) error
  func StreamEntry(s Stream) (store.Entry, bool) // the entry of a complete stored blob; false while in flight
  func ValidBase(v, source string) (string, bool)
  var ErrUnverifiedMismatch error // wraps store.ErrIntegrity
  type StatusError struct{ Status int; Header http.Header } // Header: only X-Error-Code, X-Error-Message of the upstream answer
  const (
      HeaderSHA256       = "X-OP-Mirror-SHA256"
      HeaderUnverified   = "X-OP-Mirror-Unverified"
      HeaderExpectSHA256 = "X-OP-Mirror-Expect-SHA256"
      HeaderBase         = "X-OP-Mirror-Base"
      MetaLink           = "link" // stored meta key of the upstream (or peer) Link header
  )
  ```
  `Artifact(ctx, src, key, url, sha, origin)` stays and is `ArtifactChecked(…, Check{SHA256: sha}, …)`.
- Rules:
  - An empty `Check` (no SHA256, no GitBlobSHA1) → `ErrIntegrityUnknown` on **every** cache.
  - `GitBlobSHA1`: the cache hashes `"blob " + decimal(Size) + "\x00"` followed by the body with
    SHA-1 while copying, and before commit checks the hex digest and that exactly `Size` bytes
    arrived; a mismatch aborts the writer with `store.ErrIntegrity` (joiners' final `Read` fails, as
    for sha256).
  - `ArtifactUnverified` on a source without `AllowUnverified` → `ErrIntegrityUnknown`, no request.
    Upstream: commits with `CommitUnverified`. Peer cache: the peer answer must carry
    `X-OP-Mirror-SHA256` (64 lower hex), which the body is verified against; the entry is
    unverified exactly when the answer carries `X-OP-Mirror-Unverified: 1`; no header →
    `ErrIntegrityUnknown`.
  - A checked call (`SHA256` set) that hits an **unverified** entry compares the entry's SHA256:
    equal → `MarkVerified` and serve; different → `ErrUnverifiedMismatch`, nothing served. A hit of a
    verified entry is served without comparing (Phase 1 R-T2b). A checked call never joins an
    unverified flight: it waits for it to end and looks again.
  - `refreshMeta` keeps the response's `Link` header in `meta[MetaLink]` (upstream and peer alike)
    unless the transform overrides it. Non-2xx answers return `*StatusError` with `Header` holding
    only `X-Error-Code` and `X-Error-Message`, each cut to 256 bytes of printable ASCII.
  - `ValidBase`: `v` is `http://` or `https://`, a host without userinfo, a path ending in
    `/<source>/`, at most 512 bytes, only printable ASCII without space, `"`, `<`, `>`, `,`, `;`,
    `\`; returns `v` and true, else `"", false`.
  - Fetcher `allowed(host)`: a redirect host `*.d` matches a host `x.d` (one or more labels before
    `.d`), never `d` itself; `d` must have at least two labels (`*.co` never matches).
  - `serve.buildConfigLocked` sets `AllowUnverified: a.Type().Unverified`.
  - pypi descriptor: `AdapterVersion: 2`, `Primary: true`; nothing else changes.

- [ ] **Step 1: Write the failing tests:**
  - `store_test.go`:
    - `TestStoreCommitUnverifiedPersists`: `CommitUnverified` → `Lookup(...).Unverified == true`;
      after `Close`+`Open` still true; an old-format journal line without the field reads `false`.
    - `TestStoreMarkVerified`: true → false, persisted; absent key → `ErrNotFound`.
    - `TestStoreRemoveExactKey`: entries `a/b` and `a/bc`; `Remove("s","a/b")` → `(true, nil)`,
      `a/bc` still present, `Usage()["s"].Entries == 1`.
  - `cache_test.go`:
    - `TestArtifactRefusesEmptyHash`: `Artifact(..., "", ...)` on a non-peer cache →
      `ErrIntegrityUnknown`, the fake transport saw 0 requests.
    - `TestArtifactGitBlobSHA1`: body `"hello\n"`, `Check{GitBlobSHA1: "ce013625030ba8dba906f756967f9e9ca394464a", Size: 6}` →
      stored; the same with `Size: 7` and with a wrong digest → final `Read` error wraps
      `store.ErrIntegrity`, no entry.
    - `TestArtifactUnverifiedNeedsAllow`: `AllowUnverified: false` → `ErrIntegrityUnknown`, 0
      requests; `true` → stored, `Unverified == true`, entry SHA256 equals sha256 of the body.
    - `TestCheckedHitOfUnverifiedEntry`: unverified entry with body B; `ArtifactChecked` with
      sha256(B) → served and now verified; with another hash → `errors.Is(err, ErrUnverifiedMismatch)`
      and `errors.Is(err, store.ErrIntegrity)`.
    - `TestPeerUnverifiedUsesHolderHash`: peer answer with `X-OP-Mirror-SHA256: sha256(B)` and
      `X-OP-Mirror-Unverified: 1` → stored unverified; without the SHA header →
      `ErrIntegrityUnknown`; with a wrong SHA header → integrity error.
    - `TestMetaKeepsLinkHeader`: upstream `Link: <https://hub.example/p2>; rel="next"` →
      `entry.Meta["link"]` equals it.
    - `TestStatusErrorCarriesErrorHeaders`: upstream `404` with `X-Error-Code: EntryNotFound`,
      `X-Error-Message: Entry not found`, `X-Other: x` → `StatusError{Status: 404}` whose `Header`
      has exactly the two names.
  - `fetch_test.go`: `TestFetcherWildcardRedirectHost`: redirect hosts `["*.hf.co"]` → a redirect to
    `us.aws.cdn.hf.co` and `cas-bridge.xethub.hf.co` followed; to `hf.co`, `evilhf.co` and
    `hf.co.evil.example` → `ErrHostNotAllowed`; `["*.co"]` matches nothing.
  - `mirror_test.go`: `TestValidBase` table: `http://127.0.0.1:7480/hf/` ok for source `hf`;
    `http://127.0.0.1:7480/r/<64 hex>/hf/` ok; `http://h/other/` (wrong source), `ftp://h/hf/`,
    `http://u@h/hf/`, `http://h/hf/\r\nX: y`, `http://h/hf/"`, 513 bytes → refused.
  - `serve/service_test.go`: `TestOnlyUnverifiedTypesAllowUnverified`: two fake adapters, one with
    `Unverified: true`; after `Apply` only its source has `AllowUnverified`.
  - `agent/features_test.go`: `TestMirrorFeaturesRegistered` now expects `Version == "0.31.0"`.
- [ ] **Step 2: Run** `cd server-agent && go test ./internal/mirror/... ./internal/agent/`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces. The git-blob hasher lives in the flight (fed in
  `copyBody`); verification happens in `lead` before `Commit(meta, origin, "")`. Update the version
  doc block in `agent.go` (one line: 0.31.0, storage mirror phase 2).
- [ ] **Step 4: Run** `go test -race ./internal/mirror/... ./internal/agent/ && go test ./internal/archtest/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): mirror integrity checks for git blobs and unverified files`.

### Task 2: files adapter (`internal/mirror/files`)

**Files:**
- Create: `server-agent/internal/mirror/files/{files.go,files_test.go}`
- Modify: `server-agent/internal/archtest/arch_test.go` (`internal/mirror/files: {internal/mirror, internal/mirror/store, internal/sample}`), `server-agent/mirror_wiring.go` (adapter list; root import edge), `server-agent/internal/mirror/serve/service_test.go` (fill test)

**Interfaces:**
- Consumes: Task 1 (`ArtifactChecked`, `ArtifactUnverified`, `Cache.Remove`, `StreamEntry`, headers).
- Produces:
  ```go
  func New() mirror.Adapter
  const BaseURLField = "base_url"; const MutablePathsField = "mutable_paths"
  func MutablePath(patterns, decodedPath string) bool
  ```
  `Type()`: `{Type:"files", AdapterVersion:1, Primary:true, Unverified:true,
  ConfigFields:[{base_url, url, required}, {mutable_paths, pattern, Pattern:"[A-Za-z0-9._*/,-]{0,1024}"}],
  TargetFields:[], Presets:[{Name:"github", Config:{base_url:"https://github.com",
  mutable_paths:"*/*/releases/latest,*/*/archive/refs/heads"},
  RedirectHosts:["objects.githubusercontent.com","release-assets.githubusercontent.com"]}]}`
  (GitHub release downloads redirect to `release-assets.githubusercontent.com` today; checked
  2026-12-10.)
- Routes: every path below `/<source>/`, GET and HEAD.
  - Query present, or decoded path empty, with `.`/`..`/empty segments, a `?`, a control character
    or over 1024 bytes → `400 {"code":"mirror.bad_request"}`.
  - `MutablePath(config[mutable_paths], path)` → `409 {"code":"mirror.mutable_path"}`, no request.
    `MutablePath` is true when `path.Match(p, prefix)` holds for any comma-separated pattern `p` and
    any segment prefix (`a`, `a/b`, …) of the path.
  - Store key = decoded path. Upstream = `strings.TrimSuffix(base_url,"/") + "/" + segment-escaped path`.
  - Prefill origin with a valid `X-OP-Mirror-Expect-SHA256` (64 hex, lower-cased) →
    `ArtifactChecked(Check{SHA256})`; on `ErrUnverifiedMismatch`, `Cache.Remove` and retry once.
    Otherwise → `ArtifactUnverified`. The header is ignored for on-demand origin.
  - A stored answer (`StreamEntry` true) carries `X-OP-Mirror-SHA256: <entry sha>` and, when
    unverified, `X-OP-Mirror-Unverified: 1`.
  - `ErrMissOffline` → `404` + `X-OP-Mirror: miss-offline`; other errors → `mirror.WriteError`.

- [ ] **Step 1: Write the failing tests** (`httptest` upstream behind the fetcher transport, real store in `t.TempDir()`):
  - `TestFilesOnDemandStoredUnverified`: GET `cli/cli/releases/download/v2.60.0/gh.tgz` → 200 with
    the body; the entry is unverified; a second GET makes no upstream request and carries
    `X-OP-Mirror-Unverified: 1` and `X-OP-Mirror-SHA256`.
  - `TestFilesRedirectToReleaseAssets`: upstream `302` to `release-assets.githubusercontent.com` →
    followed; to `example.org` → `502 mirror.host_not_allowed`.
  - `TestMutablePathRefused`: `cli/cli/releases/latest/download/gh.tgz` and
    `o/r/archive/refs/heads/main.tar.gz` with the preset patterns → `409 mirror.mutable_path`, 0
    upstream requests; `o/r/releases/download/latest/x` → served (not a pointer).
  - `TestFilesQueryRefused`: `a/b?x=1` → `400 mirror.bad_request`.
  - `TestFilesPrefillHashVerifies`: prefill env, `X-OP-Mirror-Expect-SHA256` = sha256(body) → stored
    verified; a wrong hash → `502 mirror.integrity_failed` (or aborted), nothing stored.
  - `TestFilesPrefillHashReplacesMismatchingEntry`: stored unverified body A; prefill with
    sha256(B) while upstream now serves B → entry replaced, verified, SHA256 = sha256(B).
  - `TestFilesExpectHeaderIgnoredOnDemand`: on-demand GET with the header → entry still unverified.
  - `TestFilesMissOffline`.
  - `serve/service_test.go`: `TestFillCopiesUnverifiedMark`: holder stores an unverified file; a
    fill of that path on a second service stores it unverified with the same SHA256; a verified
    holder entry fills verified.
- [ ] **Step 2: Run** `go test ./internal/mirror/files/ ./internal/mirror/serve/`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces; add `files.New()` to `Adapters` in `mirror_wiring.go`.
- [ ] **Step 4: Run** `go test -race ./internal/mirror/... && go test ./internal/archtest/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): files mirror adapter with unverified marks and moving-pointer refusal`.

### Task 3: huggingface adapter (`internal/mirror/huggingface`) and fills of metadata

**Files:**
- Create: `server-agent/internal/mirror/huggingface/{hf.go,routes.go,tree.go,hf_test.go,tree_test.go}` plus `testdata/` (a trimmed revision JSON and two tree pages, one with `xetHash` and `lfs`)
- Modify: `server-agent/internal/mirror/serve/{fills.go,peer.go}` and tests; archtest (`internal/mirror/huggingface: {internal/mirror, internal/mirror/store, internal/sample}`); `mirror_wiring.go`

**Interfaces:**
- Consumes: Task 1 (`ArtifactChecked`, `StatusError.Header`, `MetaLink`, `ValidBase`, `HeaderBase`).
- Produces:
  ```go
  func New() mirror.Adapter
  const BaseURLField = "endpoint"; const KindModels = "models"; const KindDatasets = "datasets"
  func ValidRepo(repo string) bool     // ^([A-Za-z0-9][A-Za-z0-9._-]{0,95}/)?[A-Za-z0-9][A-Za-z0-9._-]{0,95}$
  func ValidRevision(rev string) bool  // ^[A-Za-z0-9._/-]{1,128}$ without ".."
  func RevisionKey(kind, repo, rev string) string                          // "api/<kind>/<repo>/revision/<rev>"
  func TreeKey(kind, repo, sha, dir string, recursive bool, cursor string) string // "api/<kind>/<repo>/tree/<sha>[/<dir>]?<canonical query>"
  func ResolveKey(kind, repo, sha, path string) string                     // "<repo>/resolve/<sha>/<path>", "datasets/" prefix for datasets
  ```
  `Type()`: `{Type:"huggingface", AdapterVersion:1, Primary:true, ConfigFields:[{endpoint, url, required}],
  TargetFields:[], Presets:[{Name:"hf", Config:{endpoint:"https://huggingface.co"},
  RedirectHosts:["*.hf.co","cdn-lfs.huggingface.co","cdn-lfs-us-1.huggingface.co","cdn-lfs-eu-1.huggingface.co"]}]}`.
- Routes below `/<source>/` (paths split on the **escaped** path, so a quoted revision such as
  `refs%2Fpr%2F1` is one segment; repo validated with `ValidRepo`, revision with `ValidRevision`):

  | Route | Behaviour |
  |---|---|
  | `api/{models,datasets}/<repo>` and `…/revision/<rev>` | Upstream JSON passed through. Allowed query `blobs`, `securityStatus` (bools), `expand` (repeatable, `[A-Za-z]{1,64}`, ≤ 32); others dropped; the canonical query (sorted, `url.Values.Encode`) is part of the key and the upstream URL. TTL 10 min, immutable (100 years) when `rev` is 40 lower hex. Offline: last good copy |
  | `api/{models,datasets}/<repo>/tree/<rev>[/<dir>]` | `rev` resolved to a sha; key `TreeKey`, immutable. Query: `recursive`, `expand` (any case of true/false/1/0, canonical `true`/`false`, both always present), `cursor` (≤ 512 printable), `limit` (1..1000). Transform drops `xetHash` from every entry. Answer: the stored page plus `Link: <BASE api/<kind>/<repo>/tree/<sha>[/<dir>]?<next query>>; rel="next"` when the stored `meta["link"]` has a next URL; BASE = `ValidBase(r.Header.Get(HeaderBase))`, else the reference is `<?<next query>>`. The next query keeps only the allowed params of the stored next URL, whatever its host |
  | `<repo>/resolve/<rev>/<path>`, `datasets/<repo>/resolve/<rev>/<path>` | `rev` → sha; file info from the parent directory's pages (`TreeKey(kind, repo, sha, dir, false, cursor)`, following stored next links, at most 1000 pages). Absent → `404`, `X-Error-Code: EntryNotFound`, `X-Error-Message: Entry not found`. Headers on HEAD and GET: `X-Repo-Commit: <sha>`, `ETag` and `X-Linked-Etag` = `"<lfs.oid>"` for LFS else `"<oid>"`, `X-Linked-Size: <size>`, `Accept-Ranges: bytes`; HEAD adds `Content-Length` and fetches nothing. GET: `ArtifactChecked(key=ResolveKey, upstream=<endpoint>/[datasets/]<repo>/resolve/<sha>/<escaped path>, Check{SHA256: lfs.oid} or Check{GitBlobSHA1: oid, Size: size})` |
  | anything else (`spaces/…`, `api/spaces/…`, `…/paths-info/…`) | `404` |

  - Resolution of a mutable `rev`: `RevisionKey` meta (no query), field `sha` must be 40 lower hex,
    else `502 mirror.upstream_failed`.
  - Upstream `401`/`403`/`404` on any meta → the same status with the upstream `X-Error-Code` and
    `X-Error-Message` (from `StatusError.Header`), body `{"error":"<message>"}`; never stored.
  - `ErrMissOffline` → `404` + `X-OP-Mirror: miss-offline`, **no** `X-Error-Code`.
  - No answer ever carries `Location`, `X-Xet-*` or an upstream `Link`.
  - Decoded paths containing `?` → `400 mirror.bad_request`.
- **Fills (serve):** `fetchThrough` splits a path at the first `?` into `Path` and `RawQuery`;
  `peer.go` `mirrorPath(source, key)` does the same when it builds the holder URL. In `fillPath`, a
  path whose stored entry is `KindMeta` is fetched through `holder.refetch` (replaced with the
  holder's copy) instead of counting as done.

- [ ] **Step 1: Write the failing tests** (`httptest` upstream that serves the testdata, real store):
  - `TestRevisionPassThroughAndQuery`: `api/models/org/m/revision/main?blobs=True&foo=1` → upstream
    saw `?blobs=true` only; body equal to upstream.
  - `TestRevisionTTLAndOfflineLastGood`: `main`→sha A; upstream switches to sha B; within 10 min
    still A (0 new requests); after 10 min (test clock) B; files of A still served; then internet
    off and the clock 10 more minutes on → `main` still resolves to B (the stale last good copy),
    0 upstream requests.
  - `TestTreeStripsXetHashAndRewritesLink`: upstream page 1 with `Link:
    <https://huggingface.co/api/models/org/m/tree/<sha>?recursive=True&expand=False&cursor=abc>; rel="next"`
    and an entry with `xetHash`; request with `X-OP-Mirror-Base: http://127.0.0.1:7480/hf/` → body
    has no `xetHash`; `Link` equals
    `<http://127.0.0.1:7480/hf/api/models/org/m/tree/<sha>?cursor=abc&expand=false&recursive=true>; rel="next"`.
  - `TestTreeLinkUsesValidatedBase`: base `http://h/hf/\r\nX: y` → `Link: <?cursor=abc&expand=false&recursive=true>; rel="next"`.
  - `TestResolveHeadHeadersLFS`: HEAD on an LFS file → 200, `X-Repo-Commit: <sha>`,
    `X-Linked-Etag: "<64 hex>"`, `X-Linked-Size: <size>`, `Content-Length: <size>`, no `Location`,
    no `X-Xet-Hash`; 0 artifact requests upstream.
  - `TestResolveGetVerifiesLFSAndBlob`: GET LFS (upstream `302` to `us.aws.cdn.hf.co`) → stored,
    verified; GET a non-LFS file (upstream relative `307` to `/api/resolve-cache/…`) → verified by
    git blob id; a tampered CDN body → aborted/`502 mirror.integrity_failed`, nothing stored.
  - `TestResolveEntryNotFound`: path absent from the parent listing → 404 with
    `X-Error-Code: EntryNotFound`.
  - `TestResolveMissOfflineHasNoErrorCode`: internet off, nothing stored → 404,
    `X-OP-Mirror: miss-offline`, `X-Error-Code` absent.
  - `TestGatedRepoPassesErrorCode`: upstream revision `401` with `X-Error-Code: GatedRepo` → 401
    with `X-Error-Code: GatedRepo`; the source's credential reached only the base host (fake
    transport).
  - `TestDatasetRoutes`: `datasets/org/d/resolve/main/data/x.parquet` and
    `api/datasets/org/d/tree/main/data` route as datasets; `spaces/org/s/resolve/main/app.py` → 404.
  - `TestQuotedRevisionWithSlash`: `org/m/resolve/refs%2Fpr%2F1/config.json` → upstream revision
    request path ends with `/revision/refs%2Fpr%2F1`.
  - `tree_test.go`: `TestKeysAreCanonical`: `TreeKey("models","org/m",sha,"",true,"")` ==
    `"api/models/org/m/tree/"+sha+"?expand=false&recursive=true"`; `ResolveKey("datasets","org/d",sha,"a/b")`
    == `"datasets/org/d/resolve/"+sha+"/a/b"`.
  - `serve`: `TestFillPathWithQuery` (a fill path `api/models/org/m/tree/<sha>?expand=false&recursive=true`
    reaches the holder with that query and is stored under that key) and
    `TestFillRefreshesMetaFromHolder` (a stored `RevisionKey` entry is replaced by the holder's copy).
  - `TestPeerFillStoresTreePagesWithCursor`: a peer holder serving two pages with a relative
    `Link`; a fill of a resolve path stores the file verified.
- [ ] **Step 2: Run** `go test ./internal/mirror/huggingface/ ./internal/mirror/serve/`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces; split routing, tree paging and file info so each
  function stays under the complexity cap. Add `huggingface.New()` to `mirror_wiring.go`.
- [ ] **Step 4: Run** `go test -race ./internal/mirror/... && go test ./internal/archtest/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): huggingface mirror adapter answering resolve from the store`.

### Task 4: Prefill for huggingface and files

**Files:**
- Create: `server-agent/internal/mirror/prefill/{hf.go,files.go,fnmatch.go,hf_test.go,files_test.go,fnmatch_test.go}`
- Modify: `server-agent/internal/mirror/prefill/prefill.go` (`runEntry` dispatch, codes, messages), `server-agent/internal/transfer/document.go` (`MirrorRouteSource.Config`), `server-agent/internal/mirror/serve/internal.go` (base header, forwarded headers) and `internal_test.go`; archtest (`internal/mirror/prefill: {internal/mirror, internal/mirror/files, internal/mirror/huggingface, internal/mirror/pypi, internal/transfer}`)

**Interfaces:**
- Consumes: Task 2 `files.BaseURLField`; Task 3 `ValidRepo`, `ValidRevision`, `RevisionKey`, `TreeKey`, `ResolveKey`, `KindModels`, `KindDatasets`.
- Produces:
  - `transfer.MirrorRouteSource` gains `Config map[string]string \`json:"config,omitempty"\`` (sent in
    prefill runs only; Task 7 fills it).
  - Entry codes (fixed messages): `mirror.prefill_spec_invalid` "the entry is not a valid spec",
    `mirror.prefill_no_source` "no source of the profile serves this entry",
    `mirror.prefill_not_found` "the upstream has no such item", `mirror.prefill_access_denied`
    "the upstream refused access", `mirror.prefill_no_match` "no file matches the patterns",
    `mirror.mutable_path` "the path is a moving pointer", `mirror.integrity_failed` "a file failed
    its hash check".
  - Specs (agent-side parse, same rules as the gateway's in Task 7):
    ```go
    type hfSpec struct{ Repo string `json:"repo"`; RepoType string `json:"repo_type"`; Revision string `json:"revision"`; Include []string `json:"include"`; Exclude []string `json:"exclude"` }
    type filesSpec struct{ URL string `json:"url"`; SHA256 string `json:"sha256"` }
    func fnmatch(pattern, name string) bool
    ```
- **Internal endpoint:** before a local handler runs, `X-OP-Mirror-Base` is set to
  `http://127.0.0.1:<port>/r/<token>/<source>/` (overwriting the caller's); `forwardHeaders` adds
  `X-OP-Mirror-Base` and `X-OP-Mirror-Expect-SHA256`, so a peer builds links to this endpoint and
  sees the expected hash.
- **huggingface entry:** `repo_type` `model` → `KindModels`, `dataset` → `KindDatasets`; source = the run's first `huggingface` source with `Primary`, else none →
  `prefill_no_source`. `GET <base><src>/api/<kind>/<repo>/revision/<escaped rev>` → `sha`; then the
  recursive tree from `TreeKey(kind, repo, sha, "", true, "")`, following `rel="next"` links only
  below `<base>` (at most 1000 pages); keep `type=="file"` paths where some include matches and no
  exclude matches (none → `prefill_no_match`); GET each `ResolveKey` below `<base><src>/` (body
  discarded), report it with its holder, and call `progress` after each file. Also report
  `RevisionKey(kind, repo, rev)` when `rev` has no `/`, and every tree page key. Status mapping:
  404 → `prefill_not_found`, 401/403 → `prefill_access_denied`, an integrity failure →
  `integrity_failed`, else `upstream_failed`. Every file is tried; the entry fails with the first
  failure's code.
- **files entry:** source = the run's `files` source whose `Config["base_url"]` (trailing `/`
  trimmed) is the longest one with `url` starting with `base + "/"`; none → `prefill_no_source`.
  GET `<base><src>/<rest of url>` with `X-OP-Mirror-Expect-SHA256` when the spec has one; report the
  decoded path. 409 with code `mirror.mutable_path` → `mutable_path`; 404 → `prefill_not_found`;
  integrity → `integrity_failed`; else `upstream_failed`.
- **fnmatch** follows Python's `fnmatch.fnmatch` as `huggingface_hub.filter_repo_objects` uses it:
  `*` matches any run including `/`, `?` one character, `[...]`/`[!...]` classes; a pattern ending
  in `/` gets `*` appended.

- [ ] **Step 1: Write the failing tests** (fake internal endpoint with `httptest`):
  - `fnmatch_test.go` `TestFnmatch`: `("*.safetensors","model-00001-of-00002.safetensors")` true;
    `("*.json","sub/config.json")` true; `("onnx/","onnx/model.onnx")` true;
    `("model-?.bin","model-1.bin")` true; `("[!a]*","abc")` false; `("*.bin","model.binx")` false.
  - `hf_test.go`:
    - `TestHFEntryFetchesMatchingFiles`: tree of 4 files (`config.json`, `model.safetensors`,
      `pytorch_model.bin`, `onnx/model.onnx`), include `["*.json","*.safetensors"]`, exclude
      `["onnx/"]` → exactly 2 resolve GETs; artifacts contain both `ResolveKey`s, the revision key
      and the tree key; progress called after each file.
    - `TestHFEntryFollowsPagination`: page 1 `Link` to `<base>…&cursor=c2` → page 2 read; a next link
      outside `<base>` → entry fails `upstream_failed`.
    - `TestHFEntryNoPrimarySource` → `prefill_no_source`; `TestHFEntryNoMatch` →
      `prefill_no_match`; `TestHFEntryGated` (revision 401) → `prefill_access_denied`.
    - `TestHFSpecInvalid`: `{"repo":"a/b/c","include":["*"]}`, `{"repo":"a/b"}` (no include) →
      `prefill_spec_invalid`.
  - `files_test.go`:
    - `TestFilesEntryLongestBase`: sources `gh` (`https://github.com`) and `ghcli`
      (`https://github.com/cli`); `https://github.com/cli/cli/releases/download/v1/x` → GET on
      `ghcli` with path `cli/releases/download/v1/x`.
    - `TestFilesEntrySendsExpectHeader` (sha given → header equals the lower-cased hash).
    - `TestFilesEntryNoSource` (`https://example.org/x`) → `prefill_no_source`;
      `https://github.comx/y` does not match `https://github.com`.
    - `TestFilesEntryMutable` (409 `mirror.mutable_path`) → `mutable_path`.
  - `serve/internal_test.go` `TestInternalEndpointSetsBaseAndForwardsExpect`: a local handler sees
    `X-OP-Mirror-Base: http://127.0.0.1:<port>/r/<token>/<src>/` even when the caller sent another;
    a proxied request reaches the fake peer with both headers.
  - `transfer/document_test.go` `TestRouteSourceConfigRoundTrip` (present when set, absent when nil).
- [ ] **Step 2: Run** `go test ./internal/mirror/prefill/ ./internal/mirror/serve/ ./internal/transfer/`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces; `runEntry` dispatches by type
  (`pypi`/`huggingface`/`files`), anything else stays `prefill_type_unsupported`.
- [ ] **Step 4: Run** `go test -race ./internal/mirror/... ./internal/transfer/ && go test ./internal/archtest/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): prefill huggingface repositories and files through the internal endpoint`.

### Task 5: Client environment, forwarder base header, WSL helper feature, setup status

**Files:**
- Modify: `server-agent/internal/mirror/clientcfg/clientcfg.go` and test
- Modify: `server-agent/internal/mirror/forward/{forward.go,client.go,wsl.go}` and tests
- Modify: `server-agent/internal/installhelper/commands.go` (`helperFeatures`) and test
- Modify: `server-agent/internal/sample/sample.go` (`MirrorSetupStatus.Flags`)

**Interfaces:**
- Produces:
  ```go
  // clientcfg
  type Profile struct{ Host string; Port int; PyPI []PySource; HF, Files string } // HF/Files: primary source names, "" = none
  var EnvNames []string   // Phase 1 names + OP_MIRROR_HUGGINGFACE_URL, OP_MIRROR_FILES_URL, HF_ENDPOINT, HF_HUB_DISABLE_XET
  var EnvNamesV1 []string // the Phase 1 list, for helpers without mirror_env_hf
  func FilterEnv(env, names []string) []string
  // sample
  type MirrorSetupStatus struct{ /* existing */ ; Flags []string `json:"flags,omitempty"` } // optional mirror-setup flags the target's binary supports: "hf", "no-pypi"
  ```
- `Env(p)` appends, in `EnvNames` order and only for a valid name:
  `OP_MIRROR_HUGGINGFACE_URL=http://<host>:<port>/<hf>/`, `HF_ENDPOINT=http://<host>:<port>/<hf>`
  (no trailing slash), `HF_HUB_DISABLE_XET=1`, `OP_MIRROR_FILES_URL=http://<host>:<port>/<files>/`.
  These appear also when the profile has no pypi source. `ValidEnvEntry` accepts the new names;
  `HF_HUB_DISABLE_XET` only with the value `1`.
- `forward.profileOf`: `HF` = the first `huggingface` source flagged `Primary` (else the first of the
  type), `Files` likewise for `files`.
- Forwarder `upstreamRequest`: sets `X-OP-Mirror-Base: http://<r.Host>/<source>/` (overwriting any
  client value; `r.Host` already passed `localHost`).
- WSL: helper feature `featureMirrorEnvHF = "mirror_env_hf"`; `installhelper` lists
  `["mirror_env","mirror_config","mirror_env_hf"]`. `EnvFor("wsl:<d>")` returns the full env for a
  helper listing `mirror_env_hf`, `FilterEnv(env, EnvNamesV1)` for one listing only `mirror_env`,
  nil otherwise.
- Setup status: rows report `Flags: ["hf","no-pypi"]` for `native` and for a WSL target whose
  helper lists `mirror_env_hf`. `setupState` gains `HF string \`json:"hf,omitempty"\``;
  `setupWant` gains `HF`, set only for a target whose flags include `hf`; with system tools a
  different `HF` is `outdated`.

- [ ] **Step 1: Write the failing tests:**
  - `clientcfg_test.go`:
    - `TestEnvHuggingFaceAndFiles`: `Profile{Port:7480, PyPI:[{pypi,true}], HF:"hf", Files:"github"}` →
      contains exactly `HF_ENDPOINT=http://127.0.0.1:7480/hf`, `HF_HUB_DISABLE_XET=1`,
      `OP_MIRROR_HUGGINGFACE_URL=http://127.0.0.1:7480/hf/`,
      `OP_MIRROR_FILES_URL=http://127.0.0.1:7480/github/`, in `EnvNames` order.
    - `TestEnvHFWithoutPyPI`: `Profile{Port:7480, HF:"hf"}` → `OP_MIRROR_URL`, `OP_MIRROR_CA_FILE=`
      and the three HF entries, no `PIP_*`/`UV_*`.
    - `TestEnvInvalidHFNameSkipped`: `HF:"files"` (reserved) → no HF entries.
    - `TestValidEnvEntryNewNames`: `HF_HUB_DISABLE_XET=1` ok, `HF_HUB_DISABLE_XET=0` refused.
  - `forward_test.go` `TestForwarderSetsBase`: a request with `Host: 127.0.0.1:7480` and a client
    `X-OP-Mirror-Base: http://evil/hf/` reaches the endpoint with
    `X-OP-Mirror-Base: http://127.0.0.1:7480/hf/`.
  - `client_test.go`:
    - `TestEnvForWSLByHelperFeatures`: helper with `mirror_env_hf` → HF names present; only
      `mirror_env` → no HF names, pypi names present.
    - `TestSetupOutdatedOnHFChange`: recorded `hf:"hf"`, profile primary `hf2`, system tools on →
      `outdated`; a WSL target without `mirror_env_hf` stays `current`.
    - `TestSetupFlagsReported`: native row `Flags == ["hf","no-pypi"]`.
  - `installhelper` `TestVersionListsHelperFeatures` expects the three features.
- [ ] **Step 2: Run** `go test ./internal/mirror/clientcfg/ ./internal/mirror/forward/ ./internal/installhelper/`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces.
- [ ] **Step 4: Run** the same plus `go test ./internal/install/ ./internal/runtime/` (they consume
  `EnvNames`) and the linux-tagged forward tests in the container. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): Hugging Face and files environment for mirror clients`.

### Task 6: `mirror-setup --hf`, `--no-pypi` and `/etc/environment`

**Files:**
- Modify: `server-agent/internal/mirrorsetup/setup.go`, `setup_test.go`, `setup_unix_test.go`

**Interfaces:**
- Consumes: Task 5 (`clientcfg.Profile.HF`, `setupState.HF` field name `hf`).
- Produces: flags `--hf NAME` (a valid source name) and `--no-pypi` (usage error together with an
  explicitly set `--pypi` or `--pypi-extra`); state gains `HF string \`json:"hf,omitempty"\`` and
  `Environment *envEntry \`json:"environment,omitempty"\`` with `envEntry{Backup string}`. With
  `--no-pypi` the state records `pypi: ""`. `laterPhaseFlags` unchanged.
- With `--system-tools`: pip/uv files only when pypi is set; with `--hf` the block
  ```
  # BEGIN op-ai-server-agent mirror
  HF_ENDPOINT=http://127.0.0.1:<port>/<hf>
  HF_HUB_DISABLE_XET=1
  # END op-ai-server-agent mirror
  ```
  appended to `/etc/environment`. Order: copy the file to a backup in `/etc/op-ai-mirror/backup/`
  (numbered like the other backups), journal `Environment{Backup}` in the state, then write the new
  content to a temp file in `/etc`, fsync, rename, keeping mode, uid and gid. A missing file is
  created `0644`.
- Skips (warning on stdout, nothing changed, no `Environment` in the state): `/etc/environment` is a
  symlink; or it already has a line outside the block setting `HF_ENDPOINT` or `HF_HUB_DISABLE_XET`
  ("HF_ENDPOINT is already set in /etc/environment; not changed").
- Restore (every run first, and `--remove`): delete exactly the lines from `# BEGIN …` to
  `# END …`, keep every other line byte for byte, then delete the backup; no block → nothing.

- [ ] **Step 1: Write the failing tests:**
  - `TestHFFlagWritesEnvironmentBlock`: `/etc/environment` = `PATH="/usr/bin"\n` → afterwards
    `PATH="/usr/bin"\n` + the four block lines with port 7480 and `hf`; mode 0644 kept; the state
    names the backup.
  - `TestHFRemoveRestoresOtherEdits`: after setup the operator appends `LANG=C.UTF-8`; `--remove` →
    `PATH="/usr/bin"\nLANG=C.UTF-8\n`, backup gone.
  - `TestHFRerunDoesNotStack`: two runs with `--hf hf` then `--hf hf2` → one block naming `hf2`.
  - `TestHFOperatorLineLeftAlone`: existing `HF_ENDPOINT=https://x` → file unchanged, warning
    printed, exit 0.
  - `TestEnvironmentSymlinkLeftAlone` (unix test).
  - `TestNoPyPI`: `--system-tools --no-pypi --hf hf` → no `/etc/pip.conf`, no `/etc/uv/uv.toml`,
    state `pypi:""`; `--no-pypi --pypi x` → exit 2.
  - `TestLaterPhaseFlagsStillRefused` keeps passing.
- [ ] **Step 2: Run** `go test ./internal/mirrorsetup/` (and the unix tests in the container). Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces; update `usageText`.
- [ ] **Step 4: Run** the same. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): mirror-setup points HF_ENDPOINT at the forwarder`.

## Phase B — Gateway (`gateway/backend`)

### Task 7: Generic primaries, wildcard hosts, HF and files prefill, setup commands

**Files:**
- Modify: `gateway/backend/internal/portal/{service_mirror.go,service_mirror_types.go,service_mirror_prefill_spec.go,service_mirror_prefill.go,service_mirror_document.go,service_mirror_keys.go}`
- Create: `gateway/backend/internal/portal/service_mirror_prefill_spec_hf_test.go`
- Test: `service_mirror_test.go`, `service_mirror_prefill_test.go`, `service_mirror_document_test.go`

**Interfaces:**
- Consumes: the agent descriptors of Tasks 1–3 (fields `primary`, `unverified`), Task 4
  (`config` on prefill route sources), Task 5 (`flags` on setup rows).
- Produces:
  ```go
  type MirrorTypeDTO struct{ /* existing */ ; Primary bool `json:"primary,omitempty"`; Unverified bool `json:"unverified,omitempty"` }
  type AgentMirrorRouteSourceDTO struct{ /* existing */ ; Config map[string]string `json:"config,omitempty"` }
  type MirrorSetupStatus struct{ /* existing */ ; Flags []string `json:"flags,omitempty"` }
  func validateMirrorProfileSources(in []MirrorProfileSourceRequest, sources map[string]routing.MirrorSource, types map[string]MirrorTypeDTO) ([]routing.MirrorProfileSource, []string, error)
  func validMirrorRedirectHost(h string) bool
  var mirrorPrefillSpecCheckers map[string]func(spec string) (canonical, reason string)
  func checkHFPrefillSpec(spec string) (string, string)
  func checkFilesPrefillSpec(spec string) (string, string)
  func mirrorFilesCovers(url string, bases []string) bool
  ```
- Rules:
  - `normalizeMirrorType`: `Type=="pypi" && AdapterVersion < 2` → `Primary = true` (comment: the
    descriptor of 0.30.0 agents). `mirrorPrimaryType` is deleted; the primary rule is per type with
    `Primary`: exactly one primary per such type present; a primary on a type without it →
    `ErrMirrorProfilePrimary`. `recheckSourceProfiles` passes `types`.
  - `normalizeMirrorHosts` accepts `*.<host>` where `<host>` passes `validMirrorHost` and has at
    least two labels.
  - Prefill: `validateMirrorPrefill(in, typeOrder, filesBases)` runs the type's checker when one is
    registered (`pypi` = the existing line check, canonical = trimmed spec; `huggingface`;
    `files`) and stores the canonical spec. A files entry must be covered by one of the profile's
    files sources' `base_url` (`mirrorFilesCovers`: equal prefix then `/`), else
    `400 mirror.config_invalid` "prefill entry N: no files source of the profile covers the URL".
  - HF spec: JSON object, only the keys `repo`, `repo_type`, `revision`, `include`, `exclude`; repo
    per `validHFRepo`; `repo_type` `model` (default) or `dataset`; `revision` per `validHFRevision`
    (default `main`); `include` 1..32 and `exclude` 0..32 patterns, each 1..200 bytes printable
    without control characters. Canonical: `{"repo":…,"repo_type":…,"revision":…,"include":[…],"exclude":[…]}`
    (that key order, `exclude` always present).
  - files spec: keys `url` and optional `sha256`; `url` passes `checkMirrorHTTPSURL`, ≤ 2048 bytes;
    `sha256` 64 hex, lower-cased. Canonical `{"url":…}` or `{"url":…,"sha256":…}`.
  - Prefill run documents (`mirrorPrefillRunDoc` → `mirrorRouteSource`) carry the decoded source
    config; client sections never do.
  - Progress: `ingestPrefillResult` treats a running report whose total artifact path count exceeds
    the run's last seen count (`mirrorRuntime.prefillPaths map[string]int`, dropped when the run
    ends) as progress (`ProgressAt = now`).
  - Setup commands: `mirrorPrimarySources(prof, sources, types) (pypi string, extras []string, hf string)`;
    a command per target when `pypi != ""` or (`hf != ""` and the row's `Flags` has `hf`):
    `mirror-setup --port N --system-tools` + (`--pypi P [--pypi-extra A,B]` | `--no-pypi` when the
    row has `no-pypi`, else no command) + (`--hf H` when the row has `hf`) + (`--containers`).

- [ ] **Step 1: Write the failing tests:**
  - `TestProfilePrimaryPerDescriptor`: types pypi (v2, primary), huggingface (primary), files
    (primary), `x` (no flag): one pypi without primary → `ErrMirrorProfilePrimary`; one primary per
    type → ok; a primary `x` source → error; pypi v1 descriptor still demands a primary.
  - `TestRedirectHostWildcard`: `*.hf.co` ok; `*.co`, `*`, `*.*.hf.co`, `a.*.co` refused.
  - `TestHFPrefillSpec` table: `{"repo":"org/m","include":["*.json"]}` → canonical
    `{"repo":"org/m","repo_type":"model","revision":"main","include":["*.json"],"exclude":[]}`;
    missing include, 33 patterns, `"repo_type":"space"`, unknown key `"x"`, revision `a..b` → refused.
  - `TestFilesPrefillSpec`: `{"url":"https://github.com/o/r/releases/download/v1/x","sha256":"AB…(64)"}`
    → sha lower-cased; `http://`, a query, a fragment, a 63-hex sha → refused.
  - `TestFilesPrefillNeedsCoveringSource`: profile with files source `https://github.com`; URL
    `https://example.org/x` → 400 naming entry 0; `https://github.comx/y` → refused.
  - `TestPrefillRunDocCarriesConfig`: the run's route source has
    `config["base_url"] == "https://github.com"`; the AI client section's sources have no `config`.
  - `TestResolverForHFAndFilesNeedsNoTool`: a server reporting `huggingface` and `files` (no tool)
    with effective internet is chosen.
  - `TestRunningArtifactGrowthIsProgress`: two running reports with 3 then 5 paths → `ProgressAt`
    moves; a third with 5 → unchanged.
  - `TestSetupCommandsHF`: profile pypi + hf, row flags `["hf","no-pypi"]` →
    `sudo /opt/a mirror-setup --port 7480 --system-tools --pypi pypi --hf hf`; hf only →
    `… --system-tools --no-pypi --hf hf`; hf only and no flags → no command.
- [ ] **Step 2: Run** `cd gateway/backend && go test ./internal/portal/ -run 'Mirror|Prefill|Setup|Redirect|Resolver|Running'`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces.
- [ ] **Step 4: Run** `go test ./internal/portal/ ./internal/gateway/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(gateway): huggingface and files mirror types, prefill specs and setup flags`.

## Phase C — Cache browser

### Task 8: Agent cache listing (`store.List`, document requests, report results)

**Files:**
- Modify: `server-agent/internal/mirror/store/store.go` and test
- Modify: `server-agent/internal/transfer/{document.go,driver.go}` and tests
- Create: `server-agent/internal/mirror/serve/lists.go`, `lists_test.go`
- Modify: `server-agent/internal/mirror/serve/service.go` (`Apply`, `Report`), `server-agent/internal/agent/features.go` and test

**Interfaces:**
- Produces:
  ```go
  // store
  func (s *Store) List(source, prefix, after string, limit int) (entries []Entry, next string, matched int)
  // transfer
  type MirrorCacheList struct{ ID, Source, Prefix, After string; Limit int } // json id, source, prefix, after, limit
  // MirrorServeSection gains CacheLists []MirrorCacheList `json:"cache_lists"`
  type MirrorCacheEntry struct{ Key string; Size int64; Kind, Origin string; FetchedAt, LastAccess time.Time; Unverified bool }
  // json key, size, kind ("artifact"|"meta"), origin ("on_demand"|"prefill"|"sync"), fetched_at, last_access, unverified
  type MirrorCacheListResult struct{ ID, State, Code string; Entries []MirrorCacheEntry; Next string; Matched int }
  // json id, state ("done"|"failed"), code omitempty, entries, next, matched
  // MirrorReport gains CacheLists []MirrorCacheListResult `json:"cache_lists"`
  func BoundPrefillReport(list []MirrorPrefillResult, budget int) []MirrorPrefillResult // budget replaces the fixed MaxPrefillReportBytes
  const MaxCacheListResultBytes = 64 << 10
  // agent
  const FeatureMirrorCacheList = "mirror_cache_list" // Since sinceMirrorPhase2, declared with mirror_serve
  ```
- `List`: entries of `source` whose key starts with `prefix` and sorts after `after` (byte order),
  at most `limit` (1..200, 0 → 100); `next` = the last returned key when more match, else `""`;
  `matched` = all matching entries. Unknown source → empty.
- serve: each list runs once per id (results repeat until the id leaves the document, the Phase 1
  rule); an invalid source name, a prefix or after over 1024 bytes → `failed`
  `mirror.config_invalid`. A result is cut so it encodes within `MaxCacheListResultBytes`, `next`
  set to its last key. `Report` passes `MaxPrefillReportBytes − encoded size of the list results`
  to `BoundPrefillReport`.
- The driver merges `CacheLists` like the other mirror lists.

- [ ] **Step 1: Write the failing tests:**
  - `TestStoreListPagesAndPrefix`: keys `a/1`,`a/2`,`a/3`,`b/1`; `List("s","a/","",2)` → `a/1,a/2`,
    next `a/2`, matched 3; then `after:"a/2"` → `a/3`, next `""`.
  - `TestCacheListReported` (serve): a document with one list → the report carries its entries with
    `kind`, `origin`, `unverified`; removing it from the document drops the result.
  - `TestCacheListBoundedBytes`: 200 entries with 1000-byte keys → the result encodes ≤ 64 KiB and
    `next` is the last key it holds.
  - `TestCacheListInvalidSource` → `failed`, `mirror.config_invalid`.
  - `TestPrefillBudgetShrinksByLists` (transfer): a list result of 60 KiB → the prefill part is
    bounded at 580 KiB.
  - `TestParseDocumentCacheLists` (nil → `[]`), `TestReportMergesCacheLists`.
  - `TestMirrorCacheListFeature`: registered with `Since == "0.31.0"`, declared only when the mirror
    is configured.
- [ ] **Step 2: Run** `go test ./internal/mirror/... ./internal/transfer/ ./internal/agent/`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces.
- [ ] **Step 4: Run** `go test -race ./internal/mirror/... ./internal/transfer/ ./internal/agent/ && go test ./internal/archtest/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): list mirror cache entries on request`.

### Task 9: Gateway cache listings (in memory, document, report, endpoints)

**Files:**
- Create: `gateway/backend/internal/portal/service_mirror_cache_list.go`, `service_mirror_cache_list_test.go`
- Modify: `gateway/backend/internal/portal/{service_mirror_types.go,service_mirror_document.go,service_mirror_prefill.go,api.go}`, `gateway/backend/internal/gateway/{agent_transfers.go,portal_mirror_endpoints.go,portal_mirror_endpoints_test.go}`, generated `portal/api_tracing_gen.go`

**Interfaces:**
- Consumes: Task 8's wire types (mirrored byte for byte as `AgentMirrorCacheListDTO`,
  `AgentMirrorCacheEntryDTO`, `AgentMirrorCacheListResult`) and feature `mirror_cache_list`
  (`AgentFeatureMirrorCacheList`).
- Produces:
  ```go
  type MirrorCacheListRequest struct{ Source, Prefix, After string; Limit int } // json source, prefix, after, limit
  type MirrorCacheListingDTO struct {
      ID, State, Source, Prefix, After, Next, ErrorCode string; Matched int; Entries []MirrorCacheEntryDTO
  } // json id, state (pending|ready|failed), source, prefix, after, next, error_code, matched, entries
  type MirrorCacheEntryDTO struct{ Key string; Size int64; Kind, Origin string; FetchedAt, LastAccess time.Time; Unverified bool }
  func (s *Service) RequestMirrorCacheListing(ctx context.Context, p auth.Token, serverID string, req MirrorCacheListRequest) (MirrorCacheListingDTO, error)
  func (s *Service) MirrorCacheListing(ctx context.Context, p auth.Token, serverID, listingID string) (MirrorCacheListingDTO, error)
  var ErrMirrorCacheListUnsupported, ErrMirrorCacheListLimit, ErrMirrorCacheListExpired error
  ```
- Bounds (constants): TTL 2 min (a ready listing lives a full TTL after it arrived); ≤ 2 pending per
  server; ≤ 4 answered per server (its own oldest leave first); ≤ 64 cached in all; 8 MiB of
  agent-supplied data in all; limit 1..200 (0 → 100).
- Gate: `authorizeStorageCatalog` (viewers and managers). Refusals, in order: invalid source name or
  prefix/after not ≤ 1024 bytes of printable UTF-8 → `400 mirror.config_invalid`; agent known to
  lack `mirror_serve` or the server serves no source (the `DeleteMirrorCache` conditions) →
  `400 mirror.config_invalid`; agent not known to declare `mirror_cache_list` →
  `409 mirror.cache_list_unsupported`; pending bound → `429 mirror.cache_list_limit`. Unknown or
  expired id → `404 mirror.cache_list_expired`.
- Document: pending listings go into `storage.mirror.cache_lists` ordered by id, outside the work
  budget; the request leaves the document when answered or expired (the sweeper's prune
  republishes, as `pruneHFListings`). Report: a result counts only from the server whose document
  carried it and only while pending; `mirrorReportWithinBounds` adds ≤ 8 lists, ≤ 200 entries each,
  keys and `next` ≤ 1024 bytes.
- Endpoints: `POST /api/portal/storage-servers/{id}/mirror/cache-listings` → `202` DTO;
  `GET /api/portal/storage-servers/{id}/mirror/cache-listings/{listing}` → `200` DTO; other methods
  `405`. The three sentinels get rows in the mirror error table.

- [ ] **Step 1: Write the failing tests:**
  - `TestCacheListingRoundTrip`: request → pending, the document carries it; a report result →
    ready with entries; the next document no longer carries it; GET returns the entries.
  - `TestCacheListingViewerAllowed`: a viewer (not manager) gets `202`; a caller who cannot see the
    server → `ErrServerNotFound`.
  - `TestCacheListingRefusals`: agent lacking `mirror_cache_list` →
    `ErrMirrorCacheListUnsupported`; third pending → `ErrMirrorCacheListLimit`; prefix of 1025
    bytes → `ErrMirrorConfigInvalid`.
  - `TestCacheListingResultFromOtherServerIgnored`.
  - `TestCacheListingExpires`: clock + 2 min → GET `ErrMirrorCacheListExpired`; the document drops
    the pending request after the prune.
  - `gateway`: `TestPortalMirrorCacheListingEndpoints` (202, 200, 405, 409, 429, 404 codes) and
    `TestMirrorReportBoundsCacheLists` (9 lists → mirror part dropped, jobs still ingested).
- [ ] **Step 2: Run** `go test ./internal/portal/ -run CacheListing && go test ./internal/gateway/ -run 'CacheListing|MirrorReportBounds'`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces, modelled on `service_storage_hf.go`; run
  `go generate ./internal/tracing/...` and `scripts/add-license-headers.sh`.
- [ ] **Step 4: Run** `go test ./...` in `gateway/backend`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(gateway): mirror cache listings for storage servers`.

## Phase D — Portal (`gateway/frontend`)

### Task 10: Profiles and sources for huggingface and files

**Files:**
- Create: `gateway/frontend/src/components/mirror/PrefillSpecFields.tsx`, `PrefillSpecFields.test.tsx`
- Modify: `gateway/frontend/src/api/mirror.ts` (`MirrorType.primary?`, `unverified?`; `MirrorSetupStatus.flags?`), `components/MirrorProfilesSection.tsx` and test, `components/MirrorSourcesSection.tsx` and test, `src/i18n.ts`

**Interfaces:**
- Consumes: Task 7's DTO fields and canonical specs.
- Produces:
  ```ts
  export interface HFPrefillSpec { repo: string; repo_type: 'model' | 'dataset'; revision: string; include: string[]; exclude: string[] }
  export interface FilesPrefillSpec { url: string; sha256?: string }
  export function parseHFSpec(spec: string): HFPrefillSpec | null
  export function formatHFSpec(s: HFPrefillSpec): string   // JSON in the gateway's canonical key order
  export function parseFilesSpec(spec: string): FilesPrefillSpec | null
  export function formatFilesSpec(s: FilesPrefillSpec): string
  export function primaryTypes(types: MirrorType[]): string[] // types with primary === true
  ```
- `PRIMARY_TYPES` is removed; the profile editor uses `primaryTypes(types)`.
- Prefill rows of type `huggingface` render repo, repo type (select), revision (placeholder
  `main`), include and exclude (comma-separated) fields; `files` rows render URL and optional
  SHA-256; `pypi` keeps the text field. Patterns split on `,`, trimmed, empties dropped.
- The source form shows a note (`mirrorUnverifiedTypeNote`) for a type with `unverified`.
- New i18n keys (de and en): `mirrorPrefillRepo`, `mirrorPrefillRepoType`, `mirrorPrefillRevision`,
  `mirrorPrefillInclude`, `mirrorPrefillExclude`, `mirrorPrefillUrl`, `mirrorPrefillSha256`,
  `mirrorRepoTypeModel`, `mirrorRepoTypeDataset`, `mirrorUnverifiedTypeNote`.

- [ ] **Step 1: Write the failing tests:**
  - `PrefillSpecFields.test.tsx`: `formatHFSpec({repo:'org/m',repo_type:'model',revision:'main',include:['*.json'],exclude:[]})`
    === `'{"repo":"org/m","repo_type":"model","revision":"main","include":["*.json"],"exclude":[]}'`;
    `parseHFSpec('not json')` === null; typing `*.json, *.safetensors` into include yields
    `["*.json","*.safetensors"]`; files round trip with and without sha256.
  - `MirrorProfilesSection.test.tsx`: with descriptors where `huggingface.primary === true`, adding
    two HF sources marks the first primary and offers the radio for HF; a type without `primary`
    shows no radio; saving an HF row sends the formatted JSON spec.
  - `MirrorSourcesSection.test.tsx`: the files type shows the unverified note; pypi does not.
- [ ] **Step 2: Run** `cd gateway/frontend && npx vitest run PrefillSpecFields MirrorProfilesSection MirrorSourcesSection`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces.
- [ ] **Step 4: Run** `npm run format:check && npm run lint && npm test && npm run build`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(portal): huggingface and files prefill entries and descriptor primaries`.

### Task 11: Cache browser in the storage server's mirror section

**Files:**
- Create: `gateway/frontend/src/components/mirror/MirrorCacheBrowser.tsx`, `MirrorCacheBrowser.test.tsx`
- Modify: `gateway/frontend/src/api/mirror.ts`, `components/StorageMirrorSection.tsx` and test, `src/i18n.ts`

**Interfaces:**
- Consumes: Task 9's endpoints and DTOs; the existing `deleteStorageMirrorCache`.
- Produces:
  ```ts
  export interface MirrorCacheEntry { key: string; size: number; kind: 'artifact' | 'meta'; origin: 'on_demand' | 'prefill' | 'sync'; fetched_at: string; last_access: string; unverified: boolean }
  export interface MirrorCacheListing { id: string; state: 'pending' | 'ready' | 'failed'; source: string; prefix: string; after: string; next: string; matched: number; error_code: string; entries: MirrorCacheEntry[] }
  // mirrorApi additions:
  requestMirrorCacheListing(serverId: string, body: { source: string; prefix: string; after: string; limit?: number }): Promise<MirrorCacheListing>
  getMirrorCacheListing(serverId: string, listingId: string): Promise<MirrorCacheListing>
  ```
- `MirrorCacheBrowser` props: `{ t, api, serverId, sources: string[], canManage: boolean }`
  (sources = the served sources plus the usage rows' sources). It requests a listing, polls every
  1 s while pending (at most 30 polls, then shows `mirrorCacheTimeout`), and shows a table: path,
  size, origin, first fetch, last access, and an "unverified" badge. "Next page" requests with
  `after = next`; "Back" returns to the previous page's `after` (a stack in state).
- Managers get per row a delete button (prefix = the row's key) and one for the current filter
  prefix; both confirm with `mirrorCacheDeleteConfirm` naming the prefix and saying every entry
  starting with it is deleted; a delete refreshes the listing.
- Error codes shown: `mirror.cache_list_unsupported` → `mirrorCacheUnsupported`,
  `mirror.cache_list_limit` → `mirrorCacheBusy`, a failed listing → its code.
- New i18n keys (de and en): `mirrorCacheTitle`, `mirrorCachePrefix`, `mirrorCacheShow`,
  `mirrorCacheColPath`, `mirrorCacheColSize`, `mirrorCacheColOrigin`, `mirrorCacheColFetched`,
  `mirrorCacheColAccess`, `mirrorCacheUnverified`, `mirrorCacheNext`, `mirrorCacheBack`,
  `mirrorCacheMatched`, `mirrorCacheDeleteRow`, `mirrorCacheDeletePrefix`,
  `mirrorCacheDeleteConfirm`, `mirrorCacheTimeout`, `mirrorCacheUnsupported`, `mirrorCacheBusy`,
  `mirrorOriginOnDemand`, `mirrorOriginPrefill`, `mirrorOriginSync`.

- [ ] **Step 1: Write the failing tests** (`MirrorCacheBrowser.test.tsx`, fake timers, mocked api):
  - `lists entries after polling`: request → pending, then ready with 2 entries → both keys shown,
    one with the unverified badge, `matched` shown.
  - `pages forward and back`: `next: "a/2"` → the second request has `after: "a/2"`; Back → `after: ""`.
  - `viewer sees no delete buttons`; `manager deletes a row with its key as prefix` (confirm
    accepted → `deleteStorageMirrorCache(serverId, source, key)`).
  - `shows unsupported`: request rejects with code `mirror.cache_list_unsupported` → the text.
  - `stops polling after 30 tries`.
  - `StorageMirrorSection.test.tsx`: the browser renders for a viewer, without delete controls.
- [ ] **Step 2: Run** `npx vitest run MirrorCacheBrowser StorageMirrorSection`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces; keep polling in a hook (`useCacheListing`) so the
  component stays under the complexity cap.
- [ ] **Step 4: Run** `npm run format:check && npm run lint && npm test && npm run build`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(portal): mirror cache browser`.

## Phase E — Documentation

### Task 12: Architecture docs and ADR-141

**Files:**
- Modify: `docs/architecture/cross-cutting/storage-mirror.md`, `docs/architecture/09-architecture-decisions.md`, `docs/architecture/reference/api-surface.md`, `docs/architecture/reference/openapi.yaml`, `docs/architecture/cross-cutting/configuration.md`, `docs/architecture/reference/config-env.md`, `docs/architecture/cross-cutting/agent-runtime-manager.md`, `docs/architecture/cross-cutting/storage-servers.md` (install-helper table: `run-script` names, `mirror_env_hf`), `server-agent/README.md`
- Not modified: `docs/architecture/reference/data-model.md` (no migration; check it says nothing that became false).

**Interfaces:** Consumes everything above; produces no code.

- [ ] **Step 1: storage-mirror.md**: intro and §1 (three types); a new §3.6 "The huggingface
  adapter" (routes table, resolve headers, revision TTLs, `xetHash` stripping, `X-OP-Mirror-Base`,
  error codes passed through, miss offline without `X-Error-Code`, preset hosts and why wildcards);
  §3.7 "The files adapter" (mapping, `mutable_paths`, unverified rule, hash headers, query refusal);
  the integrity table (pypi sha256; HF LFS sha256 from `lfs.oid`; HF non-LFS git blob SHA-1 from
  `oid`; files: prefill sha256 or unverified, marked); §3.3 wildcard redirect hosts; §5 the base
  header; §6 the new env names and WSL helper levels; §8 `--hf`, `--no-pypi`, `/etc/environment`
  block and skips; §9 HF and files entries, codes, per-file progress, fills of HF metadata, the
  5 000-file reality of the 512 KiB bound; §11 `config` on prefill route sources, `cache_lists`
  and the report budget; §12 the cache browser and its rights; §14 renamed "Limits" with the phase
  2 state (no sync; apt/oci/conda/npm/maven later; no per-AI-server usage; `paths-info`, Spaces,
  revisions with `/` not replicated by fills, files with queries or `?`, relative `Link` without
  the base header); §15 new codes.
- [ ] **Step 2: ADR-141** "Hugging Face and plain files join the storage mirror: the mirror answers
  Hugging Face resolve itself, files may be stored unverified only through a descriptor-gated core
  path, and the cache browser is a request/result pair of the transfer document" — context,
  decision (rulings 1, 2, 4, 5, 8, 9, 16), alternatives (passing CDN redirects to clients;
  refusing every unhashed file; a new frame pair; gateway reads of the listener), consequences.
- [ ] **Step 3: reference docs**: api-surface (two cache-listing routes, codes, the `primary` and
  `unverified` descriptor fields, prefill spec forms) and matching `openapi.yaml` paths and
  schemas; config-env and configuration (the env names install scripts and runtime children now
  get; no new agent setting); agent-runtime-manager (features table: `mirror_cache_list` since
  0.31.0; the `0.30.0 → 0.31.0` bump paragraph); storage-servers helper table; README
  `mirror-setup` section (`--hf`, `--no-pypi`, `/etc/environment`).
- [ ] **Step 4: Run** `scripts/check-docs.sh`. Expected: PASS (the branch-local plan/spec naming
  the spec path is the only tolerated failure, as in Phase 1).
- [ ] **Step 5: Commit** `docs: storage mirror phase 2 (huggingface, files, cache browser) and ADR-141`.

---

## Self-review notes

| Spec | Tasks |
|---|---|
| §5.1 types `huggingface`, `files`, presets, no hard-coded lists | T2, T3 (adapters, presets), T7 (descriptor `primary`), T10 (portal) |
| §5.2 one profile, primary per type | T5 (`profileOf`), T7, T10 |
| §5.3 fetch rules, redirect hosts, HF rewrite + Xet stripping, integrity table, credentials, offline answers | T1, T2, T3 |
| §5.4 cache browser, rights | T8, T9, T11 |
| §5.5 env `HF_ENDPOINT`, `HF_HUB_DISABLE_XET`, `OP_MIRROR_<TYPE>_URL`, WSL | T5 |
| §5.6 `/etc/environment` with `--system-tools` | T6, T7 (command) |
| §5.7 HF and files prefill by the agent, fan-out | T4, T3 (fills), T7 |
| §5.9 trust: unverified files are the stated exception | T1, T2, T12 (ADR) |

Not in this phase: §5.8 sync, apt/oci/conda/npm/maven, per-AI-server usage (ruling 17).

## Carried to later phases

- Phase 3 (`apt`, `oci`): the descriptor `primary` flag is false for both; the `X-OP-Mirror-Base`
  header and the `?` fill-path split are available; `laterPhaseFlags` shrinks.
- Phase 4 (`npm`): use `X-OP-Mirror-Base` for absolute tarball URLs instead of a new header.
- Phase 5 (sync): store entries carry `Unverified`; a synced unverified entry must keep its mark.
