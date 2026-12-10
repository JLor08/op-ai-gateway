# Storage mirror: offline installs for AI servers

Status: design, awaiting approval. Branch `feat/storage-mirror`.

Follows the install-packages feature (PR #469, ADR-139), whose install scripts carry a reserved,
empty mirror hook (`OP_MIRROR_PIP_INDEX_URL`, `OP_MIRROR_CA_FILE`). References:
- **SS §n**: `docs/architecture/cross-cutting/storage-servers.md`
- **ARM §n**: `agent-runtime-manager.md`
- **NM §n**: `networking-mesh.md`

## 1. Intent

AI servers should be installable and runnable **without internet access of their own**. Today the
following all need the internet:
- an install script;
- a `pip install`, an `apt-get` or a `docker pull`;
- an engine that fetches a tokenizer at start.

The user's setup: **storage servers have internet, AI servers do not.** A storage server becomes a
**mirror**:
- When an AI server asks for something the mirror does not have yet, the mirror fetches it from the
  upstream source, delivers it and keeps a copy.
- Its internet use is switchable. When it is off, the mirror serves only what it holds. Anything
  missing is not available, and the install fails clearly instead of hanging.

The mirror covers every package source an AI server realistically needs, not only pip:
- Python indexes;
- Hugging Face;
- plain files, for example GitHub releases;
- apt;
- OCI/Docker registries;
- conda;
- npm;
- Maven.

New source types must be addable later without reworking the rest.

Success means this sequence works:
1. An operator sets up a fresh Linux AI server (or WSL distro) once, with a printed `sudo` command.
2. They assign it a mirror profile in the portal.
3. They switch the storage server's internet off.
4. They then install vLLM through an install package, pull a Docker image, `apt-get install` a
   package and start the engine, also inside a container.

Everything comes from the mirror's cache, prefilled beforehand from a list.

## 2. Goals, non-goals, anti-goals

**Goals**

- G1. A storage server can serve as a pull-through mirror for a set of **sources**. A source is one
  upstream of one source type, for example "PyPI", "PyTorch cu128 wheels", "Ubuntu archive" or
  "Docker Hub".
- G2. **Mirror profiles** group sources in a fixed order, for example "CUDA 12.8 / Ubuntu 24.04".
  An AI server is assigned one profile and sees exactly its sources. Prefill lists belong to a
  profile.
- G3. Internet use per storage server is switchable in the portal, under a local hard switch on the
  storage server. Off means cache-only.
- G4. Retention is configurable per storage server:
  - the default is never to delete automatically;
  - the option is a size limit with least-recently-used eviction;
  - admins can delete entries and whole sources by hand.
- G5. Several storage servers can share the work, each serving a chosen set of sources. They can
  also be redundant, with several serving the same source. An AI server fails over between them.
- G6. Each AI server has a local mirror access point run by its agent. It listens on loopback, and
  optionally on the Docker bridge for containers. Every program points there, and the agent
  forwards to the storage servers.
- G7. The agent configures user-level tools for its own account: pip, uv, conda, npm, Maven and
  Hugging Face, plus the install-script and runtime environment. A **one-time manual `sudo`
  command**, printed by the portal, does the system-level setup: apt sources, the Docker daemon, and
  system-wide tool config for operator accounts.
- G8. Prefill lists per profile: entries fetched **with all dependencies** for the profile's
  target, by real resolver tools.
- G9. Optional cache sync between storage servers that serve the same source.
- G10. Linux AI servers and WSL distros on Windows AI servers first.

**Non-goals (this project)**

- Native Windows and macOS AI servers as mirror clients. They come later.
- Re-signing signed metadata (apt `InRelease`, OCI manifests). Unsigned metadata is rewritten so
  its links point at the mirror (§5.2). The mirror never becomes a signer.
- Private upstream registries with per-user credentials. Each source may have one optional token,
  held on the storage server (§5.2).
- Publishing your own packages to the mirror. It is a cache of upstreams, not a hosted repository.
  Your own packages stay storage-server packages (SS §7).
- containerd `hosts.toml` mirror config; Docker Engine only for now.
- A mirror for the gateway host itself.

**Anti-goals (failure even if it "works")**

- The storage server turns into an open egress proxy, fetching anything an AI server names.
  Upstream fetches go only to configured sources (§5.2).
- The gateway can make the storage server use the internet although the local switch is off.
- The gateway can make an AI server's agent run the forwarder or write configuration although its
  local opt-in is off.
- The agent gains root rights, or a root helper gains write rights. The user decided this: system
  setup is a manual one-time `sudo` command, and the privileged helper (ADR-117) stays read-only.
- A partial or corrupted download is served as if complete, or a hash the upstream published is
  ignored.
- Anyone on the mesh can read the mirror. Reads need a per-AI-server key.
- An AI server is configured with sources that change what its resolver picks (several CUDA
  variants at once).
- A design where adding a source type means touching every layer's hard-coded list.

## 3. Constraints (from the existing system)

- **Storage role and directories.** The mirror is part of the `storage` role (SS §1, §4). Its data
  lives in its own agent directory, never inside the install or storage directories.
- **Listener transport rule (SS §9).**
  - The storage listener serves TLS from the gateway-issued leaf on every connection once a leaf is
    loaded.
  - Without a leaf it speaks plaintext only between NetBird or loopback addresses.
  - It binds one resolved host (SS §4) and reads no proxy from the environment.
  - Remote mirror reads go through this listener.
- **NetBird.** Policies are managed per family (NM §13). AI servers reaching storage listeners
  need a new family.
- **Feature negotiation (ARM §7).** The gateway sends nothing to an agent that has not declared the
  feature. That needs an agent version bump, shared enum additions and a new ADR number. ADR-139 is
  the latest today; check again before finalizing.
- **Local opt-ins.** The gateway can never widen them (ADR-024, ADR-137).
- **No root.**
  - The agent does not run as root; it runs as a dedicated service user (deployment view).
  - The privileged helper only reads RAPL and SMBIOS.
  - WSL work runs as `runtime_wsl_user`, never root (ARM §3.8).
- **WSL.** WSL specs already require mirrored networking mode (ARM §3.8). Telemetry, rescans and the
  inventory never boot a WSL VM.
- **Licensing.** Anaconda's repository terms restrict use and mirroring by larger organisations
  (see `docs/architecture/cross-cutting/licensing.md`).
- **Migrations.** Postgres and memory-store parity; English repo text.

## 4. Approaches considered

- **1. Mirror built into the storage agent, prefill through real resolver tools.** Chosen by the
  user.
  - The Go agent serves and fetches itself, with one adapter per source type.
  - It reuses the listener, TLS, NetBird, rights, portal and disk accounting.
  - The internet switch acts at the one place the agent fetches upstream.
  - Dependency resolution for prefill is left to the original tools (`uv`, `apt-get`, `npm`, `mvn`,
    `micromamba`). They run without root and fetch through the mirror, so everything lands in the
    cache.
  - OCI images, Hugging Face and plain files are fetched by the agent directly.
  - Costs: eight protocol adapters, and the operator installs the prefill tools.
- **2. An off-the-shelf repository manager (Nexus, Pulp) run by the agent.** Rejected:
  - Nexus Community Edition has been capped since 3.77. Since 3.87 the cap is 40,000 components and
    100,000 requests a day, after which it stops taking new components. apt, OCI and several
    profiles reach that.
  - Pulp is heavy and lacks conda and Hugging Face.
  - Either one adds a second large service with its own auth, TLS and storage.
  - Neither resolves dependencies for a prefill.
- **3. One special proxy per source type** (apt-cacher-ng, a `registry` pull-through, devpi,
  verdaccio, reposilite). Rejected: six to eight daemons, and no common switch, quota or view.

## 5. Design

### 5.1 Sources and source types

A **source type** is an adapter compiled into the agent: `pypi`, `huggingface`, `files`, `apt`,
`oci`, `conda`, `npm` or `maven`. Each adapter supplies the same parts:

1. **Serve:** the client-facing protocol under `/<source-name>/…`. OCI is the exception (§5.4).
2. **Fetch:** upstream requests, plus the integrity and rewrite rules per artifact kind (§5.2).
3. **Prefill:** resolve list entries for a profile's target and fetch them (§5.6).
4. **Client config:** the user-level files and environment it produces (§5.4).
5. **System setup template:** optional (§5.5).

An agent reports the source types it implements in its capabilities, each with an adapter version.

The gateway and portal treat source types generically. To them a type is:
- a name;
- a reported capability;
- a schema-validated upstream configuration;
- a target-profile schema.

No layer keeps a hard-coded list, so a new type is a new adapter plus an agent release.

A **source** is a gateway object with:
- an id;
- a unique short **name** used in URLs (`pypi`, `pytorch-cu128`, `ubuntu`, `ubuntu-security`,
  `dockerhub`, `ghcr`, `hf`, …);
- its type;
- its upstream configuration: the base URL and type-specific settings, such as the apt suites and
  components, or the conda channel name;
- the **redirect hosts** the fetch may follow (§5.2);
- an optional credential reference (§5.2);
- the sync flag (§5.7).

The portal ships defaults an admin adds with one click:

| Type | Defaults |
|---|---|
| pypi | pypi.org; download.pytorch.org cu126, cu128, cpu (each a separate source) |
| huggingface | huggingface.co |
| files | github.com releases |
| apt | archive.ubuntu.com, security.ubuntu.com, deb.debian.org, security.debian.org |
| oci | Docker Hub, ghcr.io, nvcr.io |
| conda | conda-forge |
| npm | registry.npmjs.org |
| maven | Maven Central |

Anaconda's default channels are not a one-click default because of their terms. An admin may add
them as a custom conda source.

### 5.2 Mirror profiles

A **profile** is a gateway object with:
- a name;
- an ordered list of sources, at most one default index per pypi resolution role (below);
- a **target**: platform and architecture, Python version, and the distro codename for apt;
- a prefill list (§5.6).

Each AI server with the mirror enabled is assigned **one** profile. It sees exactly that profile's
sources:
- its client config lists them in the profile's order;
- its forwarder routes only them;
- its read key opens only them.

For pypi, the profile names the **default index** (usually `pypi`) and its **extra indexes** (for
example `pytorch-cu128`). Client config is generated so pip and uv resolve the same way:
- pip gets `index-url` plus `extra-index-url`;
- uv gets `UV_DEFAULT_INDEX` plus `UV_INDEX` with `index-strategy = unsafe-best-match`, which is
  pip's behaviour.

A profile never holds two pypi sources that serve the same packages in different builds, such as
two CUDA variants. The portal refuses that.

### 5.3 The storage-server side

**Agent-local settings.** These are file or environment only, as with every storage setting:
- `mirror_dir`: the mirror's data directory, required for the mirror role. It holds the blob store
  and the agent's index, outside the install and storage dirs.
- `mirror_allow_internet`: bool, default `false`. This is the hard switch: when it is off, the agent
  never fetches upstream, whatever the gateway says.
- `mirror_max_bytes`: an optional local cap.
- Prefill tool paths: `mirror_tool_uv`, `mirror_tool_apt_get`, `mirror_tool_npm`, `mirror_tool_mvn`,
  `mirror_tool_micromamba`. Each is absolute and operator-installed.

**Portal settings, per storage server:**
- which sources it serves, each with a priority for ordering on AI servers;
- internet on or off (effective = portal AND local);
- retention: `keep` (the default) or `lru` with a size limit;
- per-source credential env-var names.

**Serving remote reads.**
- The routes are `GET`/`HEAD /v1/mirror/<source-name>/…` on the storage listener, under the
  transport rule of SS §9.
- Every request carries an AI server's **mirror read key** as a bearer token.
- The agent compares the key's SHA-256 against the key hashes in its document, in constant time, as
  for uploads.
- A key opens only the sources of that AI server's profile.
- The key identifies the AI server for the access log and the portal's usage view.

**Internal loopback endpoint.** The listener speaks TLS for its leaf's identity and binds one host,
so prefill tools cannot use it. For them the agent runs a second, **internal** endpoint:
- plain HTTP on `127.0.0.1`, on an ephemeral port;
- guarded by a per-run token;
- used only by its own prefill runs;
- it routes into the same serve, fetch and store code.

**Fetching.** On a miss, with effective internet on, the adapter fetches from the source's upstream.
- *Destinations:* only the source's base URL. Redirects are followed only to the source's listed
  redirect hosts, and only over https. Examples: `files.pythonhosted.org`, Hugging Face's CDN hosts,
  Docker Hub's blob CDN, `objects.githubusercontent.com`. Anything else is refused and logged. No
  environment proxy is read.
- *Rewriting unsigned metadata.* Links in unsigned metadata are rewritten to the mirror's own URLs
  before the metadata is served, so clients never leave the mirror:
  - PyPI simple pages, with absolute `files.pythonhosted.org` links and root-relative PyTorch
    links;
  - npm packument tarball URLs;
  - Hugging Face `resolve` redirects and pagination `Link` headers;
  - conda `repodata.json` where it carries URLs.

  The mirror then fetches the original URL when the rewritten one is requested. Hashes stay as
  published. Signed metadata (apt `InRelease`/`Release`, OCI manifests) is never touched.
- *Hugging Face Xet:* the adapter strips `X-Xet-*` headers from `resolve` answers, so clients
  download through the mirror instead of straight from the Xet hosts. The client environment also
  sets `HF_HUB_DISABLE_XET=1` (§5.4).
- *Single flight:* one fetch per artifact at a time; concurrent requesters wait for it.
- *Downloads:*
  - A download streams to a temp file and is renamed into the store only after it completed and
    passed its check.
  - A client may be served while the fetch runs. If the check then fails, the client connection is
    aborted, never closed as complete.
- *Integrity per artifact kind.* Where the upstream publishes a hash, the artifact is verified
  against it:

  | Artifact | Hash checked |
  |---|---|
  | PyPI files | the index's `sha256` |
  | apt `.deb` | the `Packages` hash |
  | OCI blobs | the digest |
  | npm tarballs | `integrity` |
  | Maven | the `.sha1`/`.sha256` sidecar |
  | conda | `sha256` in `repodata.json` |
  | Hugging Face LFS | the API's sha256 |
  | plain files | the optional hash in the prefill entry |

- *Metadata freshness:* immutable artifacts are kept as fetched. Metadata is refreshed after a
  per-type TTL while online; offline, the last good copy is served.
- *Credentials:* a source may name an environment variable on the storage server that holds a
  token, for example Docker Hub to lift anonymous limits, or Hugging Face for gated repos. The token
  is sent only to the source's base host and never leaves the storage server, as with
  `storage_hf_token_env` (SS §11).
- *Offline answers:* a miss with internet off gets the type's native "not found" answer plus the
  header `X-OP-Mirror: miss-offline`. The AI server's forwarder then tries the next storage server.

**Store and retention.**
- Content is stored by hash, with a per-source path index the agent owns.
- The index is crash-safe: no entry exists without a complete, verified blob, and the index is never
  rebuilt by trusting files on disk.
- Each entry records size, first fetch, last access and origin: on demand, prefill or sync.
- `keep`: when the limit is reached (portal or local, whichever is smaller), new fetches fail with
  `mirror.space_exhausted` and the portal shows it.
- `lru`: least-recently-used entries are evicted until the new item fits. Prefill entries go last.
- Admins delete single entries, a path prefix or a whole source.
- Disk usage per source is reported in telemetry.

### 5.4 Gateway

**Data:**
- `mirror_sources`;
- `mirror_profiles` with their ordered sources, target and prefill entries;
- `storage_mirror_settings`;
- `storage_mirror_sources`: server, source, priority, credential env name;
- `ai_server_mirror`: profile, container access flag, read-key hash, last status;
- prefill and sync job state.

**Documents.**
- *Each storage server* gets:
  - the sources it serves, with their config;
  - the effective internet flag;
  - retention;
  - the read-key hashes with the sources each key opens;
  - prefill work;
  - sync peers.
- *Each AI server with a profile* gets:
  - its read key, once, on issue;
  - the profile's sources in order;
  - per source, an ordered list of storage-server endpoints. Dial addresses are chosen like
    `storageDialAddress`: the NetBird address, else LAN with TLS.

**NetBird.** A new policy family, `op-gw-mirror-<storage server id>`, reconciled like
`op-gw-storage`. It allows:
- AI servers whose profile includes a source this storage server serves, to its listener port;
- sync peers (§5.7).

**Rights.**
- Only **admins** manage sources, profiles, server-to-source assignments, the profile assignment of
  AI servers, and storage-server mirror settings. These open cross-server network paths and issue
  keys.
- Storage managers of a server manage its cache (delete) and trigger prefill runs.
- Managers of an AI server see its mirror status and its setup command.

**Portal.** A Mirror area with:
- sources: type, upstream, which servers serve each, sync flag;
- profiles: sources and order, target, prefill list and status per server;
- per storage server: settings, usage per source and a cache browser;
- per AI server: the profile, container access, forwarder status per source, client-config status,
  and the exact `sudo` setup command.

### 5.5 The AI-server side: local mirror access and user-level config

**Local opt-in.** `mirror_client`: bool, default `false`, set by file or environment. Without it the
agent ignores the gateway's mirror assignment entirely: no forwarder, no config files, no env.

**The forwarder.** With the opt-in on and a profile assigned, the agent listens on:
- `127.0.0.1:mirror_client_port` (default `7480`) for every non-OCI source, under the path
  `/<source-name>/…`;
- **one port per OCI source**, assigned by the gateway in the profile from
  `mirror_client_oci_base_port` (default `7481`) upward. Each OCI source sits at the root `/v2/` of
  its own port. Registry clients address a mirror by host and port, and some Docker image stores
  drop a mirror's path.
- **Container access** (optional per AI server, portal): the same ports also on the Docker bridge
  gateway address (`docker0`, typically `172.17.0.1`), so containers and `docker build` steps reach
  the mirror. The host is then reachable from every container on that bridge (§5.9).

Routing and failover:
- The forwarder sends each request to the source's storage servers in priority order, adding the
  read key and TLS.
- On a connection error, a 5xx, a timeout or `X-OP-Mirror: miss-offline`, it tries the next server.
  A failed server is skipped for a short backoff.
- Answers are streamed through.
- With no server left, the client gets the last server's answer.

What the programs see:
- Programs speak plain HTTP to the forwarder only. The read key never reaches them.
- Docker accepts plain-HTTP mirrors on `127.0.0.0/8` without extra config. A bridge-address mirror
  needs an `insecure-registries` entry, which the setup command writes when container access is on.

**WSL.** WSL specs already require mirrored networking mode (ARM §3.8). In it, a distro's
`127.0.0.1` reaches the Windows agent's loopback forwarder. The setup command inside the distro
checks that the forwarder is reachable and fails with a clear message otherwise. A long-running
forwarder inside the distro was rejected: it would keep the VM from idling.

**User-level config.** The agent writes config for its own account. In WSL distros it writes for
`runtime_wsl_user`, in the distros that have an install helper configured (`install_wsl_helpers`),
through a new stateless helper command, on the next allowed call into the distro:

| Tool | What the agent writes |
|---|---|
| pip | `pip.conf` with `index-url` and `extra-index-url` per profile |
| uv | `uv.toml` with the default index, extra indexes and `index-strategy` |
| conda | `.condarc` with `channels`, `custom_channels` and `default_channels`, each mapped to the forwarder |
| npm | `.npmrc` with `registry` |
| Maven | `~/.m2/settings.xml` with one `<mirror>` with `mirrorOf *` |
| Hugging Face | env, below |

Rules for these files:
- The agent writes a file only if the file is absent or carries the agent's marker from an earlier
  write.
- A file the user owns is left alone and reported in the portal as "user config present".
- On disabling, the agent removes only the files that carry its marker.

**Environment.** Install scripts (ADR-139) and runtime starts get:
- `OP_MIRROR_PIP_INDEX_URL` (the reserved hook, now filled) and `OP_MIRROR_<TYPE>_URL` per type;
- the tools' own variables: `PIP_INDEX_URL`, `PIP_EXTRA_INDEX_URL`, `UV_DEFAULT_INDEX`, `UV_INDEX`,
  `UV_INDEX_STRATEGY`, `HF_ENDPOINT`, `HF_HUB_DISABLE_XET=1` and `npm_config_registry`.

`OP_MIRROR_CA_FILE` stays empty, because the forwarder speaks plain HTTP locally. A spec's own `env`
wins, so an operator can opt a spec out. Containers started by the operator get no automatic env;
the portal shows the values to pass.

### 5.6 System-level setup: the one-time `sudo` command

The operator runs it once per AI server, or once per WSL distro, as root. The portal prints it with
the right values:

```
sudo op-ai-server-agent mirror-setup --port 7480 --oci dockerhub=7481,ghcr=7482 \
     --apt ubuntu,ubuntu-security --docker --system-tools [--containers] \
     [--exclusive] [--apt-ignore-valid-until]
sudo op-ai-server-agent mirror-setup --remove
```

Inside a WSL distro the binary is the Linux agent binary at the distro's `install_wsl_helpers`
path. The portal prints that path.

What each part does:
- **apt** writes `/etc/apt/sources.list.d/op-ai-mirror.sources` (deb822), pointing at
  `http://127.0.0.1:<port>/<apt source>/`, with:
  - the host's own codename;
  - the components and `Signed-By` of the original source.

  `--exclusive` moves the original entries aside, recorded, so `apt-get update` does not fail on
  unreachable upstreams. `--apt-ignore-valid-until` (default off) adds `Check-Valid-Until: no` for
  the mirror entries only, so signed lists still verify after their validity period while the
  mirror is offline. This weakens apt's check against stale lists; the portal says so next to the
  flag.
- **Docker** sets `registry-mirrors` to `http://127.0.0.1:<dockerhub port>` in
  `/etc/docker/daemon.json`, preserving other keys. With `--containers` it also adds the bridge
  address to `insecure-registries`. It tells the operator to restart Docker and never restarts it
  itself. `registry-mirrors` covers only Docker Hub. Images from other registries are pulled by
  mirror address (`127.0.0.1:7482/<image>`), and the portal shows the rewritten reference.
- **System tools** (`--system-tools`) write system-wide config that points at the forwarder, for
  operator accounts:
  - `/etc/pip.conf`;
  - `/etc/uv/uv.toml`;
  - `/etc/npmrc`;
  - `/etc/conda/.condarc`;
  - Maven's global `settings.xml` when Maven is installed;
  - `HF_ENDPOINT` and `HF_HUB_DISABLE_XET` in `/etc/environment`.
- **`--containers`** records that container access is expected and checks that `docker0` exists.
- **`--remove`** restores exactly what the command changed, from its own record in
  `/etc/op-ai-mirror/`.

The command never contacts the gateway. It takes only flags and validates ports and source names.

Because everything points at fixed local ports, the command runs again only when the profile's set
of apt or OCI sources changes. Adding, removing or swapping storage servers needs no re-run. The
portal flags an AI server whose setup is out of date with its profile.

### 5.7 Prefill lists

A prefill list belongs to a **profile**. Each entry is a package spec in that profile's terms. The
target comes from the profile:

| Type | Entry | Target used |
|---|---|---|
| pypi | requirements (`vllm==0.11.0`) | platform/arch, Python version |
| apt | package names | codename, arch |
| oci | image references | platform (`linux/amd64`) |
| conda | specs | subdir (`linux-64`), Python version |
| npm | specs | os/cpu where relevant |
| maven | coordinates | none |
| huggingface | repo, revision, file patterns | none |
| files | URL, optional hash | none |

**Execution.**
- A prefill run resolves on **one storage server** that has the needed tool, a matching host for
  the type (apt needs a Debian-family host) and effective internet.
- The resolver runs as the agent's user, never root, against that server's internal endpoint
  (§5.3). The endpoint routes each source of the profile like an AI server's forwarder would: its
  own sources locally, others to the storage servers serving them.
- **Every storage server that serves a source receives every artifact of that source** fetched
  during the run, so redundant servers each hold the prefilled set.
- The tools:
  - `uv pip compile --python-platform … --python-version …`, then a download of the pinned set (uv
    evaluates markers for the target, unlike `pip download`);
  - `apt-get` with its own `Dir::` configuration and the profile's architecture;
  - `npm`;
  - `mvn dependency:go-offline`;
  - `micromamba create --download-only`.
- The agent fetches OCI images, Hugging Face files and plain files itself.

**Results.**
- Each entry ends ok or failed, with a reason. Examples: "sdist only, no wheel for this platform",
  "tool missing", "no Debian-family storage server available", "upstream refused".
- Fetched artifacts are marked as prefill (retention, §5.3).
- Runs start on demand or when the list changes. A periodic re-run is left to the builder.

### 5.8 Optional sync between storage servers

Each source has a sync flag, off by default. When it is on:
- Each storage server serving the source periodically compares its index of that source with each
  peer's and pulls the missing immutable artifacts from the peer over the storage listener.
- Metadata is not synced; each server refreshes its own.
- Sync works with internet off, because storage servers talk to each other.
- Peers authenticate with a per-pair key from the gateway, using the same hashing rules.
- NetBird access follows the `op-gw-mirror` family.
- Synced entries count as on-demand entries for retention.

### 5.9 Trust model

The mirror delivers what the upstream delivered and makes no untrusted upstream trustworthy.

What it does guarantee:
- a served artifact is complete;
- an artifact matches every hash the upstream published;
- signed metadata reaches clients unchanged, so their signature checks still work;
- rewritten unsigned metadata keeps every published hash.

Read access:
- Reads need a per-AI-server key, scoped to its profile's sources, so other mesh peers cannot read
  the mirror.
- On an AI server, any local process can use the loopback forwarder: the same host, and the same
  trust as the agent's other local services.
- With container access on, every container on the Docker bridge can use it too. The operator
  chooses this per AI server.
- `--apt-ignore-valid-until` trades apt's stale-list protection for offline operation, only when the
  operator sets it.

Prefill lists are admin input. The resolver tools are operator-installed and run with the agent's
rights on the storage server.

## 6. Decided by the user

- Storage servers have internet, AI servers do not. Internet use is switchable; when it is off,
  missing items are unavailable.
- All of these sources: Python indexes, Hugging Face, plain files, apt, OCI/Docker, conda, npm,
  Maven. More may come, so nothing may be static.
- The agent configures the AI server too, both for operators setting up machines and for workloads.
- No write rights for the root helper. System setup is a one-time manual `sudo` command (variant A).
- Linux and WSL first; native Windows and macOS later.
- Retention is configurable.
- Prefill by list is possible, with all dependencies for a target profile.
- Approach 1: the mirror is built into the storage agent, with prefill through real tools.
- Several storage servers per source, both for distribution and for redundancy.
- Optional sync between storage servers.
- Mirror profiles, each assigned to AI servers; prefill lists belong to profiles.
- Containers may reach the mirror, optional per AI server.
- The setup command also writes system-wide tool config for operator accounts.
- apt's `Valid-Until` check is turned off only by an explicit flag, default off.

## 7. My calls (please check)

1. The internet switch is in the portal per storage server, under a local hard switch
   `mirror_allow_internet` (default off).
2. Upstream fetches go only to configured sources and their listed redirect hosts; there is no open
   proxy.
3. Unsigned metadata is rewritten to mirror URLs; signed metadata is never touched.
4. Hugging Face Xet headers are stripped, and `HF_HUB_DISABLE_XET=1` is set.
5. Reads need a per-AI-server read key, scoped to its profile. The key never reaches programs on the
   AI server.
6. Each AI server runs a local forwarder with failover across storage servers. The `sudo` command
   runs again only when the profile's apt or OCI sources change.
7. Each OCI source gets its own local port at the root.
8. WSL relies on mirrored networking mode (already required for WSL specs). User-level config goes
   only to distros with an install helper.
9. The agent writes user-level config only into files it owns, marked as such.
10. A local opt-in `mirror_client` (default off) on AI servers.
11. Mirror env reaches install scripts and runtime starts; a spec's own env wins.
12. Prefill resolves with uv for Python. apt prefill needs a Debian-family storage server.
    Artifacts reach every server serving their source.
13. A separate internal loopback endpoint on the storage server serves prefill tools.
14. Only admins assign sources, profiles and AI-server profiles.
15. Anaconda default channels are not a one-click default, because of their terms.
16. pip and uv are configured to resolve alike (`unsafe-best-match`), and a profile never holds two
    competing CUDA indexes.
17. One PR per phase (§8), given the size.

## 8. Left to the builder

- Wire formats, field and error-code names, migrations, the ADR number and the document layout.
  The layout may extend the transfer document or add a sibling mirror document.
- The blob store and index format, and the per-type metadata TTLs.
- The forwarder's backoff numbers, TLS reuse and pooling.
- The portal layout.
- Phasing. Proposed order, one PR each:
  1. **Foundation and `pypi`:**
     - storage side: serving, fetching with rewrite, store, switch and retention, the internal
       endpoint;
     - profiles and read keys, plus the NetBird family;
     - AI side: the forwarder (including container access), user config and env;
     - `mirror-setup` with `--system-tools` for pip and uv;
     - portal basics;
     - `pypi` prefill.
  2. `huggingface` and `files`.
  3. `apt` and `oci`, plus the rest of `mirror-setup`.
  4. `conda`, `npm` and `maven`.
  5. Optional sync.
