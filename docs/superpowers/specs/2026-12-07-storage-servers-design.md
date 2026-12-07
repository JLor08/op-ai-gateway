# Storage servers: hold models and binaries centrally, copy them to AI servers

Status: design, agreed in conversation on 2026-12-07. Calls the designer made
without an explicit answer from the user are marked **(designer's call)**.

## 1. Intent

Today every model file and every model-server binary (llama.cpp builds,
sd-server, audio.cpp, …) is put onto each AI server **by hand**. A runtime spec
only references a path; the gateway knows nothing about model files at all, and
about binaries only what the agent's local `runtime_allowed_binaries` inventory
reports.

The feature adds **storage servers**: servers that hold binaries and models in
one managed place. In the portal an operator fills a storage server (upload, or
download from Hugging Face) and then copies packages from it onto the AI servers
they manage. The copy runs **directly between the two servers' agents**, never
through the gateway, the target agent reports progress to the gateway, and the
portal shows it.

The overriding requirement from the user: **it must always be guaranteed that
nobody can copy anything onto an AI server** — only an authorized operator, only
a catalogued package, only into directories the AI server itself allows, and
protected against manipulation by checksums.

## 2. Goals, non-goals, anti-goals

### Goals

1. A server can carry the **storage role**; storage servers get their own portal
   section and their own management right.
2. On a storage server an authorized operator can **upload a binary ZIP**,
   **upload model files** (one or several per package), and **download model
   files from Hugging Face**.
3. An operator who manages an AI server can **copy a package from a storage
   server they may see onto that AI server**.
4. Copy, upload and Hugging Face download show **live progress** (phase, bytes,
   rate, ETA) in the portal.
5. Every file is bound to a **SHA-256** recorded in the gateway at ingest; the
   target verifies against the gateway's value before a file becomes visible.
6. Every agent reports **free space and disk activity** of its configured
   storage and install directories, so the portal can tell whether a model
   still fits.
7. A copied binary can run **without a manual allowlist edit** when the AI
   server's operator has opted in locally (option B below), with its hash
   checked before every start.

### Non-goals (v1)

- Discovering files an operator placed into a storage directory by hand
  (only uploaded or downloaded packages are catalogued) **(designer's call)**.
- Copying between AI servers, or from an AI server back to a storage server.
- Installing Python-environment runtimes (vLLM); a "binary" package is a
  self-contained ZIP such as a llama.cpp release.
- Wiring installed packages into runtime specs automatically (no new
  placeholders such as `${MODELS_DIR}` — the existing placeholder rules
  deliberately pass that token through literally; the portal shows the absolute
  installed path to paste instead) **(designer's call)**.
- Downloads from sources other than Hugging Face (release URLs, S3, …).
- Replicating packages between storage servers.

### Anti-goals (would be a failure even if it works)

- Any path by which the gateway alone — without an agent-local opt-in on the AI
  server — can make a new binary executable there.
- Any write by the target agent outside its locally configured install
  directories, or any path chosen by the gateway or the storage server.
- A file becoming visible at its final path before its hash was verified.
- Model bytes flowing through the gateway on the copy path.
- A Hugging Face token stored in the gateway.

## 3. Constraints from the existing system

- **ADR-024 — the gateway specifies, the AI server permits.** What may execute
  is decided only by the agent's local configuration. This feature must keep
  that: install directories and the installed-binary opt-in are agent-local
  (file or environment, no flag form, never gateway-supplied).
- **ADR-027 — model secrets never enter the gateway.** The Hugging Face token
  lives on the storage server only.
- **ADR-025 — negotiation by named feature flags,** never versions. Every new
  behaviour is behind flags; an older agent is byte-identical on the wire and
  the portal hides what it cannot do.
- **The server agent imports nothing from the gateway** (separate Go module),
  runs unprivileged, and runs on Linux, Windows and macOS. CI has no Windows
  job; Windows code paths must be unit-testable on Linux where possible.
- **Agents dial out to the gateway** (WS + poll). The gateway already reaches
  an agent's router port; agent-to-agent traffic exists only for RPC cluster
  members (ports 26000–26999, mesh or LAN). A storage server therefore needs
  one new listener; an AI server must not.
- **Authorization choke points:** `portal.Service.authorizeServer` (system
  scope, `server_owners`, `server_admin_groups` + `can_manage_servers`), with a
  404 instead of 403 for anything not visible. Resource groups bundle servers
  (`resource_group_servers`).
- **Model files are huge** (10–200+ GB). No repacking, no double disk space for
  models, resumable transfers.
- Repo rules: docs under `docs/architecture/` are canonical and must be updated
  with the feature (new ADRs from ADR-131 on — check the highest number again
  before finalizing, serial PRs collide); store changes need the postgres leg.

## 4. Approaches considered

### 4.1 How a storage server exists in the system — **chosen: a role**

| | Separate entity (`storage_servers` table) | **Role on a server (chosen)** |
|---|---|---|
| Model | own table, owners, admin groups, agent tokens, portal section | `ai_servers` gets roles `ai` / `storage` (one or both) |
| Reuse | enrollment, NetBird peers/policies, server certificates, resource groups, telemetry all duplicated or generalized | all reused as-is |
| One host, both jobs | two enrollments | one server with both roles |
| Cost | much more code | `ai_servers` carries a broader meaning; a storage-only server must never route |

Chosen by the user on the designer's recommendation. The routing exclusion is
cheap: the resolver only sees applications, and a storage-only server has
none (the portal refuses to create applications on a server without the `ai`
role).

### 4.2 Transport — one sensible way: the target pulls

- **Target agent pulls from a storage-agent listener (chosen).** The AI server
  gets no new open port and only takes what it asked for under a gateway job.
- Storage pushes to the AI server — rejected: needs a listener on every AI
  server.
- Relay through the gateway — rejected by the user: bandwidth, and the gateway
  is not on the data path.
- External object storage (S3/NFS) — rejected: upload, Hugging Face download
  and telemetry must live in the agent.

### 4.3 Multi-file packages — models as files, binaries as ZIP

The user decided: **models are always stored and transferred as individual
files** (packing/unpacking 100+ GB costs too long); **binaries are stored and
transferred as a ZIP** and unpacked on the AI server.

### 4.4 Making a copied binary runnable — **chosen: B**

- A: nothing changes, the operator adds each path to
  `runtime_allowed_binaries` by hand. Safest, but a copy alone is never enough.
- **B (chosen): a local opt-in on the AI server** (`runtime_allow_installed_binaries`):
  binaries the agent itself installed through a verified job count as allowed,
  bound to their recorded SHA-256, re-checked before every start.
- C: the gateway marks binaries allowed — rejected, breaks ADR-024.

## 5. Design

### 5.1 Server roles

- New column on `ai_servers`: the role set (`ai`, `storage`; existing rows
  read back as `ai` only, byte-neutral migration).
- Adding the `storage` role requires the new management right (§5.2); the
  `ai` role keeps today's rules.
- A server without the `ai` role has no applications and no model mappings;
  health probing of applications therefore does not apply. Its agent still
  sends telemetry.
- The portal gains a **Storage servers** section listing servers with the
  storage role; the existing AI server list shows servers with the `ai` role.
  A server with both roles appears in both.
- The storage role is **effective only when the agent declares the
  `storage_role` feature** (it has storage directories configured, §5.9);
  otherwise the portal shows the role as "not configured on the agent".

### 5.2 Authorization

Two independent questions, both answered by the gateway on every request
(no existence leak: anything not visible is a 404).

**Who manages a storage server** (upload, Hugging Face download, delete
packages, manage its jobs, edit its storage settings):

- `system` scope, or
- a direct owner of the server (`server_owners`), or
- a co-manager of a linked admin group (`server_admin_groups`) holding the
  **new flag `can_manage_storage_servers`** (twin of `can_manage_servers`, new
  column on the admin-group managers table).

A new `authorizeStorageServer` is the single choke point, mirroring
`authorizeServer`. `can_manage_servers` alone does **not** grant storage
management, and vice versa.

**Who manages the server itself** (create with a role set, enrollment and
agent token, NetBird and certificate settings, admin-group links, role
changes, resource-group membership, delete) — user's decision: the caller
needs the right of **every role the server carries**. A storage-only server
needs `can_manage_storage_servers`; an `ai`-only server needs
`can_manage_servers` exactly as today; a server with both roles needs both.
Owners (`server_owners`) and `system` always pass. Creating a server needs the
right of every role it is created with; adding a role needs that role's right.
`authorizeServer` therefore becomes role-aware for these infrastructure
actions; for `ai`-only servers its behaviour is unchanged.

**Who may see a storage server's catalog and copy from it:**

- everyone who manages it (above), and
- every principal holding a **storage-access provision** in a resource group
  that contains the storage server — user's decision: a **new provision type,
  separate from routing**. A routing provision never grants catalog access,
  and a storage-access provision never grants routing, so one resource group
  can hold AI servers and storage servers without coupling the two.
  Adding or removing a storage-access provision requires managing the
  resource group **and** the storage-server right on at least one storage
  server in it (`authorizeStorageServer`), so a resource-group co-manager
  cannot widen a catalog's audience alone **(designer's call)**.
- A storage server in **no** resource group is visible only to its managers,
  regardless of `resource_provisioning_enforce` **(designer's call: fail
  closed)**.

**Who may copy onto an AI server:** `authorizeServer(target)` must pass **and**
the source must be visible as above **and** the target must carry the `ai`
role. All three are checked when the job is created; the job records the
initiating user.

### 5.3 The catalog: packages and files

A **package** is the unit that is stored, listed, copied and deleted.

- `kind`: `binary` or `model`.
- `category` (models only): `llm`, `embedding`, `image`, `audio`, … — the
  list mirrors the gateway's existing model kinds; the builder picks the exact
  enum from the routing model kinds **(designer's call)**.
- `name` (and `version` for binaries, e.g. `llama.cpp` / `b6100-cuda`). Both
  are validated as single safe path segments (`[A-Za-z0-9._-]`, no leading dot,
  no `..`, bounded length) at the gateway **and** again by every agent.
- `source`: `upload` or `huggingface` (`repo`, pinned commit `revision`,
  original file paths).
- `files`: `{rel_path, size, sha256}` each. For a binary: exactly one file, the
  ZIP, plus its validated entry listing. For a model: one or more files; a
  `rel_path` may contain subdirectories only as safe segments.
- `state`: `ingesting`, `ready`, `failed`, `deleting`.

The gateway stores the catalog (`storage_packages`, `storage_package_files`);
**the hashes recorded here are the trust anchor** for every later copy. The
storage agent also keeps the files under its own directories (§5.9) laid out as
`<binaries_dir>/<name>/<version>.zip` and
`<models_dir>/<category>/<name>/<rel_path>`.

### 5.4 Filling a storage server

All ingest runs as a persisted **ingest job** (§5.7) with live progress.

**Upload through the portal (binary ZIP, or one or more model files).**

- A model upload may carry **several files into one package** (user's
  decision), e.g. GGUF shards plus an `mmproj`. Each file is its own resumable
  upload inside one upload session; the package becomes `ready` only when
  every file has arrived and been hashed, and is immutable afterwards.

- Chunked and resumable: the browser sends fixed-size chunks; after a broken
  connection it asks which chunks have arrived and continues.
- The gateway streams chunks to the storage agent's listener and stores
  nothing itself (bounded memory per upload). The fronting proxy's body-size
  and timeout limits must allow chunk-sized requests only, not whole files.
- The storage agent writes into a staging area inside its storage directory,
  computes SHA-256 while receiving, and on completion reports the hash.
  Optionally the operator enters an expected SHA-256 in the portal; a
  mismatch fails the job.
- A **binary ZIP is validated at ingest**: every entry must be a regular file
  or directory, with a relative, `filepath.IsLocal`-clean path, no symlinks,
  no absolute or `..` paths, no duplicate names (case-insensitive, for
  Windows targets), bounded entry count and bounded uncompressed size
  (zip-bomb guard). A ZIP that fails never enters the catalog. The validated
  entry listing (path, size, CRC, SHA-256 per entry) is stored with the
  package.

**Download from Hugging Face.**

- The operator enters a repo (optionally a revision); the **storage agent**
  lists its files through the Hugging Face API (so a gated repo's token never
  leaves the storage server) and the portal shows them; the operator picks
  files (e.g. one GGUF quant plus its `mmproj`) and a package name/category.
- The agent resolves the revision to a commit SHA and pins it in the package.
- LFS files carry a SHA-256 from Hugging Face; the agent verifies the download
  against it. Small non-LFS files carry only a git blob id; the agent verifies
  that and computes SHA-256 itself.
- Downloads resume via HTTP range requests after an interruption.
- The token comes from agent-local config (`storage_hf_token_env`: the name of
  an environment variable on the storage server); the portal can show only
  "token configured: yes/no".

### 5.5 Copying a package onto an AI server

1. **Portal:** the operator picks a package and one or more target AI servers.
   The dialog lists only targets they manage that carry the `ai` role and whose
   agent declares `storage_target` with an install directory for this package
   kind, each with a fits / does not fit indicator from the latest disk
   telemetry.
2. **Gateway** re-checks authorization (§5.2), package `ready`, free space
   (package size plus a safety margin), and refuses a target that already has
   an identical package installed (same name/version and hashes: reported as
   "already present") or a different package at the same name/version
   (collision; v1 never overwrites) **(designer's call)**. It persists a
   **copy job** and creates a random job secret, stored sealed with the
   `enc:`/`plain:` scheme (ADR-007) in the job row until the job ends.
3. **Jobs are desired state, not commands** **(designer's call)**. The existing
   gateway→agent channel carries whole documents (push with ETag, poll as the
   reliable backstop, frames may be dropped), never one-shot commands. Each
   agent therefore gets a **transfer document** listing every job that
   concerns it, re-delivered on every change and every poll until the job
   ends, so agent and gateway restarts both survive and staging resumes:
   - the target's entry: job id, source server address (mesh or LAN, chosen
     like a RPC cluster's network), the job secret, and the **manifest from
     the gateway's catalog** (names, files, sizes, SHA-256s) — never a path;
   - the storage agent's entry: job id, package id, the requesting server's
     id and addresses, the **hash** of the job secret, and an expiry.
4. **Target agent pulls** each file from the storage listener, presenting job
   id and secret. The storage agent serves only that package, only to that
   job, only until expiry or completion, and only to a connection whose
   source address is one of the requesting server's known mesh/LAN addresses
   (defence in depth behind the secret; server certificates are server-auth
   only, so mutual TLS is not available) **(designer's call)**. It re-checks
   each file's SHA-256 (or its cached `(size, mtime)`-keyed hash) before
   serving, so a file changed on the storage disk is refused at the source.
5. The target writes into a staging directory **inside** the matching install
   directory (`<install_dir>/.staging/<job-id>/`), resumes per file with range
   requests, and verifies every file against the **gateway manifest's**
   SHA-256 — not against anything the storage server says.
6. For a binary ZIP the target re-validates and extracts it inside staging
   with the same rules as at ingest (§5.4) through an `os.Root` anchored at the
   staging directory, then hashes every extracted file into the ledger (§5.6).
7. Only after all checks pass does the target **rename** the staged result to
   its final place: `<binaries_install_dir>/<name>/<version>/` or
   `<models_install_dir>/<category>/<name>/`. The final path is computed by the
   agent from its local config and the validated name segments; it is never
   received.
8. Before writing, the target checks free space again and reserves it for the
   job (concurrent jobs must not overcommit the volume).

**Transport security.** The storage listener terminates TLS with the server's
existing gateway-issued `server` certificate when the certificate module is
on, and the target verifies it against the gateway's trust (internal CA or
ACME); without certificates, transfers run only over the NetBird mesh, whose
WireGuard tunnel encrypts them, and a LAN transfer without TLS is refused
**(designer's call)**. Integrity never depends on the transport: the SHA-256
check against the gateway catalog is the guarantee.

**Network path.** Under NetBird deny-by-default the gateway manages a new
policy family (like `op-gw-rpc-<id>`, networking-mesh §12): the gateway may
always reach a storage server's listener port (uploads), and an AI server may
reach it while it has a running copy job from that storage server, kept for a
linger period after the last job (default 24 h) so consecutive copies do not
each wait for a policy reconcile. The first copy accepts the 10–60 s
reconcile delay; the target retries the connection during it
**(designer's call)**. On a LAN path the operator's firewall must allow it,
as for RPC members.

**The gateway as a caller of the storage agent** **(designer's call)**:
control operations — Hugging Face listing and import, package deletion,
ingest start — travel as entries of the storage agent's own document (§3
above) with results reported upward, like the runtime manager's model probe.
Only upload bytes use the listener: each upload session has its own secret,
delivered the same way as a copy grant, and the listener accepts chunks for
that session only.

**Cancel and failure.** The portal can cancel a job; it leaves both agents'
documents, and the target deletes its staging directory. A failed or
cancelled job leaves nothing outside `.staging`. On start an agent removes
only staging directories of jobs that are no longer in its document, so a
running job resumes after an agent restart.

**Concurrency.** The agent-local `storage_max_concurrent_transfers` (default
2) is authoritative; the gateway knows it from the agent's sample and keeps
excess jobs in `queued`, releasing them into the documents as slots free up.
It is not editable in the portal **(designer's call)**.

### 5.6 Installed-binary allowlist (option B)

- New agent-local setting on the AI server: **`runtime_allow_installed_binaries`**
  (bool, file or environment, no flag form, default off).
- The target agent keeps an **install ledger** in its own state directory (not
  inside an install directory, so a file dropped there cannot forge it):
  package, version, job id, and every installed file with its SHA-256.
- `LocalPolicy.Permit` gains a second way to allow a binary: the opt-in is on,
  the exact binary path is a ledger entry under the binaries install
  directory, and **every file of that package** (the binary and its shared
  libraries/DLLs) matches its ledger hash. The check runs before every start;
  hashing is cached by `(path, size, mtime)` like the binary inventory, and a
  mismatch refuses the start with a `not_permitted` error naming the setting,
  never paths.
- With the opt-in off, nothing changes: installed binaries need a manual
  `runtime_allowed_binaries` entry, exactly as today.
- Installed binaries appear in the existing binary inventory (with `allowed`
  reflecting the result above), so version and RPC-protocol probing work for
  them unchanged.

### 5.7 Jobs, progress and history

- **Persisted job record** for every ingest, copy and delete: kind, initiating
  user, source, target, package, hashes, timestamps, outcome, error. This is the
  audit trail of what came onto which server and from whom.
- **Live progress** is volatile, held in the gateway's RAM like the runtime
  status: phase (`queued`, `transferring`, `verifying`, `extracting`,
  `installing`, `done`, `failed`, `cancelled`), bytes done/total, rate, ETA,
  current file. The agent doing the work (the target for a copy, the storage
  agent for an ingest) reports it at a bounded rate (about once per second).
- After a gateway restart, live progress resumes with the agent's next report;
  a job whose agent stays silent past a timeout is marked failed.
- The portal shows running jobs per storage server and per AI server, and the
  job history.

### 5.8 Disk telemetry

- Every agent (AI and storage role alike) reports, for each configured
  directory (binaries/models storage dirs on a storage server; binaries/models
  install dirs on an AI server): the volume's total and free bytes, and the
  volume's read and write throughput (bytes/s). Directories on the same volume
  are reported once with their names.
- Platform sources are the builder's choice (statfs / `GetDiskFreeSpaceEx` for
  space — `diskFreeMB` exists already in `server-agent/internal/runtime`;
  `/proc/diskstats`, Windows performance counters, macOS IOKit for
  throughput). Throughput may be absent on a platform; space must not be.
- The portal shows it on both server kinds and uses it for the fits check.

### 5.9 Agent configuration (all agent-local, file or environment, no flag form)

Storage server:

- `storage_binaries_dir`, `storage_models_dir` — where packages are kept.
  Either set ⇒ the agent declares `storage_role`.
- `storage_listen` — bind address of the transfer listener (operator
  controlled, like the router's bind host); the port comes from config with a
  default.
- `storage_hf_token_env` — name of the environment variable holding the
  Hugging Face token.
- `storage_max_concurrent_transfers` (default 2).

AI server:

- `install_binaries_dir`, `install_models_dir` — **separately configurable**
  (user's decision). Each set ⇒ the agent accepts copies of that package kind
  (`storage_target`); an unset one refuses that kind (fail closed).
- `runtime_allow_installed_binaries` (§5.6).

The setting names are proposals; the builder aligns them with the existing
`runtime_*` naming.

### 5.10 Deleting

- On a storage server: managers can delete a package; running copy jobs of it
  are cancelled first.
- On an AI server: whoever manages the server can delete an **installed**
  package. The agent deletes only what its ledger lists and refuses while a
  running instance uses a binary from it **(designer's call)**. Files it did
  not install are never touched.

### 5.11 Feature flags

Agent-declared: `storage_role`, `storage_target`, `disk_telemetry`,
`runtime_installed_binaries`. Gateway-declared where the agent must know the
gateway understands the new frames (job push, progress). Exact naming and
which list each sits on follow §7 of the runtime-manager chapter.

### 5.12 Portal surfaces

- **Storage servers** (new section): list with disk usage; per server a
  catalog (binaries, models grouped by category, each with size, source,
  hashes), *Upload*, *Import from Hugging Face*, *Copy to AI server*, running
  jobs and history, and the server's roles.
- **AI server detail**: installed packages (with absolute installed paths to
  paste into a runtime spec), disk usage, running and past copy jobs, delete.
- **Admin groups**: the new `can_manage_storage_servers` co-manager flag.
- **Resource groups**: storage servers can be members (reuses the existing
  server membership picker), and the provision list gains the storage-access
  type beside routing.
- All strings in both portal languages.

## 6. Security summary

| Threat | Defence |
|---|---|
| Someone copies onto a server they don't manage | `authorizeServer(target)` on job creation; job bound to target server; 404 for invisible servers |
| Someone reads a storage server they may not see | separate storage-access provision in resource groups (never coupled to routing), fail closed outside any group |
| A third party pulls from a storage listener | one-time job secret, bound to package, requesting server and expiry; TLS or mesh |
| Manipulated file at the storage server or in transit | target verifies every file against the gateway catalog's SHA-256 before it becomes visible; storage re-checks before serving |
| Path traversal (names, ZIP entries) | names are single validated segments, final paths computed by the agent; ZIP validated at ingest and at extraction via `os.Root` |
| Gateway alone makes a new binary run | impossible without the local `runtime_allow_installed_binaries` opt-in |
| Installed binary or DLL swapped later | ledger hashes checked before every start |
| HF token leak | token only on the storage server |
| Disk filled | fits check in the gateway plus reservation in the agent |

**Accepted residuals (stated, not solved):**

- The storage agent computes the hash recorded at upload; a compromised
  storage server could catalogue a manipulated upload under a matching hash.
  Mitigations: the optional operator-supplied expected hash, and for Hugging
  Face the upstream SHA-256. The gateway does not independently re-hash.
- A compromised gateway can copy any catalogued package into allowed install
  directories, and with the opt-in on, that binary runs. That is the
  operator's decision when enabling the opt-in — the gateway already chooses
  argv for allowed binaries today.

## 7. Left to the builder

- Wire formats of the new frames and the storage listener's HTTP API, chunk
  sizes, rate limits.
- Migration and ADR numbers, table and column naming.
- Exact category enum (from the existing model kinds), setting names.
- Portal layout and component structure, within the surfaces in §5.12.
- How the target chooses mesh vs LAN for the source address (follow the RPC
  cluster's per-cluster network choice where it fits).
- Phase cut for the plan. A suggested order: (1) roles, the new right,
  resource-group visibility, disk telemetry; (2) storage catalog, upload,
  Hugging Face import; (3) copy jobs and progress; (4) install ledger, the
  installed-binary opt-in, installed inventory and delete.

## 8. Decisions of 2026-12-07 (second round) — binding for the plans

- **Delivery:** all four phases on one branch, **one pull request** (user's
  decision). One agent version bump for the whole branch (0.28.0).
- **Binary archives:** `.zip` **and** `.tar.gz` (user's decision). Both are
  validated at ingest and at extraction with the same rules (§5.4): regular
  files and directories only, no symlinks/hard links/devices, relative
  `filepath.IsLocal` paths, no duplicates (case-insensitive), bounded entry
  count and uncompressed size. The package records `archive_format`
  (`zip`|`tar.gz`). Unix permission bits stored in the archive are kept for
  the owner-execute bit only (0755 for entries marked executable, 0644
  otherwise) **(designer's call)**.
- **Bandwidth:** optional agent-local `storage_max_transfer_mbps` on the
  storage server (default 0 = unlimited), applied across all transfers it
  serves (user's decision on the designer's recommendation). No per-job
  setting in the portal.
- **End-to-end test:** locally on the developer machine only (one gateway, two
  agents: one storage, one AI). The user's GPU test VMs are not used.
- **Binary package name/version** are prefilled from the archive file name in
  the upload dialog and editable **(designer's call)**.
- **Job history** is never pruned automatically; it is the audit trail
  **(designer's call)**.
- **Catalog drift:** the storage agent reports its package inventory (ids and
  per-file size); a catalogued file missing or changed in size on the storage
  disk marks the package `missing`, which is not copyable until it is deleted
  or the files return **(designer's call)**.
