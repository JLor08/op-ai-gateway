# Storage Mirror — Phase 3 (apt, oci, the rest of mirror-setup) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** `apt-get update`/`install` and `docker pull` (Docker Hub, ghcr.io, nvcr.io) work offline
through the storage mirror, with every `.deb`, index file, manifest and blob verified, prefill for
both types, and a `mirror-setup` that points apt and Docker at the forwarder and restores exactly.

**Architecture:**
- **Agent core** (`internal/mirror`, `.../store`): a per-call upstream header hook on `Source`
  (Accept and a pull token to the base host only), a Basic credential scheme, an uncached upstream
  GET for token requests, an artifact put from bytes, a suffix lookup in the store, the
  `X-OP-Mirror-Key` header and a descriptor flag `own_port`.
- **Two adapters**: `internal/mirror/apt` (signed release files byte-exact, index files verified
  against the stored release and stored under their by-hash key, pool files verified against a
  bounded index of the stored `Packages` files) and `internal/mirror/oci` (the distribution API
  for pulls, manifests negotiated by `Accept`, the registry token flow done by the mirror itself).
- **AI side**: one forwarder listener per oci source on `mirror_client_oci_base_port` + the
  gateway's offset; `mirror-setup --apt/--exclusive/--apt-ignore-valid-until/--oci/--docker`
  with journaled, exactly restorable edits of the apt sources and `/etc/docker/daemon.json`.
- **Prefill**: apt through the operator's `apt-get` with a private `Dir` tree against the internal
  endpoint (which now records what it served), oci by the agent itself.
- **Gateway**: generic descriptors (`own_port`), persisted port offsets (migration 135), per-type
  prefill checks and setup flags, the client section's port offsets and a minimal client config.
- **Portal**: apt and oci prefill editors, the setup command with two client-side toggles, OCI
  ports and rewritten image references.

**Tech Stack:** Go 1.26 (`server-agent`, `gateway/backend`), one new agent dependency
`github.com/ulikunitz/xz` (BSD-3-Clause, pure Go), React + TypeScript + vitest
(`gateway/frontend`), Markdown docs. Migration 135.

**Spec:** `docs/superpowers/specs/2026-12-10-storage-mirror-design.md` (§8 item 3). Read §5 wherever
apt, oci, Docker or `mirror-setup` appear, §5.9 and §7. What Phases 1 and 2 built is
`docs/architecture/cross-cutting/storage-mirror.md`, ADR-140 and ADR-141; read all three before any
task. Phase 1 and 2 rulings stand unless this plan says otherwise (R3-13).

**Scope:** spec §8 phase 3, one PR (R3-1).

## Global Constraints

- **Repo rules:** English repo text (PRs, issues, commits, docs); no local host names or LAN IPs
  anywhere in repo text; no co-author trailer and no AI mention in commits; never commit to
  `main`; all work on `feat/storage-mirror-phase3`.
- **Agent version:** `agent.Version = "0.32.0"` (bumped once, in Task 1). New const
  `sinceMirrorPhase3 = "0.32.0"` in `features.go`, introduced in Task 5 with the feature
  `mirror_oci_ports` (an unused const fails the linter; Phase 2 ruling T1-c3).
- **ADR:** **ADR-142** (highest on origin/main 2523e76b is ADR-141). **Migration 135** (highest is
  134). Both, and 0.32.0, must be rechecked against `origin/main` right before the PR; a collision
  renumbers in this branch (memory: serial roadmap PRs collide).
- **Go, per module** (`server-agent`, `gateway/backend`): `golangci-lint fmt --diff`,
  `golangci-lint run` (gofumpt, gocritic), `go test ./...`, `GOOS=windows go vet ./...`, and
  `go test ./internal/archtest/` after any new package or import (exact edges; new packages need
  allowlist entries). Linux-tagged agent tests (`mirrorsetup` unix tests, `forward` bridge) run in
  the local `golang:1.26` container with the module cache mounted and `GOPROXY=off`; check
  `docker info` first and never start Docker Desktop (ask the user). The new xz module must be in
  the mounted module cache before a container run (`go mod download` on the host first).
- **Dependencies:** only `github.com/ulikunitz/xz` is added (Task 2); run
  `scripts/gen-third-party-notices.sh` in the same task and commit `THIRD-PARTY-NOTICES.md`.
- **Gateway:** after new `portal.API` methods run `go generate ./internal/tracing/...` in
  `gateway/backend`, then `scripts/add-license-headers.sh` (this phase adds none; Task 10 adds store
  methods only if the routing store interface changes, then the routing-store tracing too). Store
  changes are verified with
  `OP_AI_GATEWAY_TEST_POSTGRES_DSN=postgres://postgres:postgres@localhost:55432/op_test?sslmode=disable`
  set (provisioned like CI) and `forEachRoutingStore`; the postgres subtests skip silently without it.
- **Frontend:** `npm run format:check`, `npm run lint`, `npm test`, `npm run build`; no ES2023 lib
  methods (`findLast`, `toSorted`, `toReversed`, …: use loops); every new i18n key in `de` and `en`;
  never `toBeInstanceOf(Blob)`.
- **Complexity:** Sonar cognitive complexity ≤ 15 per function (Go and TS), ≤ 7 parameters.
- **Secrets:** a key, token, pull token or credential value is never logged, never in a URL, never
  in an error message or report. The run token of the internal endpoint appears only in loopback
  URLs and in files of the run's private 0700 directory, never on a command line.
- **Wire names:** source names `^[a-z0-9][a-z0-9-]{0,31}$`, reserved `v1`, `r`, `files`.
- **Agent messages:** fixed English per code; never a path, URL, tool output or upstream body in a
  message (the OCI error bodies carry fixed texts too).
- **Verification before the PR:** all of the above, `scripts/check-docs.sh`, and the local Sonar
  gate (`make sonar-scan`, then `make sonar-findings && make sonar-branch-findings`), judged by
  branch-attributed findings.

## Facts observed while planning (anonymous, 2026-12-11)

- **Registry blob redirects** (token from the realm, then `GET /v2/<repo>/blobs/<digest>`, Location
  host recorded; a `HEAD` of a blob answered `200` directly on all three):
  - `registry-1.docker.io` (`library/hello-world`, `library/alpine`, 9 GETs):
    `307` → `production.cloudfront.docker.com` every time, which answers `200`.
  - `ghcr.io` (`containerd/busybox`): `307` → `pkg-containers.githubusercontent.com` → `200`.
  - `nvcr.io` (`nvidia/k8s-device-plugin`): `307` → `layers.nvcr.io` → `200`.
  - Not observed but listed by Docker's own firewall allowlist and resolving in DNS:
    `docker-images-prod.6aa30f8b08e16409b46e0173d6de2f56.r2.cloudflarestorage.com` (included in the
    preset as an exact name so a CDN switch does not break pulls; no wildcard is needed for any
    preset).
- **Challenges:** `registry-1.docker.io` → `Bearer realm="https://auth.docker.io/token",service="registry.docker.io"`;
  `ghcr.io` → `realm="https://ghcr.io/token",service="ghcr.io"` and, on `/v2/`, a foreign
  `scope="repository:user/image:pull"` (so the challenge's scope must be ignored); `nvcr.io` →
  `realm="https://nvcr.io/token",service="registry"`. Token answers: Docker Hub
  `{token, access_token, expires_in: 300, issued_at}`, ghcr `{token}` (no expiry), nvcr
  `{token, expires_in: 600}`. A Docker Hub repo that does not exist answers `401 UNAUTHORIZED`
  even with a fresh token.
- **Multi-arch tag manifests:** Docker Hub `library/hello-world:latest` →
  `Content-Type: application/vnd.oci.image.index.v1+json` with `Docker-Content-Digest`; its
  entries are `application/vnd.oci.image.manifest.v1+json` with `platform`, every second one an
  attestation (`platform {os: unknown, architecture: unknown}`,
  `annotations["vnd.docker.reference.type"] = "attestation-manifest"`), plus two Windows entries
  of `application/vnd.docker.distribution.manifest.v2+json`. ghcr `containerd/busybox:latest` and
  nvcr `k8s-device-plugin:v0.17.0` → `application/vnd.docker.distribution.manifest.list.v2+json`
  with `application/vnd.docker.distribution.manifest.v2+json` entries; arm64 entries may carry
  `variant: v8`.
- **apt:** all four preset releases say `Acquire-By-Hash: yes`. Uncompressed `Packages` is listed
  in every release but answered `404` by every host (path and by-hash). `security.debian.org`
  publishes `Packages.xz` only (no `.gz`), so indexing needs an xz decoder. Debian's release lists
  `binary-all/Packages*`; `security.debian.org` carries `Valid-Until` (7 days).

## Rulings made while planning (R3-1..R3-13, refined where the code requires; copy into the ledger)

- **R3-1 Scope.** As given: apt and oci adapters with integrity, both prefills, forwarder OCI ports,
  `mirror-setup --apt --exclusive --apt-ignore-valid-until --oci --docker` (`laterPhaseFlags`
  disappears), gateway, portal, docs + ADR-142; 0.32.0, `sinceMirrorPhase3 = "0.32.0"`.
- **R3-2 apt serve routes.** As given, **refined:**
  - *Index files are stored under their by-hash key.* A request for a listed index path `P`
    below `dists/<suite>/` is answered from the artifact
    `dists/<suite>/<dir of P>/by-hash/SHA256/<hex listed for P>`, fetched from the upstream by-hash
    URL when the release says `Acquire-By-Hash: yes`, else from `P`. Reason: `P` is replaced with
    every release, and an artifact key never changes (Phase 1 R-T1c); the by-hash key dedups with
    the by-hash requests modern apt sends. The answer names the key in `X-OP-Mirror-Key`.
  - *Index lookups read the stored release without refreshing it* (it is fetched only when none is
    stored), so one `apt-get update` sees one release.
  - *The pool index is a bounded LRU of parsed `Packages` files*, not a rebuilt path map: a pool
    lookup walks the source's stored releases (InRelease preferred per suite), each listed
    `Packages` file whose by-hash key is held, parsed on first use (gzip, xz, bzip2 or plain) and
    kept by the entry's SHA-256; at most **500 000 entries** in total over all apt sources, least
    recently used file first out (it is parsed again when needed). This is the "rebuilt lazily
    after a restart" of R3-2 by construction.
  - *A pool path no held `Packages` lists* → `404` "not listed" without an upstream fetch; when the
    source holds **no** `Packages` file at all (it cannot judge, e.g. the client's update went to
    another storage server) the `404` also carries `X-OP-Mirror: miss-offline`, so the forwarder
    tries the next server.
  - *Size* is implied by the SHA-256 (the core checks the hash; no separate size check).
  - `Release` and `Release.gpg` are refreshed as a pair (a request for either refreshes `Release`
    then `Release.gpg`), so a client never gets two upstream states within one TTL.
  - Adds the dependency `github.com/ulikunitz/xz` (facts above).
- **R3-3 apt config.** As given; `suite_suffixes` is optional and absent means the bare codename
  only (the gateway treats a blank value as absent). Patterns in Task 2.
- **R3-4 oci serve routes.** As given, **refined:** `Accept` matching ignores parameters (`;q=`),
  accepts `*/*` and `type/*`, and an absent `Accept`; the digest-addressed manifest is negotiated
  the same way. Tag TTL 10 min. Upstream `401`/`403`/`404` become fixed OCI errors (`UNAUTHORIZED`,
  `DENIED`, `MANIFEST_UNKNOWN`/`BLOB_UNKNOWN`), never the upstream text, and no `WWW-Authenticate`
  is sent to clients. A `HEAD` of a blob that is not stored starts its download (as Phase 1's
  in-flight `HEAD`). A manifest over 4 MiB or of another media type is `502 mirror.upstream_failed`
  and not stored. The adapter never answers with a `Location`.
- **R3-5 oci upstream auth.** As given, **refined:** the challenge's `scope` is ignored (ghcr's
  `/v2/` challenge names a foreign one, observed); a learned challenge is kept per source so later
  requests fetch a token before they ask; a tag manifest is read with `MetaFresh` first (so a `401`
  is never hidden behind a stale copy), and falls back to the stale copy only on a non-auth
  failure; a `Basic` challenge is not supported (`401 UNAUTHORIZED`). Token cache: per
  (source, repo), until `min(expires_in, 3600) − 10 s` (`expires_in` absent or < 60 → 60), at most
  1024 entries. Presets with the observed redirect hosts (facts above).
- **R3-6 Forwarder OCI ports.** As given, **refined:** the gateway knows which sources get a port
  from a new descriptor flag **`own_port`** (oci sets it), so it stays generic; the wire field is
  `port_offset` on a client route source; the feature is `mirror_oci_ports`; a source whose port
  cannot be used is `down` with `code: mirror.port_unavailable`.
- **R3-7 mirror-setup.** As given, **refined:** the mirror stanza also copies the original's
  `Architectures` (else apt would fetch architectures the original never asked for and fail
  offline); a deb822 stanza that has its own `Enabled:` field is not disabled by `--exclusive`
  (warning; two `Enabled` fields are a parse error); `registry-mirrors` gets the mirror
  **prepended** to the operator's entries instead of replacing them, and restore removes exactly
  the added entries; with `--containers`, every `--oci` port on the docker0 address goes into
  `insecure-registries` whether or not `--docker` is given; an unreadable, non-object, symlinked
  or non-regular `daemon.json` is left untouched with a warning (the `/etc/environment` rule).
  State version 3 is also written when only `--oci` ports are recorded (the client's setup status
  reads them, and a v2 reader would drop them silently; today's reader refuses any version it
  does not know, setup.go:380).
- **R3-8 apt prefill.** As given, **refined:** apt-get reads all its settings from a private
  `apt.conf` through `APT_CONFIG` (the run token lives only in the private sources.list, never on
  the command line); `Acquire::Languages "en"` so the clients' default `Translation-en` is
  prefetched; an agent running as root sets `APT::Sandbox::User "root"` (no privilege drop into
  the 0700 tree); one `apt-get update` per run, then one `install --download-only` per entry (effective internet
  stays the Phase 1 resolver requirement, no new check). The
  internal endpoint records every `200` GET it serves (source, holder, key from `X-OP-Mirror-Key`
  else the path) and hands the records to the runner. Codes: `mirror.prefill_tool_missing`,
  new `mirror.prefill_host_unsupported`, `mirror.prefill_resolve_failed`.
- **R3-9 oci prefill.** As given, **refined:** the target field is **`oci_platform`**, not
  `platform` (the gateway checks a shared field name against every type's descriptor, and pypi's
  `platform` enum `linux-x86_64` would make every pypi+oci profile invalid); an entry is a full
  image reference whose registry domain selects the source (`docker.io`, `index.docker.io`,
  `registry-1.docker.io` or none → the profile's `library_prefix` source; else the oci source whose
  base host equals the domain); new code `mirror.prefill_no_platform`.
- **R3-10 Gateway.** As given, **refined:** to let the agent compute "outdated", a client route
  source carries a minimal `config`: `base_url` for an apt source, `library_prefix` (only when
  `true`) for an oci source, nothing for other types (registry `mirrorClientConfigKeys`); the
  setup command carries `apt_toggles: true` when it has `--apt`, so the portal knows where the two
  toggles apply; a command without pypi/hf parts has no `--system-tools`.
- **R3-11 Portal.** As given.
- **R3-12 Docs.** As given, plus the data-model anchor rename (section 4 counts migrations) and
  `docs/architecture/cross-cutting/storage-servers.md` (helper feature `mirror_setup_apt_oci`).
- **R3-13** Everything Phase 1/2 decided stays; related minor findings are fixed in the same change.

## Review Focus

1. **An apt client asks for an index the stored release does not list** (an architecture or
   component added on the client, `Contents-*` of a release that has none, `Packages.zst`).
   Expected: plain `404`, no upstream request, nothing stored. → Task 2
   `TestAptIndexNotListedIs404WithoutUpstream`.
2. **`apt-get update` and `install` after a storage-agent restart with internet off.** Expected:
   `InRelease` from the last good copy whatever its age, a listed index path from its by-hash
   artifact, the pool index rebuilt from the held `Packages.xz`, the `.deb` served; zero upstream
   requests. → Task 2 `TestAptOfflineAfterRestart`.
3. **A `docker pull` whose `Accept` does not match the stored manifest** (an old client asking
   only for `…docker.distribution.manifest.v2+json` while an index is stored; `Accept` with
   `;q=0.5`; `*/*`). Expected: no match → `404` `MANIFEST_UNKNOWN` in OCI JSON; a parameterized or
   wildcard match → served with the stored media type and digest. → Task 4
   `TestManifestAcceptNegotiation`.
4. **A token realm on an unexpected host** (`https://evil.example/token`, `http://auth.docker.io/token`,
   a realm on a redirect host, a realm with userinfo). Expected: no token request,
   `502 mirror.host_not_allowed`, the credential never sent anywhere. → Task 3
   `TestRealmOnForeignHostRefused`.
5. **A sources format `mirror-setup` does not recognise** (a deb822 stanza with an inline
   `Signed-By` key block, a one-line entry with spaced `[ arch=amd64 signed-by=… ]`, `deb-src`
   only, `cdrom:`, a commented entry, a regional mirror host, a CRLF file). Expected: recognised
   forms matched, everything else byte-identical, the unmatched source skipped with a message,
   exit 0, and `--remove` restores every file byte for byte. → Task 8
   `TestAptSourcesUnrecognisedLeftAlone` (the unrecognised forms); the recognised ones are pinned by
   `TestAptInlineSignedByCopied` and `TestParseOneLineOptions` in the same task.

---

## Phase A — Agent (`server-agent`)

### Task 1: Core hooks for registries and release-driven adapters, version

**Files:**
- Modify: `server-agent/internal/mirror/{mirror.go,fetch.go,cache.go,serve_util.go}`, `fetch_test.go`, `cache_test.go`, `mirror_test.go`
- Modify: `server-agent/internal/mirror/store/store.go`, `store_test.go`
- Modify: `server-agent/internal/sample/sample.go` (`MirrorType.OwnPort`), `server-agent/internal/agent/agent.go` (version block), `features_test.go`

**Interfaces:**
- Consumes: `mirror.Source` (mirror.go:21), `Fetcher.setCredential` (fetch.go:227), `Cache.get` (cache.go:156), `newStatusError` (fetch.go:274), `store.Writer.Commit` (store.go:523), `store.Store.List` (store.go:320).
- Produces:
  ```go
  // mirror
  type Source struct{ /* existing */
      // UpstreamHeaders, when set, is called for every request to the base host (the first
      // request and any redirect hop back to it), after the credential is set; it adds the
      // call's headers (Accept, Authorization with a pull token). Never called for another host.
      UpstreamHeaders func(h http.Header)
      // CredentialScheme: "" sends the CredentialEnv value as "Bearer <v>"; CredentialBasic
      // sends a "user:token" value as "Basic base64(v)" (a value without ':' sends nothing and
      // warns once per variable).
      CredentialScheme string
  }
  const CredentialBasic = "basic"
  var ErrNoUpstream error // Cache.Get on a peer cache
  func (c *Cache) Get(ctx context.Context, src Source, rawURL string, h http.Header) (*http.Response, error)
  func (e Env) PutArtifact(key string, body []byte, sha256Hex string, meta map[string]string) (store.Entry, error)
  func (e Env) Find(prefix, suffix string, limit int) []store.Entry
  const HeaderKey = "X-OP-Mirror-Key"
  const MetaContentType = "content-type" // the exported name of the stored content-type meta key
  // StatusError gains: Challenge string // WWW-Authenticate of a 401 from the base host, ≤ 1024 printable ASCII; "" otherwise
  // store
  func (s *Store) Find(source, prefix, suffix string, limit int) []Entry // keys with prefix and suffix, sorted, ≤ limit (1..4096)
  // sample
  type MirrorType struct{ /* existing */ ; OwnPort bool `json:"own_port,omitempty"` }
  ```
- Rules:
  - `Cache.Get` is the fetcher's `Get` (no store, no flight); the caller owns the body. On a peer
    cache it returns `ErrNoUpstream` and makes no request.
  - `Env.PutArtifact` computes the SHA-256 of `body`; a mismatch with `sha256Hex` is
    `store.ErrIntegrity`, nothing stored. A key already stored returns that entry unchanged (the
    first commit wins, Phase 1 R-T1c). It commits with the env's origin.
  - `metaContentType` becomes `MetaContentType` (rename, one meaning).
  - Agent version 0.32.0 with one doc line "0.32.0: storage mirror phase 3 (apt, oci)".

- [ ] **Step 1: Write the failing tests:**
  - `fetch_test.go`:
    - `TestUpstreamHeadersOnlyToBaseHost`: `UpstreamHeaders` sets `Accept: a/b` and
      `Authorization: Bearer t1`; upstream `307` to an allowed redirect host → the base-host request
      carried both, the redirect-host request carried `Accept: a/b` and no `Authorization`; the hook
      was called exactly once.
    - `TestCredentialBasicScheme`: `CredentialEnv: "OP_MIRROR_CRED_X"`, value `u:p`,
      `CredentialScheme: "basic"` → `Authorization: Basic dTpw`; value `nocolon` → no
      `Authorization` and one warning logged across two requests.
    - `TestStatusErrorChallenge`: base host answers `401` with
      `WWW-Authenticate: Bearer realm="https://auth.example/token",service="s"` → `StatusError.Challenge`
      equals it; a `401` from a redirect host → `Challenge == ""`; a 2000-byte value is cut to 1024.
  - `cache_test.go`:
    - `TestCacheGetIsUncached`: `Get` twice → 2 upstream requests, the store holds no entry.
    - `TestCacheGetOnPeerCache`: `NewPeerCache(...).Get` → `errors.Is(err, ErrNoUpstream)`, 0 peer calls.
    - `TestPutArtifact`: body `"manifest"` with its SHA-256 → entry stored, `Kind == store.KindArtifact`,
      `Meta["content-type"]` as given; a wrong hash → `store.ErrIntegrity`, no entry; a second put
      of other bytes under the same key with their own hash → returns the first entry.
  - `store_test.go` `TestStoreFind`: keys `dists/noble/InRelease`, `dists/noble-updates/InRelease`,
    `dists/noble/main/by-hash/SHA256/aa`, `pool/x.deb` → `Find("s","dists/","/InRelease",10)` returns
    the first two, sorted; limit 1 → one.
  - `features_test.go`: `TestMirrorFeaturesRegistered` expects `Version == "0.32.0"`.
- [ ] **Step 2: Run** `cd server-agent && go test ./internal/mirror/... ./internal/agent/`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces. `setCredential` calls `UpstreamHeaders` last, only
  when `normalizeHost(req.URL.Host) == st.base`; `newStatusError` reads `WWW-Authenticate` only for
  `401` and only when the answer came from the base host (`!offBase`).
- [ ] **Step 4: Run** `go test -race ./internal/mirror/... ./internal/agent/ && go test ./internal/archtest/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): mirror core hooks for registry auth and release-driven adapters`.

### Task 2: apt adapter (`internal/mirror/apt`)

**Files:**
- Create: `server-agent/internal/mirror/apt/{apt.go,routes.go,release.go,pool.go,decompress.go,apt_test.go,release_test.go,pool_test.go}`
- Modify: `server-agent/go.mod`, `go.sum` (`github.com/ulikunitz/xz`), `THIRD-PARTY-NOTICES.md` (regenerated), `server-agent/internal/archtest/arch_test.go` (`internal/mirror/apt: {internal/mirror, internal/mirror/store, internal/sample}`), `server-agent/mirror_wiring.go` (adapter list)

**Interfaces:**
- Consumes: Task 1 (`Env.Find`, `MetaContentType`, `HeaderKey`), `Env.Meta`, `Env.Held` (mirror.go:124), `Cache.ArtifactChecked` (cache.go:211), `mirror.WriteError`, `mirror.ServeStream`.
- Produces:
  ```go
  func New() mirror.Adapter
  const (
      BaseURLField = "base_url"; SuiteSuffixesField = "suite_suffixes"; ComponentsField = "components"
      TargetCodename = "codename"; TargetArch = "arch"
  )
  func Suites(codename, suffixes string) []string // codename + each comma-separated suffix, in order, "" = the codename
  func ValidPackageSpec(spec string) bool          // ^[a-z0-9][a-z0-9+.-]+(=[0-9][A-Za-z0-9.+~:-]{0,127})?$, ≤ 200 bytes
  func ByHashKey(suite, dir, hex string) string     // "dists/<suite>/<dir>/by-hash/SHA256/<hex>" (dir "" → no dir segment)
  ```
- `Type()`: `{Type:"apt", AdapterVersion:1, Tool:"apt-get",
  ConfigFields:[{base_url, url, required}, {suite_suffixes, pattern, Pattern:"(-[a-z][a-z0-9]{0,30})?(,(-[a-z][a-z0-9]{0,30})?){0,15}"},
  {components, pattern, required, Pattern:"[a-z0-9][a-z0-9/-]{0,63}(,[a-z0-9][a-z0-9/-]{0,63}){0,15}"}],
  TargetFields:[{codename, pattern, required, Pattern:"[a-z][a-z0-9-]{1,31}"},
  {arch, enum, Enum:[amd64 arm64 armhf i386 ppc64el riscv64 s390x], Default:"amd64"}],
  Presets:[ubuntu {https://archive.ubuntu.com/ubuntu/, ",-updates,-backports", "main,restricted,universe,multiverse"},
  ubuntu-security {https://security.ubuntu.com/ubuntu/, "-security", same components},
  debian {https://deb.debian.org/debian/, ",-updates", "main,contrib,non-free,non-free-firmware"},
  debian-security {https://security.debian.org/debian-security/, "-security", same}], each RedirectHosts: []}`
  (`Primary`, `OwnPort`, `Unverified` false).
- Routes below `/<source>/` (GET and HEAD; other methods `405`; a query, a decoded path over 1024
  bytes, a segment outside `[A-Za-z0-9._+~-]+`, or `.`/`..` → `400 mirror.bad_request`):

  | Route | Behaviour |
  |---|---|
  | `dists/<suite>/InRelease` | `Meta`, key = path, TTL 5 min, no transform (byte-exact); offline the last good copy |
  | `dists/<suite>/Release`, `…/Release.gpg` | Same, refreshed as a pair: `Release` first, then `Release.gpg`, the asked one answered |
  | `dists/<suite>/<dir>/by-hash/SHA256/<64 hex>` | `ArtifactChecked(key=path, upstream=base+path, Check{SHA256: hex})`; then the Packages hook (below) |
  | `dists/<suite>/<P>` (any other) | The suite's release (`InRelease`, else `Release`; `Meta` with TTL 100 years, i.e. fetched only when none is stored); `P` must be in its `SHA256` section, else plain `404` "not listed" with no upstream request; answered from `ArtifactChecked(key=ByHashKey(suite, dir(P), hex), upstream=by-hash URL if Acquire-By-Hash else base+dists/<suite>/P, Check{SHA256: hex})` with `X-OP-Mirror-Key: <by-hash key>`; then the Packages hook |
  | `pool/…/<file>.{deb,udeb,ddeb}` | The pool lookup (below); listed → `ArtifactChecked(key=path, upstream=base+path, Check{SHA256})`; not listed → plain `404` "not listed", with `X-OP-Mirror: miss-offline` only when the source holds no `Packages` file at all |
  | anything else (`pool/…/*.dsc`, `.orig.tar.*`, `dists/<suite>/by-hash/MD5Sum/…`) | plain `404` |

  - `suite` = `[A-Za-z0-9][A-Za-z0-9._-]{0,63}`. `ErrMissOffline` → `404` + `X-OP-Mirror: miss-offline`;
    an upstream `404`/`410` → plain native `404` (never stored); other errors → `mirror.WriteError`.
  - **Release parsing** (`release.go`): `parseRelease(body []byte) (release, error)` strips a
    cleartext signature (the header block up to the first blank line after
    `-----BEGIN PGP SIGNED MESSAGE-----`, everything from `-----BEGIN PGP SIGNATURE-----`, the
    `- ` dash escapes), reads `Acquire-By-Hash` and the `SHA256` section (` <hex> <size> <path>`).
    It never verifies a signature. Parsed releases are cached per (source, key) by the stored
    entry's SHA-256, at most 256.
  - **Packages hook:** after a by-hash artifact is served from a complete stored entry, when the
    suite's held release lists its hex for `<comp>/binary-<arch>/Packages{,.gz,.xz,.bz2}` or
    `<comp>/debian-installer/binary-<arch>/Packages*`, the file is parsed into the pool cache
    (synchronously, before the handler returns).
  - **Pool lookup** (`pool.go`): for each release returned by
    `Env.Find("dists/", "/InRelease", 256)` (then `"/Release"` for suites without InRelease), for
    each listed Packages group (one directory), the first variant in the order `.xz`, `.gz`, plain,
    `.bz2` whose by-hash key is `Held`; its parsed map comes from the pool cache (keyed by
    (source, by-hash key), valid while the entry SHA-256 matches) or is parsed now. `Filename:`,
    `SHA256:` and `Size:` per stanza; a stanza without all three is skipped. Bounds: 500 000
    entries in the cache (cost = a file's stanzas, least recently used first out), decompressed
    size ≤ 512 MiB per file, a line ≤ 1 MiB; a file that fails to parse is skipped and logged once
    (source and key).

- [ ] **Step 1: Write the failing tests** (fixtures built in the test: a `Packages` text with
  `hello` → `pool/main/h/hello/hello_2.10-3_amd64.deb`, body `"hello-deb-v1"`, its SHA-256 and
  size 12; compressed to `.gz` and `.xz` with the stdlib and `xz.NewWriter`; an InRelease that
  clearsigns a Release listing them and `main/i18n/Translation-en.gz`; real store in `t.TempDir()`,
  an in-memory transport counting requests):
  - `release_test.go` `TestParseReleaseClearsigned`: the InRelease parses to `AcquireByHash == true`
    and the 3 listed paths with their hex; a dash-escaped line `- -----x` reads `-----x`; a plain
    `Release` parses the same; a section line with 2 fields is skipped.
  - `apt_test.go`:
    - `TestAptReleaseByteExactAndTTL`: InRelease answered byte-identical; a second GET within
      5 min makes no request; after 5 min (test clock) one refresh; offline after 5 more minutes →
      the stored copy, 0 requests.
    - `TestAptReleasePairRefresh`: a GET of `Release.gpg` with both stale → upstream saw `Release`
      then `Release.gpg`.
    - `TestAptIndexServedFromByHashKey`: GET `dists/noble/main/binary-amd64/Packages.xz` → upstream
      saw `…/binary-amd64/by-hash/SHA256/<xz hex>`; answer carries
      `X-OP-Mirror-Key: dists/noble/main/binary-amd64/by-hash/SHA256/<xz hex>`; the store holds that
      key and not the path; a later GET of the by-hash path makes no request.
    - `TestAptIndexWithoutAcquireByHash`: release without the field → upstream saw the path URL;
      the entry is stored under the by-hash key.
    - `TestAptIndexNotListedIs404WithoutUpstream`: `dists/noble/main/binary-i386/Packages.xz`,
      `dists/noble/Contents-amd64.gz` and `dists/noble/main/binary-amd64/Packages.zst` → `404`, no
      `X-OP-Mirror` header, 0 requests after the release, nothing stored.
    - `TestAptIndexHashMismatch`: upstream index body differs from the listed hash → aborted or
      `502 mirror.integrity_failed`, nothing stored.
    - `TestAptPoolVerifiedAgainstPackages`: after the `.xz` index was served, GET the pool path →
      `200` with `"hello-deb-v1"`, stored; a tampered upstream body → integrity failure, nothing
      stored.
    - `TestAptPoolNotListed`: with the index held, `pool/main/x/x_1_amd64.deb` → `404`, no
      `X-OP-Mirror`, 0 requests; with **no** Packages file held → `404` with
      `X-OP-Mirror: miss-offline`, 0 requests.
    - `TestAptSourcePackagesNotServed`: `pool/main/h/hello/hello_2.10-3.dsc` → `404`, 0 requests.
    - `TestAptOfflineAfterRestart`: online, serve InRelease, the `.xz` index by path and the pool
      file; close the store; open a new store on the same dir and a **new** adapter (empty
      caches); internet off; advance the clock 30 days → InRelease `200` byte-identical, the
      index by path `200`, the pool file `200`; 0 upstream requests.
    - `TestAptBadPaths`: `dists/../x`, `dists/noble/InRelease?x=1`, a 1025-byte path → `400 mirror.bad_request`.
    - `TestAptDescriptor`: `Tool == "apt-get"`, 4 presets with the URLs, suffixes and components of
      R3-3, every `RedirectHosts` empty; `Suites("noble", ",-updates,-backports")` ==
      `[noble noble-updates noble-backports]`; `Suites("bookworm","")` == `[bookworm]`;
      `ValidPackageSpec` true for `nvidia-driver-550=550.127.05-0ubuntu1`, `libc6`; false for
      `-o`, `a`, `x;y`, `foo=bar`.
  - `pool_test.go` `TestPoolCacheBound`: bound set to 3 in the test; two Packages files of 2
    stanzas each → the first is evicted and parsed again on its next lookup (parse counter 3).
- [ ] **Step 2: Run** `go test ./internal/mirror/apt/`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces; `go get github.com/ulikunitz/xz@latest`, then
  `scripts/gen-third-party-notices.sh`; add `apt.New()` to `Adapters` in `mirror_wiring.go`. Keep
  routing, release, pool and decompression in separate functions under the complexity cap.
- [ ] **Step 4: Run** `go test -race ./internal/mirror/... && go test ./internal/archtest/ && GOOS=windows go vet ./...`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): apt mirror adapter verifying index and pool files against the release`.

### Task 3: oci upstream auth (`internal/mirror/oci/auth.go`)

**Files:**
- Create: `server-agent/internal/mirror/oci/{auth.go,auth_test.go}`
- Modify: `server-agent/internal/archtest/arch_test.go` (`internal/mirror/oci: {internal/mirror, internal/mirror/store, internal/sample}`)

**Interfaces:**
- Consumes: Task 1 (`Cache.Get`, `ErrNoUpstream`, `CredentialBasic`, `StatusError.Challenge`, `Source.UpstreamHeaders`), `mirror.HostAllowed`-style normalization (`Source.BaseHost`).
- Produces (package-internal, used by Task 4):
  ```go
  type challenge struct{ realm *url.URL; service string }
  func parseChallenge(v string) (challenge, bool)       // Bearer only; quoted params, commas inside quotes; scope ignored
  func realmAllowed(realm *url.URL, baseHost, authHost string) bool
  type auth struct{ /* bounded token cache, learned challenges, warn-once set */ }
  func newAuth(now func() time.Time) *auth
  func (a *auth) bearer(env mirror.Env, repo string) string                         // cached, unexpired token or ""
  func (a *auth) refresh(ctx context.Context, env mirror.Env, repo, challengeHeader string) (string, error)
  func (a *auth) prefetch(ctx context.Context, env mirror.Env, repo string) string   // token via the learned challenge, "" without one
  const AuthHostField = "auth_host"
  var errAuthDenied error // the realm refused the pull token (401/403)
  ```
- Rules:
  - `realmAllowed`: scheme `https`, no userinfo, no query beyond what the realm itself carries, host
    (normalized, `:443` dropped, no other port) equal to `baseHost` or to `authHost` (the source's
    `auth_host`, normalized; "" = only the base host). A redirect host is never a realm host.
  - `refresh`: parse the header; refused → `mirror.ErrHostNotAllowed` (one warning per source and
    realm host, never the URL); learn the challenge for the source; request
    `<realm>?service=<service>&scope=repository:<repo>:pull` (query built with `url.Values`) through
    `env.Cache.Get` with a token source `{Name: src.Name, Type: src.Type,
    Config: {"base_url": "https://<realm host>"}, BaseURLField: "base_url",
    CredentialEnv: src.CredentialEnv, CredentialScheme: mirror.CredentialBasic}` and
    `Accept: application/json`; no redirect hosts (the token endpoint is followed nowhere).
    `200` JSON ≤ 64 KiB with `token` (else `access_token`) of 1..8192 printable ASCII bytes →
    cached; `401`/`403` → `errAuthDenied`; anything else → `mirror.ErrUpstream`; `ErrNoUpstream`
    (peer cache) → `""` and nil (a peer's `401` is final).
  - Cache: key (source name, repo), expiry `issued(now) + min(expires_in, 3600) − 10 s`,
    `expires_in` absent or < 60 → 60; at most 1024 entries, the soonest-expiring out first.
  - The registry-facing source never carries the credential: the adapter clears `CredentialEnv`
    on its copy (Task 4); the credential goes only to the realm, as Basic.

- [ ] **Step 1: Write the failing tests** (fake transport; base `https://registry-1.docker.io`, `auth_host` `auth.docker.io`):
  - `TestParseChallenge` table: the three observed headers (facts) parse with their realm and
    service; ghcr's `scope="repository:user/image:pull"` is ignored; `Basic realm="x"` → false;
    `Bearer realm="https://a/t,b",service="s"` keeps the comma in the realm.
  - `TestRealmOnForeignHostRefused`: realms `https://evil.example/token`, `http://auth.docker.io/token`,
    `https://production.cloudfront.docker.com/token` (a redirect host),
    `https://user@auth.docker.io/token`, `https://auth.docker.io:8443/token` → `refresh` returns
    `ErrHostNotAllowed`, the transport saw **0** requests, the credential env was never read
    (counting `Getenv`), one warning logged for two refusals of the same host.
  - `TestTokenFetchedWithScopeAndBasic`: credential `OP_MIRROR_CRED_HUB=u:p` → the token request
    went to `auth.docker.io` with `service=registry.docker.io&scope=repository%3Alibrary%2Fubuntu%3Apull`
    and `Authorization: Basic dTpw`; no request reached `registry-1.docker.io` with that header.
  - `TestTokenCacheExpiry`: `expires_in: 300` → `bearer` returns it until +289 s, `""` at +291 s;
    `{token}` without expiry → valid 50 s; `access_token` used when `token` is absent; a
    9000-byte token → `ErrUpstream`, nothing cached.
  - `TestTokenCacheBound`: 1025 repos → 1024 cached, the soonest-expiring evicted.
  - `TestTokenDenied`: realm answers `401` → `errAuthDenied`.
  - `TestAuthOnPeerCache`: a peer cache → `refresh` returns `"", nil`, 0 requests.
  - `TestPrefetchUsesLearnedChallenge`: after one `refresh` for repo A, `prefetch` for repo B
    requests a token with B's scope; without a learned challenge it returns `""` and requests nothing.
- [ ] **Step 2: Run** `go test ./internal/mirror/oci/`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces.
- [ ] **Step 4: Run** `go test -race ./internal/mirror/oci/ && go test ./internal/archtest/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): registry pull tokens for the oci mirror, realm restricted to the source's hosts`.

### Task 4: oci adapter (`internal/mirror/oci`)

**Files:**
- Create: `server-agent/internal/mirror/oci/{oci.go,routes.go,manifest.go,ref.go,oci_test.go,ref_test.go}`
- Modify: `server-agent/mirror_wiring.go` (adapter list), `server-agent/internal/mirror/serve/service_test.go` (fill test)

**Interfaces:**
- Consumes: Task 1 (`Env.PutArtifact`, `MetaContentType`, `Source.UpstreamHeaders`), Task 3 (`auth`, `AuthHostField`), `Env.Meta`/`MetaFresh`, `Cache.ArtifactChecked`, `mirror.ServeStream`.
- Produces:
  ```go
  func New() mirror.Adapter
  const (
      BaseURLField = "base_url"; LibraryPrefixField = "library_prefix"; TargetPlatform = "oci_platform"
      DockerHubDomain = "docker.io"
  )
  var ManifestMediaTypes = []string{ // the upstream Accept, in this order
      "application/vnd.oci.image.index.v1+json",
      "application/vnd.docker.distribution.manifest.list.v2+json",
      "application/vnd.oci.image.manifest.v1+json",
      "application/vnd.docker.distribution.manifest.v2+json",
  }
  type Reference struct{ Domain, Name, Tag, Digest string }
  func ParseReference(s string) (Reference, bool) // docker grammar; Domain "" = docker.io; tag or sha256 digest, not both; no tag and no digest → Tag "latest"
  func ValidName(name string) bool                // distribution name grammar, ≤ 255 bytes
  func MapName(name string, libraryPrefix bool) string // one component + prefix → "library/<name>"
  func ManifestKey(name, ref string) string       // "v2/<name>/manifests/<ref>"
  func BlobKey(name, digest string) string        // "v2/<name>/blobs/<digest>"
  const MetaDigest = "digest"                     // stored meta key of a tag manifest's sha256:<hex>
  ```
- `Type()`: `{Type:"oci", AdapterVersion:1, OwnPort:true,
  ConfigFields:[{base_url, url, required}, {auth_host, pattern, Pattern:"[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+"},
  {library_prefix, enum, Enum:["true","false"], Default:"false"}],
  TargetFields:[{oci_platform, pattern, Pattern:"[a-z0-9]+/[a-z0-9_]+(/[a-z0-9]+)?", Default:"linux/amd64"}],
  Presets:[dockerhub {base_url "https://registry-1.docker.io", auth_host "auth.docker.io", library_prefix "true"},
  RedirectHosts ["production.cloudfront.docker.com","docker-images-prod.6aa30f8b08e16409b46e0173d6de2f56.r2.cloudflarestorage.com"];
  ghcr {"https://ghcr.io", "ghcr.io", "false"} ["pkg-containers.githubusercontent.com"];
  nvcr {"https://nvcr.io", "nvcr.io", "false"} ["layers.nvcr.io"]]}`.
- Routes below `/<source>/` (escaped path split; GET and HEAD, others `405` with
  `{"errors":[{"code":"UNSUPPORTED",…}]}` and `Allow: GET, HEAD`):

  | Route | Behaviour |
  |---|---|
  | `v2/` (and `v2`) | `200` `{}` with `Docker-Distribution-API-Version: registry/2.0`; no upstream request |
  | `v2/<name>/manifests/<tag>` | `name` → `MapName`; key `ManifestKey`. `MetaFresh` (TTL 10 min) with `Accept: <ManifestMediaTypes joined ", ">` and the bearer through `UpstreamHeaders`; on `401` with a challenge → `auth.refresh` → once more; on another failure → `Meta` (the stale copy, else the error). Transform: body unchanged; `Content-Type` (without parameters) must be one of `ManifestMediaTypes`, body ≤ 4 MiB, the computed `sha256:<hex>` must equal an upstream `Docker-Content-Digest` when present; meta `{content-type, digest}`. Then `Env.PutArtifact(ManifestKey(name, digest), body, hex, {content-type})`. Answer: when the client's `Accept` allows the stored type → `200`, `Content-Type`, `Docker-Content-Digest`, `Content-Length` (HEAD: headers only); else `404 MANIFEST_UNKNOWN` |
  | `v2/<name>/manifests/sha256:<64 hex>` | `ArtifactChecked(key, upstream=<base>/v2/<name>/manifests/sha256:<hex>, Check{SHA256: hex})`, same Accept/bearer/retry; served with its stored type when `Accept` allows, `Docker-Content-Digest: sha256:<hex>` |
  | `v2/<name>/blobs/sha256:<64 hex>` | `ArtifactChecked(BlobKey, upstream=<base>/v2/<name>/blobs/sha256:<hex>, Check{SHA256})`, bearer/retry; `Docker-Content-Digest`, `Content-Type` as stored (else `application/octet-stream`); a HEAD of a blob not stored starts the download (`ServeStream`'s in-flight HEAD) |
  | `v2/<name>/tags/list`, `v2/_catalog`, `v2/<name>/referrers/…`, `v2/<name>/blobs/uploads/…` | `404 UNSUPPORTED` |
  | an invalid name / tag / non-sha256 digest | `400 NAME_INVALID` / `400 TAG_INVALID` / `400 DIGEST_INVALID` |

  - Tag `[A-Za-z0-9_][A-Za-z0-9._-]{0,127}`. Errors are OCI JSON
    `{"errors":[{"code":"<CODE>","message":"<fixed text per code>","detail":{"mirror_code":"<mirror code, when one>"}}]}`
    with `Content-Type: application/json`. Mapping: miss offline → `404 MANIFEST_UNKNOWN`/
    `BLOB_UNKNOWN` + `X-OP-Mirror: miss-offline`; upstream `404` → `404 MANIFEST_UNKNOWN`/
    `BLOB_UNKNOWN`/(name) `NAME_UNKNOWN` never stored; a `401` after the refresh, `errAuthDenied`,
    or a `Basic` challenge → `401 UNAUTHORIZED` (no `WWW-Authenticate`); upstream `403` →
    `403 DENIED`; host refused → `502` `UNKNOWN` with `mirror_code: mirror.host_not_allowed`;
    integrity → `502` with `mirror.integrity_failed`; space → `507` with `mirror.space_exhausted`;
    other upstream failure → `502` with `mirror.upstream_failed`.
  - `Accept` match: split on `,`, each media range trimmed with parameters dropped; empty header,
    `*/*`, `<type>/*` or an exact match allows.
  - The registry-facing source copy: `CredentialEnv = ""`, `UpstreamHeaders` set per request
    (Accept for manifests, `Authorization: Bearer <tok>` when `auth.bearer` or `auth.prefetch`
    yields one).

- [ ] **Step 1: Write the failing tests** (fake registry behind the transport: `/v2/` answers `401`
  with the Docker Hub challenge, the token endpoint issues `t1` then `t2`, manifests and blobs need
  `Bearer t*`, the blob GET answers `307` to `production.cloudfront.docker.com`):
  - `ref_test.go` `TestParseReference` table: `ubuntu` → `{"" ,"ubuntu","latest",""}`;
    `ubuntu:24.04`; `ghcr.io/org/img@sha256:<64 hex>` → Domain `ghcr.io`, Digest set;
    `nvcr.io/nvidia/cuda:12.4.1-base-ubuntu22.04`; `localhost:5000/x` → Domain `localhost:5000`;
    refused: `Ubuntu`, `a:b:c`, `x@sha512:<128 hex>`, `x:tag@sha256:<hex>`, a 256-byte name;
    `MapName("ubuntu", true) == "library/ubuntu"`, `MapName("org/x", true) == "org/x"`,
    `MapName("ubuntu", false) == "ubuntu"`.
  - `oci_test.go`:
    - `TestPingAnswersLocally`: `GET v2/` → `200`, body `{}`, header
      `Docker-Distribution-API-Version: registry/2.0`; 0 upstream requests.
    - `TestTagManifestTokenFlowAndDigestCopy`: GET `v2/ubuntu/manifests/24.04` on a
      `library_prefix: true` source → upstream saw `/v2/library/ubuntu/manifests/24.04` first without
      `Authorization` (`401`), then a token request, then the retry with `Bearer t1`; the answer is
      byte-identical with the index's `Content-Type` and `Docker-Content-Digest`; the store holds
      `v2/library/ubuntu/manifests/24.04` (meta, `digest` set) and
      `v2/library/ubuntu/manifests/sha256:<hex>` (artifact). A second GET of another tag of the same
      repo sends `Bearer t1` on its first request (cached).
    - `TestManifestAcceptNegotiation`: stored index; `Accept: application/vnd.docker.distribution.manifest.v2+json`
      → `404`, body `errors[0].code == "MANIFEST_UNKNOWN"`; `Accept: application/vnd.oci.image.index.v1+json;q=0.5, */*;q=0.1`
      → `200`; `Accept: */*` → `200`; no `Accept` → `200`; `Accept: application/*` → `200`; the
      digest route with the v2-only Accept → `404` too.
    - `TestBlobRedirectAndIntegrity`: GET a blob → the CDN request carried no `Authorization`,
      the answer has `Docker-Content-Digest`; stored; a tampered CDN body → aborted or
      `502` with `detail.mirror_code == "mirror.integrity_failed"`, nothing stored; a redirect to
      `evil.example` → `502` with `mirror.host_not_allowed`.
    - `TestBlobHeadStartsDownload`: HEAD of an unstored blob → `200` with `Content-Length`; after
      the handler returns the blob ends up stored.
    - `TestExpiredTokenRetriedOnce`: the registry rejects `t1` after the first use → the next GET
      gets `401`, refreshes to `t2`, retries once, `200`; a registry that rejects every token →
      `401` `UNAUTHORIZED`, exactly 2 manifest requests and no `WWW-Authenticate` on the answer.
    - `TestTagStaleCopyNotHidingAuth`: tag stored, 11 min later the registry answers `401` with a
      challenge → refreshed and served fresh (MetaFresh path), not the stale copy; with internet
      off → the stale copy, 0 requests.
    - `TestUnknownRepoIs401`: the Docker Hub behaviour (401 with a fresh token) → `401 UNAUTHORIZED`.
    - `TestManifestMissOffline`: nothing stored, internet off → `404` `MANIFEST_UNKNOWN` +
      `X-OP-Mirror: miss-offline`; a blob → `BLOB_UNKNOWN` + the header.
    - `TestUnsupportedRoutes`: `tags/list`, `_catalog`, `referrers/sha256:<hex>`, `blobs/uploads/`
      → `404` `UNSUPPORTED`; `PUT` → `405`; `manifests/Bad Tag` → `400 TAG_INVALID`;
      `blobs/sha512:…` → `400 DIGEST_INVALID`.
    - `TestManifestTooLargeOrWrongType`: a 5 MiB manifest and a `text/html` answer → `502`
      `mirror.upstream_failed`, nothing stored; a `Docker-Content-Digest` that differs from the
      body → `502` `mirror.integrity_failed`.
    - `TestCredentialNeverReachesRegistry`: with `credential_env` set, no request to
      `registry-1.docker.io` or the CDN carried the credential value (Basic or Bearer).
    - `TestDescriptorPresets`: `OwnPort == true`, `Tool == ""`, the three presets with the facts'
      redirect hosts; `oci_platform` default `linux/amd64`.
  - `serve/service_test.go` `TestFillOCITagAndBlobs`: a holder service stores a tag (meta), its
    digest copy and a blob; a fill of those three paths on a second service stores all three,
    the blob verified against its digest.
- [ ] **Step 2: Run** `go test ./internal/mirror/oci/ ./internal/mirror/serve/`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces; add `oci.New()` to `mirror_wiring.go`.
- [ ] **Step 4: Run** `go test -race ./internal/mirror/... && go test ./internal/archtest/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): oci mirror adapter for pulls with negotiated manifests and verified blobs`.

### Task 5: Forwarder OCI ports

**Files:**
- Modify: `server-agent/internal/config/config.go` and `config_test.go` (`mirror_client_oci_base_port`)
- Modify: `server-agent/internal/transfer/document.go` (`MirrorRouteSource.PortOffset`), `document_test.go`
- Modify: `server-agent/internal/mirror/forward/{forward.go,client.go}` and tests; create `forward/oci.go`, `oci_test.go`
- Modify: `server-agent/internal/sample/sample.go` (`MirrorSourceStatus.Port/Code`, `MirrorClientCaps.OCIBasePort`)
- Modify: `server-agent/internal/agent/{features.go,features_test.go}` (`sinceMirrorPhase3`, `mirror_oci_ports`), `server-agent/mirror_wiring.go` (`OCIBasePort`)

**Interfaces:**
- Consumes: `forwarder.forward` (forward.go:461), `upstreamRequest` (forward.go:415), `localHost` (forward.go:370), `Client.ensureLocked` (client.go:650), `bridgePeerAllowed` (client.go:621), `profileOf` (client.go:408).
- Produces:
  ```go
  // config
  Config.MirrorClientOCIBasePort int // mirror_client_oci_base_port, OP_AGENT_MIRROR_CLIENT_OCI_BASE_PORT, default 7481
  const DefaultMirrorClientOCIBasePort = 7481
  // transfer
  type MirrorRouteSource struct{ /* existing */ ; PortOffset *int `json:"port_offset,omitempty"` }
  // sample
  type MirrorSourceStatus struct{ /* existing */ ; Port int `json:"port,omitempty"`; Code string `json:"code,omitempty"` }
  type MirrorClientCaps struct{ /* existing */ ; OCIBasePort int `json:"oci_base_port,omitempty"` }
  // forward
  Options.OCIBasePort int
  const codePortUnavailable = "mirror.port_unavailable"
  // agent
  const sinceMirrorPhase3 = "0.32.0"
  const FeatureMirrorOCIPorts = "mirror_oci_ports" // declared with mirror_client
  ```
- Rules:
  - Config: `1024..65535` and `!= mirror_client_port` while `mirror_client` is on (or the value is
    non-zero): "mirror_client_oci_base_port must be 1024..65535 and differ from mirror_client_port, got N".
  - A route source of type `oci` with `PortOffset` (≥ 0) gets port `OCIBasePort + offset`; a port
    outside `1024..65535` or equal to `Port` → no listener, status `down`, `Code: mirror.port_unavailable`.
    A bind failure → the same status, retried by the 30 s bind loop (first failure warns, later at
    debug, recovery at info — the existing `bindFailed` rule). A listener whose source left the
    document or whose port changed is closed.
  - Each OCI listener binds `127.0.0.1:<port>`, and with container access also `<docker0>:<port>`
    with the existing peer filter. Its handler: `GET`/`HEAD` only (`405 mirror.method_not_allowed`),
    the `localHost` rule (`421`), the path must be `/v2` or start with `/v2/` (else
    `404 mirror.source_unknown`); it forwards `rest = escaped path without the leading "/"` through
    `upstreamRequest(r, key, name, rest)` and `forward` with the source's endpoints — the same
    failover, headers (Accept passes) and status bookkeeping as the main port. The source stays
    routed on the main port too (`/<source>/v2/…`).
  - Status rows carry `Port` for every oci source with a usable port; `Caps().OCIBasePort` is the
    configured base whenever the client is enabled.

- [ ] **Step 1: Write the failing tests:**
  - `config_test.go` `TestMirrorClientOCIBasePort`: default 7481; env `7600` → 7600; `7480` with
    client port 7480 → error naming the setting; `80` → error.
  - `document_test.go` `TestRouteSourcePortOffset`: `{"port_offset":0}` → `*PortOffset == 0`;
    absent → nil; marshals back with the field only when set.
  - `forward/oci_test.go`:
    - `TestOCIPortRoutesV2`: route sources `dockerhub` (oci, offset 0) and `ghcr` (oci, offset 1),
      base 0 in the test replaced by two free ports → `GET http://127.0.0.1:<p1>/v2/library/ubuntu/manifests/24.04`
      reaches the fake storage listener as `/v1/mirror/ghcr/v2/library/ubuntu/manifests/24.04` with
      the read key and the client's `Accept`; `/v2/` on `<p0>` reaches `/v1/mirror/dockerhub/v2/`.
    - `TestOCIPortRefusals`: `POST` → `405`; `Host: evil.example` → `421`; `/other` → `404`.
    - `TestOCIPortCollision`: offset that lands on `Port` → status row `{name: dockerhub, state: down, code: mirror.port_unavailable}`,
      no listener; a port already bound by the test → the same until it is freed, then `ok` with
      `Port` set after the next bind tick.
    - `TestOCIListenerFollowsDocument`: offset 1 → 2 rebinds; the source removed → the port is free.
    - `TestOCIWithoutOffsetMainPortOnly`: no `PortOffset` → no extra listener, no `Port` on the
      row, `/<source>/v2/` on the main port still routes.
  - `client_test.go` `TestCapsReportOCIBasePort`: `Caps().OCIBasePort == 7481`.
  - `agent/features_test.go` `TestMirrorOCIPortsFeature`: registered with `Since == "0.32.0"`,
    declared only with `mirror_client`.
  - Linux container: `TestBridgeListenerForOCIPort` (bridge_linux_test.go): with container access
    the OCI port also listens on the bridge address and refuses a peer outside the bridge networks.
- [ ] **Step 2: Run** `go test ./internal/config/ ./internal/transfer/ ./internal/mirror/forward/ ./internal/agent/`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces; keep the OCI listener set in `oci.go` (a map
  source → bound listeners) so `reconcileLocked` stays under the complexity cap.
- [ ] **Step 4: Run** the same with `-race`, the linux-tagged forward tests in the container, and `go test ./internal/archtest/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): one forwarder port per oci source`.

### Task 6: apt prefill and the internal endpoint's fetch records

**Files:**
- Create: `server-agent/internal/mirror/prefill/{apt.go,apt_test.go,testdata/fake-apt-get.sh}`
- Modify: `server-agent/internal/mirror/{mirror.go}` (`FetchRecord`), `server-agent/internal/mirror/serve/{service.go,internal.go}` and `internal_test.go`, `prefill_test.go`
- Modify: `server-agent/internal/mirror/prefill/prefill.go` (`Run` signature, dispatch, codes, `Options`), `server-agent/internal/config/config.go` (`mirror_tool_apt_get`), `server-agent/mirror_wiring.go`; archtest (`internal/mirror/prefill` gains `internal/mirror/apt`)

**Interfaces:**
- Consumes: Task 2 (`apt.Suites`, `apt.ValidPackageSpec`, `apt.BaseURLField`, `SuiteSuffixesField`, `ComponentsField`, `TargetCodename`, `TargetArch`), Task 1 (`HeaderKey`), `Options.Run` (prefill.go:130), `startInternal` (internal.go:63).
- Produces:
  ```go
  // mirror
  type FetchRecord struct{ Source, Holder, Key string }
  // serve
  type PrefillRunner interface {
      Run(ctx context.Context, run transfer.MirrorPrefillRun, internalBase string, fetched func() []mirror.FetchRecord, progress func(transfer.MirrorPrefillResult)) transfer.MirrorPrefillResult
  }
  Options.ToolAptGet string
  Options.DebianFamily func() bool // nil: reads /etc/os-release (ID or ID_LIKE contains "debian")
  // prefill
  Options.AptGet string; Options.Euid func() int; Options.TempDir string // "" = os.TempDir()
  const codeHostUnsupported = "mirror.prefill_host_unsupported" // "the storage server is not a Debian-family host"
  // config
  Config.MirrorToolAptGet string // mirror_tool_apt_get, OP_AGENT_MIRROR_TOOL_APT_GET, absolute
  ```
- **Records:** the internal endpoint records, per run, each `GET` answered `200` (local or relayed):
  the source, the holder (the `X-OP-Mirror-Holder` value it sends), and the key: the answer's
  `X-OP-Mirror-Key` when it is 1..1024 bytes of printable ASCII without `..` segments, else the
  decoded path below the source. In request order, deduplicated by (source, holder, key), at most
  20 000; `fetched()` returns a copy.
- **Tool usability:** `toolUsable("apt-get")` = `ToolAptGet` absolute, a regular file, and
  `DebianFamily()`; the apt descriptor's `Tool: "apt-get"` makes the gateway's resolver choice
  require it (no Debian-family server → `409 mirror.no_resolver`, Phase 1 rule).
- **apt entry:** spec must pass `apt.ValidPackageSpec` (else `prefill_spec_invalid`); no `AptGet`
  → `prefill_tool_missing`; `DebianFamily` false → `prefill_host_unsupported`; no apt source in the
  run → `prefill_no_source`. The first apt entry of a run prepares the run's tree (0700, below
  `TempDir`, removed when the run ends) and runs `update`; a failed update fails every apt entry
  of the run with `prefill_resolve_failed`. Then `install`. After each apt-get call, the new
  records of apt sources go into the entry's artifacts (per source and holder), and `progress` is
  called.
  - `<tree>/apt.conf` (exact keys; every path absolute below the tree):
    ```
    Dir "<tree>/"; Dir::State "<tree>/state/"; Dir::State::status "<tree>/state/status";
    Dir::Etc "<tree>/etc/"; Dir::Etc::SourceList "<tree>/etc/sources.list";
    Dir::Etc::SourceParts "<tree>/etc/sources.list.d/"; Dir::Etc::Parts "<tree>/etc/apt.conf.d/";
    Dir::Etc::Preferences "<tree>/etc/preferences"; Dir::Etc::PreferencesParts "<tree>/etc/preferences.d/";
    Dir::Cache "<tree>/cache/"; Dir::Cache::archives "<tree>/archives/"; Dir::Log "<tree>/log/";
    APT::Architecture "<arch>"; APT::Architectures { "<arch>"; };
    Debug::NoLocking "true"; Acquire::Languages { "en"; }; Acquire::http::Proxy "DIRECT"; Acquire::Retries "0";
    ```
    plus `APT::Sandbox::User "root";` when `Euid() == 0`; `state/status` empty.
  - `<tree>/etc/sources.list`: for every apt source of the run in run order, for every suite of
    `apt.Suites(target codename, config suite_suffixes)`, one line
    `deb [trusted=yes arch=<arch>] <internalBase><source>/ <suite> <components space-separated>`.
  - Env exactly `APT_CONFIG=<tree>/apt.conf`, `PATH=/usr/sbin:/usr/bin:/sbin:/bin`, `LC_ALL=C`,
    `HOME=<tree>`. Args: `["-q","update"]`, then `["-q","install","--download-only","-y",<spec>]`.
    Timeout per call: `Options.Timeout` (30 min). A non-zero exit → `prefill_resolve_failed`.
    `trusted=yes` is sound because the mirror never checks apt signatures and the clients verify
    with their own `Signed-By` (comment in code, ADR-142).
- `PrefillRunner` callers: `serve.runPrefill` passes `run.fetched`; pypi, huggingface and files
  entries ignore it.

- [ ] **Step 1: Write the failing tests:**
  - `serve/internal_test.go`:
    - `TestInternalRecordsServedKeys`: a local handler answering `200` with
      `X-OP-Mirror-Key: dists/noble/main/binary-amd64/by-hash/SHA256/<hex>` for path
      `dists/noble/main/binary-amd64/Packages.xz`, a `200` without the header for `pool/a.deb`, a
      `404` for `pool/b.deb`, a relayed `200` from peer `s2` → records
      `[{apt, "", <by-hash key>}, {apt, "", pool/a.deb}, {apt, s2, <path>}]`; a repeat adds nothing;
      a header with `../x` records the path instead.
    - `TestInternalRecordsBounded`: 20 001 distinct keys → 20 000 records.
  - `prefill/apt_test.go` (fake `Run` capturing name, args, env and the files of the tree; a fake
    `fetched`):
    - `TestAptEntryWritesPrivateTree`: target `{codename: noble, arch: amd64}`, sources `ubuntu`
      (suffixes `,-updates`, components `main,universe`) and `ubuntu-security` (`-security`, `main`)
      → sources.list lines exactly
      `deb [trusted=yes arch=amd64] <base>ubuntu/ noble main universe`,
      `deb [trusted=yes arch=amd64] <base>ubuntu/ noble-updates main universe`,
      `deb [trusted=yes arch=amd64] <base>ubuntu-security/ noble-security main`;
      apt.conf contains `APT::Architecture "amd64";` and `Acquire::Languages { "en"; };`; the
      tree is mode 0700; env is exactly the four entries; no argument contains `/r/`.
    - `TestAptUpdateOncePerRun`: two apt entries → calls `update`, `install … libc6`,
      `install … curl` in that order.
    - `TestAptEntryReportsRecords`: records appended between calls end up in the entries'
      artifacts per source and holder; progress called after each call.
    - `TestAptEntryCodes`: spec `-o` → `prefill_spec_invalid`; no `AptGet` →
      `prefill_tool_missing`; `DebianFamily` false → `prefill_host_unsupported`; update exits 100 →
      both entries `prefill_resolve_failed`; install exits 100 → that entry
      `prefill_resolve_failed`, the next still runs.
    - `TestAptRootSandboxUser`: `Euid` 0 → apt.conf has `APT::Sandbox::User "root";`; 1000 → absent.
    - `TestAptTreeRemoved`: after the run the tree directory no longer exists.
  - `serve/service_test.go` `TestToolUsableAptGet`: an existing absolute file and
    `DebianFamily` true → `Tools["apt-get"] == true`; false host → false.
  - `config_test.go` `TestMirrorToolAptGetAbsolute`: `apt-get` (relative) → error naming the setting.
- [ ] **Step 2: Run** `go test ./internal/mirror/prefill/ ./internal/mirror/serve/ ./internal/config/`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces. `/etc/os-release` parsing: `ID=` and `ID_LIKE=`
  (quotes stripped, space-separated tokens). Wire `MirrorToolAptGet` into `serve.Options` and
  `prefill.Options` in `mirror_wiring.go`.
- [ ] **Step 4: Run** `go test -race ./internal/mirror/... ./internal/config/ && go test ./internal/archtest/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): apt prefill with a private apt-get tree against the internal endpoint`.

### Task 7: oci prefill

**Files:**
- Create: `server-agent/internal/mirror/prefill/{oci.go,oci_test.go}`
- Modify: `server-agent/internal/mirror/prefill/prefill.go` (dispatch, codes); archtest (`internal/mirror/prefill` gains `internal/mirror/oci`)

**Interfaces:**
- Consumes: Task 4 (`oci.ParseReference`, `MapName`, `ManifestKey`, `BlobKey`, `ManifestMediaTypes`, `LibraryPrefixField`, `BaseURLField`, `TargetPlatform`, `DockerHubDomain`), Task 6 (`Run` signature), `fetchDoc`/`fetchArtifact` (prefill.go:361, :387), the HF per-file progress pattern (`hf.go`).
- Produces: `const codeNoPlatform = "mirror.prefill_no_platform"` ("the image has no manifest for the target platform").
- Rules:
  - Source: `Domain` `""`, `docker.io`, `index.docker.io` or `registry-1.docker.io` → the run's
    first oci source whose `Config["library_prefix"] == "true"`; else the first oci source whose
    `base_url` host (normalized) equals `Domain`; none → `prefill_no_source`. The request name is
    `MapName(name, true)` for the Docker Hub source, else `name`, so request paths equal store keys.
  - `GET <base><src>/v2/<name>/manifests/<tag|digest>` with `Accept` = `ManifestMediaTypes`.
    An index: keep entries with `platform.os`/`architecture` equal to the target's
    (`oci_platform`, default `linux/amd64`) and, when the target names a variant, the same variant;
    skip entries whose `annotations["vnd.docker.reference.type"] == "attestation-manifest"` or
    `os == "unknown"`; first match wins; none → `prefill_no_platform`. A single manifest is used as
    is. Then `GET` the platform manifest by digest, then the config and every layer blob (body
    discarded), progress after each blob.
  - Reported keys (with each answer's holder): the tag key (when the reference is a tag), the
    index or manifest's digest key (`sha256` of the body received), the platform manifest key, the
    config and layer blob keys.
  - Status mapping as HF: miss-offline `404` → `upstream_failed`; other `404` → `prefill_not_found`;
    `401`/`403` → `prefill_access_denied`; integrity → `integrity_failed`; else `upstream_failed`.
    A manifest body > 4 MiB or unparsable → `upstream_failed`. Every blob is tried; the entry fails
    with the first failure's code. The 512 KiB artifact bound applies as for HF.

- [ ] **Step 1: Write the failing tests** (fake internal endpoint serving an OCI index with an
  amd64, an arm64 `v8` and an attestation entry):
  - `TestOCIEntryFetchesPlatformImage`: `ubuntu:24.04`, target `linux/amd64`, sources `dockerhub`
    (library_prefix true) → requests in order: `dockerhub/v2/library/ubuntu/manifests/24.04`,
    the amd64 manifest by digest, the config blob, 2 layer blobs; artifacts =
    `[v2/library/ubuntu/manifests/24.04, v2/library/ubuntu/manifests/sha256:<index hex>, …/manifests/sha256:<amd64 hex>, …/blobs/<config>, …/blobs/<l1>, …/blobs/<l2>]`;
    progress called 3 times (after each blob).
  - `TestOCIEntryArmVariant`: target `linux/arm64` matches the `v8` entry; `linux/arm64/v8` too;
    `linux/s390x` → `prefill_no_platform`.
  - `TestOCIEntrySkipsAttestation`: an index whose first entry is the attestation → the amd64 entry chosen.
  - `TestOCIEntrySourceByDomain`: `ghcr.io/org/img:1` with sources `dockerhub`, `ghcr` → requests on
    `ghcr`; `quay.io/x:1` → `prefill_no_source`; `nvcr.io/nvidia/cuda:12` with no nvcr source →
    `prefill_no_source`.
  - `TestOCIEntryByDigest`: `ubuntu@sha256:<amd64 hex>` → no tag key reported, the manifest is used directly.
  - `TestOCIEntryCodes`: manifest `404` → `prefill_not_found`; `401` → `prefill_access_denied`; a
    blob `502` with `mirror.integrity_failed` → `integrity_failed` while the other blobs were still
    tried; spec `UPPER:1` → `prefill_spec_invalid`.
- [ ] **Step 2: Run** `go test ./internal/mirror/prefill/`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces; `runEntry` dispatches `apt` and `oci` too.
- [ ] **Step 4: Run** `go test -race ./internal/mirror/... && go test ./internal/archtest/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): oci prefill of platform images through the internal endpoint`.

### Task 8: `mirror-setup --apt`, `--exclusive`, `--apt-ignore-valid-until`

**Files:**
- Create: `server-agent/internal/mirrorsetup/{aptsources.go,apt.go,aptsources_test.go,apt_test.go}`
- Modify: `server-agent/internal/mirrorsetup/setup.go` (flags, state, usage, version), `setup_test.go`, `setup_unix_test.go`

**Interfaces:**
- Consumes: `writeManaged` (setup.go, the journal-before-change pattern), `backupName`, `copyFile` and `replaceEnvironment`'s atomic replace (environment.go:181, :205), `clientcfg.ValidSourceName`.
- Produces:
  ```go
  // flags
  apt []aptSource // --apt NAME=URL[,NAME=URL], ≤ 16, names unique and valid, URL http/https with a host
  exclusive, aptIgnoreValidUntil bool // each needs --apt (usage error otherwise)
  type aptSource struct{ Name string `json:"name"`; URL string `json:"url"` }
  // state
  type aptState struct {
      Requested []aptSource   `json:"requested"` // the --apt list as given (what the client status compares)
      Disabled  []editedFile  `json:"disabled,omitempty"` // originals --exclusive changed
  }
  type editedFile struct{ Path, Backup string } // json path, backup
  state.Apt *aptState `json:"apt,omitempty"`
  const stateVersionV3 = 3 // written when the state records Apt, Docker or OCI (Task 9)
  const aptSourcesPath = "/etc/apt/sources.list.d/op-ai-mirror.sources" // a managed path
  const disabledMarker = "# op-ai-server-agent mirror disabled: "        // one-line prefix
  const stanzaMarker = "# op-ai-server-agent mirror: disabled by mirror-setup --exclusive" // deb822, followed by "Enabled: no"
  func parseSources(name string, content []byte) []aptEntry // file order; unrecognised lines yield nothing
  type aptEntry struct{ File string; Deb822 bool; Index int; URIs, Suites, Components []string; SignedBy, Archs string; HasEnabled bool }
  func sameAptURL(a, b string) bool // host (lower case, default port dropped) and path (trailing "/" trimmed) equal; scheme ignored
  ```
- Rules:
  - Read `/etc/apt/sources.list`, `/etc/apt/sources.list.d/*.list` and `*.sources` (sorted; not
    `op-ai-mirror.sources`; a symlinked file is read but never edited). Recognised: deb822 stanzas
    (fields case-insensitive, continuation lines kept verbatim, `Types` containing `deb`, `Enabled`
    not `no`); one-line `deb [opts] uri suite [components…]` (options `arch=`, `signed-by=` with
    spaces allowed inside `[ ]`). Everything else (comments, `deb-src`, `cdrom:`, `file:`,
    `mirror+…`, malformed lines) is ignored. CRLF files are read; written stanzas use `\n`.
  - For each `--apt` source in order, for each recognised entry with a URI `sameAptURL` to its URL,
    in file order: one stanza (exact field order):
    ```
    Types: deb
    URIs: http://127.0.0.1:<port>/<NAME>/
    Suites: <the entry's suites>
    Components: <the entry's components>
    Signed-By: <verbatim, only when the entry has one>
    Architectures: <only when the entry has one>
    Check-Valid-Until: no          (only with --apt-ignore-valid-until)
    ```
    Identical stanzas are written once. A source matching no entry prints
    `mirror-setup: apt source NAME: no matching entry in the host's apt sources; skipped` and is
    still recorded in `Requested`. No stanza at all → no file. The file is written through
    `writeManaged` (marker line first, then a blank line, then the stanzas separated by blank lines).
  - `--exclusive`: every matched original is disabled: a one-line entry gets `disabledMarker`
    prefixed; a deb822 stanza gets `stanzaMarker` and `Enabled: no` appended as its last two lines;
    a stanza with its own `Enabled:` field is left as is with
    `mirror-setup: <file>: a matched entry has its own Enabled field; not disabled`. Per file:
    journal `editedFile` (with the backup name) in the state, copy the file to the backup, replace
    atomically keeping mode, uid and gid (the `/etc/environment` order).
  - Restore (every run first, and `--remove`): for each `Disabled` file remove exactly the
    `disabledMarker` prefixes and the `stanzaMarker`+`Enabled: no` line pairs, keep every other line
    byte for byte; delete the backup; when no marker is found and the file differs from the
    backup, the backup is kept (the environment rule). The managed `.sources` file restores like
    `pip.conf`.
  - Prints `mirror-setup: apt: run apt-get update` when a stanza was written.
  - State version 3 when `Apt` is set; `readState` accepts 1..3.

- [ ] **Step 1: Write the failing tests:**
  - `aptsources_test.go`:
    - `TestParseDeb822Ubuntu`: the stock Ubuntu 24.04 `ubuntu.sources` (two stanzas: archive with
      `noble noble-updates noble-backports`, security with `noble-security`, both
      `Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg`) → 2 entries with those suites.
    - `TestParseOneLineOptions`: `deb [ arch=amd64 signed-by=/usr/share/keyrings/x.gpg ] http://deb.debian.org/debian bookworm main contrib`
      → URIs `[http://deb.debian.org/debian]`, `Archs == "amd64"`, `SignedBy == "/usr/share/keyrings/x.gpg"`.
    - `TestSameAptURL`: `https://archive.ubuntu.com/ubuntu/` vs `http://archive.ubuntu.com/ubuntu`
      true; vs `http://de.archive.ubuntu.com/ubuntu` false; `HTTP://Archive.Ubuntu.com:80/ubuntu` true.
  - `apt_test.go`:
    - `TestAptStanzaFromDeb822`: `--apt ubuntu=https://archive.ubuntu.com/ubuntu/,ubuntu-security=https://security.ubuntu.com/ubuntu/`
      → `op-ai-mirror.sources` has the marker line and two stanzas exactly as specified with port
      7480, suites copied, `Signed-By` copied; the originals are unchanged.
    - `TestAptInlineSignedByCopied`: a stanza whose `Signed-By:` is an inline key block of 5
      continuation lines (including a ` .` line) → copied byte for byte.
    - `TestAptExclusiveAndRestore`: `--exclusive` → the original deb822 stanzas end with the two
      marker lines, a one-line `sources.list` entry is prefixed; the operator then appends a line
      to `sources.list`; `--remove` → both files equal the originals plus the operator's line,
      backups gone, `op-ai-mirror.sources` gone.
    - `TestAptOwnEnabledFieldNotDisabled`: a stanza with `Enabled: yes` stays unchanged, warning printed.
    - `TestAptIgnoreValidUntil`: stanzas carry `Check-Valid-Until: no`; the originals do not.
    - `TestAptUnmatchedSourceSkipped`: `--apt x=https://example.org/debian/` → message printed,
      exit 0, no file, state `apt.requested == [{x, https://example.org/debian/}]`.
    - `TestAptSourcesUnrecognisedLeftAlone`: a `sources.list` with a CRLF line ending, a comment,
      `deb-src http://archive.ubuntu.com/ubuntu noble main`, `deb cdrom:[Ubuntu]/ noble main`, a
      malformed `deb http://x`, `deb http://de.archive.ubuntu.com/ubuntu noble main`, and a
      `.sources` stanza with `Enabled: no` → with `--apt ubuntu=https://archive.ubuntu.com/ubuntu/ --exclusive`:
      nothing matched, the skip message, every file byte-identical, exit 0; after `--remove`,
      every file still byte-identical.
    - `TestAptFlagsNeedApt`: `--exclusive` alone and `--apt-ignore-valid-until` alone → exit 2;
      `--apt ubuntu` (no `=`) → exit 2; `--apt v1=https://x/` (reserved) → exit 2; duplicate names → exit 2.
    - `TestStateV3WithApt`: the state has `version: 3`; a v2 state is still read and restored.
  - `setup_unix_test.go` `TestAptExclusiveKeepsOwnerAndMode` (root in the container): a
    `0640 root:adm` sources file keeps mode and owner after `--exclusive` and after `--remove`.
- [ ] **Step 2: Run** `go test ./internal/mirrorsetup/` (and the unix tests in the container). Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces; remove `apt`, `exclusive` and `apt-ignore-valid-until`
  from `laterPhaseFlags`; extend `usageText`.
- [ ] **Step 4: Run** the same. Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): mirror-setup points apt at the forwarder and can set the originals aside`.

### Task 9: `mirror-setup --oci`, `--docker`, the client's setup status and the helper feature

**Files:**
- Create: `server-agent/internal/mirrorsetup/{docker.go,docker_test.go}`
- Modify: `server-agent/internal/mirrorsetup/setup.go` (flags, `laterPhaseFlags` removed, `Options.InterfaceAddr`), `setup_test.go`, `setup_unix_test.go`
- Modify: `server-agent/internal/mirror/forward/{client.go,wsl.go}` and `client_test.go`
- Modify: `server-agent/internal/installhelper/commands.go` (`helperFeatures`) and test

**Interfaces:**
- Consumes: Task 5 (`MirrorRouteSource.PortOffset`, `Options.OCIBasePort`, the port rule), Task 8 (`aptSource`, `stateVersionV3`, `state.Apt`), `setupState`/`setupWant`/`setupMatches` (client.go:518-597), the client route `Config` subset of Task 10 (`base_url` for apt, `library_prefix` for oci).
- Produces:
  ```go
  // mirrorsetup
  oci []ociPort  // --oci NAME=PORT[,…]: ports 1024..65535, distinct, != --port, names valid and unique
  docker string  // --docker NAME: needs --oci and NAME among its names
  type ociPort struct{ Name string `json:"name"`; Port int `json:"port"` }
  type dockerState struct {
      Backup string `json:"backup,omitempty"`; Created bool `json:"created,omitempty"`
      AddedMirrors []string `json:"added_mirrors,omitempty"`; AddedInsecure []string `json:"added_insecure,omitempty"`
      CreatedKeys []string `json:"created_keys,omitempty"`
  }
  state.OCI []ociPort `json:"oci,omitempty"`; state.Docker string `json:"docker,omitempty"`; state.DockerFile *dockerState `json:"docker_file,omitempty"`
  Options.InterfaceAddr func(name string) (netip.Addr, bool) // docker0's IPv4
  const daemonJSONPath = "/etc/docker/daemon.json"
  // forward
  setupState gains Apt []setupApt `json:"apt"`, OCI []setupOCI `json:"oci"`, Docker string `json:"docker"`
  setupWant gains Apt []setupApt, OCI []setupOCI, Docker string
  func setupFlags() []string // ["hf","no-pypi","apt","oci","docker"]
  const featureMirrorSetupAptOCI = "mirror_setup_apt_oci"
  // installhelper
  helperFeatures = ["mirror_env","mirror_config","mirror_env_hf","mirror_setup_apt_oci"]
  ```
- Rules (mirror-setup):
  - With `--docker NAME`: `registry-mirrors` gets `http://127.0.0.1:<NAME's port>` prepended (an
    equal entry already there is not added). With `--containers` and `--oci`: `insecure-registries`
    gets `<docker0 IPv4>:<port>` for every `--oci` port, appended, existing entries not duplicated.
    Only the strings actually added are recorded; a key that did not exist is recorded in
    `CreatedKeys`.
  - The file is read as a JSON object of raw values (`map[string]json.RawMessage`), both keys
    must be arrays of strings when present; written with two-space indent and a final newline
    (keys sorted; the backup keeps the operator's formatting). Missing `/etc/docker` → warning
    "Docker not installed (no /etc/docker); daemon.json not changed", nothing recorded. A missing
    file is created `0644 root:root` (`Created`). A symlink, a non-regular file, invalid JSON, a
    non-object or a key of another shape → untouched, warning
    `mirror-setup: /etc/docker/daemon.json is not a plain JSON object file; not changed`.
  - Order: journal `DockerFile` in the state, copy the file to the backup (`daemon.json`, numbered
    like the others), replace atomically keeping mode, uid and gid.
  - Restore: remove exactly `AddedMirrors`/`AddedInsecure` from their arrays, delete a key in
    `CreatedKeys` whose array is then empty, keep every other key's raw value; delete the file when
    `Created` and the object is then empty; delete the backup (kept when neither key holds an added
    string any more and the file differs from it).
  - Prints `mirror-setup: docker: restart the Docker daemon to use the mirror (for example systemctl restart docker)`
    after a change; never restarts Docker. The `--oci` list is recorded with or without `--docker`.
  - `laterPhaseFlags` and `refuseLaterPhaseFlags` are deleted; state version 3 when `Apt`,
    `OCI`, `Docker` or `DockerFile` is set.
- Rules (client setup status):
  - `setupWantLocked`: `Apt` = the route sources of type `apt` in profile order with
    `Config["base_url"]`; `OCI` = the oci sources with a usable port (Task 5) as name+port;
    `Docker` = the oci source with `Config["library_prefix"] == "true"` that has a usable port.
  - `setupMatches` additionally (with a mirror section): for a target whose flags include `apt`,
    the recorded `apt` list equals `Apt` (name and URL, order-sensitive); with `oci`, the recorded
    `oci` list equals `OCI` and `docker` equals `Docker` (only when the flags include `docker`).
    Absent recorded lists read as empty. Versions 1..3 are read.
  - WSL rows: `apt`, `oci`, `docker` only for a helper listing `mirror_setup_apt_oci`
    (`hf`, `no-pypi` keep their `mirror_env_hf` gate); without it `want.Apt`, `want.OCI`,
    `want.Docker` are cleared before the compare.

- [ ] **Step 1: Write the failing tests:**
  - `docker_test.go`:
    - `TestDockerMirrorPrepended`: daemon.json `{"log-driver":"journald","registry-mirrors":["https://m.example"]}`,
      `--oci dockerhub=7481,ghcr=7482 --docker dockerhub` → `registry-mirrors == ["http://127.0.0.1:7481","https://m.example"]`,
      `log-driver` unchanged; the restart message printed; the state records `added_mirrors`.
    - `TestDockerContainersInsecure`: `--containers` with docker0 `172.17.0.1` →
      `insecure-registries == ["172.17.0.1:7481","172.17.0.1:7482"]` and `created_keys` holds it.
    - `TestDockerRestoreKeepsOperatorEdits`: after setup the operator adds `"debug": true` and a
      second mirror; `--remove` → `debug` kept, the operator's mirrors kept, ours gone,
      `insecure-registries` key gone.
    - `TestDockerCreatedFileRemoved`: no daemon.json → created `0644`; `--remove` → gone.
    - `TestDockerBadFileLeftAlone`: invalid JSON, `[]`, `{"registry-mirrors":"x"}` and a symlink
      → byte-identical, warning, exit 0, no `docker_file` in the state.
    - `TestDockerNotInstalled`: no `/etc/docker` → warning, exit 0.
    - `TestOCIFlagValidation`: `--docker x` without `--oci` → 2; `--docker x --oci y=7481` → 2;
      `--oci a=7480` with `--port 7480` → 2; `--oci a=7481,b=7481` → 2; `--oci a=80` → 2.
    - `TestNoLaterPhaseFlagsLeft`: `--apt`, `--oci`, `--docker`, `--exclusive`,
      `--apt-ignore-valid-until` are no longer refused by name (each reaches its own validation).
  - `client_test.go`:
    - `TestSetupOutdatedOnAptChange`: recorded `apt: [{ubuntu, https://archive.ubuntu.com/ubuntu/}]`,
      the document's apt source `base_url` changed to `https://deb.example/ubuntu/` → `outdated`;
      equal → `current`; a native row reports flags `[hf no-pypi apt oci docker]`.
    - `TestSetupOutdatedOnOCIPortOrDocker`: recorded `oci: [{dockerhub,7481}]`, document offset
      moves to 1 → `outdated`; recorded `docker: ""` while the profile has a library_prefix source
      → `outdated`.
    - `TestSetupWSLAptGatedByHelperFeature`: a helper without `mirror_setup_apt_oci` and a changed
      apt set → `current` and flags `[hf no-pypi]` (with `mirror_env_hf`); with it → `outdated`
      and all five flags.
    - `TestSetupReadsV3State`: a v3 state → not `unknown`.
  - `installhelper` `TestVersionListsHelperFeatures` expects the four features.
- [ ] **Step 2: Run** `go test ./internal/mirrorsetup/ ./internal/mirror/forward/ ./internal/installhelper/`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces; update `usageText` with every flag.
- [ ] **Step 4: Run** the same plus the unix tests in the container (`TestDockerKeepsOwnerAndMode`:
  a `0600 root:root` daemon.json keeps both). Expected: PASS.
- [ ] **Step 5: Commit** `feat(agent): mirror-setup points Docker at the forwarder; setup status follows apt and oci`.

## Phase B — Gateway (`gateway/backend`)

### Task 10: Types, port offsets (migration 135), checks, documents

**Files:**
- Modify: `gateway/backend/internal/store/migrate.go` (migration 135), `sqlite_mirror.go`, `mirror_conformance_test.go`; create `migration135_mirror_port_offset_test.go`
- Modify: `gateway/backend/internal/routing/{mirror.go,memory_mirror.go}`
- Modify: `gateway/backend/internal/portal/{service_mirror.go,service_mirror_types.go,service_mirror_prefill_spec.go,service_mirror_document.go,service_storage_document.go}` and tests; create `service_mirror_prefill_spec_apt_oci_test.go`
- Modify: `gateway/backend/internal/gateway/{agent_transfers.go,agent_ingest.go}` and tests

**Interfaces:**
- Consumes: the agent descriptors of Tasks 2 and 4 (`own_port`, `tool: apt-get`), Task 5 (`port_offset`, `port`, `code`, `oci_base_port`, feature `mirror_oci_ports`), Task 9 (the client config subset it reads).
- Produces:
  ```go
  // routing
  type MirrorProfileSource struct{ SourceID string; Primary bool; PortOffset int } // -1: none
  // portal
  type MirrorTypeDTO struct{ /* existing */ ; OwnPort bool `json:"own_port,omitempty"` }
  type MirrorProfileSourceDTO struct{ /* existing */ ; PortOffset *int `json:"port_offset,omitempty"` }
  type MirrorSourceStatus struct{ /* existing */ ; Port int `json:"port,omitempty"`; Code string `json:"code,omitempty"` }
  type MirrorClientCaps struct{ /* existing */ ; OCIBasePort int `json:"oci_base_port,omitempty"` }
  type AgentMirrorRouteSourceDTO struct{ /* existing */ ; PortOffset *int `json:"port_offset,omitempty"` }
  const AgentFeatureMirrorOCIPorts = "mirror_oci_ports"
  const mirrorAptType = "apt"; const mirrorOCIType = "oci"
  func assignMirrorPortOffsets(prev, next []routing.MirrorProfileSource, sources map[string]routing.MirrorSource, types map[string]MirrorTypeDTO) []routing.MirrorProfileSource
  var mirrorProfileRules map[string]func(configs []map[string]string) error // oci: at most one library_prefix "true"
  var mirrorClientConfigKeys map[string][]string // apt: base_url; oci: library_prefix (only when "true")
  func checkAptPrefillSpec(spec string) (string, string)
  func checkOCIPrefillSpec(spec string) (canonical, domain, reason string)
  func mirrorOCIRefCovered(domain string, configs []map[string]string) bool
  ```
- Rules:
  - Migration 135 `mirror_profile_source_port_offset`:
    `addColumnIfMissing(ctx, tx, dl, "mirror_profile_sources", "port_offset integer not null default -1")`;
    the SQL store reads and writes it; the memory store copies it.
  - Offsets: on create and update a source whose type has `OwnPort` keeps its offset from `prev`
    (matched by `SourceID`, any position), a new one takes the lowest offset ≥ 0 not held; every
    other source gets −1. The DTO shows `port_offset` only for ≥ 0. A request's own offsets are
    ignored (gateway-assigned).
  - Profile rule (`ErrMirrorProfileConflict`): two oci sources with `library_prefix` `"true"` →
    "two Docker Hub sources (library_prefix) in one profile".
  - apt spec: trimmed; `^[a-z0-9][a-z0-9+.-]+(=[0-9][A-Za-z0-9.+~:-]{0,127})?$`, ≤ 200 bytes;
    canonical = the trimmed spec. oci spec: the docker reference grammar of `oci.ParseReference`
    (re-implemented; the gateway does not import the agent), canonical = trimmed; subject = the
    domain normalized (`""`, `index.docker.io`, `registry-1.docker.io` → `docker.io`, lower case).
    Coverage: `docker.io` → some oci config with `library_prefix == "true"`; else some oci config
    whose `base_url` host equals the domain; else `400 mirror.config_invalid` "prefill entry N: no
    oci source of the profile covers the registry". A change of an oci source's config rechecks the
    profiles holding it (the Phase 2 F15 path).
  - Client section: a route source of an `OwnPort` type carries `PortOffset` only for an agent
    declaring `mirror_oci_ports`; every route source carries `Config` with only the keys of
    `mirrorClientConfigKeys[type]` (none → no `config`). Prefill run route sources keep the full
    config (Phase 2).
  - `agent_ingest.go`: a flip of `mirror_oci_ports` pushes the transfer document (with the other
    mirror flips).
  - `validMirrorClientCaps`: `OCIBasePort` outside `0..65535` → 0; a source row's `Port` outside
    `0..65535` → 0; `Code` ≤ `maxMirrorTokenLen` and `[a-z0-9_.]` else dropped to "".

- [ ] **Step 1: Write the failing tests:**
  - store (all three drivers via `forEachRoutingStore`, postgres DSN set):
    `TestMirrorProfileSourcePortOffsetRoundTrip`: offsets `0`, `-1`, `3` survive create, update
    and reload; `TestMigration135AddsPortOffset`: an existing row reads `-1` after the migration.
  - `TestAssignPortOffsets`: oci `a`, `b`, pypi `p` → `a=0`, `b=1`, `p=-1`; reorder to `b,a` →
    offsets kept; remove `a`, add `c` → `c=0`; add `d` → `d=2`.
  - `TestProfileTwoDockerHubSourcesRefused` → `ErrMirrorProfileConflict`.
  - `TestAptPrefillSpec` table: `libc6`, `nvidia-driver-550=550.127.05-0ubuntu1` ok; `-o`, `a`,
    `x y`, `foo=bar` refused.
  - `TestOCIPrefillSpecAndCoverage`: `ubuntu:24.04` covered by a library_prefix source and refused
    without one; `ghcr.io/org/img:1` covered by `https://ghcr.io`; `quay.io/x` refused with the
    entry index; `x:t@sha256:<hex>` refused.
  - `TestTargetFieldsAptOCI`: a profile with pypi, apt and oci sources validates
    `{platform: linux-x86_64, python_version: 3.12, codename: noble, arch: amd64, oci_platform: linux/arm64}`
    and fills `oci_platform` `linux/amd64` when absent.
  - `TestClientSectionPortOffsetsAndConfig`: agent with `mirror_oci_ports` → the oci route has
    `port_offset` and `config {"library_prefix":"true"}` (Docker Hub source only), the apt route
    `config {"base_url": …}`, the pypi route no config; an agent without the feature → no
    `port_offset`.
  - `gateway`: `TestOCIPortsFeatureFlipPushesDocument`; `TestMirrorClientCapsOCIBounds`
    (`oci_base_port: 70000` → 0, `code: "x y"` → "").
- [ ] **Step 2: Run** `cd gateway/backend && go test ./internal/store/ ./internal/routing/ ./internal/portal/ ./internal/gateway/ -run 'Mirror|Prefill|Offset|Target|OCI|Migration135'`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces (regenerate the routing-store tracing wrapper if the
  store interface changed; `scripts/add-license-headers.sh`).
- [ ] **Step 4: Run** `go test ./...` in `gateway/backend` with the postgres DSN set. Expected: PASS.
- [ ] **Step 5: Commit** `feat(gateway): apt and oci mirror types, persisted oci port offsets and prefill checks`.

### Task 11: Setup command with `--apt`, `--oci`, `--docker`; OCI routes for the portal

**Files:**
- Modify: `gateway/backend/internal/portal/{service_mirror_keys.go,service_mirror_types.go,service_mirror_storage.go}` and `service_mirror_test.go`

**Interfaces:**
- Consumes: Task 10 (`PortOffset`, `OCIBasePort`, `mirrorClientConfigKeys`, `AgentFeatureMirrorOCIPorts`), `mirrorSetupCommands` (service_mirror_keys.go:121), `shellQuote` (:215).
- Produces:
  ```go
  const (mirrorSetupFlagApt = "apt"; mirrorSetupFlagOCI = "oci"; mirrorSetupFlagDocker = "docker")
  type MirrorSetupCommandDTO struct{ /* existing */ ; AptToggles bool `json:"apt_toggles"` }
  type MirrorOCIRouteDTO struct{ Source string; Port int; Registry string; DockerHub bool } // json source, port, registry, docker_hub
  type ServerMirrorDTO struct{ /* existing */ ; OCIRoutes []MirrorOCIRouteDTO `json:"oci_routes"` }
  func mirrorSetupSources(prof routing.MirrorProfile, sources map[string]routing.MirrorSource) (apt []mirrorSetupApt, oci []mirrorSetupOCI, docker string)
  ```
- Rules:
  - Parts, in this order: `mirror-setup --port N`; the system-tools part as today (only when the
    profile has pypi, or hf with the `hf` flag); `--apt NAME=URL,…` (profile order, URL = the
    source's `base_url`; the whole value through `shellQuote`) when the profile has apt sources
    and the row's flags have `apt`; `--oci NAME=PORT,…` (port = `OCIBasePort + offset`, profile
    order) when the profile has oci sources with offsets, the agent reports `OCIBasePort` in
    `1024..65535` and declares `mirror_oci_ports`, and the flags have `oci`; `--docker NAME` when
    the profile's library_prefix source is in `--oci` and the flags have `docker`; `--containers`.
    A command is emitted when at least one of the system-tools, apt or oci parts is present.
    `AptToggles` is true exactly when the command has `--apt`.
  - `OCIRoutes`: for each oci source with an offset (profile order): its name, the port (0 when the
    agent reports no base port), `Registry` = the `base_url` host, `DockerHub` = library_prefix.
    Empty list without oci sources. Shown to whoever may view the server (no other server's data).

- [ ] **Step 1: Write the failing tests:**
  - `TestSetupCommandsAptOCI`: profile pypi (primary), hf, `ubuntu` and `ubuntu-security` (presets),
    `dockerhub` (offset 0), `ghcr` (offset 1); agent port 7480, base 7481, all five flags →
    `sudo /opt/a mirror-setup --port 7480 --system-tools --pypi pypi --hf hf --apt ubuntu=https://archive.ubuntu.com/ubuntu/,ubuntu-security=https://security.ubuntu.com/ubuntu/ --oci dockerhub=7481,ghcr=7482 --docker dockerhub`
    with `apt_toggles: true`.
  - `TestSetupCommandsAptOnly`: profile with only `debian` → `sudo /opt/a mirror-setup --port 7480 --apt debian=https://deb.debian.org/debian/`
    (no `--system-tools`); the same row without the `apt` flag → no command.
  - `TestSetupCommandsOCIWithoutBasePort`: agent without `oci_base_port` → no `--oci`, no `--docker`.
  - `TestSetupCommandQuotesURL`: a base URL with `~` → the `--apt` value is single-quoted.
  - `TestServerMirrorOCIRoutes`: the DTO lists `{dockerhub, 7481, registry-1.docker.io, true}`,
    `{ghcr, 7482, ghcr.io, false}`.
- [ ] **Step 2: Run** `go test ./internal/portal/ -run 'SetupCommand|OCIRoutes'`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces; split argument building per part to stay under the complexity cap.
- [ ] **Step 4: Run** `go test ./internal/portal/ ./internal/gateway/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(gateway): mirror-setup commands for apt, oci and Docker`.

## Phase C — Portal (`gateway/frontend`)

### Task 12: apt and oci prefill editors

**Files:**
- Modify: `gateway/frontend/src/components/mirror/PrefillSpecFields.tsx` and test, `components/MirrorProfilesSection.tsx` and test, `src/api/mirror.ts`, `src/i18n.ts`

**Interfaces:**
- Consumes: Task 10 (`own_port`, `port_offset`, target fields from descriptors).
- Produces:
  ```ts
  // api/mirror.ts
  MirrorType.own_port?: boolean; MirrorProfileSource.port_offset?: number
  // PrefillSpecFields.tsx
  export function validAptSpec(spec: string): boolean   // the gateway's apt regex
  export function validOciSpec(spec: string): boolean   // the reference grammar (domain, name, tag or sha256 digest)
  // Props gains: target?: Readonly<Record<string, string>>
  ```
- `apt` rows: one text field (`mirrorPrefillAptPackage`, helper `mirrorPrefillAptPackageHelp`,
  error `mirrorPrefillAptPackageInvalid` when non-blank and invalid). `oci` rows: one text field
  (`mirrorPrefillOciImage`, helper `mirrorPrefillOciImageHelp`, error `mirrorPrefillOciImageInvalid`)
  and the line `mirrorPrefillOciPlatform(target.oci_platform || 'linux/amd64')`. The profile editor
  shows `mirrorProfilePortOffset(n)` ("port +n") next to a source with `port_offset`.
- New i18n keys (de and en): `mirrorPrefillAptPackage`, `mirrorPrefillAptPackageHelp`,
  `mirrorPrefillAptPackageInvalid`, `mirrorPrefillOciImage`, `mirrorPrefillOciImageHelp`,
  `mirrorPrefillOciImageInvalid`, `mirrorPrefillOciPlatform` (function), `mirrorProfilePortOffset`
  (function).

- [ ] **Step 1: Write the failing tests:**
  - `PrefillSpecFields.test.tsx`: `validAptSpec('libc6') === true`, `validAptSpec('-o') === false`;
    `validOciSpec('nvcr.io/nvidia/cuda:12.4.1-base-ubuntu22.04') === true`, `validOciSpec('Ubuntu') === false`;
    an oci row with `target {oci_platform: 'linux/arm64'}` shows "linux/arm64"; typing `foo=bar` in
    an apt row shows the invalid text and still calls `onChange('foo=bar')`.
  - `MirrorProfilesSection.test.tsx`: a profile whose oci source has `port_offset: 1` shows "+1";
    saving an apt row sends `{type: 'apt', spec: 'curl'}`.
- [ ] **Step 2: Run** `cd gateway/frontend && npx vitest run PrefillSpecFields MirrorProfilesSection`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces.
- [ ] **Step 4: Run** `npm run format:check && npm run lint && npm test && npm run build`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(portal): apt and oci prefill entries`.

### Task 13: Setup command toggles, OCI ports and rewritten references

**Files:**
- Create: `gateway/frontend/src/components/mirror/{MirrorSetupCommands.tsx,MirrorSetupCommands.test.tsx,MirrorOciRoutes.tsx,MirrorOciRoutes.test.tsx}`
- Modify: `gateway/frontend/src/components/ServerMirrorSection.tsx` and test, `src/api/mirror.ts`, `src/i18n.ts`

**Interfaces:**
- Consumes: Task 11 (`apt_toggles`, `oci_routes`), Task 10 (`port`, `code` on source rows).
- Produces:
  ```ts
  MirrorSetupCommand.apt_toggles?: boolean; MirrorSourceStatus.port?: number; MirrorSourceStatus.code?: string
  export interface MirrorOCIRoute { source: string; port: number; registry: string; docker_hub: boolean }
  ServerMirror.oci_routes?: MirrorOCIRoute[]
  export function withAptToggles(command: string, exclusive: boolean, ignoreValidUntil: boolean): string // appends " --exclusive" then " --apt-ignore-valid-until"
  export function rewrittenReference(route: MirrorOCIRoute, image: string): string // "127.0.0.1:<port>/<image without the registry host>"
  ```
- `MirrorSetupCommands` (props `{ t, commands }`): each command in a copyable code block; for a
  command with `apt_toggles`, two checkboxes (`mirrorSetupExclusive` with
  `mirrorSetupExclusiveHelp`; `mirrorSetupIgnoreValidUntil` with the warning
  `mirrorSetupIgnoreValidUntilWarning` always visible next to it, as an `Alert severity="warning"`
  when checked); the shown and copied command is `withAptToggles(...)`. Toggles are not persisted.
  When a command has `--docker`, the note `mirrorSetupDockerRestart`.
- Forwarder table: a `mirrorServerPort` column (port or `-`); a row with `code` shows
  `mirrorPortUnavailable` for `mirror.port_unavailable` (else the code).
- `MirrorOciRoutes` (props `{ t, routes }`): per non-Docker-Hub route
  `mirrorOciRouteRewrite(registry, port)` ("Pull <registry>/<image> as 127.0.0.1:<port>/<image>"),
  for the Docker Hub route `mirrorOciRouteDockerHub(port)`; hidden when `routes` is empty; a port 0
  shows `mirrorOciRouteNoPort`.
- New i18n keys (de and en): `mirrorSetupExclusive`, `mirrorSetupExclusiveHelp`,
  `mirrorSetupIgnoreValidUntil`, `mirrorSetupIgnoreValidUntilWarning`, `mirrorSetupDockerRestart`,
  `mirrorServerPort`, `mirrorPortUnavailable`, `mirrorOciRoutesTitle`, `mirrorOciRouteRewrite`
  (function), `mirrorOciRouteDockerHub` (function), `mirrorOciRouteNoPort`. The warning text (en):
  "Signed package lists keep being accepted after their validity period while the mirror is
  offline. This weakens apt's protection against stale lists." (de): "Signierte Paketlisten werden
  auch nach Ablauf ihrer Gültigkeit akzeptiert, solange der Mirror offline ist. Das schwächt den
  Schutz von apt vor veralteten Listen."

- [ ] **Step 1: Write the failing tests:**
  - `MirrorSetupCommands.test.tsx`: `withAptToggles('sudo x mirror-setup --apt a=u', true, true)`
    === `'sudo x mirror-setup --apt a=u --exclusive --apt-ignore-valid-until'`; a command without
    `apt_toggles` shows no checkbox; checking "ignore Valid-Until" shows the warning alert; the copy
    button copies the toggled command; a `--docker` command shows the restart note.
  - `MirrorOciRoutes.test.tsx`: `rewrittenReference({source:'ghcr',port:7482,registry:'ghcr.io',docker_hub:false}, 'ghcr.io/org/img:1')`
    === `'127.0.0.1:7482/org/img:1'`; the Docker Hub route shows its port with the Docker Hub text;
    an empty list renders nothing.
  - `ServerMirrorSection.test.tsx`: a source row `{name:'ghcr', state:'down', port:7482, code:'mirror.port_unavailable'}`
    shows 7482 and the port-unavailable text.
- [ ] **Step 2: Run** `npx vitest run MirrorSetupCommands MirrorOciRoutes ServerMirrorSection`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Interfaces; `ServerMirrorSection` delegates the commands block to
  `MirrorSetupCommands` (its current markup moves there).
- [ ] **Step 4: Run** `npm run format:check && npm run lint && npm test && npm run build`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(portal): mirror-setup toggles, oci ports and rewritten image references`.

## Phase D — Documentation

### Task 14: Architecture docs and ADR-142

**Files:**
- Modify: `docs/architecture/cross-cutting/storage-mirror.md`, `docs/architecture/09-architecture-decisions.md`, `docs/architecture/reference/data-model.md`, `docs/architecture/reference/api-surface.md`, `docs/architecture/reference/openapi.yaml`, `docs/architecture/cross-cutting/configuration.md`, `docs/architecture/reference/config-env.md`, `docs/architecture/cross-cutting/agent-runtime-manager.md`, `docs/architecture/cross-cutting/storage-servers.md`, `docs/architecture/cross-cutting/licensing.md` (only if it lists agent dependencies by name), `server-agent/README.md`

**Interfaces:** Consumes everything above; produces no code.

- [ ] **Step 1: storage-mirror.md**: intro and §1 (five types, migration 135, the forwarder's OCI
  ports); §3.2 descriptor table rows for `apt` (tool `apt-get`, base `base_url`, presets) and `oci`
  (`own_port`), the `own_port` flag; new **§3.9 "The apt adapter"** (routes table, release TTL and
  pair refresh, index files under their by-hash key with `X-OP-Mirror-Key`, the pool index bound
  and its lazy parsing, the not-listed and cannot-judge answers, the no-signature-check rule) and
  **§3.10 "The oci adapter"** (routes, `Accept` negotiation, the token flow and realm rule, the
  credential as Basic to the realm only, presets with the observed redirect hosts, OCI errors);
  the integrity table rows (`apt` index file: the stored release's SHA-256; `.deb`: the held
  `Packages` SHA-256; oci manifest by digest and blob: the digest; tag manifest: its digest
  stored with it); §5 the OCI ports, `mirror.port_unavailable`; §6 apt and oci write no client
  file and set no environment (see ADR-142); §8 the new flags, the stanza format, `--exclusive`
  markers and restore, `daemon.json` edits and restore, state version 3, the flags a binary
  reports and the outdated rule for apt/oci/docker; §9 apt and oci entries, tools, codes
  (`mirror.prefill_host_unsupported`, `mirror.prefill_no_platform`), the internal endpoint's
  records; §11 `port_offset`, the client `config` subset, `mirror_oci_ports`; §12 the portal
  additions; §13 trust (`trusted=yes` in the prefill tree, `--apt-ignore-valid-until` is the
  operator's trade-off); §14 limits: deb-src and source packages not served; `tags/list`,
  `_catalog`, referrers and pushes not served; containerd `hosts.toml` and podman
  `registries.conf` not written; only Docker Hub through `registry-mirrors` (others by rewritten
  reference); a pool file listed only in a superseded `Packages` is `404`; a `Basic` registry
  challenge is unsupported; `ports.ubuntu.com` is no preset (an admin adds it); §15 the new codes.
- [ ] **Step 2: ADR-142** "apt and OCI join the storage mirror: apt index files are verified
  against the stored release and kept under their by-hash key, pool files against a bounded index
  of the held Packages files; each OCI source gets its own forwarder port from a gateway-assigned
  offset, and the mirror fetches registry pull tokens itself" — context, decision (R3-2, R3-4,
  R3-5, R3-6, R3-7, R3-8 with their refinements; the per-type registries extended under ADR-141's
  deviation; the client config subset; no apt/oci environment), alternatives (index files keyed by
  path; a rebuilt global pool map; passing CDN redirects or tokens to clients; one port with a path
  prefix; replacing `registry-mirrors`), consequences (memory bound, xz dependency, rate limits
  and `credential_env`, state version 3).
- [ ] **Step 3: reference docs**: data-model (migration 135 row; section 4 heading count → 135 and
  every anchor `#4-migration-history-134-migrations` in `docs/` renamed —
  `grep -rn '134-migrations' docs/` must return nothing; `mirror_profile_sources.port_offset`);
  api-surface and openapi (`own_port`, `port_offset`, `port`/`code`, `oci_base_port`,
  `apt_toggles`, `oci_routes`, the apt/oci prefill spec forms); config-env and configuration
  (`mirror_tool_apt_get`, `mirror_client_oci_base_port` with env names and ranges);
  agent-runtime-manager (features table: `mirror_oci_ports` since 0.32.0; the `0.31.0 → 0.32.0`
  bump paragraph); storage-servers helper table (`mirror_setup_apt_oci`); README `mirror-setup`
  section (all flags, examples, the restart note).
- [ ] **Step 4: Run** `scripts/check-docs.sh`. Expected: PASS (the branch-local plan and spec naming
  the spec path are the only tolerated failures, as in Phases 1 and 2).
- [ ] **Step 5: Commit** `docs: storage mirror phase 3 (apt, oci, mirror-setup) and ADR-142`.

---

## Self-review notes

| Spec | Tasks |
|---|---|
| §5.1 types `apt`, `oci`, adapter parts, presets, no hard-coded lists | T2, T4 (adapters, presets), T10 (`own_port`, per-type registries), T12 |
| §5.2 profile target: distro codename and arch, OCI platform | T2/T4 (target fields), T10 (`TestTargetFieldsAptOCI`) |
| §5.3 fetch destinations and redirect hosts (Docker Hub blob CDN), signed metadata untouched, integrity (apt `.deb` vs Packages, OCI blobs vs digest), TTLs, credentials, offline answers | T1, T2, T3, T4 |
| §5.4 gateway data (port offsets), documents, portal | T10, T11, T12, T13 |
| §5.5 one port per OCI source from `mirror_client_oci_base_port`, container access, plain-HTTP loopback | T5 |
| §5.6 `--apt`, `--exclusive`, `--apt-ignore-valid-until` (portal warning), `--oci`, `--docker`, `--containers` insecure-registries, never restarts Docker, exact `--remove`, rerun only on apt/OCI changes | T8, T9, T11, T13 |
| §5.7 apt prefill on a Debian-family server with `apt-get` and its own `Dir::`, oci fetched by the agent, fan-out to every serving server | T6, T7 (fills through T2/T4 routes) |
| §5.9 trust: signed metadata unchanged, `--apt-ignore-valid-until` operator's choice | T2, T4, T13, T14 |
| §7 items 2, 3, 6, 7, 12 | T1–T5, T6, T9 |
| §8 item 3 | the whole plan |

Not in this phase: §5.8 sync; conda, npm, maven.

Deliberate decisions to confirm (spec text vs this plan):
- §5.5 names `OP_MIRROR_<TYPE>_URL` per type. apt and oci get none: neither has a primary source
  (a profile holds several apt sources, and each oci source has its own port), so one URL per type
  would be arbitrary; programs reach them through the system setup and the portal's references.
  Recorded in ADR-142 and §6/§14.
- §5.6's example `--apt ubuntu,ubuntu-security` and a bare `--docker` are superseded by R3-7's
  `--apt NAME=URL` (the command never contacts the gateway) and `--docker NAME`.
- §5.3 "a token is sent only to the source's base host" is refined for oci by R3-5: the
  credential goes as Basic to the realm (base host or `auth_host`) only.

## Carried to later phases

- Phase 4 (`conda`, `npm`, `maven`): the internal endpoint's `FetchRecord`s and `X-OP-Mirror-Key`
  serve every tool-driven prefill (`npm`, `mvn`, `micromamba` fetch through the endpoint like
  `apt-get`); `own_port` stays false for them; extend `mirrorClientConfigKeys` only if a setup
  status needs a config value; the `toolUsable` switch gains their tool keys; the `Source.UpstreamHeaders`
  hook is available for registries that need per-call headers.
- Phase 5 (sync): apt by-hash index files and pool files, oci digest manifests and blobs are
  immutable artifacts and sync as such; release files and tag manifests are metadata and are not
  synced (each server refreshes its own); a synced `Packages` by-hash file feeds that server's pool
  index through the same lazy parse.
