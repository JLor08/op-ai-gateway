# Install packages: files plus an install script, native and in WSL

Status: design, awaiting approval. Branch `feat/install-packages`.
Follows the storage-servers feature (PR #464, `docs/architecture/cross-cutting/storage-servers.md`,
cited below as **SS §n**) and the agent's WSL execution mode (`agent-runtime-manager.md` §3.8,
ADR-101, ADR-102, cited as **ARM §3.8**).

## 1. Intent

The engines worth running on a Windows AI server (vLLM, SGLang) run there only inside WSL2
(ARM §3.8). They are Python environments, not single executables: thousands of files, with
absolute paths baked into their launch scripts, so they cannot be packed once and unpacked
somewhere else. Today a storage-server package is "one archive, extract, done" (SS §7, §16.4).
On a Windows agent it lands in the Windows install directories, and the installed-binary opt-in
(SS §18) covers native specs only. A WSL spec needs a hand-written `wsl://` allowlist entry, gets
no ledger verification, and reads models through the slow `/mnt/c` bridge.

The user wants to **extend the package concept**: a package may carry files **plus an install
script**. The target server:

1. verifies the unpacked files;
2. runs the script;
3. records the resulting state;
4. verifies that state before every start.

The recorded state is kept on the agent and, as an independent second copy, in the gateway. The
same holds natively on Linux and macOS agents and inside a WSL distribution of a Windows agent,
where packages and models land **in the distro's own filesystem**.

Success means an operator uploads a vLLM install package once to a storage server and copies it
to a Linux server or into a WSL distro of a Windows server. A WSL or native runtime spec then
starts the package's declared entry point without any hand-written allowlist entry, under a local
opt-in. Every start is refused if the installed tree changed since the install.

## 2. Goals, non-goals, anti-goals

**Goals**
- G1. Packages may declare an install script (POSIX `sh`) and entry points. A plain binary
  package without them behaves exactly as today.
- G2. Scripts run on native Linux and macOS agents and inside WSL distros of Windows agents.
- G3. Unpacked files are verified before the script runs. After the script, the agent records a
  snapshot of the resulting tree in its ledger, makes the tree read-only, and verifies it before
  every start of an entry point.
- G4. WSL targets: binary and model packages install into the distro filesystem. The Windows
  agent drives this through a Linux helper (the Linux agent binary) run with `wsl.exe`.
- G5. The gateway stores the snapshot digest per installed package as a second witness. It
  shows it, and shows a deviation or a failed verification.
- G6. Packages declare a platform. The portal offers only matching copy targets (a server, or a
  WSL distro of a server).
- G7. A mirror hook: the script environment carries fixed variables (index URL, CA bundle) that
  stay empty for now, so the later storage mirror needs no package changes.

**Non-goals (this project)**
- The storage server as a pip or other mirror. This is the **next project**; only the hook (G7)
  is in scope.
- Native Windows install scripts (PowerShell). Native Windows packages stay plain file packages.
- Updating or re-running a script in place. A new version is a new package; reinstalling is
  delete plus copy.
- Gateway-driven agent self-updates, including the agent maintaining its WSL helper. The user
  plans this separately. This design must keep it possible (§5.4), not build it.
- Making pip installs reproducible across servers. Equal packages may yield different snapshot
  digests.

**Anti-goals (failure even if it "works")**
- Anything the gateway sends can make a script run or an entry point start without the
  agent-local opt-ins. ADR-024 and ADR-137 stay intact: the gateway's copy of the digest
  **never** permits a start.
- A second, divergent implementation of the archive and tree checks for WSL. The checks must be
  the same Go code natively and in the distro.
- A script running as root, natively or in WSL.
- A tree that the first start already "changes" (for example `__pycache__`), so verification
  fails by design.

## 3. Constraints (from the existing system)

- Archive inspection and extraction rules stay as in SS §14 and §16.4, step 4. The archive
  verdict does not depend on the host OS.
- The ledger stays the agent's own record. It lives outside every install and storage directory,
  is never rebuilt from disk, and a corrupt ledger permits nothing (SS §17).
- Feature negotiation: the gateway sends nothing to an agent that has not declared the feature
  (ARM §7). An agent version bump, shared enum additions and a new ADR number are needed. ADR-138
  is the latest today: check again before finalizing (serial PRs collide).
- WSL: the Linux user is the agent's `runtime_wsl_user`, never root. `runtime_wsl_exe` is
  operator-set. Distro names follow `^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$` (ARM §3.8).
- English for repo text. Postgres and memory store parity for every migration.

## 4. Approaches considered

- **A. Shell commands through `wsl.exe`** (`tar`, `find`, `sha256sum`, `chmod` in the distro,
  output parsed on Windows). Nothing to install in the distro, but it re-implements the Go
  archive and tree checks in shell, depends on each distro's tools (GNU versus BusyBox), and
  leaves two implementations to drift. Rejected for anti-goal 2.
- **B. The Linux agent binary as a helper in the distro** (chosen by the user). The operator
  places the published Linux agent binary in the distro. The Windows agent invokes helper
  subcommands through `wsl.exe` and streams archives over stdin. Same Go code and same checks as
  native, tested in Linux CI. Costs: a second binary to install and keep current, and a
  version handshake.
- **C. A separate Linux agent inside the distro.** Rejected: the host would appear as two
  servers sharing the same GPUs without knowing of each other, which is exactly what the WSL
  mode's RAM and VRAM attribution exists to prevent (ADR-101).

## 5. Design

### 5.1 The package descriptor

An install-capable binary package carries **`op-package.json` at the archive root**. It is part
of the archive, so it is covered by the archive hashes and the package digest, and the gateway
cannot alter it after ingest. Fields:

- `platform`: one of `linux-x86_64`, `linux-aarch64`, `darwin-arm64`, `windows-x86_64`.
- `install_script`: optional relative path of a regular file in the archive, run with `sh`.
- `entrypoints`: relative paths, in the **post-script** tree, that a runtime may start. At least
  one when `install_script` is set; optional otherwise.
- `network`: bool. It declares that the script needs network access. It is informational: the
  portal shows it, nothing blocks it.

The storage ingest (upload and import) parses and validates it: known fields only, safe relative
paths, a platform from the list. A script and `platform: windows-*` is refused. The catalog row
stores the parsed values, and the portal shows them. A binary package **without** the file is a
legacy package: platform unknown, no script, entry points as today. Model packages get no
descriptor; their platform is "any".

### 5.2 Copy targets and platform matching

An agent reports its **install targets** in the `install` block of its telemetry sample:

- `native`, with its own platform (from `GOOS`/`GOARCH`);
- for a Windows agent, each configured **WSL install root** with distro, platform
  (`linux-<arch>`) and helper status (§5.4).

The portal's copy dialog offers the target server plus, for a Windows server, its WSL targets.
Only targets whose platform matches the package are offered. A legacy (unknown-platform) binary
package keeps being offered to native targets with a visible warning, as today. A copy job
carries the chosen target context (`native` or `wsl:<distro>`), and the gateway validates it
against the reported targets.

New agent settings, file or environment only, no flag form, as with every install setting:

- `install_wsl_roots`: a list of `wsl://<distro>/<absolute path>` entries. Each is a root in the
  distro holding `binaries/` and `models/` (computed as `<root>/binaries/<name>/<version>/` and
  `<root>/models/<category>/<name>/`), plus the root's own `.staging/`.
- `install_wsl_helper`: per distro, `wsl://<distro>/<absolute path>` of the helper binary.
- `install_allow_scripts`: bool, default `false` (§5.3).
- `install_script_timeout`: duration, default 2 h.

### 5.3 Install flow with a script

The install flow of SS §16.4 changes only after step 4. The script must run **at the final
path**, because a venv bakes absolute paths into its scripts, so a scripted install renames
before the script runs:

1. Pull and verify, as today.
2. Extract into staging and check against the entry listing, as today.
3. Check the descriptor. If `install_script` is set and `install_allow_scripts` is off on the
   agent, the job fails with `install.scripts_not_allowed` before anything moves. A script
   package on a target whose platform does not match fails with `install.platform_mismatch`.
4. Write a **pending** record with phase `scripting` (`Begin`), then rename the tree to the final
   path. A pending record never permits and is never listed (SS §17).
5. **Run the script** with `sh <install_script>`:
   - cwd is the final path, as the agent's user natively and as `runtime_wsl_user` in WSL;
   - the agent refuses to run scripts natively while it runs as uid 0;
   - minimal environment plus `OP_INSTALL_DIR`, `OP_PACKAGE_NAME`, `OP_PACKAGE_VERSION`,
     `OP_PLATFORM` and the mirror hook (G7): `OP_MIRROR_PIP_INDEX_URL` and `OP_MIRROR_CA_FILE`,
     empty for now and documented as reserved;
   - stdout and stderr are captured to a bounded log (tail kept), reported with the job and shown
     in the portal;
   - network is allowed;
   - limits: `install_script_timeout` and the job's cancel. A non-zero exit, a timeout or a
     cancel fails the job (`install.script_failed`, `install.script_timeout`, `cancelled`).
6. **Seal** first (ruling while planning: sealing changes ctime, so sealing after the snapshot
   would leave every cached hash stale), then **snapshot:** walk the final path without following links and record every entry: relative
   path, kind (file, directory, symlink), size, SHA-256 for files, link target for symlinks, and
   mode. The tree check of SS §18 is relaxed for snapshot packages only:
   - **symlinks are allowed and recorded with their target.** A venv needs them, for example
     `bin/python -> /usr/bin/python3.12`. A target outside the tree, such as the system
     interpreter, is accepted as operator-trusted, like `runtime_wsl_exe`;
   - special files still refuse;
   - every entry point must exist as a regular, executable file in the snapshot, or the job fails
     with `install.entrypoint_missing`.
7. Sealing removes write permission from every file and directory in the tree (owner too).
8. **Commit** the record. It now holds the archive files, the descriptor, the snapshot and the
   **snapshot digest** (a `pkgfmt`-style digest over the snapshot entries). Report `done` with the
   snapshot digest.
9. Any failure in steps 5 to 8 removes the tree at the final path and drops the pending record.

**Reconcile at start (changed for scripted installs).** A pending `scripting` record whose tree
exists cannot be completed: the snapshot was never taken. The agent removes the tree at the
recorded final path and drops the record. This is the one case where reconcile touches the disk,
and it is bounded: the path was computed by the agent and recorded before the rename. A pending
record without the `scripting` phase reconciles as today.

Packages without a script follow today's flow unchanged, natively and in WSL.

### 5.4 The WSL helper

**Staging stays native** (ruling while planning): a WSL copy of a kind requires the agent's native
install directory of that kind; the pull, its reservation and its resume run there as today, and
the verified bytes are then streamed into the distro. Snapshots are stored beside the ledger,
one file per record, with their digest in the record.

The helper is the Linux build of `op-ai-server-agent`, run as `op-ai-server-agent install-helper
<cmd>`. It holds no state; the ledger stays on the Windows side. That is bookkeeping, not a
security boundary: ARM §3.8 states that a distro process can reach the Windows user's files
through `/mnt/c` and start Windows programs through interop, and the helper and the installed
trees are writable by `runtime_wsl_user`. The trust model is §5.8. Every call goes through `wsl.exe -d <distro> -u <runtime_wsl_user> -- <helper> install-helper
…`. The commands:

- `version`: reports the helper protocol version. The Windows agent requires an exact match and
  checks it at start and on every rescan. The result appears per WSL target as helper status
  `ok`, `missing`, `version_mismatch` or `unavailable`. Only `ok` targets are offered and run.
- `statfs <root>`: total and free bytes, so the space reservation (SS §16.4, step 1) and disk
  telemetry work for the distro root.
- `extract <root> <job>`: the archive on stdin, the entry listing as an argument file. Extraction
  and listing checks into `<root>/.staging/<job>/tree` use the same `pkgfmt.Extract` code; the
  result is the verified entry list.
- `model-put <root> <job> <index>`: a model file on stdin, hashed while written. The Windows agent
  still pulls and verifies against the gateway manifest first.
- `rename`, `run-script`, `snapshot`, `seal`, `remove`: steps 4 to 9, and deletion (SS §19), at
  paths inside the root that the helper computes from validated segments.
- `verify <path> <snapshot-file>`: the start check, using the same hash-cache rule as SS §17/§18
  (size, mtime, ctime and inode unchanged mean no re-hash). The cache lives on the Windows side
  and is passed in; the helper returns which files it re-hashed and the verdict.

The helper refuses any path outside the root it is given, and the root must equal a configured
`install_wsl_roots` entry, which the Windows agent passes and the helper re-validates.
**When the agent calls into a distro (VM boot).** ARM §3.8's rule stays: telemetry, rescans and
the inventory never boot the WSL VM. Helper `version` and `statfs` run only while the distro is
already running (the existing `--list --running` check) and otherwise keep their last result,
shown as stale. Only a copy job admitted for that WSL target, a delete of a package there, or the
start of a spec in that distro may boot it, and only for that distro. A WSL pending record waits
for the first such call to be reconciled. The gateway's copy-target space check (SS §16.1) does
not require a fresh disk sample for a WSL target, because the agent reserves space at admission
and fails closed (`install.no_space` / `install.space_unknown`).

**Self-maintenance of the helper is a later project**: the version handshake and the reported
helper status are the hook for it.

### 5.5 Starting an entry point

`LocalPolicy.Permit` gains a ledger path for snapshot packages:

- **Native spec:** under `runtime_allow_installed_binaries`, a binary equal to `<final
  path>/<entrypoint>` of a committed snapshot record is permitted after the tree verifies against
  the snapshot. Paths are compared as today, with no PATH lookup.
- **WSL spec:** under the same opt-in, a WSL spec whose distro and Linux binary equal a committed
  WSL snapshot record's `<final path>/<entrypoint>` is permitted without a `wsl://` allowlist
  entry, after `install-helper verify` passes. All other WSL rules of ARM §3.8 stay: user, work
  dir and execution mode.
- A failed verification is `not_permitted` with a class (`file missing`, `file changed`,
  `unexpected file`, `link changed`, `verification error`). The agent also reports it as the
  package's verification state (§5.6).
- Only declared entry points are permitted. Other executables in the snapshot are not.
- **Packages without a script.** A binary package with a descriptor but no script is limited to
  its declared entry points too, natively and in WSL. A package without a descriptor (legacy)
  keeps today's rule: every executable file of its archive. A script-less package installed into
  a distro is startable under the same opt-in, verified by `install-helper verify` against its
  archive file list with today's tree rules (no symlinks). Its record has no snapshot.
- **Off the event loop.** `Permit` runs on the manager's event loop (ARM §5.5, SS §18). A
  `wsl.exe` call, and a cold hash of a multi-GB tree, must not block it. A spec whose package
  needs verification therefore enters a **verifying** pre-admission state, like the WSL UID
  lookup: every check that walks the tree runs off the loop, the stat-only warm check included
  (decided by the user while building: a 200,000-entry tree must not stall the loop on every
  start). An off-loop result counts as **fresh for 30 s** (natively and in WSL). On the loop, right
  before the start, only two things are checked: the deleting mark and the identity of the
  entry-point file (stat identity, size, mtime, ctime against the verified result). Fresh and
  unchanged starts in that loop step; otherwise the spec goes back to verifying (a warm off-loop
  check, then a full one on a cache miss). A delete that begins during verification is therefore
  still caught at start, which keeps SS §19's delete-while-in-use guarantee. A change elsewhere in
  the tree within the 30 s window is caught by the next start's check and by the background
  re-verification (§5.6), not by this start.

The binary inventory lists entry points of snapshot packages: native paths as today, and WSL ones
as `wsl://<distro>/<path>`. The runtime picker therefore offers them. Probing goes through the
same verification first, as SS §18 does today.

### 5.6 The gateway witness

The `installed_packages` entry (SS §19) gains:

- `target` (`native` or `wsl:<distro>`);
- `snapshot_digest`;
- `verification`: last result and time, `ok` or a failure class.

The reported `snapshot_digest` is **recomputed from the tree on disk**, not copied from the
ledger. A background re-verification does this: natively on the prewarm cadence (start, ledger
change, every 10 min), using the hash cache so only changed files are re-hashed; in WSL on the
same cadence, but only while the distro is running (§5.4). A start or probe also updates it. The
gateway stores the digest reported in the install job's `done` result with the job, and compares
each later inventory entry against it. A different digest for the same install job, or
a failed verification, is shown in the portal on the installed package as "state changed". It is
display and audit only; it never permits or blocks a start.

### 5.7 Deletion

Deleting an installed package (SS §19) restores the owner write bit on the tree before it removes
the files: natively directly, in WSL through `install-helper remove`. Removal follows the snapshot
(the recorded entries) rather than the archive file list.

### 5.8 Trust model

An install script, and the package it builds, is trusted **as far as the account it runs as**:
the agent's account natively, `runtime_wsl_user` in WSL, the same trust level every runtime
workload already has (ARM §3.8). A script, or a started entry point, can therefore write
anything that account can write, including the ledger natively, other installed packages and the
WSL helper, and undo the seal. The start check does **not** defend against a malicious package.
Whether a package is trustworthy is decided by the operator, who turns `install_allow_scripts` on
and controls what is uploaded to the storage servers.

What the snapshot, the seal and the start check do guarantee: an installed tree that was changed
after its install, by another account, by an accident or by bit rot, does not start, and the
change is visible in the gateway. The architecture docs and the ADR must state this boundary
plainly, as ARM §3.8 does for WSL. Separate users for scripts and runtimes are out of scope.

## 6. Decided by the user

- Package = files plus a script. Data are verified before the script runs, the state is
  recorded afterwards and kept on the agent with a second copy in the gateway.
- Scripts may use the internet. The storage server as a mirror comes later, as its own project,
  with a hook prepared now.
- WSL packages and their models install into the distro filesystem.
- Scripts are `sh` only, for Linux, macOS and WSL. No native Windows scripts.
- Trust model (a): a script and its package are as trusted as the account they run as (§5.8).
- Approach B: the Linux agent binary as a helper in the distro. Gateway-driven agent updates that
  could maintain the helper come later.

## 7. My calls (please check)

1. A separate local opt-in `install_allow_scripts` (default off), on top of
   `runtime_allow_installed_binaries`.
2. The descriptor lives inside the archive (`op-package.json`), not in portal fields, so the
   gateway cannot change the script or entry points of an ingested package.
3. Only declared entry points may start.
4. The tree is sealed read-only after the snapshot. Verification before each start uses the
   existing hash cache.
5. Symlinks are allowed in snapshot packages, recorded with their target, and targets outside the
   tree are accepted as system files.
6. The script runs at the final path, after a pending rename. A crash mid-script removes the tree
   at reconcile, the one exception to "reconcile never touches the disk".
7. Scripts never run as root. A native agent running as uid 0 refuses scripts.
8. Default script timeout of 2 h, configurable locally. Script log tail shown in the portal.
9. Platform matching in the copy dialog. Legacy packages without a platform stay copyable to
   native targets with a warning.
10. The gateway witness is display and audit only.
11. WSL VM: telemetry, rescans and the inventory never boot it. Only a job or a start for that
    distro may (§5.4).
12. Descriptor entry points limit script-less packages too. Legacy packages keep today's rule.
    Script-less packages are startable in WSL under the opt-in (§5.5).
13. Verification before start runs off the event loop in a "verifying" state. On the loop right
    before the start only the deleting mark and the entry-point file are checked against a result
    at most 30 s old (§5.5; changed by the user while building).
14. The witness digest is recomputed from disk on the prewarm cadence, in WSL only while the
    distro runs (§5.6).

## 8. Left to the builder

- Wire formats and exact names of fields, error codes, migrations and the ADR number.
- The helper's stdin and stdout protocol and argument files.
- The snapshot digest definition, as long as it is deterministic over the sorted entries.
- Portal layout for the target choice, the script log and the "state changed" marker.
- Phasing. A natural cut:
  1. descriptor and platform;
  2. native scripted install, snapshot, seal and permit;
  3. WSL helper and WSL targets (plain and scripted);
  4. gateway witness and portal.
