# Agent-Managed Model Runtime

How the gateway drives model server *processes* on an AI server — the launch
specifications it stores, the admission rules the agent enforces before starting
one, the single router port every managed model is reached through, the lifecycle
an operator sees in the portal, and the timeout budget the whole feature exists
to fix.

This replaces [llama-swap](https://github.com/mostlygeek/llama-swap) with
first-party machinery: the same on-demand behaviour (a request for a cold model
starts it, waits for it to become healthy and then proxies), but with the launch
command, the co-residency rules and the per-GPU VRAM demands held in the gateway
database and edited in the portal (VRAM budgets and a host-wide RAM pool are
detected by the agent itself, §5.1), and with authoritative loaded-state reported
back through telemetry instead of scraped out of a third-party status page.
Classic non-managed applications keep working unchanged on the same server, so a
fleet can migrate one server at a time.

Everything here is **negotiated and additive**. The feature is active for a
server only when the gateway and that server's agent both declare the
`runtime_manager` feature flag; an agent without the flag is byte-identical on
the wire to a pre-feature agent, and a gateway that never sees the flag stores
launch specifications that simply do nothing. Nothing in the routing layer
changed: the resolver sees an ordinary application with ordinary model mappings.

## 1. Overview

```mermaid
flowchart TB
    subgraph gw["Gateway"]
        portal["portal.Service<br/>runtime specs · co-residency<br/>GPU budgets · limits"]
        srv["gateway.Server<br/>PushRuntimeConfig<br/>runtime status registry"]
        db[("agent_runtime_specs<br/>agent_runtime_spec_gpus<br/>agent_coresidency_rules<br/>ai_server_gpu_budgets<br/>server_runtime_reports")]
    end

    subgraph server["AI server host"]
        agent["server-agent<br/>internal/runtime"]
        router["router<br/>one HTTP port<br/>(:router_listen)"]
        m1["model process A<br/>127.0.0.1:ephemeral"]
        m2["model process B<br/>127.0.0.1:ephemeral"]
        gpu["nvidia-smi / rocm-smi"]
    end

    client["AI client"] -->|"inference"| srv
    portal --> db
    portal -->|"notifyRuntimeChanged"| srv
    srv -->|"WS runtime_config frame<br/>(full document + ETag)"| agent
    agent -->|"GET /api/agent/v1/runtime-config<br/>(If-None-Match, poll backstop)"| srv
    agent -->|"GET /api/agent/v1/features"| srv
    agent -->|"telemetry sample:<br/>capabilities · runtimes · loaded_models"| srv
    agent -->|"runtime_report (file mode)"| srv
    srv -->|"proxied inference<br/>(model name in JSON body)"| router
    router --> m1
    router --> m2
    agent -.->|"measured VRAM by PID"| gpu
```

- **Gateway side** (`internal/portal/service_runtime.go`,
  `internal/gateway/agent_runtime.go`, `internal/routing`, `internal/store`):
  the launch specifications and limits, the document assembled from them, the
  push that announces a change, a volatile in-RAM status registry, and the
  portal admin screen.
- **AI-server side** (`server-agent/internal/runtime`, aliased `runtimectl` by
  importers because the package name shadows the standard library's `runtime`):
  the config source, the admission policy, the process manager, the router, the
  agent-local security policy, and the driver that ties them into the agent's
  main loop behind `Deps.RuntimeDriver`.
- **One `Application` row per server, not per model.** The agent exposes a
  single router port; the gateway sees an ordinary application of type
  `server_agent` and dispatches it through the same shared
  `provider.NewOpenAICompatibleClient` used for `vllm`, `llama_cpp`,
  `llama_swap` and `litellm`, because the router speaks the OpenAI-compatible
  dialect.

## 2. Why it exists: the cold-load problem

A long investigation into cold-load and time-to-first-token failures produced
the constraint set this feature is built around. The relevant facts are recorded
in [API Compatibility & Inference](compatibility-and-inference.md); the two that
shape the design are:

- **`Application.timeout_ms` is a total deadline on a non-streaming request,
  never reset by upstream activity.** A non-streaming request that meets a cold
  load longer than the stock 30 s therefore fails reproducibly with
  `502 provider.timeout`. On the gateway's own benchmark streams, the Load among
  them, it sets the first-data budget, and at 30 s against the default 120 s
  idle budget that grants no heartbeat credit: a silent cold start there ends
  at the idle budget ([§12](#12-the-timeout-budget)). This is why the
  `server_agent` application type defaults `timeout_ms` to 600000 (10 minutes)
  — a value a later "consistency" cleanup must not normalise back.
- **The application health probe flips an application unreachable after a single
  failed 3 s cycle.** A model server that blocks its health endpoint during a
  cold load therefore drops out of routing and can never warm up again. Escaping
  that trap is precisely what llama-swap did for the fleet, and it is the
  property the agent's router must preserve.

A long time-to-first-token from a large prefill is the *same* failure class as a
cold load — a silent window with no bytes — not a separate problem, which is why
the router's streaming heartbeats (§4.4) cover both phases.

The gateway-side remedies that need routing intelligence — deadlines computed
from measured `load_time_ms` and prompt-token rate, and the cross-server
double-load fix — are deliberately deferred to a later routing-integration
sub-project. This feature contributes the authoritative loaded-state that work
will consume. The gateway's own benchmark streams need none of it: until their
first event, the router's heartbeats keep them alive up to the larger of the
application's `timeout_ms` and the idle budget ([§12](#12-the-timeout-budget)).
A live translate stream gets no such credit ([Risks & Technical Debt
§11.1](../11-risks-and-technical-debt.md#111-operational-risks)).

## 3. Authority: the gateway specifies, the AI server permits

The full launch specification — binary, argv, environment, working directory,
config files, listen port, health path, timeouts — lives in the gateway database and is
maintained in the portal. What may actually execute is decided **only** on the
AI server, by the agent's own local configuration. The rule is: *the server
operator decides what may run at all; the gateway decides when and how.*

See [ADR-024](../09-architecture-decisions.md#adr-024--managed-runtime-the-gateway-specifies-the-launch-the-ai-server-permits-it).

### 3.1 The agent-local policy

`LocalPolicy.Permit` (`server-agent/internal/runtime/policy_local.go`) applies
three checks, in order, and the asymmetry of the two empty-list defaults is
deliberate:

| Check | Rule | Empty list means |
|---|---|---|
| Binary allowlist | `runtime_allowed_binaries` / `OP_AGENT_RUNTIME_ALLOWED_BINARIES`. `spec.binary` must be absolute (`filepath.IsAbs`) and match an entry **exactly**; non-absolute allowlist entries are skipped when scanning. Only **native** entries count: a `wsl://` entry (§3.8) is never consulted for a native spec, and neither is a malformed or wrong-case one. | **Nothing starts** natively (no native entry). An unconfigured agent refuses every spec — enabling the feature is an explicit act on each host. |
| Work-directory containment | `runtime_allowed_dirs` / `OP_AGENT_RUNTIME_ALLOWED_DIRS`. `filepath.Clean` both sides, then require exact equality or a prefix up to *and including* the separator. A bare entry is already a subtree; `allowedDirBase` accepts a trailing whole-segment wildcard (`<dir>/*` or `<dir>\*`) as an exactly-equivalent synonym by stripping it to `<dir>` before that same check (see §3.1.1). Only native entries count, so a `wsl://<distro>/…` entry confines `wsl` specs (§3.8) and never a native `work_dir`. | **Any `work_dir` permitted** (no native dir entry and `runtime_allow_binary_dirs` off). The directory check is defence in depth behind an already-allowlisted binary, not the primary boundary. |
| Placeholder expansion | §3.2. | — |

Three details are one line away from a bypass and must not be "simplified":
the absolute-path requirement (a relative binary would otherwise resolve through
`PATH`); the exact match plus the empty-list refusal together (a config-file typo
such as `runtime_allowed_binaries: [""]` would otherwise exactly-match an empty
`spec.binary`); and the separator boundary in the containment check (a bare
`strings.HasPrefix` admits `/srv/models-evil` against a `/srv/models` rule).

**An empty `work_dir` runs the child beside its binary (R2).** A spec that sets
no `work_dir` is *permitted* — `effectiveWorkDir` resolves it to
`filepath.Dir(spec.Binary)`, the directory the allowlisted binary lives in, and
the child actually launches there (`cmd.Dir` at exec) and is reported as running
there (the log panel's `ResolvedCommand.WorkDir`). This holds **independent of
`runtime_allowed_dirs`**: the binary is on the exact `runtime_allowed_binaries`
boundary, so its own directory is trusted by construction, and Permit returns
`nil` for an empty `work_dir` before it consults `AllowedDirs` at all — a narrow
`runtime_allowed_dirs` cannot reject the binary's directory. `effectiveWorkDir`
is a pure read at each of the three call sites, never a write-back into
`spec.WorkDir`: `reconcile` diffs the stored spec with `reflect.DeepEqual`, so a
rewrite would read as a changed spec and could trigger a needless restart.

A non-empty `runtime_allowed_dirs` still contains every spec that *does* set a
`work_dir`: such a `work_dir` must sit inside one of the permitted subtrees, or
the spec lands in `not_permitted`. That refusal message names the *setting* and
the *count* of configured paths, never the paths themselves, because the text
travels to the gateway as `last_error.message` and the allowlist is the agent
operator's local filesystem layout. "Make the error more helpful by listing the
allowed directories" leaks it.

There is no shell interpreter anywhere on this path: the agent `exec`s directly
with an argv array, as an unprivileged user, in its own process group on unix.

A second, equally local way to permit a binary exists for binaries the agent installed
itself through a verified copy job: the opt-in `runtime_allow_installed_binaries`, bound to the
install ledger's hashes of the whole package (or its snapshot, for a package built by an install
script), limited to declared entry points, and verified off the event loop before a start (§3.1.4). With it
off, everything above holds unchanged.

#### 3.1.1 Wildcards in `runtime_allowed_dirs` are subtree synonyms, not a glob

`withinDir` already makes a **bare** entry mean "the directory itself and
everything strictly beneath it". A trailing whole-segment wildcard — `<dir>/*`
or `<dir>\*` — is therefore not a new capability; it is an **exactly
equivalent** spelling that an operator naturally reaches for ("`c:\llama_cpp\*`
= der Ordner und alle Unterordner"). `allowedDirBase`
(`server-agent/internal/runtime/policy_local.go`) strips that trailing
separator-plus-`*` from the entry and hands the concrete base to the unchanged
`withinDir`. Both separators are recognised on every GOOS, deliberately: this
is a Windows deployment and CI runs no Windows job, so the backslash form is
handled — and unit-tested — on the Linux runner (`TestAllowedDirBase`).

It is emphatically **not** a glob, and that is the security decision:

- The untrusted `work_dir` is never matched against a wildcard. There is no
  glob engine. `allowedDirBase` only ever **shortens the trusted operator
  config entry**; the candidate still flows through `filepath.Clean` and the
  separator-boundary check in `withinDir`. A `*` never participates in
  matching, so it can never swallow a separator to jump levels — `c:\llama_cpp\*`
  rejects `c:\llama_cpp\..\windows` and the sibling `c:\llama_cpp_evil`, exactly
  as a bare `c:\llama_cpp` does.
- A `*` that is not a whole trailing segment (`/srv/models*`, `a/*/b`, `**`) is
  left verbatim, so it stays an ordinary path character and matches nothing
  useful — `/srv/models*` does **not** permit `/srv/models-evil`.
- A bare `*` reduces to `""`, which `withinDir` treats as "permits nothing"
  (fail closed), never the whole filesystem.

Mid-path globbing, and any convention where `**` would mean a subtree, are
explicitly not supported: the operator's only need is a trailing star standing
for the subtree, which the bare entry already delivers, and a real glob would
move containment off the audited `withinDir` for a capability nobody asked for.
`runtime_allow_binary_dirs` (§3.1.2) reuses this same `withinDir` subtree check,
so the auto-added binary directories and the wildcard entries agree on semantics
by construction.

#### 3.1.2 `runtime_allow_binary_dirs` auto-allows each binary's parent directory

The agent config toggle `runtime_allow_binary_dirs` /
`OP_AGENT_RUNTIME_ALLOW_BINARY_DIRS` (a bool, **no flag form**, same
operator-only provenance as the two allowlists) treats each
`runtime_allowed_binaries` entry's **parent directory** as an allowed `work_dir`
prefix without the operator also listing it in `runtime_allowed_dirs`. It is
consumed inside `Permit`, after the explicit `AllowedDirs` loop: for each
absolute allowed binary, `withinDir(spec.WorkDir, filepath.Dir(binary))`. A
non-absolute allowlist entry contributes no directory (it can never permit a
binary, so it must not widen the work-dir set either), and `AllowedBinaries` is
guaranteed non-empty at that point because the empty-allowlist gate returned
early, so the toggle always has at least one directory to add.

Because those auto-added directories are plain paths handed to the **same**
`withinDir` that the explicit `runtime_allowed_dirs` entries use (§3.1.1), R3 and
R4 agree on containment by construction — a binary directory permits its subtree
and rejects a separator-boundary sibling exactly as an explicit entry does.

**Composition (R2/R3/R4).** The three are orthogonal and funnel through the one
audited primitive:

- **R2 stands alone.** An empty `work_dir` returns `nil` at the top of Permit's
  work-dir section, before any `AllowedDirs`/`AllowBinaryDirs` logic; the
  binary's own directory is trusted by `runtime_allowed_binaries` and needs no
  auto-allow plumbing to pass.
- **R3 governs a non-empty `work_dir`** that sits under a binary's parent
  directory; it enlarges the effective allowed set.
- **R4 governs how each `runtime_allowed_dirs` entry is matched**;
  `allowedDirBase` normalises the trusted entry and `withinDir` does the
  untrusted-candidate containment.

All three leave `withinDir` and its symlink/TOCTOU acceptance exactly as audited;
`runtime_allowed_binaries` (exact, absolute match) remains the real boundary and
work-dir containment stays defence in depth.

**Footgun, intended:** turning `runtime_allow_binary_dirs` on while
`runtime_allowed_dirs` is empty flips work-dir handling from permissive (any) to
restrictive (the binary subtrees, plus R2's empty case) — the same flip adding
the first `runtime_allowed_dirs` entry causes.

#### 3.1.3 `runtime_allowed_log_dirs`: which files the agent may read

A spec may name log files for the agent to tail (`log_files`,
[§14.9](#149-log-files)). That is the first time the agent **reads a file the
gateway chose**, so the path policy for it is a security boundary, not the
defence in depth that `work_dir` containment is
([ADR-121](../09-architecture-decisions.md#adr-121--the-agent-may-read-files-the-gateway-names-under-these-rules)).
The gateway names a path; the agent alone decides whether it may open it
(`server-agent/internal/runtime/logfile_policy.go`).

**The allowed roots.** A declared file is tailable only strictly below one of
these (`strictlyWithinDir`: a root itself is never a file):

- the instance's own `${CONFIG_DIR}`, `<config_files_dir>/<spec-id>` or
  `…/<spec-id>#<k>` (`instanceConfigDir`), always;
- an entry of `runtime_allowed_log_dirs` / `OP_AGENT_RUNTIME_ALLOWED_LOG_DIRS`
  (`config.Config.RuntimeAllowedLogDirs`, handed to `LocalPolicy.AllowedLogDirs`).
  It is agent-local like the other allowlists: file or environment, **no flag
  form**, never gateway-supplied. Its entry syntax is `runtime_allowed_dirs`'s
  (a bare entry or a trailing `/*` / `\*` is the subtree, `allowedDirBase`);
  `nativeLogRoots` drops a relative entry, the empty base of a bare `*` and a UNC
  base, and the agent logs a startup warning for a relative entry
  (`allowlistEntryWarning`, `isAbsoluteLogDirEntry`). `wsl://` entries are
  split off for `wsl` specs (§3.8).

**Empty means `${CONFIG_DIR}` only.** `runtime_allowed_dirs` is deliberately not
reused: empty there means *any* `work_dir`, which here would mean *any file*,
and a work dir is only defence in depth behind an allowlisted binary, while
this list is the boundary itself.

**The lexical half** (`LocalPolicy.resolveLogFile`) expands the path with the
non-secret placeholders only (`expandNonSecretText`, surface
`surfaceLogFilePath`; `${API_TOKEN}` and every `${AGENT_ENV…}` spelling are
errors, and `${CONFIG_DIR}` keeps its native separators), then refuses: a UNC
or device path in either spelling (`hasTwoLeadingSeparators`), a path that is
not absolute, anything under `/proc`, `/sys` or `/dev` (`underPseudoFS`), a path
outside every root, and, for a Windows path, a reserved device name, an
alternate data stream, or a name ending in a dot or space below the root
(`windowsNameRefused`). The part below the matched root must be
`filepath.IsLocal`, so a `..` cannot climb out.

**The anchored half** (`openLogFile`) is what makes containment hold against a
server that controls the files. The open goes through an `os.Root` at the root
the path matched (`openLogRoot`), and the relative rest is opened **inside** it
(`openInRoot`). `os.Root` walks one component at a time from the root's handle:
it follows a symlink only while the link stays below the root, refuses an
absolute link (even one that points inside the root), a junction (its target is
absolute), and a `..` that climbs out, so a parent directory swapped for a link
mid-walk cannot lead outside. Only the matched root is open, so a link from one
allowed root into another is refused too (fail closed). The instance's
`${CONFIG_DIR}` counts as a root only while it is a **real directory chain**
below `config_files_dir`: `openInstanceRoot` opens the base and walks down on
directory handles, refusing a symlink, junction or other reparse point
(`openRealSubdir`, `isRealDir`), so a server that replaces its own instance
directory with a link to `/etc` gets a refusal, not a new root. The platform
open never blocks (`O_NONBLOCK|O_NOCTTY` on Unix, cleared once the descriptor
is a regular file) and accepts only a regular file (a pre-open `Root.Stat` and
the descriptor's `fstat` on Unix; `GetFileType` `FILE_TYPE_DISK` plus the stat
on Windows). On Windows `Root.OpenFile` opens with
`FILE_SHARE_READ|FILE_SHARE_WRITE|FILE_SHARE_DELETE`, so the tail never stops
the server from writing, renaming or deleting its log.

**Hard links.** An inside name of an outside file passes every walk, so after
the open `bindOpenedLogFile` requires the descriptor's link count to be exactly
1 (`openedLinkCount`: `Nlink` on Unix, `NumberOfLinks` on Windows) and then
observes the name **once more** through the same root (`statLogFileName`): it
must be the same file as the descriptor (`os.SameFile`; volume serial and file
index on Windows), a regular file, with one link. A file with more than one
link is refused. The residual window is stated in `openLogFile`'s doc: the
lookup of the last component and the read of its link count are separate steps
(inside the kernel on Unix, two calls on one handle on Windows), so a name can
change between them. Exploiting it needs a server that can create and remove a
hard link to an outside file it could not read itself (macOS, or Linux without
`fs.protected_hardlinks`).

**Outcomes.** A name that is missing, or that is removed, rotated or replaced
between the open and the binding, is `errLogFileVanished`, an
`fs.ErrNotExist` that the tailer retries like a file not created yet. An escape,
a second link or a file that is not regular wraps `errLogFileNotPermitted`.
Every refusal that leaves the agent names the setting
(`logFileSettingNames`) and a count of roots, **never a path**; the paths go to
the agent's own log (`slog.Warn`), the rule of every policy refusal (§3.1). The
policy runs on **every** open, including the probe of every poll and the reopen
after a rotation (§14.9), because the file behind the name can change.

**What was not run.** The Windows half (`logfile_open_windows.go`, and the tests
in `logfile_policy_windows_test.go`, which build only on Windows) compiles and
passes `GOOS=windows go vet`, but CI has no Windows job and none of it has run on
a Windows host yet: the share mode, the junction and reparse-point refusals,
`NumberOfLinks` and `FILE_TYPE_DISK` are proven only by reading the Go standard
library's `os.Root` implementation and the Win32 documentation. The lexical
Windows rules (`windowsNameRefused`, `windowsDirKey`, `relWithinWindowsDir`) are
pure string logic and are tested on Linux.

#### 3.1.4 `runtime_allow_installed_binaries`: installed binaries under the local opt-in

A binary that the agent installed itself through a verified copy job
([Storage Servers §16-§19](storage-servers.md#17-the-install-ledger)) may start without a
`runtime_allowed_binaries` entry when the operator turns on
`runtime_allow_installed_binaries` / `OP_AGENT_RUNTIME_ALLOW_INSTALLED_BINARIES` (bool, file or
environment only, **no flag form**, default off), the same operator-only provenance as the two
allowlists
([ADR-137](../09-architecture-decisions.md#adr-137--installed-binaries-run-only-under-the-agent-local-opt-in-bound-to-the-ledger-hashes-of-the-whole-package-and-re-verified-before-every-start)).
`main` sets `LocalPolicy.InstalledBinaries` (an `InstalledBinaryVerifier`, implemented by
`*install.Ledger`; `runtime` does not import `install`) only when the opt-in is on **and**
`install_binaries_dir` is set **and** the install ledger opened; otherwise it is nil and
`Permit` is exactly what it was, byte for byte in its messages.

**`Permit` for a native spec**, in order:

1. An empty native allowlist **with no verifier** refuses everything (unchanged message).
2. `spec.binary` must be absolute (checked before the verifier is ever asked).
3. An exact allowlist match permits the binary; the verifier is not consulted.
4. Otherwise, with no verifier, the ordinary `is not in the allowed-binaries list` refusal.
   With one, `permitInstalled`: on Windows a binary that does not end in `.exe` (ASCII case
   insensitive) is "not installed", because `os/exec` would re-resolve an extension-less name to
   another file and a `.bat` or `.cmd` runs through `cmd.exe`; then `CheckInstalledEntrypoint`,
   the only verifier call made on the event loop: not installed (not an entry point of a
   committed record, or its package is being deleted) is the same not-in-the-list refusal (an
   operator who never installed anything sees what they always saw); an entry point that is no
   longer the file the last off-loop check saw, no such result, or a result whose check ended more
   than 30 s ago (`installedVerifyFreshness`) is `ErrVerificationCold` (`ErrEntrypointChanged`
   for the first), which is **not a refusal** (below); a failure is `runtime: installed binary
   failed verification (runtime_allow_installed_binaries): <class>` with the class `file
   missing`, `file changed`, `unexpected file`, `link changed`, or `verification error` for any
   error without a known class (the verifier's own wording never passes through, so no path can
   leak); a fresh, unchanged result permits.
5. The RPC member rule ([§3.6](#36-rpc-cluster-members-and-heads)) and the work-directory rules,
   unchanged, except that a verified installed binary's directory counts like an allowlisted
   binary's: R2 runs an empty `work_dir` in the package directory, and with
   `runtime_allow_binary_dirs` (§3.1.2) the verified binary's parent joins the allowed set (only
   that spec's binary; `Permit` enumerates no other ledger entry).

What "verified" means (the path's canonical spelling, the same file and directories as
recorded, a package tree with no unlisted file or link, every file's size and SHA-256) is
described in [Storage Servers §18](storage-servers.md#18-installed-binaries-the-local-opt-in).
The manager executes exactly the verified string: `startProcess` reads the same `st.spec` that
`Permit` checked, in the same event-loop turn, with no `LookPath` or symlink resolution in
between; a file swapped in that window is the same time-of-check residual an allowlisted binary
has, and every later start verifies again. The check therefore holds only while the install
directories are writable by the agent's account and administrators alone; on Unix the agent warns
at start about a group- or world-writable one, on Windows the operator must set the ACL
([Storage Servers §18](storage-servers.md#18-installed-binaries-the-local-opt-in)). The verification covers the binary and its package
directory, nothing more: `spec.Env` (`LD_LIBRARY_PATH`, `LD_PRELOAD`, `DYLD_*`) and a spec-set
`work_dir` (on the Windows DLL search path) can still make the process load other code, exactly
as for an allowlisted binary.

**Only declared entry points.** For a package with `op-package.json` (an install package,
[Storage Servers §20](storage-servers.md#20-install-packages-descriptor-scripts-and-snapshots)) only its declared entry points may start, and one that declares
none has nothing startable; a legacy package (no descriptor) keeps
"every executable file of the archive", and a snapshot package (built by an install script) is
verified against its snapshot instead of the archive file list.

**The event-loop bound: no package walk on the loop.** `Permit` runs on the manager's event loop
and costs one `Lstat` of the entry point there, never a walk of the package and never a hash
([ADR-139](../09-architecture-decisions.md#adr-139--install-packages-run-an-sh-script-at-the-final-path-under-a-local-opt-in-are-sealed-and-snapshotted-and-are-verified-off-the-event-loop-wsl-targets-use-the-linux-agent-binary-as-a-stateless-helper)). An installed binary without a fresh, unchanged result is held back by
`heldForInstalledVerify` (`manager.go`) before admission, the way the WSL UID lookup holds a
spec: `waitingOnVerify`, `decidedTurn` 0, its state untouched, no error recorded, nothing evicted.
`requestInstalledVerify` (`proc_control.go`) starts at most one check per binary, however many
instances wait for it, on a goroutine **not** tracked by the manager's WaitGroup (a cold check
reads the whole package and cannot be cancelled, and `Close` must not wait for it; its answer is
dropped once the owner stopped): natively the stat-only warm check (`CheckInstalledBinaryWarm`,
hashes from the ledger's cache, cold for any file the cache does not cover), then on a cold answer
the full `VerifyInstalledBinary`, skipped while the manager closes; for a WSL spec
`VerifyInstalledWSL` (§3.8). The answer returns as `cmdInstalledVerified`
(`handleInstalledVerified`): a failure refuses every waiting instance `not_permitted` with the
class; a success wakes admission, whose ask runs `Permit`'s entry-point check, the deleting mark
included, in the turn that starts the process, so a delete that began during the check still
refuses the start (the delete-while-in-use guarantee of
[Storage Servers §19](storage-servers.md#19-installed-packages-and-their-deletion) holds). If that
ask finds the entry point changed again, one more check runs, and a second change in a row is
refused as `file changed`, so an entry point that keeps changing cannot keep an instance verifying
forever. A **burst** instance does not wait: it is refused with `ErrInstanceNoCapacity` while the
check starts anyway, so the next attempt finds the cache warm. Freshness is measured from the end
of the check, so a check longer than 30 s still lets its start go, and a result more than 30 s in
the future does not count. A change elsewhere in the tree inside the 30 s window is caught by the
next start's check and by the background re-verification, not by this start. The waiting
instance's admission timeout keeps running, so a slow first verification of a large cold package
can time the request out; the next one finds the cache warm.

**Binary inventory.** With the opt-in on, the inventory's entries are the allowlist plus the
ledger's entry points under the install binaries directory, and the `wsl://` entry points of
packages installed in a distro (see [Binary inventory](#binary-inventory)).

### 3.2 Placeholders, and why no secret enters the gateway

A spec's `env` values are **referential placeholders** resolved on the AI
server, e.g. `{"HF_TOKEN": "${AGENT_ENV:HF_TOKEN}"}`. The value stays on the AI
server, so the system-wide no-plaintext-secrets rule needs no new exception:
nothing here gives the gateway a model secret to store. The accepted cost,
stated plainly: the secret must already exist on the AI server, and the portal
cannot set it. Two channels can still carry a **resolved** value upward, both
arising on the agent side and both stated in §8.3: a **literal** secret written
into `args` rather than referenced as `${AGENT_ENV:NAME}`, and a child that
prints its own argv or environment into the output that
`last_error.stderr_tail` samples. Since agent 0.26.0 the second is narrowed, not
closed: literal occurrences of the generation's own resolved secrets are masked
in the output before it is retained
([below](#resolved-secrets-are-masked-in-the-output-too-agent-0260)). The third
place a resolved value could have
travelled — the launch command the log stream reports — masks every
placeholder-derived value by recorded provenance instead
([§14.7](#147-the-resolved-command-what-actually-ran)).
See [ADR-027](../09-architecture-decisions.md#adr-027--model-secrets-never-enter-the-gateway).

Exactly seventeen placeholders are resolved, in both `args` and `env` values — all but
the two secret-bearing ones, `${AGENT_ENV:NAME}` and `${API_TOKEN}`, also in a
spec's config-file content ([§3.5](#35-config-files-the-agent-writes-before-it-launches-the-child)):

- `${PORT}` — an exact match substitutes the child's listen port.
- `${MODEL}` — an exact match substitutes the spec's **`upstream_model`**: the
  **application-side** model name, i.e. the owning mapping's `app_model_name`,
  *not* the gateway-facing `model` (`gateway_model_name`). That distinction is
  the whole point of the placeholder — it is what the model server itself calls
  the model, so `["--alias", "${MODEL}"]` or
  `/srv/models/${MODEL}/weights.gguf` name the thing the child expects. An
  **empty `upstream_model` while `${MODEL}` is used is a hard error**, on the
  same reasoning as a missing variable; a spec that never mentions the
  placeholder is unaffected. The gateway-facing name has no placeholder: it was
  not asked for, and a second token would have to be named so neither reading is
  ambiguous (`${GATEWAY_MODEL}`, never `${MODEL_NAME}`).
- `${HOST_GPU_IDS}` — an exact match substitutes the spec's own declared GPU
  indices **as the host sees them**, in the operator's declared order,
  deduplicated, comma-separated (`"2,5"`). It is the manual escape hatch beside
  `set_visible_devices`
  ([§3.3](#33-set_visible_devices-turning-the-gpu-list-into-an-enforcement)):
  an operator on a runtime the agent has no vendor mapping for writes
  `{"ONEAPI_DEVICE_SELECTOR": "level_zero:${HOST_GPU_IDS}"}` themselves rather
  than hand-copying the index list into a second place where it can drift from
  the GPU rows that drive admission. **The name carries the invariant on
  purpose**: these are *host* indices, and the child renumbers from zero, so
  the same digits mean different cards on the two sides of the `exec` boundary
  — a token called `${GPU_IDS}` would have read as either. Using it on a spec
  that declares **no** GPUs is a hard error, on the same reasoning as an empty
  `upstream_model`: substituting `""` produces an empty visibility value, and
  an empty visibility value does not mean "no restriction", it means *nothing
  is visible*. **Declared order, not sorted**: the store persists an explicit
  `agent_runtime_spec_gpus.position` column (migration 73) and reads the rows
  back `order by position, gpu_index`, so `spec.GPUs` arrives in the order the
  operator set in the portal, and that order is what reaches this list.
  Deduplicated (first occurrence wins) because CUDA stops parsing the list at
  the first repeated entry, so `1,1,2` would silently yield one visible device
  rather than three. Host indices are vendor-local (NVIDIA 0 and AMD 0 are both
  `0`), so the token, and `${HOST_GPU_IDS_MAIN_LAST}` below, is refused for a
  spec whose GPUs span NVIDIA and AMD ([§3.10](#310-mixed-vendor-gpu-hosts)).
- `${HOST_GPU_IDS_MAIN_LAST}` — an exact-match sibling of `${HOST_GPU_IDS}`: the
  same declared, deduplicated host index list with the **first** entry (the main
  card) moved to the **end** (`2,0,1` declared → `"0,1,2"`; one GPU renders
  itself). It exists for an engine that takes host card numbers with its main card
  last — Strata's config `gpu` (`"gpu": "${HOST_GPU_IDS_MAIN_LAST}"` in `strata.json`), whose stage order is `[helper…, main]`
  ([ADR-111](../09-architecture-decisions.md#adr-111--strata-one-type-string-for-an-application-and-a-runtime-spec-a-main-last-gpu-placeholder-and-an-opt-in-windows-job-object-process-tree)) — while the
  operator keeps the portal convention that the first GPU row is the main one. The
  same empty-set refusal as `${HOST_GPU_IDS}`, on the same reasoning. It is
  generic, not Strata's: the name says what it renders. It resolves in config-file
  content too, and ships behind the `runtime_gpu_main_last` flag
  ([§7](#7-feature-negotiation), agent 0.21.0): an older agent passes it through
  literally, so the portal warns when a spec uses it against an agent that has not
  declared the flag.
- `${CUDA_DEVICES}` / `${VULKAN_DEVICES}` / `${METAL_DEVICES}` — exact-match
  siblings of `${HOST_GPU_IDS}` that render the same ordered/deduplicated index
  list as llama.cpp `--device` names instead of bare host indices:
  `<prefix><localIndex>` per GPU, prefix `CUDA`, `Vulkan` or `MTL` (llama.cpp's
  own Metal device name is `MTL`, not `Metal`). `["--device",
  "${CUDA_DEVICES}"]` on a spec declaring GPUs `[3, 2]` yields
  `--device CUDA3,CUDA2` — the operator's order, not ascending. Same empty-set
  refusal as `${HOST_GPU_IDS}`, on the same reasoning: a spec declaring no GPUs
  is a hard error rather than an empty `--device` value. `${CUDA_DEVICES}` and
  `${METAL_DEVICES}` are refused for a spec whose GPUs span NVIDIA and AMD, like
  `${HOST_GPU_IDS}`. **`${VULKAN_DEVICES}` names the renumbered `Vulkan0..k-1`
  in declared order whenever the agent injected `GGML_VK_VISIBLE_DEVICES`** (a
  `vulkan` spec with `set_visible_devices` in `env` mode whose cards' Vulkan
  ordinals the agent knows, [§3.3](#33-set_visible_devices-turning-the-gpu-list-into-an-enforcement)):
  then the child's `Vulkan0` is exactly the first declared card. Without that
  injection it renders the declared host indices, and on a host with NVIDIA and
  AMD GPUs it is refused instead (`runtime.vulkan_visible_devices_required`,
  [§3.10](#310-mixed-vendor-gpu-hosts)), because there a host index names no
  reliable Vulkan device. **On the paths that render host indices the number is
  still the backend's own enumeration, not the host/PCI GPU index**: Vulkan and
  Metal enumerate their devices independently of the host, so `Vulkan0` or
  `MTL0` is not guaranteed to be the same physical card as host GPU 0 — an
  operator relying on these placeholders verifies the mapping with llama.cpp's
  own `--list-devices` output. (CUDA without `CUDA_VISIBLE_DEVICES` set
  happens to match the host's own order, but that is llama.cpp's CUDA backend,
  not a guarantee this agent makes.) `${METAL_DEVICES}` additionally only does
  anything useful against a **macOS** host running a llama.cpp build compiled
  with multi-device Metal support — the portal shows a hint when the placeholder
  is used against a non-macOS agent, since stock llama.cpp Metal builds expose
  one device.
- `${RPC_SERVERS}` — an exact match, **cluster heads only**: the comma-joined
  endpoint addresses of the head's `cluster.endpoints`, in the operator's member
  order (`100.64.0.5:26001,100.64.0.6:26001`). The gateway resolves the
  *configured* membership, never liveness, into the wire field and the agent
  substitutes it, so a literal `${RPC_SERVERS}` can never reach a child. On a
  spec that is not a head it is a hard error.
- `${RPC_DEVICES}` — an exact match, heads only: `RPC0,RPC1,…,RPC(n−1)`, n
  being the sum of the endpoints' `device_count`. A member exposing k devices
  takes k consecutive names in `--rpc` order, which is why the count is part of
  the wire and the agent verifies it against the member's startup banner
  ([§3.6](#36-rpc-cluster-members-and-heads)). An error on a non-head, and when
  the endpoints declare no devices.
- `${DEVICES}` — an exact match, any spec: on a head the RPC devices first,
  then the spec's local GPUs in declared order (`RPC0,RPC1,CUDA3,CUDA2`); on any
  other spec the local GPUs only. The prefix is the spec's `device_backend`
  (`auto` by default, resolved per spec from the vendors of its own GPUs, §3.3),
  and the local names are the spec's device plan's: renumbered from 0 when the
  agent injected the visibility variable that governs that backend
  (`CUDA_VISIBLE_DEVICES` for CUDA, `ROCR_VISIBLE_DEVICES` for ROCm,
  `GGML_VK_VISIBLE_DEVICES` for Vulkan), else the declared host indices. A
  plan the agent refuses (§3.3) refuses the token with the plan's code. A head
  without GPUs renders only its RPC devices; a non-head without GPUs is a hard
  error, on the same reasoning as `${CUDA_DEVICES}`. RPC devices come first
  because llama.cpp puts the output layer on the **last** device and `--fit`
  fills devices back to front, so "RPC first, local last" keeps the output layer
  local.
- `${FIRST_LOCAL_DEVICE}` — an exact match, any spec: the first local GPU in
  declared order, for flags that take exactly one device (`-mmdev`, whose
  default would otherwise be the first listed device, `RPC0`). On a head
  without GPUs it falls back to the first RPC device; on a non-head without GPUs
  it is a hard error.
- `${CUDA_FIRST_DEVICE}` / `${VULKAN_FIRST_DEVICE}` / `${METAL_FIRST_DEVICE}` —
  the first GPU in declared order, rendered like the matching `${…_DEVICES}`
  sibling with an **explicit** prefix (`CUDA3` for GPUs `[3, 2]`; `Vulkan0`
  under an injected `GGML_VK_VISIBLE_DEVICES`), with the same refusals. Without
  GPU rows it is a hard error.
- `${CONFIG_DIR}` — an exact match substitutes the **absolute per-instance
  directory the agent writes the spec's config files into**,
  `<config_files_dir>/<spec-id>` for instance 0 and
  `<config_files_dir>/<spec-id>#<k>` for instance k ≥ 1 of a replicable spec
  ([§3.5](#35-config-files-the-agent-writes-before-it-launches-the-child), issue #257, §6.1):
  `["--config", "${CONFIG_DIR}/server.json"]`. It is a plain path the agent
  chose, **not a secret**: it records no secret span, and the reported launch
  command ([§14.7](#147-the-resolved-command-what-actually-ran)) shows the
  resolved path. It resolves in `args`, `env` **and** config-file content, so a
  multi-file config can name a sibling by absolute path. It resolves whether or
  not the spec carries any files, because it is only a path — the directory
  exists once a launch has written something into it — and it has no
  empty-value refusal, since the base directory has a non-empty default.
- `${AGENT_ENV:NAME}` — resolved from the agent's own process environment. A
  **missing variable is a hard error naming the variable**, never a silent empty
  substitution.
- `${API_TOKEN}` — **exact match only**, like `${MODEL}`/`${HOST_GPU_IDS}`/the
  three device placeholders: it does not join the `PORT`/`AGENT_ENV` near-miss
  group below, so a near-miss such as `${API_TOKENS}` is not resolved and
  passes through as literal text. It substitutes the **decrypted upstream
  token** the gateway resolved for this spec's `api_token_mode` and pushed in
  the wire `Spec.api_token` field — **not** a value read from the agent's own
  environment, so it is deliberately **not** folded into the `${AGENT_ENV:…}`
  branch even though both carry secrets: `${AGENT_ENV:NAME}` calls `getenv`,
  this reads a field the gateway put on the wire, and the two must not be
  conflated. `${API_TOKEN}` with an **empty** resolved token — mode `off`,
  mode `app` against an application with no token, or a gateway-side decrypt
  failure — is a **hard launch error**, on the same reasoning as a missing
  `${AGENT_ENV:NAME}` variable: never a silent empty substitution. Like
  `${AGENT_ENV:NAME}`, it records its **own** secret span at the point of
  substitution (label `${API_TOKEN}`) so the reported launch command masks it
  ([§14.7](#147-the-resolved-command-what-actually-ran)) — new code, not a
  reuse of the `${AGENT_ENV}` span path, because the two provenances must
  never be conflated in a log frame either. Valid in **Env values
  (recommended) and in Args** — the portal shows a prominent, non-blocking
  warning when it lands in Args, since a value there is readable via the
  process listing (`ps aux`, `/proc/<pid>/cmdline`) and may be echoed by the
  model server's own startup log, neither of which the agent's masking can
  reach. See the token modes and the full security posture below, and
  [ADR-035](../09-architecture-decisions.md#adr-035--the-gateway-owns-the-runtime-spec-upstream-token)
  for the decision.

**Renumbering, and which tokens never renumber.** Under `set_visible_devices` in
`env` mode the child sees only its visible devices, numbered from 0. The
generic `${DEVICES}` and `${FIRST_LOCAL_DEVICE}` therefore render the local part as
`<prefix>0 … <prefix>(k−1)` (declared order) **when the agent actually injected
a visibility variable that governs the resolved backend**
(`CUDA_VISIBLE_DEVICES` for `CUDA`, `ROCR_VISIBLE_DEVICES` for `ROCm`). Otherwise
they render the declared host indices, as `${CUDA_DEVICES}` does: in `args` mode,
when no variable is injected (Apple), and always for `Vulkan`, `SYCL` and `MTL`,
which enumerate independently of those variables. The **explicit** tokens
(`${CUDA_DEVICES}`, `${CUDA_FIRST_DEVICE}` and their Vulkan and Metal siblings)
**never renumber**, in any mode. The backend's own enumeration order versus the
host index is a documented limitation of all of them (§3.6).

The seven cluster and generic tokens are exact-match like their siblings, carry
the same accepted cost (a typo reaches the child as literal text), and are
understood by every agent that declares `rpc_cluster`; an older agent passes
them through literally, which is why a head is only ever pushed to an agent that
declares it (§3.6).

Everything else passes through byte-for-byte so a model server's own templating
syntax survives — *except* a near-miss, which is a hard error: if the
upper-cased inner text has the **prefix** `PORT` or `AGENT_ENV`, the token is
refused by name (`${PORTX}`, `${PORT_1}`, `${port}`, `${AGENT_ENVV:…}`,
`${AGENT_ENV:}`). The accepted consequence is that `${PORT_RANGE}` is refused
rather than passed through: in this position it is far more likely a typo of
`${PORT}` than genuine templating.

**`MODEL` and `HOST_GPU_IDS` are deliberately absent from that prefix list**,
and the asymmetry is a decision, not an oversight. The near-miss rule's own justification is that
nothing plausible starts with `PORT` or `AGENT_ENV` except an attempt at those
placeholders — and that reasoning does not transfer: `${MODEL_PATH}`,
`${MODELS_DIR}`, `${MODEL_ID}` and `${MODEL_NAME}` are all plausible tokens an
operator wants handed to a model server that templates them itself, so a prefix
rule on `MODEL` would reintroduce, under a new name, exactly the defect fixed
when a containment rule on `PORT` wrongly refused `${TRANSPORT}`,
`${EXPORT_DIR}` and `${IMPORT_PATH}`. The accepted cost, stated so it is not a
surprise: a typo (`${MDOEL}`) or the wrong case (`${model}`) reaches the child
as literal text rather than erroring — the cheaper of the two mistakes, since an
over-eager refusal breaks specs that work while a literal pass-through breaks
only a spec that was already wrong. `HOST_GPU_IDS` inherits that rule for the
same reason (`${GPU_IDS_FILE}`, `${HOST_GPU_IDS_JSON}`), with the same accepted
cost: `${GPU_IDS}` — the shorter name this token deliberately does *not* use —
reaches the child as literal text. `HOST_GPU_IDS_MAIN_LAST` is matched exactly as well (the
near-miss `${HOST_GPU_IDS_MAIN_LAS}` passes through literally). `CUDA_DEVICES`, `VULKAN_DEVICES` and
`METAL_DEVICES` are exact-match only for the identical reason and carry the
identical accepted cost, and so is `CONFIG_DIR` (`${CONFIG_DIR_X}` is a plausible
pass-through token): a typo such as `${CONFIG_DIRECTORY}` reaches the child as
literal text.

`${MODEL}` and `${HOST_GPU_IDS}` need **no feature flag**
([ADR-025](../09-architecture-decisions.md) negotiation), and that was checked
rather than assumed. The silent failure mode is real — an agent that does not
know a token passes it through as literal characters instead of failing loudly
— but no such agent can exist in the field: `runtime_manager` and both
placeholders ship in the same unreleased `0.2.0`, so every agent that can run a
spec at all understands them. The same argument covers `set_visible_devices`:
an agent that did not know the field would ignore it and silently run
unconstrained, but no such agent exists.
`agent.Features` is append-only and an entry can never be removed, so a flag
whose intersection is true from the day it ships is permanent dead weight. The
branch's single `0.2.0` bump covers this change; no further bump (`Version` is
per shipped change, not per commit).

**That argument does not transfer to `${CUDA_DEVICES}`/`${VULKAN_DEVICES}`/
`${METAL_DEVICES}` or to `visible_devices_mode`.** They ship two releases
later, behind the `gpu_selection` flag ([§7](#7-feature-negotiation)), precisely
*because* already-deployed agents that support `runtime_manager` but predate
them genuinely exist in the field — the "no such agent can exist" premise
above is what makes `${MODEL}`/`${HOST_GPU_IDS}` the exception, not the rule.
`${CONFIG_DIR}` is in the same position and ships behind the
`runtime_config_files` flag ([§7](#7-feature-negotiation)): an agent that
predates it passes the token through as literal text.

Four properties of that one pass are load-bearing, and each has a wrong
implementation that shipped once:

1. **Prefix, not containment.** `strings.Contains(inner, "PORT")` rejects every
   legitimate `${TRANSPORT}`, `${EXPORT_DIR}`, `${REPORT_INTERVAL}`,
   `${MY_AGENT_ENVIRONMENT}`.
2. **Classify against the original text, inside the single substitution pass.**
   Scanning the *substituted result* misclassifies a resolved secret whose value
   happens to contain `${…}` — a JSON blob or a connection string — and echoes a
   literal fragment of that secret into the error message.
3. **Non-recursive.** A resolved value's own `${…}` content is never re-scanned.
4. **No error path formats a value.** Errors name an argument *index*, a
   variable *name*, a binary path, a `work_dir` or the malformed token — never
   the content, because the caller cannot know which arguments are sensitive.
   `expand arg 3: required agent environment variable "HF_TOKEN" is not set` is
   the shape.

Two namespaces are refused rather than resolved:

- **`${AGENT_ENV:OP_AGENT_*}`** — refused before `getenv` is consulted. Without
  it a portal-authored spec could read `OP_AGENT_TOKEN`, the bearer token that
  authenticates the certificate endpoint which issues a private key, and the
  spawned child could then act as that agent.
- **A spec `env` key naming any base variable** (the six below), in **any**
  capitalisation — refused unconditionally, even when the agent's own
  environment defines none of them. A gateway-supplied `PATH` or `SystemRoot`
  would undo the absolute-binary allowlist by steering a permitted binary's
  dynamic linker, DLL search or any helper it shells out to; `HOME`,
  `USERPROFILE` and `LOCALAPPDATA` influence config and cache discovery in the
  same class. A model server needing a non-default base gets it from the
  agent's own process environment. Reversing this needs an explicit opt-in, not
  a silent allow.

The child's environment is built **from scratch**: the base copied from the
agent's environment only where actually defined there (nothing is fabricated),
then the spec's expanded `env` in sorted-key order for determinism. Nothing
else. `os.Environ()` as the base — the default habit in Go — would leak the
agent's bearer token and every other model's secrets into every child.

The base is **OS-appropriate**, and that is one list, not a `GOOS` switch:
`PATH`, `HOME`, `USERPROFILE`, `LOCALAPPDATA`, `SYSTEMROOT`, `WINDIR`, each
copied only when the agent itself has it. Presence does the selecting — a Linux
agent defines none of the four Windows names and its children see exactly the
`PATH`/`HOME` they always did; a Windows agent defines no `HOME` and its
children get the Windows four instead. A union rather than a per-platform list
because **CI compiles nothing for Windows**
([§11.1](../11-risks-and-technical-debt.md)), so a `GOOS`-selected list would
hide the Windows half behind a branch no test on any CI host can enter — the
same blind spot that let two case-sensitivity defects ship. As a union it is
exercised end-to-end from a Linux runner through the injected `getenv` seam.

`USERPROFILE` is what a Windows child actually needs and what a POSIX-shaped
base denied it: Windows sets no `HOME`, so such a child received **no home
indicator at all** and every per-user path resolution failed —
`llama-server` reports it as `failed to initialize router models: Failed to
determine HF cache directory`, since the Hugging Face cache root is
`~/.cache/huggingface` and `~` on Windows *is* `%USERPROFILE%`. `LOCALAPPDATA`
is the same failure one function over (llama.cpp's `fs_get_cache_directory()`
reads it directly on `_WIN32`). **`SYSTEMROOT` is the one a reader will be
tempted to delete as unnecessary and must not**: besides the system DLL search
path, Winsock initialisation fails without it (`WSAStartup` → `10107`), so a
child missing it is not a model server with a bad cache path but a network
server that cannot open a socket — a far more confusing failure than the one
that prompted the fix.

Deliberately **outside** the base, and therefore still settable by a spec:
`TEMP`/`TMP` (a legitimate per-spec lever on a host that downloads multi-gigabyte
weights; `GetTempPath` still falls back to `%USERPROFILE%`), `APPDATA`,
`PATHEXT`, `COMSPEC`, `NUMBER_OF_PROCESSORS`, `PROCESSOR_ARCHITECTURE` and
`HOMEDRIVE`/`HOMEPATH`. That last one matters operationally: because `HOME` is
reserved in every spelling, the pair — or the tool's own `HF_HOME`,
`HF_HUB_CACHE`, `XDG_CACHE_HOME`, `LLAMA_CACHE` — is what a Windows operator has
left to redirect a child's home or cache. The reservation must never close the
last door, so the exclusion list is chosen as deliberately as the base is.

Every placeholder-expansion failure maps to lifecycle state `not_permitted`,
including a missing variable, because none of them resolve without an operator
editing the spec or the host environment. Treating a missing variable as
transient would send it into crash backoff instead of surfacing it as the
configuration error it is. Expansion is also **dry-run with port 0 before any
resource is acquired**, so a permanently broken spec fails without grabbing an
ephemeral port; the port value only substitutes a decimal string, so the dry run
is faithful. The config-file half of a launch joins the same dry run
([§3.5](#35-config-files-the-agent-writes-before-it-launches-the-child)): a secret or malformed placeholder in a file's content, an
OS-unsafe file name or a spec id that would escape the base directory is the
same class of operator error, found at port 0 before a port is acquired or a
byte is written, and it is `not_permitted` too. Only a genuine filesystem
failure while writing is a start failure.

#### The runtime-spec API token: a deliberate, one-off exception to "no secret enters the gateway"

`${API_TOKEN}` exists to let a spec require an upstream token on its launched
child **and** have the gateway authenticate to that child with the same
token. Everything above this point in §3.2 is a placeholder whose *value*
never touches the gateway; this one is the opposite by design, and the
divergence from ADR-027 is conscious and scoped, not an erosion of it — it is
exactly the posture `routing.Application.APIToken` already has (§1
background), extended one level down to a per-mapping override. See
[ADR-035](../09-architecture-decisions.md#adr-035--the-gateway-owns-the-runtime-spec-upstream-token)
for the decision and its trade-offs; this section states the mechanism.

A spec's `api_token_mode` (migration 74, [Data Model §4](../reference/data-model.md#runtime-spec-api-token)) is one of four:

| Mode | Where the token comes from | `${API_TOKEN}` requirement |
|---|---|---|
| `app` (**default**) | `Application.APIToken` (today's edge behaviour, reused for this mapping's child too) | optional — absent means only the edge sends it, as before |
| `set` | the spec's own sealed `api_token`, operator-written | required |
| `random` | the spec's own sealed `api_token`, gateway-generated (`crypto/rand`), rotatable, never shown to anyone | required |
| `off` | none — sent to neither the child nor the edge, even if the application has one | forbidden |

`app` mode against an application with **no** token is valid, not an error:
it means auth is off for this mapping, exactly as it is for the application
itself, and the portal states this as a hint rather than refusing the save —
there is deliberately no "app-mode-unset" error code. The four-error-code
validation that keeps a spec's mode and its `${API_TOKEN}` placeholder
consistent is in
[API Surface](../reference/api-surface.md#agent-managed-model-runtime).

Both directions read the mode through one function,
`routing.SpecUpstreamAuth(spec, app)`: it returns the sealed token and the
**effective header** (`spec.APITokenHeader` when
`api_token_header_source = custom`, else `app.APITokenHeader` — so a spec can
reuse the application's header convention or set its own). The gateway's
resolver (`resolver.go` `targetFrom`) calls it to authenticate every ordinary
request to a `server_agent` mapping's child, and the **VRAM benchmark and
capacity-probe** Target builders (`internal/gateway/benchmark_runner.go`) call
the identical function rather than reading `Application.APIToken` directly —
without that, a `set`/`random` child would 401 every scheduled benchmark and
capacity probe, fail-closed but silently breaking measurement. Injection is
the mirror image: when the gateway assembles the pushed runtime-config
document for a spec, it resolves the same mode to a **decrypted** value and
sets it on the wire `Spec.api_token` field, which is what `${API_TOKEN}`
substitutes agent-side. The agent also keeps that value in its runtime-config disk cache
(sealed with the `agent_key` when set, plaintext 0600 otherwise;
[§8.1](#81-gateway-mode-push-poll-and-a-disk-cache)). Same token on both sides because the gateway is the
one party that holds it; no router change was needed on either the gateway or
the agent, because the agent's router already forwards the inbound
`Authorization` header verbatim to the selected child. That same verbatim
forwarding now carries a second purpose (issue #58): the gateway's
`GET /upstream/{model}/props` capability probe
([§4.1](#41-control-routes), [§10](#10-runtime-status-volatile-and-a-full-snapshot-every-time))
rides it too, which is why an api-key'd child's live-progress verdict is
recoverable without the agent attaching anything of its own.

**The agent's own child probes carry the same credential (agent 0.21.0,
[ADR-111](../09-architecture-decisions.md#adr-111--strata-one-type-string-for-an-application-and-a-runtime-spec-a-main-last-gpu-placeholder-and-an-opt-in-windows-job-object-process-tree)).** Forwarding covers
requests the gateway makes; the agent's **own** probes of a child — the
Prometheus metrics scrape, the context probe and the `/props`-shaped capability
probes of §10 — used to send nothing, so a keyed child (Strata, or a
llama-server started with `--api-key`) answered them 401: its metrics and context
read as unreachable, and a 401 from the capability probe was cached as a
conclusive "no verdict". The pushed spec now carries **`api_token_header`**
beside a non-empty `api_token`: the effective header name from the same
`routing.SpecUpstreamAuth` (the spec's custom header, else the application's;
empty means `Authorization: Bearer`). It is additive and `omitempty` — a
token-less spec's document is byte-identical, and an older agent ignores the key —
and the file-mode report mirrors it (a header name is not a secret). The agent's
`probeRuntimeChild` derives the credential once with the gateway's own rule (the
raw token under a named header, else `Authorization: Bearer <token>`) and hands it
to the scrape (`collector.NewPromScraper`) and, through the context
(`collector.WithProbeAuth`, whose value redacts itself when printed), to the
`/props`-shaped probes. An authenticated probe follows **no redirect**, so the
credential never travels to a location the child names (Go strips only
`Authorization` across hosts, not a custom header). The token and header live in
the in-memory runtime status only (`json:"-"`), never in a log line, an error
string or a reported URL. `api_token_header` is probe-only and stripped from
`sameLaunchShape`, so a header edit never relaunches a child. A spec without a
token sends exactly what it sent before. No feature flag: it is a behaviour fix
covered by the `0.21.0` bump, and the gateway gates nothing on it.

**Sealed at rest, decrypted only at the moment of use, fail-closed on
decrypt.** `set` and `random` values are sealed with the same capture cipher
used everywhere else secrets are stored (`capture.SealSecret` /
`capture.OpenSecret`; [ADR-007](../09-architecture-decisions.md#adr-007--secrets-at-rest-the-encplain-scheme)),
never returned to the UI (`api_token_set bool`, presence only), and a
keyless disk store refuses to seal one at all — `capture.ErrKeyRequired`
surfaces as a 400 **before any persist**, for both a fresh `set` value and a
`random` generation, never a silent `plain:` fallback. When the gateway
builds the pushed document and a decrypt fails, it pushes an **empty**
token rather than a garbled or partial one — the agent then hard-errors at
`${API_TOKEN}` exactly as it would for mode `off`, which is the safe failure:
a child that never started requiring nothing is worse than a child that
refused to start at all.

**On the wire, this is genuinely on the wire — the one place this feature
does not mirror `${AGENT_ENV:NAME}`.** The decrypted token rides the
gateway→agent channel, which is authenticated always but encrypted only when
the configured gateway URL is `https`; the agent accepts an `http://` URL
without complaint, and on that transport the pushed token — like the agent's
own bearer credential today — travels in clear. Any mode other than `off`
therefore depends on an operator-supplied `https` gateway URL for
confidentiality in transit; nothing refuses an `http://` one. The AGENT is
the only party that reliably knows its own configured gateway URL scheme
(`portal.Service` does not hold the gateway's own public URL, so it cannot
make this call at all), so it is the agent, not the portal, that loudly warns:
`GatewaySource` (`server-agent/internal/runtime/config_client.go`) logs a
single WARN, once per running agent process, the first time it applies a
runtime config — fetched or WS-pushed, whichever comes first — whose base
gateway URL it can confidently classify as `http://` (not `https://`; a base
with no scheme, or anything else, is left unclassified rather than guessed
at) AND that carries a non-empty per-spec `api_token`. The line never
includes the token value, only the fact of the insecure scheme. This is a
**log warning, not enforcement** — it does not refuse the config, does not
downgrade the mode, and has no portal-visible counterpart; an operator still
has to be reading the agent's own log to see it.

**Argument-list placement is allowed, not blocked, and costs real
protection.** All three backends in the operator hint table accept the key
via an environment variable, so Args exists only for a backend that takes it
exclusively as a flag. A value there is readable by any co-tenant process on
the agent host via the process listing, and a model server that echoes its
own argv at startup can put it in the very output the agent's `stderr_tail`
capture samples (§8.3). The agent's masking of the *reported command* cannot
reach either channel; its output masking (agent 0.26.0, below) catches a
literal startup echo of the resolved token, but not the process listing and not
an encoded echo. The
portal surfaces this as a loud, non-blocking
warning rather than a refusal, on the same reasoning `${AGENT_ENV:NAME}`'s
own Args exception already accepts (ADR-027): the operator keeps the
fallback, informed of its cost.

**A structural limitation this feature cannot lift.** Ollama has no native
inbound-auth mechanism at all; LM Studio's token is a GUI-only toggle with no
headless equivalent; llama-swap only reads `apiKeys` from its own YAML, never
from an env var or flag a spec could set. Against any of the three, wiring
`${API_TOKEN}` into Env or Args launches a child that never checks it, and
the gateway-side authentication is then theatre — the token is sent, but
nothing on the other end demands it. A `server_agent` runtime spec carries no
typed field for *which* child model server it launches (`application.type`
is always `server_agent`; that is what owns a spec at all), so the portal
cannot gate a warning on the backend the way it gates the args-leak warning
on the Args field's own contents. It shows a **general** structural warning
whenever `api_token_mode != off`, regardless of the spec's binary, plus an
**optional** cosmetic hint — derived from the binary's basename matching
`ollama` or `llama-swap`/`llama_swap` — that only appends a sentence to the
same banner and never gates whether it renders. See ADR-035 for why this
replaced an earlier, unworkable design that keyed the warning off
`application.type`.

Capability flag `runtime_api_token` (`Since: "0.5.0"`) marks an agent that
understands `${API_TOKEN}` at all; see [§7](#7-feature-negotiation).

#### Resolved secrets are masked in the output too (agent 0.26.0)

A model server that prints its own argv or environment at startup used to put
every value the agent resolved into the output that the log view and
`last_error.stderr_tail` carry. Since agent 0.26.0 the agent masks **literal
occurrences of the secrets it resolved itself**, in process output and in the
text of every declared log file alike (#430, `server-agent/internal/runtime/secret_mask.go`):

- **What.** Exactly the values this generation substituted for `${API_TOKEN}`
  and `${AGENT_ENV:NAME}`, taken from the launch's recorded secret spans
  (`newSecretMasker` over the `expandedSpec`'s `argSpans` and `envSpans`), each
  replaced by the placeholder that produced it, the same text the resolved
  command shows (§14.7). Plain `env` and argument values and the agent-computed
  placeholders (`${PORT}`, `${MODEL}`, …) are not masked: `CUDA_VISIBLE_DEVICES=0`
  would otherwise mask every `0`. Values shorter than **8 bytes**
  (`minMaskedSecretLen`) are skipped, because they would shred the output.
  Overlapping and adjacent matches merge into one masked span, rendered as one
  placeholder, so no byte of any matched value stays in clear.
- **Where.** In `LogStore.write`, before the ring, under the store's lock
  (`secretMasker.mask`). The ring, the live stream, `stderr_tail` and
  `log_file_tails` therefore only ever hold masked text — the same
  "what is retained is already masked" rule as the resolved command. The gateway
  does not re-mask, for the reason §14.7 gives.
- **Split across reads.** Each stream keeps a carry (`maskCarry`) of only the
  longest suffix that could still begin a secret, never splitting a UTF-8
  character, so the result is the same however the output is chunked, and live
  delivery lags by at most those bytes. The carry is resolved at the end of a
  stream (`procLog.Flush`: process exit, a tailer's stop, a rotation or
  truncation). At a cut the log-file tailer makes itself (a line cut, a skip past
  its read-rate cap, §14.9) the carry is **discarded** and counted as dropped
  (`procLog.DiscardCarry`), because resolving it there would write the first
  part of a secret that straddles the cut in clear.
- **What it does not catch**, stated in the code as well: an encoded form (URL- or
  JSON-escaped, base64, hex), a value the child splits across lines or
  interleaves with other text, a value shorter than 8 bytes, a literal secret
  typed into the spec (it was never resolved), any secret the child obtained in
  another way, and everything an agent older than 0.26.0 sends. It is a guard
  against the common case, a server echoing its own argv or environment, not a
  data-loss filter. Operator guidance is unchanged: a secret goes into `env` as
  `${AGENT_ENV:NAME}`.

The masking is agent-local and needs no feature flag: a current gateway simply
receives masked text where it received the value before.

### 3.3 `set_visible_devices`: turning the GPU list into an enforcement

A spec's `gpus` rows drive the per-GPU admission arithmetic
([§5.2](#52-the-three-gates)) and the VRAM measurement mapping
([§5.1](#51-the-per-gpu-data-model)) — but on their own they are
a **declaration, not an enforcement**. Nothing constrains the child to those
cards. Set `CUDA_VISIBLE_DEVICES` yourself in `env` and the two agree; forget
to, and the accounting believes a model sits on GPU 2 with 18 GB while it
actually landed on GPU 0. Nothing warns, because nothing can: the agent has no
way to know which card a process *meant* to use.

The obvious shell workaround does not exist on this path. The agent runs
`exec.Command(spec.Binary, args...)` with an explicit `cmd.Env` and **no shell**
([§3.1](#31-the-agent-local-policy)), and the allowlist requires an exact
absolute binary path — so `VAR=x /path/binary` cannot work, on Linux either, and
Windows has no prefix form at all. A per-spec option is therefore the only clean
route, and it is OS-independent for the same reason: the environment is built
programmatically.

**`set_visible_devices` (per spec, default off)** asks the agent to set the
visibility variable that **this spec's device backend** honours, to **this
spec's own GPUs**. The agent decides it **per spec** (`planDevices`,
`device_plan.go`, #434), from the vendors of the spec's own GPU rows (an empty
vendor read as the host's legacy vendor, [§3.10](#310-mixed-vendor-gpu-hosts))
and the backend they resolve to, against the hardware it detected itself:

| Spec's GPUs | `device_backend` | Variable set (`env` mode) | Device names `${DEVICES}` renders |
|---|---|---|---|
| NVIDIA only | `auto` or `cuda` | `CUDA_VISIBLE_DEVICES` = the host indices | `CUDA0..k-1` |
| AMD only | `auto` or `rocm` | `ROCR_VISIBLE_DEVICES` = the host indices — **and nothing else** | `ROCm0..k-1` |
| any vendors | `vulkan`, or `auto` with NVIDIA and AMD | `GGML_VK_VISIBLE_DEVICES` = the cards' **Vulkan ordinals**, declared order | `Vulkan0..k-1` |
| Apple only | `auto` or `metal` | *nothing*, and that is a success, not an error | `MTL` + host index |
| one vendor | `sycl` (or `metal` on NVIDIA/AMD: refused, below) | that vendor's variable above = the host indices | `SYCL` + host index |
| no recognised vendor (a host where detection found none) | an explicit backend | *nothing*, a success as before | prefix + host index |
| both NVIDIA and AMD | `cuda`, `rocm`, `metal` or `sycl` | refused: `runtime.gpu_vendor_backend_mismatch` | — |
| one vendor | another vendor's native backend (`rocm` for NVIDIA GPUs, …) | refused: same code | — |

`auto` follows the spec's **own** GPUs: NVIDIA only → `cuda`, AMD only →
`rocm`, Apple only → `metal`, NVIDIA and AMD → `vulkan`. A spec without GPUs
keeps the host-level rule (the host's one detected vendor's backend, `vulkan`
for several, a hard error for none). On a single-vendor host this is exactly
the result the host-level rule gave before; on a mixed host a single-vendor
spec now gets its native backend instead of Vulkan, deliberately.

The Vulkan row needs the card-to-ordinal mapping of the hardware report
([§3.10](#310-mixed-vendor-gpu-hosts)). Where a declared card has no known
ordinal (no `vulkaninfo`, a card missing from its output or listed twice, or a
spec started before the first hardware report reached the runtime), and for
every WSL spec (§3.9: its child enumerates Vulkan inside the distro, never in the
Windows host's `vulkaninfo` order the map was read from, so WSL keeps its pre-#434
behaviour), a single-vendor host falls back to exactly the pre-#434 behaviour, the host
vendor's variable with the host indices and host-index device names, and a host
with NVIDIA and AMD GPUs refuses the spec (`runtime.vulkan_mapping_unavailable`).

> **Operator-visible change for `vulkan` specs, on every host.** Before #434 a
> `vulkan` spec with `set_visible_devices` in `env` mode got
> `CUDA_VISIBLE_DEVICES`/`ROCR_VISIBLE_DEVICES`, which the Vulkan driver
> ignores, so its pinning did nothing and its devices kept their unfiltered
> numbers. Now it gets `GGML_VK_VISIBLE_DEVICES` and its devices are
> `Vulkan0..k-1` in declared order, so a spec that names a literal
> `--device VulkanN` in its `args` (computed against the old, unfiltered
> numbering) **must be adapted**: write `${VULKAN_DEVICES}` or `${DEVICES}`, or
> `Vulkan0..k-1` in declared order. Without `set_visible_devices` (or in `args`
> mode) a single-vendor host keeps the old behaviour, host index = Vulkan
> index with the caveat of §3.2; a mixed host refuses that spec
> (`runtime.vulkan_visible_devices_required`).

`GGML_VK_VISIBLE_DEVICES` is ggml-vulkan's own filter, verified against the
pinned llama.cpp source and on the two single-vendor test VMs: its indices
address the raw `vkEnumeratePhysicalDevices` order (CPU devices such as
llvmpipe included in the count), the listed order is kept (`1,0` makes
`Vulkan0` the card at ordinal 1), an index at or past the device count makes
the child fail to start, and an empty value selects no device. Unset, ggml
numbers its **own filtered** list (supported GPUs, de-duplicated across
drivers) rather than the loader's order, which is why the agent never renders
a loader ordinal as a device name without injecting the variable.

The per-spec table above describes `visible_devices_mode = "env"` (the default, and the
whole of pre-existing behaviour). **`visible_devices_mode` (per spec, default
`env`)** chooses *how* `set_visible_devices` enforces, and only matters when
the option is on:

| Mode | Behavior |
|---|---|
| `env` (default) | The agent injects the variable from the table above (before this field existed, `env` was the only behaviour). |
| `args` | The agent injects **no** visibility variable at all. The spec itself carries the restriction: the operator places one of the `${CUDA_DEVICES}`/`${VULKAN_DEVICES}`/`${METAL_DEVICES}` placeholders, the generic `${DEVICES}`, or one of the host-numbered card lists `${HOST_GPU_IDS}`/`${HOST_GPU_IDS_MAIN_LAST}` ([§3.2](#32-placeholders-and-why-no-secret-enters-the-gateway)) in the spec's own `args` **or in a config file's content** — `["--device", "${CUDA_DEVICES}"]` for llama.cpp, `"gpu": "${HOST_GPU_IDS_MAIN_LAST}"` in Strata's `strata.json`. The portal labels this mode "Via args or config file"; the stored value stays `args`. |

`args` mode exists because a visibility variable hides every other card from
the whole child process, while llama.cpp's own `--device` flag is
finer-grained; it is a second lever beside the variable, not a replacement for
it, which is why `env` stays the default and every pre-existing spec keeps its
old behaviour untouched. An **`args`-mode spec must carry one of the six
card-list placeholders — the three `${…_DEVICES}` lists, `${DEVICES}`,
`${HOST_GPU_IDS}` or `${HOST_GPU_IDS_MAIN_LAST}` — somewhere in `args` or in a
config file's content** (the `${…_FIRST_DEVICE}` and
`${FIRST_LOCAL_DEVICE}` tokens alone do not count: they name one device and
restrict nothing). The two host-numbered lists count because they name the
spec's full card set for a model server that takes its card list itself and
numbers cards like the host: such a server must not get a visibility variable
(it would renumber the cards from 0 and break the host-numbered list), so
`args` mode is the only enforcement that fits it, and the config file is
where that list lives (the Strata launch shape in
[§3.4](#34-runtime-server-kind-and-per-kind-probe-path-derivation)).
Existing specs are unchanged: no default moved, and the rule only widened. The check is a
substring match over `args` and every config file's content; it does not
parse the file. Turning the option on, selecting `args`,
and never mentioning a placeholder would have the agent inject nothing *and*
the args say nothing, silently leaving every card visible to the child — the
exact failure trap 1 below exists to prevent, reached through the other door.
The portal refuses that combination at save
(`runtime_spec.visible_devices_args_no_placeholder`, HTTP 400); a malformed
`visible_devices_mode` value (anything but `env`/`args`, checked regardless of
whether the option is even on) is
`runtime_spec.visible_devices_mode_invalid`, also HTTP 400. Both run **before
any mutation**. Unlike the empty-value and conflict traps below, these two
mode rules are **portal-only** — the agent does not re-enforce them at launch:
it degrades an unknown or empty `visible_devices_mode` to `env` rather than
refusing it, and does not itself require an `args` placeholder, so a
hand-written file-mode document is not guarded against the
args-without-placeholder combination the way the portal guards it. **The
conflict trap (trap 3 below) holds in both modes**: a hand-set
`CUDA_VISIBLE_DEVICES`/`ROCR_VISIBLE_DEVICES`/`HIP_VISIBLE_DEVICES` in `env`
is refused whenever `set_visible_devices` is on, regardless of
`visible_devices_mode` — the mode changes what the agent injects, never
whether a hand-set entry may coexist with the option. `GGML_VK_VISIBLE_DEVICES`
joined the owned set with #434, so a spec that hand-set it beside the option is
now refused, by the agent at start and by the portal on its next save.

The vendors come from the **same** detection the telemetry collectors use
(`collector.DetectGPUCollectors`, which probes nvidia → amd → apple in that
fixed order and keeps whichever reports `Available()`), and the Vulkan mapping
from the agent's own hardware report. Both are hardware capabilities discovered
locally, never gateway-supplied values — the same posture as the VRAM measurer
([§5.1](#51-the-per-gpu-data-model)). The gateway carries the boolean, the
backend and each GPU's vendor and index, and nothing about the variable name,
because it cannot know what is in the machine.

**When a plan refusal bites.** The plan is made for every launch from one
snapshot of the host's topology, so the dry runs and the real expansion agree
even if a hardware report lands in between. A refused plan carries its stable
code to `last_error.code` (`not_permitted`). On a host with NVIDIA and AMD GPUs
a model spec whose plan is refused is refused at start **whether or not**
anything consumes the plan, and a plan that fails for another reason (an
unknown `device_backend`, say) refuses the injection there too. On every other
host the refusal stays where the plan is consumed (the injected variable,
`${DEVICES}`, `${FIRST_LOCAL_DEVICE}`, the Vulkan tokens), and an injection
whose plan fails for an uncoded reason falls back to the legacy vendor's
variable with the host indices, so a spec that worked before the plan existed
starts as it did. A `not_permitted` spec is evaluated again on its next ensure
or document apply at least 5 s later (`notPermittedRetryInterval`); a hardware
report alone does not wake it.

> **AMD sets the ROCR level only, and adding `HIP_VISIBLE_DEVICES` is the
> mistake to expect.** The two are not synonyms, they are *stacked* filters.
> `ROCR_VISIBLE_DEVICES` is read by the ROCr runtime and selects from the
> machine's real cards; `HIP_VISIBLE_DEVICES` is read one layer up by HIP and
> selects from **what ROCR already left visible**. Setting both to the same host
> list is the classic double-filter trap: with `ROCR_VISIBLE_DEVICES=2,3` the
> HIP layer sees two devices numbered `0,1`, so a simultaneous
> `HIP_VISIBLE_DEVICES=2,3` selects two devices that do not exist and the child
> comes up with **no usable GPU at all**. One level — the lowest one — is the
> whole of the correct answer.

#### The four traps, and where each is handled

1. **An empty value is not "no restriction" — it means "nothing visible".** The
   option with no GPU rows would emit `CUDA_VISIBLE_DEVICES=`, hiding every card
   from the model; it presents as a model that silently falls back to CPU, or
   fails with *no CUDA-capable device is detected*, for a reason nothing in the
   config hints at. **Refused, not emitted** — by the portal at save
   (`runtime_spec.visible_devices_no_gpus`, HTTP 400) **and** by the agent at
   launch (`not_permitted`). Both, deliberately: only the portal can tell an
   operator *in the moment*, and only the agent covers the **file-mode** path,
   where a hand-written local document never passes through the portal at all.
   The agent's refusal is **vendor-independent** — an Apple host refuses the
   combination too, although it would have set nothing — because one rule on
   every platform is the only version a reader can check, and because a spec
   document that is silently fine on the laptop and hides every card on the GPU
   box is the worst available behaviour.
2. **The child renumbers from 0.** With `CUDA_VISIBLE_DEVICES=3,4` the child
   enumerates devices `0` and `1`, not `3` and `4` — so any **argument** naming
   a device number (`--main-gpu`, `--tensor-split`, `--device`) is expressed in
   the *child's* numbering from then on, while the spec's GPU rows, the budgets
   and the measurements stay in the *host's*. This cannot be enforced: the agent
   cannot parse an arbitrary model server's argv. It is therefore **surfaced
   where the operator turns the option on** — the portal states it in the hint
   directly under the checkbox, in German and English, and a test asserts the
   hint is there. It does **not** make two specs interfere (see below). **This
   trap is specific to `env` mode.** An `args`-mode spec injects no visibility
   variable, so the child sees every card and the `${CUDA_DEVICES}`/
   `${VULKAN_DEVICES}`/`${METAL_DEVICES}` names it consumes are not renumbered
   by a filter — they are still the backend's *own* independent enumeration,
   which is a different caveat ([§3.2](#32-placeholders-and-why-no-secret-enters-the-gateway)), not this one.
3. **Conflict with a hand-set entry.** The option together with a
   visibility variable in the spec's own `env` is **refused, never silently
   resolved**. Both resolution orders are defensible, which is exactly the
   problem: whichever wins, the spec reads identically, so an operator cannot
   tell from the configuration which cards the model is on. Refusing converts an
   invisible ambiguity into a message
   (`runtime_spec.visible_devices_conflict`, HTTP 400; `not_permitted`
   agent-side). The owned set is `CUDA_VISIBLE_DEVICES`,
   `ROCR_VISIBLE_DEVICES`, `HIP_VISIBLE_DEVICES` and (since #434)
   `GGML_VK_VISIBLE_DEVICES`, compared case-insensitively,
   and it is **vendor-independent on both sides** — the gateway cannot know the
   target host's hardware, and a portal rule that could not mirror the agent's
   would reintroduce, in the validator, the very "two states that look identical
   and mean different things" defect this option removes. `HIP_VISIBLE_DEVICES`
   is in the set although the agent never *sets* it, precisely because it
   double-filters what ROCR already filtered. `ONEAPI_DEVICE_SELECTOR` and
   `GPU_DEVICE_ORDINAL` are deliberately **not** owned: composing one of those
   with the option is the documented escape hatch (`${HOST_GPU_IDS}`), not a
   contradiction.
4. **Host indices, not child indices.** The emitted CUDA or ROCm value is the
   spec's declared indices as the **host** sees them — the same numbers
   `nvidia-smi` and the KFD topology report, and the same ones the per-GPU
   budgets and measurement rows are keyed by (with the vendor). The Vulkan value
   is the cards' Vulkan ordinals instead, which is what that filter
   addresses. `${HOST_GPU_IDS}` carries host indices too, which is why it is named that
   and not `${GPU_IDS}` ([§3.2](#32-placeholders-and-why-no-secret-enters-the-gateway)).
   **In the operator's declared order, not sorted** — the store persists that
   order explicitly (`agent_runtime_spec_gpus.position`, migration 73) and
   reads the rows back `order by position, gpu_index`, replacing the earlier
   behaviour of numerically sorting the spec's GPU indices before building this
   value. The migration **backfilled** every pre-existing row's `position` to
   its ascending-by-`gpu_index` rank, so no already-deployed spec's emitted
   order changed on upgrade — the order only moves when an operator actively
   reorders the GPU rows in the portal.

#### Isolation is structural

Every spec has its own setting and they do not interfere — one model on three
GPUs, another on two, at the same time. That is not a property that had to be
added: the child environment is built **per spec** in `ExpandPlaceholders`, from
the spec it was handed, into a fresh slice that becomes exactly one
`exec.Cmd.Env`. There is no shared or process-wide state for one spec's value to
leak into another's. It is nevertheless **pinned by a test that runs two
co-resident specs on disjoint GPU sets concurrently and asserts on what each
*child* read out of its own environment** — proved rather than assumed, because
"structurally impossible" is what every leak looked like before it was found.

**A spec with the option off is byte-identical to the pre-feature behaviour** —
same environment entries, same order — which is every deployment that exists
today. A test asserts that literally, on all four vendor values, including for a
spec that declares GPUs (the case where the feature had something it *could*
have emitted).

### 3.4 Runtime-server kind and per-kind probe-path derivation

A spec's `Type` (`""` | `vllm` | `llama_cpp` | `tgi` | `ollama` |
`stable_diffusion_cpp` | `audio_cpp` | `vllm_sr` | `sglang` | `sglang_omni` | `strata` | `custom`; migration 75, `text not null default ''`)
is what tells the gateway — and, through it, the agent — which conventions govern
*this* child's metrics and context-window endpoints (design 2026-09-07), and,
for `stable_diffusion_cpp`, its health path. `""` (every pre-feature row) is
not "unknown", it is **auto-detect**: `DetectRuntimeSpecType`
(`routing/runtime_spec_type.go`) matches case-insensitive substrings of the
launched binary's basename, first match wins — `vllm-srun`/`vllm_srun`
(before `vllm`, whose substring they contain), then `sgl-omni`/`sgl_omni`/`sglang-omni`/`sglang_omni`
(`sglang_omni`, before `sglang`, whose substring they contain), then `sglang`, then `vllm`, then
`llama-server`/`llama_cpp`/`llama.cpp`, then
`text-generation-launcher`/`tgi`, then `sd-server`/`stable-diffusion`, then
`audiocpp_server`/`audio.cpp`, then `ollama`, then `strata` (last, so it shadows no
earlier row) — and falls back to `custom` when nothing matches.
`EffectiveRuntimeSpecType(spec)` resolves the type that actually governs a
spec: the explicit `Type` when set, else the detected one.

`DeriveProbePaths(type, metricsOverride, contextOverride)` turns a resolved
type into the two endpoints the agent probes, an operator override always
winning **per field** over the type's own default:

| Type | Metrics endpoint (default) | Context endpoint (default) | Context field |
|---|---|---|---|
| `vllm` | `/metrics` (Prometheus) | `/v1/models` | `data[].max_model_len` |
| `llama_cpp` | `/metrics` (Prometheus) | `/props` | `default_generation_settings.n_ctx` (falls back to a top-level `n_ctx`) |
| `tgi` | `/metrics` (Prometheus; `tgi_batch_current_size`=active, `tgi_queue_size`=queue) | `/info` | `max_total_tokens` |
| `ollama` | *(none)* — Ollama exposes no Prometheus-style `/metrics` endpoint at all | `/api/show` — **POST**, body `{"model": "<the spec's model>"}` (see below) | `model_info["<arch>.context_length"]`, matched by suffix (e.g. `llama.context_length`) |
| `stable_diffusion_cpp` | *(none)* — measured: `sd-server` serves no metrics endpoint of any kind | *(none)* — no `/props`, no context-length field in its capability document, and an image model has no context window | — |
| `audio_cpp` | *(none)* — an audio server's design relies on no Prometheus-style scrape | *(none)* — `/v1/models` entries carry `family`, `task`, `mode`, `loaded` and `path`, not a context length, and a speech or transcription model has no context window | — |
| `vllm_sr` | `/metrics` (Prometheus; `vllm_srun_queue_depth`=queue, **no** running gauge, so active stays 0) | `/v1/models` | `data[].limits.max_input_tokens` (the first entry that carries it; the best-effort scan is the fallback) |
| `sglang` | `/metrics` (Prometheus, needs `--enable-metrics`; `sglang:num_queue_reqs`=queue, `sglang:num_running_reqs`=active) | `/v1/models` | `data[].max_model_len` |
| `sglang_omni` | *(none)* — sglang-omni has no `/metrics` | *(none)* — its `/v1/models` carries no context length | — |
| `strata` | `/metrics?format=prometheus` (the bare `/metrics` answers JSON; the Prometheus body uses llama.cpp's names, so `llamacpp:requests_processing`=active, `llamacpp:requests_deferred`=queue) | `/props` | `default_generation_settings.n_ctx` (the llama.cpp extractor, then the best-effort scan) |
| `custom` | *(none — operator paths only)* | *(none — operator paths only)* | best-effort: scans the response for the first `n_ctx`/`max_model_len`/`context_length`(-suffixed) key at any depth |

These upstream shapes were verified against each project's own documentation
on 2026-09-07 (vLLM's `ModelCard.max_model_len`, llama.cpp's `tools/server`
docs, TGI's `openapi.json` and metrics reference, Ollama's `api.md`), and the
best-effort scan is also what `custom` and any type this portal build does not
yet recognize fall back to — never a hard failure, since a spec's real backend
is exactly what an operator picking `custom` is telling the gateway it cannot
assume.

**`audio_cpp` is the second kind with no probe paths, and its capability verdicts come
from the agent's own read of the child's `/v1/models` (issue #255).** audio.cpp's `audiocpp_server`
(`routing.RuntimeSpecTypeAudioCpp`) is the backend of `POST /v1/audio/speech` and of
`POST /v1/audio/transcriptions` ([API Compatibility & Inference
§3.6](compatibility-and-inference.md#36-openai-audio-speech),
[§3.7](compatibility-and-inference.md#37-openai-audio-transcriptions)). What this kind does is
small and entirely gateway-side: a binary basename containing `audiocpp_server` or
`audio.cpp` detects as it (an explicit `type` always wins), `DeriveProbePaths` answers
`("", "")` (an operator override still wins per field), the spec accepts the
`openai_audio` flavor (the launch-spec form ticks it alone, with both endpoint modes
`disabled`, when an untouched spec's Type is switched to the kind), and `health_path`
takes the stock `/health`, because audio.cpp serves
`GET /health` (the one place it differs from `stable_diffusion_cpp`, whose server
answers it with 404 and so takes `/v1/models`). The agent's **path** derivation has no
branch of its own for the kind: it receives the gateway-resolved type string and the
derived probe paths, both empty, so it scrapes no metrics and probes no context window.
Its **capability** probe does have one ([§10](#10-runtime-status-volatile-and-a-full-snapshot-every-time)):
an `audio_cpp` child's probe GETs the child's **own** `/v1/models` over loopback
(`collector.ProbeAudioCppVerdicts`, path `collector.AudioCppModelsPath`), because that
listing is the only place audio.cpp states what a model does. The entry whose `id` is the
spec's model carries a `task`, and one parser decides both verdicts from it: `tts` or
`clon` is `(speech, yes)` with `(transcription, no)`, `asr` the reverse, any other
non-empty task `no` for both, and an unlisted model or a taskless entry no verdict. The
verdicts ride the sample under the source `audiocpp_models`, and the agent sends them
**only while the gateway declares `capability_source_audiocpp`**, a name on the
**gateway's** list alone that mirrors `capability_source_sdcpp` for images (§7): while the
gateway does not declare it the child is not probed and nothing is cached, and a verdict
cached earlier is withheld. The agent reads the child directly because the agent router's
aggregate `/v1/models` carries no `task`; that is also why the gateway's own health loop,
whose audio.cpp pass reads the same document from a **static** `audio_cpp` *application*,
deliberately leaves a `server_agent` application alone. The gateway's ingest accepts the
source for the `speech`, `transcription`, `transcription_streaming`, `speech_clone` and
`speech_streaming` rows only, at the
probe rank, so an
operator's manual verdict still outranks it and remains the override, and the fallback
for an agent before 0.9.1 and for a model the listing does not name (the `transcription`,
`transcription_streaming` and `speech_clone` names were deliberately left off the ingest's reserved agent
names so that this source could report them; `transcription_streaming` — the model's
`mode`, `yes` for `mode=streaming` and only for an ASR model — was added by the agent at
0.9.2 on this same source with no new feature flag, issue #262,
[ADR-065](../09-architecture-decisions.md#adr-065--streaming-transcription-the-gateway-relays-the-sse-for-a-streaming-model-gated-by-a-transcription_streaming-verdict-with-a-retry-buffered-on-500-safety-net-bills-the-streamed-call-from-the-wav-header-and-the-portal-chat-run-streams-the-transcript); `speech_clone` — the model's `task`, `yes` for `clon` and only for a speech model, which the portal chat picker excludes — was added the same way at 0.10.1, issue #252,
[ADR-063](../09-architecture-decisions.md#adr-063--speech-in-the-portal-chat-is-a-third-run-kind-the-model-is-the-affordance-the-run-reuses-the-speech-endpoint-over-loopback-and-the-wav-lives-in-chat_blobs);
`speech_streaming` — the same `mode`, `yes` for `mode=streaming` and `no` for `offline`, for a
`tts` or `clon` model — at 0.11.1, issue #263,
[ADR-068](../09-architecture-decisions.md#adr-068--streaming-speech-synthesis-the-gateway-relays-the-pcm-stream-of-a-streaming-model-meters-it-from-the-bytes-it-relayed-audio_bytes-or-audio_second-over-a-benchmark-learned-byte-rate-and-the-portal-composer-plays-it-as-it-arrives)). The kind's agent-side launch shape (arguments, ensure route, VRAM
measurement) has no worked example here. **Serving transcription needed no agent
change:** an agent-launched child is sent the upload through the router's existing
multipart branch (§4.2), which peeks the model from the form whatever the path and
relays the child's JSON response untouched, so the agent version did not move for it,
and the gateway gates the relay on the same `multipart_proxy` feature as the image edit
(§7, [API Compatibility & Inference
§3.7](compatibility-and-inference.md#37-openai-audio-transcriptions))
([Routing & Model Selection
§2.3](routing-and-model-selection.md#23-the-capability-gate),
[ADR-061](../09-architecture-decisions.md#adr-061--speech-is-the-second-endpoint-on-the-capability-gate-a-distinct-speech-capability-a-coarse-openai_audio-flavor-the-audio_cpp-kind-and-a-binary-relay-that-serves-wav-only),
[ADR-062](../09-architecture-decisions.md#adr-062--transcription-is-multipart-in-and-json-out-on-the-shared-openai_audio-flavor-a-distinct-transcription-capability-billing-read-from-the-response-body-and-every-divergence-from-speech-keyed-on-the-endpoint)).

**`vllm_sr` is the agent-launched vLLM Semantic Router worker `vllm-srun`, not the
Docker-orchestrating `vllm-sr` CLI ([ADR-099](../09-architecture-decisions.md#adr-099--vllm-semantic-router-an-engine-mode-application-type-and-an-agent-launched-vllm-srun-runtime-spec-type-the-gateway-warns-on-an-unsupported-api_version-and-never-refuses-phase-3-of-373)).**
The agent supervises one child process, and the `vllm-sr serve` CLI starts containers,
so the spec's binary is the worker (`routing.RuntimeSpecTypeVllmSR`, which is a
different namespace from the application type of the same name). Its facts, each from
the code:

- **Detection** puts `vllm-srun` and `vllm_srun` before `vllm`
  (`DetectRuntimeSpecType`), because the worker's name contains `vllm`; a plain `vllm`
  binary still detects as `vllm`, and an explicit `type` always wins. The bare `vllm-sr`
  is no detection substring: the CLI is no spec binary, and the substring would also
  catch names such as `vllm-srv` or `vllm-sriov` (both detect as `vllm`).
- **Probe paths** are `/metrics` and `/v1/models`. The health path keeps the stock
  `/health`: the worker answers 503 until the model is loaded **and** its golden check
  passed (a golden verdict of `unverified`, as on NVIDIA, still answers 200, so the
  agent's readiness poll treats it as ready).
- **Launch shape** (the portal form's type note): `serve ${MODEL} --device cuda:0 --host
  127.0.0.1 --port ${PORT}`. The device is `cuda:0` because `set_visible_devices`
  remaps the GPU the child sees (§3.3).
- **Install**: `vllm-srun` is **not on PyPI**. It is installed from a checkout of the
  pinned commit (`pip install ./src/model-runtime`), and the venv's binary directory
  is allowed through `runtime_allow_binary_dirs` (§3.1.2). The first start downloads
  the model, so the first ensure can take minutes.
- **No authentication.** The worker checks no key, so it stays on loopback (the
  launch template's `--host 127.0.0.1`); the agent router in front of it is the
  authenticated surface.
- **Context** is read from `data[].limits.max_input_tokens` of the same `/v1/models`
  body (`extractVLLMSRContext`), best effort.
- **Metrics:** only a waiting gauge exists. The scrape reads `vllm_srun_queue_depth`
  as the queue depth after the vLLM, llama.cpp and TGI names, and reports no running
  count.
- **`runtime_api_version`** (a runtime-sample field, omitted when unknown): the
  top-level `api_version` of that same `/v1/models` body, read by the context probe with
  no second request (`collector.ProbeContextInfo`). It is reported **whenever the body
  parsed, even when no context limit came out of it**, and is cached only together
  with a real context size. The agent records it and never judges it; the gateway does
  ([Routing & Model Selection](routing-and-model-selection.md#1-data-model), ADR-099).
- **No `/props` probe:** a `vllm_sr` child serves no `/props` and no capability
  document, so the capability probe (§10) returns before sending a request, and no
  verdict is reported for it.
- **Agent `0.18.1` → `0.18.2` is PATCH** (§7.1): no `agent.Features` entry changed.
  Against an older agent the type is harmless: it ignores the type string, so
  the gateway sees a best-effort context, no queue gauge and no `runtime_api_version`
  (unknown, never a warning).

**`sglang` and `sglang_omni` are two spec types for two different servers, both launched as an agent child ([ADR-103](../09-architecture-decisions.md#adr-103--sglang-and-sglang-omni-runtime-spec-types-duration-fallbacks-for-non-audiocpp-audio-and-inline-only-media-for-sglang-omni)).**
`sglang` is SGLang (`routing.RuntimeSpecTypeSGLang`, read off `v0.5.23`), a text server. `sglang_omni` is sglang-omni
(`routing.RuntimeSpecTypeSGLangOmni`, read off `v0.2.0`), a multimodal server that serves chat, speech and transcription;
Ming-3.0-TTS (`inclusionAI/Ming-3.0-tts-tiny` and `-0.5B`), a model family it serves, offers `/v1/audio/speech` at 44.1 kHz in
wav, mp3, flac and pcm, with voice cloning through `ref_audio`. Their facts, each from the code:

- **Detection** checks `sgl-omni`, `sgl_omni`, `sglang-omni` and `sglang_omni` first, so an omni name never detects as
  `sglang`, then `sglang`, and both before `vllm`. The binary base name `sglang` (SGLang's console script, `sglang serve`)
  detects as `sglang`, unless the spec's args hold `--model-type omni` or `--model-type=omni`: SGLang's serve CLI hands
  either spelling to the sglang-omni serve backend (its `omni` entry point, which nothing else selects), so that spec is
  `sglang_omni`, and its probe paths, role, warning and media guards follow (`routing.EffectiveRuntimeSpecType`). Any
  occurrence counts, which errs on the stricter guards. `python -m sglang.launch_server` has a base name that says nothing, so it
  needs an explicit `type`. An explicit `type` always wins.
- **Probe paths.** `sglang` uses `/metrics` (SGLang serves it only with `--enable-metrics`) and the context probe `/v1/models`
  (`data[].max_model_len`, read by the same extractor as vLLM's; a body without a positive one falls back to the best-effort
  key scan, as `vllm_sr`'s does). `sglang_omni` has neither a metrics path nor a context probe. The health path stays the stock
  `/health` for both.
- **Metrics.** The scrape reads `sglang:num_queue_reqs` as the queue depth and `sglang:num_running_reqs` as the running count,
  after the existing names. SGLang emits one series per scheduler rank, labelled `tp_rank`, `dp_rank`, `pp_rank` and
  `moe_ep_rank`. For these two names the series are grouped by `dp_rank` (a series without the label is one group), each group
  counts its largest value, and the groups are summed: the tensor-parallel ranks of a group repeat its numbers and its
  pipeline stages share one queue, so neither `--tp-size 2` nor `--pp-size 2` doubles the figure, while data-parallel groups
  (DP attention included) hold disjoint requests and add up. The `dp_rank` value is read by a label-block parser, so a
  `my_dp_rank` label or a quoted value that contains `dp_rank=` is not taken for it. If pipeline stages ever held disjoint
  queues the figure would undercount (unverified upstream). Every other metric family is aggregated as before.
- **No `/props` probe:** neither type serves `/props` or a capability document, so the capability probe (§10) returns before
  sending a request, as for `vllm_sr`. An `sglang_omni` server's speech and transcription verdicts are manual.
- **Role.** `routing.DeriveRole` falls back to chat for `sglang`, like `vllm`. `sglang_omni` has no type fallback, because one
  server may host a text, speech or ASR model: its capabilities decide, and a bare mapping is `other`.
- **Launch shape** (the portal form's type notes). `sglang`: `serve ${MODEL} --host 127.0.0.1 --port ${PORT} --enable-metrics`;
  set `--mem-fraction-static` when the card is shared, because the automatic default takes most of it; `--api-key` leaves
  `/health` and `/metrics` open. `sglang_omni`: `serve --model-path ${MODEL} --model-name ${MODEL} --host 127.0.0.1 --port ${PORT}`.
  Keep `--host 127.0.0.1`: sglang-omni authenticates nothing and listens on `0.0.0.0` by default. On Windows both run in the
  WSL execution mode (§3.8).
- **Portal defaults.** Switching an untouched spec to `sglang_omni` ticks the flavors `openai` and `openai_audio` and sets
  `responses_mode` and `messages_mode` to `disabled`: v0.2.0 serves neither route, and a passthrough would bypass the media
  guard below. `sglang` keeps the stock defaults. A `sglang_omni` spec without `openai_audio` raises the advisory warning
  `api_flavors_no_audio_on_sglang_omni`, because speech and transcription are routed only under that flavor.
- **Inline media only.** For a resolved target of effective type `sglang_omni`, the gateway relays only inline media, because
  sglang-omni reads a bare path from the model host, fetches any URL (its chat image connector allows private addresses) and
  authenticates nothing. Speech `ref_audio` and every `references[]` `audio_path`, `ref_audio` and `audio` must be `data:`
  URLs (keys are matched case-insensitively, and a malformed `references` value or a body that is not one JSON object is
  refused); chat `image_url.url`, including images translated from Anthropic Messages, must be `data:` too; an image edit's
  source must be an uploaded file (no `url`/`url[]`, a filename on `image`/`image[]`, exactly one parseable `form-data`
  Content-Disposition per part, every part relayed with gateway-written headers). The refusals are 400
  `speech.reference_audio_unsupported`, 400 `chat.media_url_unsupported` and 400 `images.source_unsupported`, logged at Warn
  and recorded as a usage row. A `responses_mode` or `messages_mode` of `passthrough` is served as translate for such a target,
  so neither coding-agent body reaches it raw. The top-level chat fields `audios`, `images` and `videos` never reach the
  provider, which rebuilds the body from known fields. Chat audio is not relayed either: the gateway's chat model carries text
  and images only (an `input_audio` part is refused at parse, `modalities` and `audio` are dropped), so only text and inline
  images reach sglang-omni chat. Two residuals stay: a misdeclared type (an explicit `custom` on an sglang-omni binary) and a
  static application fronting an sglang-omni server are not guarded.
- **No host paths for `sglang`.** For a resolved target of effective type `sglang`, a chat `image_url.url` must be a `data:`,
  `http://` or `https://` URL (the scheme case-insensitive), because SGLang reads a `/` or `file://` reference from its host;
  anything else is refused with the same 400 `chat.media_url_unsupported`. http(s) stays allowed, as for vLLM. A raw
  `/v1/responses` or `/v1/messages` passthrough to an `sglang` target is not checked; switching those modes to translate closes
  that, and the portal's type note says so. With `--api-key`, `/v1/models` needs the key, so the context probe (which sends
  none) reads nothing.
- **Audio billing.** sglang-omni sends none of audio.cpp's duration signals, so the gateway measures the audio itself, but only
  where audio.cpp's signal is absent ([Compatibility & Inference §3.6 item 6](compatibility-and-inference.md#36-openai-audio-speech)).
- **Realtime.** `/v1/realtime` is served by a later change ([ADR-104](../09-architecture-decisions.md#adr-104--v1realtime-a-websocket-relayed-through-a-new-agent-realtimemodel-route-that-holds-the-spec-admitted-for-the-session-meters-one-usage-row-and-is-served-only-by-an-agent-that-declared-realtime_proxy)): a `realtime: yes` verdict (manual) on a model of an `sglang_omni` server started with `--enable-realtime`, relayed through §4.5's route.
- **Agent `0.19.1` → `0.19.2` is PATCH** (§7.1): no `agent.Features` entry changed. Against an older agent the types are
  harmless: it ignores the type string, so the gateway sees a best-effort context and no `sglang:` queue gauge, and the agent
  still sends the `/props` probe.

**`strata` is Strata's `strata serve`, launched as an agent child
([ADR-111](../09-architecture-decisions.md#adr-111--strata-one-type-string-for-an-application-and-a-runtime-spec-a-main-last-gpu-placeholder-and-an-opt-in-windows-job-object-process-tree)).** Read off
`Niko1221/Strata@c6f6427` (release 0.2.17, engine 0.1.63); the same string is also an
application type ([Routing & Model Selection §1](routing-and-model-selection.md#1-data-model)).
Its facts, each from the code:

- **Detection** matches the binary's basename exactly, case-insensitively: `strata`,
  `strata.cmd`, `strata.exe`, or an engine helper `strata-<name>` / `strata-<name>.exe`
  (`strata-vision.exe`), checked after every other row. A name that merely contains the
  word (`mystrata-tool`, `stratagem`) stays `custom`. A spec whose binary is
  the bundled `python.exe` needs an explicit `type`.
- **Probe paths.** Metrics `/metrics?format=prometheus`, used verbatim, query included;
  context `/props`, read by the llama.cpp extractor (`default_generation_settings.n_ctx`
  first, so another `n_ctx` elsewhere in the body cannot win). The health path is the stock
  `/health`, which Strata answers without a key. Every other route needs the key, which the
  agent's own probes now send ([§3.2](#the-runtime-spec-api-token-a-deliberate-one-off-exception-to-no-secret-enters-the-gateway)).
- **`/props` is probed** for capabilities as for llama.cpp (`strata serve` serves it), and
  `EffectiveMappingContextProbePath` keeps the router's `/upstream/{model}/props` default for
  the type.
- **Role** falls back to chat. Live timings and live progress stay off.
- **Launch shape** (the portal template, filled into a new spec when the type is chosen; an
  edited stored spec is never prefilled): binary hint
  `%LOCALAPPDATA%\Strata\terminal\current\bin\strata.cmd` (the field takes the absolute
  path, `C:\Users\<user>\AppData\Local\…`, which must be in `runtime_allowed_binaries`), args
  `serve --config ${CONFIG_DIR}/strata.json --host 127.0.0.1 --port ${PORT} --output jsonl --shutdown-timeout 3` (`strata serve` has no `--gpu` flag; the card list is in the config file),
  env `STRATA_API_KEY=${API_TOKEN}`, `set_visible_devices` **on in `args` mode** (§3.3:
  the agent injects no `CUDA_VISIBLE_DEVICES`, which would renumber the cards from 0; the
  config's host-numbered `gpu` list is the enforcement, and its
  `${HOST_GPU_IDS_MAIN_LAST}` satisfies the args-mode placeholder rule — so a Strata spec
  saves only once it has a GPU row and the imported `strata.json`), startup timeout 960 s, health path `/health`,
  flavors `openai` and `anthropic`, `responses_mode` and `messages_mode` `passthrough`,
  `process_tree` `job` ([§3.9](#39-the-windows-process-tree-process_tree)). The run config
  itself is the config file `strata.json` ([§3.5](#35-config-files-the-agent-writes-before-it-launches-the-child)),
  imported from `strata launch` ([§11.5](#115-what-each-remaining-tab-shows)). `--shutdown-timeout 3`
  because the agent drains in-flight requests itself before it signals (§6), so Strata's own
  second drain is redundant. **Which binary the template documents:** `strata.cmd` starts correctly in job mode and stops cleanly through Ctrl-Break (both verified on hardware, 2026-11-23, see §3.9); cmd.exe's "Terminate batch job" prompt only adds a cosmetic log line and a root exit code of -1, so the bundled `python.exe` fallback is not needed.
- **GPU roles are the row order.** The first GPU row is main, the rest helpers;
  the imported config's `"gpu": "${HOST_GPU_IDS_MAIN_LAST}"` moves the main card last for Strata's stage order (a comma-separated string, valid JSON before expansion; Strata reads `"0,1,2"` like `[0,1,2]`), and `"gpu_order": "as_given"` stops Strata reordering them. A `gpu` set by hand wins over `gpu_roles` upstream, so the file carries no `gpu_roles`.
- **The startup timeout is 960 s**, `max(engine_ready_s, 900) + 60` for Strata's default
  engine wait of 900 s, so the agent never gives up before Strata does. `engine_ready_s`
  is that ceiling, not a load time (a real load took one to two minutes). Against the
  default `server_agent` `timeout_ms` of 600000 this raises `timeout_ms_below_startup_timeout`
  (§11.5) — truthfully; the type note says to raise the parent application's timeout to at
  least 960000 ms.
- **Windows account.** The supported setup is the agent running under the account that
  installed Strata: the install is `%LOCALAPPDATA%`-relative and the run config's
  `component:` references resolve per user. An agent under LocalSystem or another account is
  unsupported for Strata.
- **Host paths are refused** for a Strata target, on the translate path and in the raw
  passthrough body ([Compatibility & Inference §3.1](compatibility-and-inference.md#31-openai-chat-completions)).

**Strata's telemetry endpoints, prepared but not yet read.** `strata serve` offers more than
the gateway reads today. With the spec token now on the agent's probes, all of these are
reachable; which of them the portal shows is a follow-up.

| Endpoint | Auth | What it is | Read today |
|---|---|---|---|
| `/health` | none | `{"status":"ok","service":"strata","loaded":…}` | the agent's health probe |
| `/v1/models` | key | one model, id = the config's `model_name`; newer releases add `status.value`, `context_length`, `meta.n_ctx`, `architecture.input_modalities` | by the gateway for a `strata` **application** (context and vision, [Routing & Model Selection §1](routing-and-model-selection.md#1-data-model)) |
| `/props` | key | llama.cpp-shaped server properties, with the context size | context and capability probes |
| `/metrics` | key | JSON by default; Prometheus with `?format=prometheus` or an `Accept` of `text/plain`/openmetrics, with llama.cpp's names (`llamacpp:requests_processing`, `llamacpp:requests_deferred`, `llamacpp:prompt_tokens_seconds`, `llamacpp:predicted_tokens_seconds`) plus `strata:*` counters (`strata:drafts_offered_total`, `strata:drafts_accepted_total`, …) | running and queued counts only |
| `/v1/telemetry` | key | Strata's versioned telemetry contract (upstream `docs/TERMINAL_TELEMETRY_FIELDS.md`) | no |
| `/slots` | key | llama.cpp-style slot state | no |
| `/v1/status` | key | server status, with the engine version | no |

The desktop app's LAN share (the app port + 1) serves only `/v1/models`,
`/v1/chat/completions`, `/v1/messages` and `/v1/responses` and none of the endpoints above.
Per-request rates come from the `timings` object of chat completions. `strata serve`'s
`/v1/messages` and `/v1/responses` carry none, so for a streamed Claude Code or Codex request
the gateway measures both rates itself (#426): generation over the first-content-to-end window,
prompt over the time to first content. The prompt figure needs 256 processed tokens, is
analytics-only and never feeds routing: it errs low when the upstream reports its cache reads
and reads high when an upstream reuses a prefix cache without reporting it ([Telemetry §8.4.3](telemetry-usage-observability.md#843-running-connections-active-requests)).
A buffered `/v1/messages` or `/v1/responses` records none. Candidate follow-ups: host tokens/s
gauges, speculative-draft acceptance, conversation-cache hits, the engine version in the agent
panel.

**`ollama` is the one row whose verb is not `GET`, and having it wrong made
that probe unsatisfiable for as long as it existed (issue #54, fixed).**
Ollama's `/api/show` is POST-only and takes the model in the body; since
server v0.7.0 it answers a `GET` with `405` `text/plain` (a `404` before
that), so the probe reported `context_probe = "unreachable"` on every cycle
forever — indistinguishable, in the portal, from a genuinely misconfigured
endpoint. Two consequences of the body carrying a model name, both
load-bearing. A spec with no model resolved yet issues **no request at all**
(`collector.ErrOllamaModelRequired`): Ollama answers a modelless POST with
`400 model is required`, so sending it would spend a round trip to learn
what the agent already knows. And the model joins the context cache's
invalidation key beside the PID, `Type` and `ContextProbePath`
([§10](#10-runtime-status-volatile-and-a-full-snapshot-every-time)), because
**one `ollama serve` process serves many models**: repointing a running spec
at a different model changes which model's context length `/api/show`
reports, with the same PID throughout.

**`llama_cpp` in multi-model router mode is its own probe state, not a broken
server (issue #55).** llama.cpp's `llama-server` can run as a multi-model
router that spawns per-model children; in that shape `GET /props` (no
`?model=`) answers with a dummy document carrying `"role": "router"` and
`n_ctx: 0`, and `/metrics` requires `?model=<name>`, answering `400` otherwise.
The context probe recognizes the `role: "router"` dummy — the same
discriminator the capability probes already gate on — and reports a distinct
`context_probe = "router"` (the portal shows its own neutral "Router mode" chip)
rather than recording that `0` or collapsing it onto `unreachable`. The metrics
scrape now **rejects any non-2xx reply**: previously it read a `400` body as an
empty metric set and recorded a plausible idle `active=0/queue=0` with
`metrics_probe = "ok"`; it now reports `unreachable`, honestly. A router
server's per-model context and metrics live behind `/v1/models` and
`/metrics?model=<name>`; probing those per model is separate work (issue #49).

**What the number means did not change, and that was a decision rather than
an omission.** `/api/show`'s `model_info.<arch>.context_length` is the
MODEL MAXIMUM and stays the reported figure. Ollama also exposes
`/api/ps`, whose `context_length` is a different quantity — the loaded
runner's effective `num_ctx`, and `0` when nothing is loaded — so switching
to it would silently change what every operator reads off this column for
every Ollama spec. That is its own change with its own migration story, and
it is **out of scope** here.

**Resolution happens gateway-side, and only the resolved values cross the
wire.** `EffectiveRuntimeSpecType` + `DeriveProbePaths` run in
`internal/portal` when the runtime-config document is assembled; the agent
receives concrete `type`/`metrics_path`/`context_probe_path` values in its
`AgentRuntimeSpecDTO` — it never re-implements the detection or the per-type
table itself. The portal's own `GET` additionally echoes **read-only**
`effective_type`/`resolved_metrics_path`/`resolved_context_probe_path`
alongside the raw stored `type`/`metrics_path`/`context_probe_path`, so an
operator relying on auto-detect can see the outcome without guessing, and one
that types a raw override still sees the exact resolved string the agent will
use. An invalid `type` (anything that is neither empty nor one of the six named
kinds above) is refused before any mutation as `runtime_spec.type_invalid`
(400).

What the resolved paths are actually *used for* — the per-child probe cycle
itself, and the three sample fields it fills — is [§10](#10-runtime-status-volatile-and-a-full-snapshot-every-time)
below.

**A `server_agent` application's three gateway-side probe fields are cleared
by the portal, and the gateway derives their effective values itself.** An
ordinary application's `context_probe_path`/`loaded_models_path`/
`loaded_models_format` drive the gateway's own app-level context probe and
model-status poller against the application's single upstream (§7 of
[Routing & Model Selection](routing-and-model-selection.md#7-model-selection-metrics)).
A `server_agent` application has no single upstream to probe that way: its
upstream is the agent's router, whose routes are fixed
([§4.1](#41-control-routes)), and model discovery and context size come per
model, from each managed child's own runtime spec. The application editor
therefore **disables and clears** those three fields specifically for
`type === 'server_agent'`, so a value left over from an earlier, different
application type never lingers unread on the stored row. Two pure resolvers
in `internal/routing/application_probes.go` supply what the fields would say:

- `EffectiveLoadedModelsProbe` returns the stored `loaded_models_path` and
  `loaded_models_format` when the path is set. Otherwise it returns
  `/running` and `llama_swap` for a `server_agent` application, with no
  feature gate, because every agent router serves that route. A failed ask
  gives "cannot confirm", never a wrong answer.
- `EffectiveContextProbePath` returns the stored `context_probe_path` when it
  is set. Otherwise it returns `/upstream/{model}/props` for a `server_agent`
  application whose agent declares `runtime_upstream_props`
  ([§7](#7-feature-negotiation)), because an older router answers that probe
  with 404 forever.
- `EffectiveMappingContextProbePath` narrows that answer for one mapping by
  its spec's effective type (`EffectiveRuntimeSpecType`): the router default
  becomes "no probe" for a type whose server serves no `/props` — `vllm`,
  `tgi`, `ollama`, `vllm_sr` and `sglang`, which state their context size on
  another path (the table below), and `stable_diffusion_cpp`, `audio_cpp` and
  `sglang_omni`, which have none. `llama_cpp`, `strata` (whose `strata serve` serves
  a llama.cpp-shaped `/props`) and `custom` (the detection
  fallback, which may be a llama-server under another name) keep the default,
  and a stored `context_probe_path` still wins for every type. The router
  forwards the passthrough to whatever child runs, so before this narrowing a
  child without `/props` answered 404 to app health's `{model}` pass on every
  cadence tick (the application's health-check interval, 30 s by default), a
  second time after the 2 s retry, and gave back nothing: no context size and
  no capability verdict, which only a llama.cpp `/props` document carries.
  Such a type's context size, where it has one, comes from the agent's own
  per-type probe, which the benchmark falls back to
  ([§10](#10-runtime-status-volatile-and-a-full-snapshot-every-time)).

The readers that go through the resolvers are the speed benchmark's cold
check ([§11.9](#119-manual-runs-on-an-images-only-mapping)), the residency
check the Load and the VRAM run share (`modelResident`,
[§11.6](#116-the-vram-benchmark-load-one-model-alone-and-measure-what-it-costs)),
the model warmer's skip-if-loaded check, the context-size read of the speed
benchmark and of the standalone context probe (`startContextProbe`), and app
health's `{model}` context pass. The two gateway-side writers of the
loaded-model registry, the ones that probe for themselves, stay on the raw
stored field: app health's loaded pass and the load core's
`reflectLoadedAfterLoad` (the Load and the VRAM run). The third writer is the
agent ingest, which stores the agent's own report (`SetAgentReport`). For a
`server_agent` application the agent's own report is the registry's truth, and
an entry from a one-shot gateway poll would stay "loaded" for as long as the
agent reports an empty set.

An application-level value set through the API still wins over the derived
one. That is an API-only escape hatch, and the next save from the form clears
it. The supported per-model override is the runtime spec's own
`context_probe_path` (above), which the agent's own probe uses. The
application DTO echoes only the stored values: the context source differs per
spec and per agent feature, so no application-level value would be true.

`capacity_probe_path` is the one sibling field this does **not** apply to: it
stays backend-only (feeding the capacity benchmark, [Routing & Model Selection
§6.1](routing-and-model-selection.md#61-cp1cp2--the-capacity-benchmark-engine))
and was never surfaced in the application editor at all, for any application
type.

#### A worked `sd-server` launch under `stable_diffusion_cpp`

stable-diffusion.cpp's `sd-server` (`leejet/stable-diffusion.cpp`) is the
image backend behind `POST /v1/images/generations` (see [API Compatibility &
Inference](compatibility-and-inference.md#34-openai-images-generations)), and
it is the first runtime this chapter documents that is not shaped like a
chat/completions server. `RuntimeSpec` — `Binary` plus an opaque `Args` array,
`Env`, `WorkDir`, `ListenPort` and the timeout fields above — expresses its
launch, multi-file model weights included, with **no schema change**: a spec is
1:1 per `ModelMapping`, so each mapping under the agent's router port launches
its own process.

**A kind of its own, which reverses an earlier `custom`-only decision**
([ADR-044](../09-architecture-decisions.md#adr-044--stable-diffusioncpp-is-a-first-class-type-and-openai_images-is-a-coarse-opt-in-flavor)
(d)). That decision chose `Type: "custom"` over a dedicated kind because a new
kind would touch thirteen files for auto-detection and a friendlier dropdown
label, while `custom` with explicit paths cost nothing. The kind exists as
`stable_diffusion_cpp` because it was requested explicitly, and because it does
not carry only a label. It carries behaviour:

- **A health path that works by default.** `sd-server` answers `GET /health`
  with 404 (measured), and the agent kills a child whose health path keeps
  failing once `startup_timeout_seconds` elapses, so the stock default made
  every `sd-server` spec that left the field empty unusable, and an explicit
  health path was the only way around it. Whenever a spec's
  `health_path` is empty, the backend (`runtimeSpecHealthPathDefault`,
  `internal/portal/service_runtime.go`) now picks it from the spec's
  **effective** type — the explicit `type`, or the one detected from `binary` —
  and stores `/v1/models` for `stable_diffusion_cpp`, `/health` for every other
  kind.
- **The form's argument guidance.** With the kind selected, the spec editor
  shows `sd-server`'s own argument shape (`--listen-port ${PORT}`, literal
  weight paths) and a note on the type field saying why; its hardcoded-port
  warning recognises `--listen-port` as well as `--port`.
- **Detection.** A binary whose basename contains `sd-server` or
  `stable-diffusion` resolves to the kind under Type Auto.

Both probe paths default to empty (the table above), exactly as `custom`'s do.
Every other site that keys behaviour off the resolved kind — the
live-timings-capable set, the two live-progress kind resolutions, the
live-progress shape gate, the benchmark runner's live-progress lookup and the
agent's own capability probes — was checked and treats the kind as neither
live-timings- nor live-progress-capable, which is correct for an image server;
none needed a change, and the agent needs none either.

**How the form treats the health path**, because the form cannot see what the
backend sees: under Auto the form does not know what `binary` will detect to
(that detection is Go-only), so its own displayed default is a guess.

- On a spec's **first write**, an untouched health-path field — one still
  showing the current type's displayed default — is sent **empty**, so the
  backend's effective-type default decides. A first write is a create, and
  also an edit of a mapping that has no spec yet (`configured: false`),
  where the field shows the form's own fallback rather than a stored value.
  Edit reaches that state readily: it is offered on every row, deleting a
  spec keeps its mapping, and a create whose spec write failed leaves a
  mapping to retry through Edit. Type Auto with an `sd-server` binary
  therefore gets `/v1/models` too, rather than the `/health` the form was
  displaying.
- A change of the type field to an **explicit** type, on create and on edit
  alike, moves an untouched field (one still showing the previous type's
  displayed default, Auto's `/health` included) to the new type's default, and
  leaves an edited one alone. A change **to Auto** moves nothing: Auto's
  `/health` is a guess, not a default, so the field keeps what it shows and an
  `sd-server` spec switched to Auto on edit keeps `/v1/models`.
- An empty field is sent empty, so the backend's effective-type default
  decides; the field's placeholder names that default for an explicit type and
  is blank under Auto.
- On an **edit of a stored spec**, the field is sent exactly as displayed, so
  the backend never re-derives a stored value: it changes only when the
  operator edits it or a type change visibly moves it.

`Type: "custom"` with an explicit `health_path` still works: the kind is a
default, not a requirement.

A representative spec:

```json
{
  "type": "stable_diffusion_cpp",
  "binary": "/opt/sd-server/sd-server",
  "args": [
    "--listen-port", "${PORT}",
    "--diffusion-model", "/srv/models/sdxl/unet.safetensors",
    "--vae", "/srv/models/sdxl/vae.safetensors",
    "--clip_l", "/srv/models/sdxl/clip_l.safetensors",
    "--clip_g", "/srv/models/sdxl/clip_g.safetensors"
  ],
  "startup_timeout_seconds": 300
}
```

It names no `health_path`, and is stored with `/v1/models`. What each remaining
fact about this runtime is, and why:

- **Why `/v1/models` is the health path.** The chosen path was verified
  directly against `leejet/stable-diffusion.cpp` at commit `cc515a0`
  (2026-09-16, the current `master`): `examples/server/main.cpp` constructs the
  model context and only calls `svr.listen()` afterward — the listen port never
  opens until the model has loaded — and `examples/server/routes_index.cpp`
  registers `svr.Get("/", ...)` unconditionally, with no auth check, which
  returns the bundled or placeholder page with an implicit `200` (the one
  exception is an operator who also passes `--serve-html-path` pointing at a
  file that cannot be read, which 500s — avoid that flag, or point it at a file
  that exists). The server's own `README.md` says the same thing in its own
  words: "After the server starts successfully: the web UI is available at
  `http://127.0.0.1:1234/`." `GET /v1/models`
  (`examples/server/routes_openai.cpp:250`) is an equally unconditional `200`
  and has no file-path dependency at all, and it is part of the documented
  OpenAI-compatible surface (`examples/server/api.md`) rather than the index
  page — the more future-proof choice if a later release changes how `/`
  decides what to serve, and the reason it is the kind's default. `/` remains a
  valid explicit `health_path`. What is not valid is the agent's own fallback:
  `pollHealth` (`server-agent/internal/runtime/manager.go`) probes `/health`
  for a spec that arrives with no health path at all.

- **The weights path is written literally in `Args`; `${MODEL}` is not
  used.** `${MODEL}` resolves to `spec.UpstreamModel`
  (`server-agent/internal/runtime/policy_local.go:885-890`) — the
  application-side model **name** the owning mapping carries — while
  `sd-server`'s `-m`/`--model`, and the standalone `--diffusion-model`/
  `--vae`/`--clip_l`/`--clip_g`/`--t5xxl` flags, all take filesystem
  **paths** (`leejet/stable-diffusion.cpp`
  `examples/common/common.cpp:381-462`). A name is not a path, so every
  weights file an `sd-server` spec needs is a literal string in `Args`
  instead. `${PORT}` (same file, lines 877-879) has no such mismatch and is
  used exactly as documented in
  [§3.2](#32-placeholders-and-why-no-secret-enters-the-gateway) above — the
  agent's chosen listen port substitutes directly into `--listen-port`.

- **The timeout budget needs headroom well past the general 30 s
  default.** `defaultApplicationTimeoutMS = 30000`
  (`gateway/backend/internal/portal/service_applications.go`) is the
  application-level default for every type except two, which default to
  600000 for this reason: `server_agent` (`defaultServerAgentTimeoutMS`, the
  parent of every agent-launched `sd-server`) and the external
  `stable_diffusion_cpp` application type (`defaultStableDiffusionTimeoutMS`)
  — see [§12](#12-the-timeout-budget) for the full timeout table. That default
  covers the *parent application*; an operator who lowers it, or who leaves
  a `startup_timeout_seconds` too tight for a multi-gigabyte checkpoint to
  load, reintroduces the 30 s failure mode the parent default exists to
  avoid. A real text-to-image request is seconds to low minutes of
  inference (a 512x512 generation measured about 17 s) on top of a cold
  model load that can itself take minutes.

- **No authentication, wide-open CORS — run this behind the agent or a
  network boundary, never exposed directly.** Verified directly:
  `examples/server/main.cpp`'s `set_pre_routing_handler` echoes the
  request's `Origin` header (or `"*"` when absent) back as
  `Access-Control-Allow-Origin`, sets `Access-Control-Allow-Credentials:
  true`, and allows every method and header; no handler under
  `examples/server/` reads an `Authorization` header or any bearer/key
  equivalent, and `SDSvrParams` (`examples/server/runtime.h:20-30`) has no
  such field to configure one. The `${API_TOKEN}` placeholder therefore has
  nothing to bind to for this runtime: setting `api_token_mode` on the spec
  produces a value `sd-server` never inspects. Its own default `listen_ip`
  is `127.0.0.1` — loopback-only — which already matches the one address
  this agent's own health probe ever dials
  (`endpointFor`, `server-agent/internal/runtime/manager.go:490-492`, always
  `http://127.0.0.1:<port>`); leave `--listen-ip` unset rather than binding
  it to a routable address.

- **Live progress is legitimately empty for this runtime.** Verified
  directly: the library declares a progress callback
  (`sd_progress_cb_t`/`sd_set_progress_callback`,
  `include/stable-diffusion.h:450,455`), but nothing under
  `examples/server/` ever calls `sd_set_progress_callback` —
  `examples/server/main.cpp` wires only `sd_set_log_callback`. The native
  `sdcpp` API's own async job states
  (`queued`/`generating`/`completed`/`failed`/`cancelled`,
  `examples/server/api.md`) carry no percentage or step field either. There
  is nothing for this gateway's live-progress machinery to read from this
  runtime — that is a fact about `sd-server` as shipped, not a gap here.

- **An agent-launched `sd-server` serves images only when both flavor stages
  admit it.** Candidacy gates on the parent `server_agent` application's
  `api_flavors`, and the images relay then enforces the resolved spec's own
  (`targetServesFlavor`, [API Compatibility & Inference
  §6](compatibility-and-inference.md#6-endpoint-modes-and-native-passthrough)),
  so `openai_images` must be in both. A spec is **images-only** when its
  flavors list `openai_images` and neither text flavor (`openai`,
  `anthropic`); an empty list is not. Such a child receives no text request,
  although its parent keeps `openai` for its text siblings:
  `/v1/chat/completions` refuses it at the translate dispatch
  (`targetIsImagesOnly`) with 404 `routing.no_model_route`, and `/v1/responses`
  and `/v1/messages` refuse it too, ordinarily with their `*.endpoint_disabled`
  404, because it lists neither endpoint's flavor. None of these refusals is
  retried against another application. No listing offers it as a text model
  either, while its spec can be read: every listing, and the unknown-model
  redirect's offering, reads a mapping's flavors from its spec by the rule
  dispatch follows, so the child carries `openai_images` alone, and that only
  while its parent declares the flavor too
  ([ADR-045](../09-architecture-decisions.md#adr-045--a-model-listing-advertises-what-dispatch-serves-one-flavor-rule-read-from-the-spec),
  [API Compatibility & Inference
  §9](compatibility-and-inference.md#9-model-discovery)). The gateway's own background chat
  prompts skip it too: the benchmark scheduler and the model warmer judge a
  mapping by its effective flavors ([Routing & Model Selection
  §7](routing-and-model-selection.md#7-model-selection-metrics)), and a speed
  benchmark's cold pass on a `server_agent` application streams to no sibling
  at all. No run an operator starts by hand sends it one either: a context
  probe or a mapping-scope benchmark of such a mapping is refused with 409
  `benchmark.images_only`, an application- or server-scope benchmark skips it,
  and a Load or a VRAM probe starts the child through the router's ensure
  route without generating, on an agent that declares `runtime_ensure`
  ([§11.9](#119-manual-runs-on-an-images-only-mapping)).
  A spec that keeps `openai` stays a text candidate its
  upstream cannot serve, so an `sd-server` spec lists `openai_images` alone
  ([API Compatibility & Inference
  §6](compatibility-and-inference.md#6-endpoint-modes-and-native-passthrough)).
  Two runtime warnings name the two ways to get this wrong (§11.5):
  `api_flavors_text_on_stable_diffusion` for an `sd-server` spec whose flavors
  are not images-only, and `api_flavors_not_on_application` for a spec that
  lists `openai_images` alone under a parent that lacks it, which leaves the
  child served, and listed, under no API at all. An advisory one,
  `api_flavors_no_audio_on_sglang_omni`, is the audio counterpart for an
  sglang-omni spec (below).
  Both forms offer `openai_images` as a third flavor checkbox, in the shared
  `ApiVariantControls`: tick it on the
  `server_agent` application for candidacy and on each image spec for the
  relay. It is opt-in: the `server_agent` application form does not tick it
  by default, and a spec's first write — the create form, or Edit of a
  mapping that has no spec yet — starts from its parent application's flavors
  without `openai_images`, unless the parent lists `openai_images` alone,
  which the first write then inherits
  ([§11.5](#115-what-each-remaining-tab-shows)). The spec type sets no flavor
  in the backend; the launch-spec form does, for an untouched spec: switching
  its Type to `stable_diffusion_cpp` while the flavors still equal the parent's
  template ticks `openai_images` alone and disables both endpoint modes, and
  switching back to an explicit non-sd type restores what that replaced
  ([§11.5](#115-what-each-remaining-tab-shows)). The type field's note for
  `stable_diffusion_cpp` says which boxes to tick.

- **Its `image` verdict is automatic too, read through the agent rather than
  around it.** The gateway's health loop reaches only an **external**
  `stable_diffusion_cpp` application's `/sdcpp/v1/capabilities` — the agent's
  router passes only `/props` (and, since 0.11.0, an audio.cpp child's
  `/v1/audio/voices`, and since 0.13.0 its `/v1/models`) through per model, so the health loop cannot reach an
  agent-launched sd-server child's capabilities document at all. Instead the agent's own per-type
  capability probe reads that same document over its loopback connection to
  the child and reports the verdict under the identical `sdcpp_capabilities`
  source (§10; [Routing & Model Selection
  §2.3](routing-and-model-selection.md#23-the-capability-gate)), but only
  while the gateway declares the agent feature `capability_source_sdcpp` —
  while it does not, the child is not probed at all and a verdict cached
  earlier is not sent, and the agent re-asks the gateway at most every 30 s
  (§10). **One limit remains: a
  spec that has never run.** The images gate refuses a request for a mapping
  without an `image: yes` verdict before the router could even start the
  child to ask it, so an unpinned spec's first request has no document for
  either reader to have read yet. Pin the spec, start it once so the
  automatic path can run — a Load from the Models catalog does, on an agent
  that declares `runtime_ensure` (§11.9) — or set the verdict by hand once (after which it is
  stored, like any other verdict) — the manual path also remains the only one
  for a gateway or agent build old enough to predate this source. Until the
  verdict arrives no listing offers it for use: the portal chat offers a model
  whose only flavor is `openai_images` only with `image: true`, the Models
  view's "Available via" column shows it with a muted "no image verdict" note
  instead of a flavor, and no text listing names it ([API Compatibility &
  Inference §9](compatibility-and-inference.md#9-model-discovery)).

The facts above about `sd-server` itself were checked against
`leejet/stable-diffusion.cpp` at commit `cc515a0` (`master`, 2026-09-16); a
later `sd-server` release could in principle change any of them.

### 3.5 Config files the agent writes before it launches the child

A launch specification can carry **zero or more config files**, each a
`{name, content}` pair of plain text (issue #257,
[ADR-066](../09-architecture-decisions.md#adr-066--agent-provisioned-config-files-one-child-per-spec-a-0n-config-files-facet-written-to-an-agent-owned-directory-a-config_dir-placeholder-and-non-secret-content-only)). The agent writes them into an agent-owned directory
**before it execs the child**, and the spec's `args` or `env` point the server at
them with `${CONFIG_DIR}` ([§3.2](#32-placeholders-and-why-no-secret-enters-the-gateway)).

It exists because a launch specification could otherwise express only a command
line. A server that reads the models it serves from a config file — audio.cpp's
`server.json`, an array of `{id, path, task, mode}` — had that file made by hand
on every host, outside the run-spec workflow, and the id in it drifted from the
`upstream_model` the gateway rewrites a request to: audio.cpp then answers
`unknown model id: <name>`, which surfaces as an HTTP 500. With the id written
as `${MODEL}` in the file's content, the drift is impossible by construction.
**One child still serves one spec**: each spec provisions its own files, port and
GPU, and a shared server assembled from several specs was rejected because it
would make lifecycle, admission and GPU accounting server-scoped (ADR-066). A
replicable spec runs one child per **instance** instead, and the rule holds per
instance: each provisions its own config directory (`<S>#<k>` for k ≥ 1) and its
own ephemeral port ([§6.1](#61-one-lifecycle-per-instance)).

The facet is general, not audio.cpp-specific, and holds up to **16 files per
spec**, so a server that needs a per-model or per-voice file as well is covered
without a second mechanism. A spec with none (`config_files: []`, the default of
every spec that predates the facet) behaves byte-for-byte as before: the base
directory is not even required.

**Where the files go.** `<config_files_dir>/<spec-id>/<name>` for instance 0 —
every spec that is not replicable has no other — and
`<config_files_dir>/<spec-id>#<k>/<name>` for instance k ≥ 1 of a replicable spec
(§6.1: each instance is its own process with its own port, and a file may carry
`${PORT}`), under an agent-owned base directory the operator sets on the agent
(`config_files_dir`, [§15](#15-configuration-reference); default
`server-agent-config-files` beside the binary). It is **never the spec's
`work_dir`**: that is operator-chosen and may be a read-only mount or the
binary's own directory, so the one place the agent can be sure to write is a
directory it owns. The per-instance subdirectory, keyed by the instance key
(`S` or `S#k`), is what makes uniqueness structural — two specs, or two instances
of one spec, that name their file `server.json` land in different directories and
can never overwrite each other. The gateway supplies a
file's relative name and content and **never where on the host it is written**,
exactly as it never supplies the binary allowlist.

Each file is written **on every launch** (an idempotent overwrite) **after** the
listen port is chosen and the placeholders are resolved, and **before** the
`exec`, so `${PORT}` in a file is the real port of that generation. The write is
atomic — a temp file created inside the target directory, `chmod 0600`, renamed
into place, the same helper the runtime-config cache uses (§8.1) — so a child, or
a crash mid-write, sees the old file or the new one and never a torn one. The
per-instance directory is created `0755` if needed. The whole spec's files are
validated and expanded **before the first byte is written**, so a bad second file
cannot leave a half-provisioned directory behind. A change to a spec's
`config_files` is **launch-affecting** ([§5.6](#56-what-a-pushed-config-applies-and-what-it-does-not)):
the child reads its files at startup, so a content edit relaunches it.

**What a file's content may contain.** Placeholders are expanded in content by
a small expander over the **same resolver** the `args`/`env` pass uses
(`resolveNonSecretToken`), restricted to the **non-secret** tokens: `${PORT}`,
`${MODEL}`, `${HOST_GPU_IDS}`, `${HOST_GPU_IDS_MAIN_LAST}`, `${CUDA_DEVICES}`, `${VULKAN_DEVICES}`,
`${METAL_DEVICES}` and `${CONFIG_DIR}`, each meaning exactly what it means on the
command line — with one difference in spelling: on a **Windows** agent,
`${CONFIG_DIR}` in **content** resolves with forward slashes (`C:/…/<spec-id>`),
because the native `C:\…` form is invalid inside a JSON string (`\U` and `\s` are
not JSON escapes) and Win32 file APIs, Python and the common config formats
accept forward slashes (`contentPathsUseSlashes`, applied in
`expandNonSecretText` to the `surfaceConfigFileContent` surface only). In `args`,
`env` and a declared log file's path it keeps the native form, and a `wsl` spec
resolves to a POSIX path either way. `${API_TOKEN}` and any `${AGENT_ENV…}` spelling are **hard
errors** in content, as is a `PORT`-prefixed near-miss; every other `${…}`
passes through literally, so a server's own templating survives. The expander is
deliberately not `expandSpec`: that function *resolves* the two secret
placeholders and records secret spans so the reported command can mask them,
neither of which means anything for a file that lands on disk and is never
reported. A written file outlives the process and sits where other local users
and backups can read it, so a decrypted secret is never put there; secrets keep
travelling through `env`/`args`, where the reported command masks them. Errors
name the offending token, never a value. The gateway refuses the two secret
placeholders at submit time as well.

**A worked example: Strata's run config.** A `strata` spec (§3.4) carries one file,
`strata.json`, which the portal's "Import run config" action makes from the JSON
`strata launch` wrote (§11.5) and the args name as `--config ${CONFIG_DIR}/strata.json`.
Shortened, with the paths redacted, the stored content looks like this:

```json
{
  "exe": "component:strata-engine",
  "args": ["--pack", "C:\\Users\\<user>\\…", "--max-context", "262144", "--vision", "--kv", "fp16"],
  "vision": {"exe": "…", "mmproj": "…", "model": "…", "gpu": true, "max_tokens": 1024},
  "layer_split": "auto",
  "vram_reserve_mib": 700,
  "engine_ready_s": 1845,
  "log": "${CONFIG_DIR}/engine.log",
  "model_name": "${MODEL}",
  "gpu_order": "as_given"
}
```

`model_name` is `${MODEL}`, so the id Strata lists can never drift from the mapping's
upstream model, and, when the server's agent declares `runtime_log_files`, the import
rewrites the source's `log` to `${CONFIG_DIR}/engine.log` and declares that file as the
spec's log file `engine` (below and §14.9); on a Windows agent the forward-slash
`${CONFIG_DIR}` above is what keeps this JSON valid. An older agent writes the native
`C:\…` form there, which is invalid JSON, so for it the import keeps `log` as written
(§7.1). The card order is the file's `"gpu": "${HOST_GPU_IDS_MAIN_LAST}"` (`strata serve` has no `--gpu` flag): the import drops the source's `gpu`,
`gpu_roles`, `gpu_cards` and `gpu_order`, writes that `gpu` (none when the source named no cards) and sets `"gpu_order": "as_given"`. The key is
never in the file; it travels as `STRATA_API_KEY=${API_TOKEN}` in `env`, and every key named
`api_key` (any case, at any depth, e.g. inside `vision`, whatever its value) in the pasted
JSON is dropped with a notice. For this file the import proposes a
startup timeout of `max(1845, 900) + 60` = 1905 s.

**Names, counts and sizes.** The gateway's runtime-spec PUT refuses a list
that breaks any rule with 400 `runtime_spec.config_files_invalid` (the message
names the file and the rule, never its content, which can hold the very secret
that tripped the check): at most 16 files; each name a single file name (no
separator of either OS, no `:` volume or stream marker, not blank or `.`/`..`, no
control character); names unique **case-insensitively**; each content at most
64 KiB; no secret placeholder. Count and size are the gateway's alone: the agent
does not re-check them (`ParseConfig` never counts files or measures content). The
agent does not trust that the name rule ran, and layers two checks of its own, which
cover **names** and path **containment** only:

- `ParseConfig` applies the **gateway's name rule, no stricter and no laxer**, to
  every spec. It is the single parser for gateway- and file-mode documents, so a
  stricter rule would fail a document the gateway already stored and take the
  whole runtime configuration down. A bad or repeated name is therefore a **hard
  parse error for the document**, like a duplicate spec id (§8.1), reported as
  the closed code `invalid_config_file_name` (§8.3); only a hand-written
  file-mode `runtime.json` can reach it.
- The **write boundary** adds the platform strictness that one spec should fail
  alone rather than the document: a trailing dot or space (Windows strips them,
  aliasing another name), a Windows reserved device name (`CON`, `NUL`, `COM1`…,
  with or without an extension), and an invisible Unicode format character (a
  bidirectional override can make a name read as another extension). It applies
  on every GOOS, because the document may be authored on one OS and run on
  another. It also requires the spec's directory to lie **strictly inside** the
  base — a file-mode spec id such as `../evil` would otherwise resolve beside or
  above it — compared lexically on purpose, like the work-directory check.

**Failure classification.** The faults a retry can never fix — a secret or
malformed placeholder, an unsafe name, a spec id that escapes the base, a spec
that has files on an agent with no `config_files_dir` — are found by
`planSpecConfigFiles`, which joins the pre-port dry run (§3.2, port 0, because the
port only ever substitutes `${PORT}`) and reports `not_permitted`, rate-limited
like a bad `args` placeholder. The filesystem writes that follow are the only
step that can fail for an environmental reason (an unwritable directory, a full
disk, a failed rename), and that is `start_failed` with crash backoff, with a
message naming the file or directory — never `not_permitted`, which would claim
the configuration can never work (§6).

**A server's log file belongs in `${CONFIG_DIR}` (#430).** The recommended way to
make a server's own log visible in the portal is to point the server at
`${CONFIG_DIR}/<file>` (a `--log-file` argument, or a key in a config file) and to
declare the same path in the spec's `log_files` ([§14.9](#149-log-files)). The
Strata import does both (`importStrataRunConfig`, `strataRunConfig.ts`): `log`
becomes `${CONFIG_DIR}/engine.log`, declared as `engine`; a run config with
`replicas` gets one declaration per replica instead (`engine-r<i>` at
`${CONFIG_DIR}/engine.r<i>.log`, the names Strata derives itself, at most four, the
editor warning beyond that), and the Strata template's default declares `engine`
too. A re-import replaces exactly the rows it declares (`engine`, `engine-r<i>`) and
keeps the operator's others. All of this happens only while the server's agent
declares `runtime_log_files` (`StrataImportOptions.declareEngineLog`; a report that
has not settled counts as not declared): otherwise the import keeps the source's
`log`, declares no log file and warns that the engine log can be shown once the
agent is 0.26.0 or newer, and the template declares none (§7.1). A `${CONFIG_DIR}`
file is the one log file the agent treats as the generation's own, and it gets
three things an external path does not (`prepareLogFiles`,
`manager_log_files.go`):

- **The directory exists before exec.** If any declared file lies directly in the
  instance's `${CONFIG_DIR}`, the agent creates that directory (`0755`,
  `ensureInstanceConfigDir`) even when the spec has no `config_files`, because the
  server cannot create its log in a directory that does not exist. A failure is
  logged and the start goes ahead; the tab then reports `file_waiting`.
- **It is removed before exec**, so the file of a generation is that generation's
  alone and is tailed from offset 0 (`removeConfigDirLogFile`). Only a file whose
  **parent is the instance directory itself** (`logFileTarget.InConfigDir`) is
  removed: the removal runs on a directory handle from `openInstanceRoot`, does
  not follow the leaf (a symlink is removed as a link), and refuses a leaf that
  is a directory. A file in a **subdirectory** of `${CONFIG_DIR}` is tailed like
  an external path (from its end as of the start) and never removed, because the
  subdirectory could be a link the server planted. A file outside `${CONFIG_DIR}`
  is never removed or truncated by the agent. A file directly in `${CONFIG_DIR}`
  whose name is one of the spec's `config_files` (compared case-insensitively on
  Windows, exactly elsewhere; `logFileShadowsConfigFile`) is neither removed nor
  tailed: the agent has just written that config file for the child, so the
  declaration is refused and its tab shows `file_not_permitted`. The gateway and
  the portal refuse the overlap at submit time (§14.9); `ParseConfig` stays
  permissive, so a file-mode document with it remains valid.
- **A failed removal does not fail the start.** If the old file cannot be removed
  (a lingering process holds it without delete sharing, say), the name is stale:
  its tab gets a `file_stale` marker and the tail starts at the current end, so
  the previous run's lines are not shown as this run's.

A log file never fails a start and never relaunches a child: `log_files` is not
launch-affecting ([§5.6](#56-what-a-pushed-config-applies-and-what-it-does-not)).

**Negotiation and visibility.** Writing the file is an observable agent
behavior, so the agent declares `runtime_config_files` (`Since: "0.10.0"`, [§7](#7-feature-negotiation)).
The agent gates nothing on it; the portal reads it to warn that a connected
agent older than `0.10.0` would ignore the facet (§11.5). The file-mode upward
report masks a config file's content like an `env` value (§8.3).

### 3.6 RPC cluster members and heads

A **cluster** runs one model across several AI servers. A *head* is an ordinary
`llama_cpp` spec whose launch command carries `--rpc`: its `llama-server`
offloads part of the model to **members**, `ggml-rpc-server` processes on other
AI servers. The gateway configures, orders and secures the cluster; it is never
on the RPC data path. This section is the agent's half of that design; the
gateway's half is [§3.7](#37-the-gateways-half-of-a-cluster). It is
active only while the gateway declares `rpc_cluster`
([§7](#7-feature-negotiation)): without it the agent drops every `rpc_server`
spec and every spec carrying a `cluster` block (and their co-residency pairs) at
parse, so an old gateway, or a file-mode document, can never start a member as a
model and never run a head whose `${RPC_SERVERS}` would otherwise reach the
child as literal text.

**Heads.** A spec with a non-empty `cluster.endpoints` list is a head. The
endpoints are the members' addresses in operator order (that order is the
`RPC<n>` numbering), each with the device count the member exposes;
`cluster.transport` (`direct` or `relay`) and `cluster.network` (`mesh` or
`lan`) describe how they are reached, and `cluster.generation` is an opaque
value the gateway derives from its members' configuration. All of `cluster` is
launch-affecting, so a member-side fix that changes the generation (a matching
binary after a version mismatch, say) lifts a sticky verdict the head rests
under and relaunches it. The agent sets `GGML_RPC_NO_COMM=1` in a head's
environment (the data path is the plain RPC connection; this closes the
separate communicator listener on builds that would negotiate one).

**The rpc_server member kind.** A spec with `kind: "rpc_server"` runs
`ggml-rpc-server` instead of a model server. It has no upstream model, no
listen port and no health, metrics or context probe paths, is never replicable,
is addressed by its spec id on the `/rpc/*` routes below, and stays out of
model routing, `/v1/models`, `loaded_models` and the instance scaler. The agent
owns the bind and device flags:

- `-H`, `-p`, `-d` and `-c` are **agent-owned**; an operator argument that sets
  any of them (including the `--host`/`--port`/`--device`/`--cache` spellings
  and the `flag=value` form) is refused (`runtime.not_permitted`). Operator
  `args` carry `-t` and whatever upstream adds later.
- `-d` is the member's **device plan** (`memberDevicePlan`, the per-spec plan
  of §3.3) joined: the spec's GPUs as device names with the backend its own
  GPUs resolve to, in the declared order and with the declared host indices,
  or `CPU` for a member with no GPUs. A member never runs in
  visibility-variable mode on its own (`set_visible_devices` in `env` mode is
  refused on an `rpc_server` spec): without `-d` a multi-backend build exposes
  each card twice and shifts every `RPC<n>`. **One exception**, decided by the
  agent alone: a Vulkan member on a host with NVIDIA and AMD GPUs is planned as
  if `set_visible_devices` were on in `env` mode, so the agent injects
  `GGML_VK_VISIBLE_DEVICES` with the cards' Vulkan ordinals and `-d` names the
  renumbered `Vulkan0..k-1` of that filtered list (without it ggml numbers its
  own filtered list, not the loader's order). Such a member whose cards have no
  known ordinal is refused (`runtime.vulkan_mapping_unavailable`); a member
  whose backend cannot drive one of its GPUs is refused
  (`runtime.gpu_vendor_backend_mismatch`), each code on `last_error.code`. A
  member env entry that hand-sets the variable its plan injects is refused
  (`runtime.not_permitted`, with no code of its own): the agent's device list is
  numbered against its own value. A declared-GPU member whose backend cannot be
  resolved is a hard error. The banner's device count is checked against one
  device per distinct GPU key (vendor and index: NVIDIA 0 and AMD 0 are two
  cards).
- `-H`/`-p` follow the transport. `direct` binds `rpc.bind_ip` and `rpc.port`
  exactly (a mesh address, `0.0.0.0` on a LAN, or the server's LAN address).
  `relay` binds the child to `127.0.0.1` on an ephemeral port and listens on
  `rpc.bind_ip:rpc.port` with the agent's own relay (below). The parser drops a
  member (logged, the rest of the document applies) whose `rpc.transport` is
  neither `direct` nor `relay` (an empty one included: the relay and the
  observer each act on exactly one, so such a member would run and never be
  held), whose `rpc.bind_ip` is not an IP address, whose port lies outside
  1–65535, that has no `rpc` block, or that sets `listen_port` or
  `upstream_model`.
- **A launch change while claimed waits.** A launch-shape change of a member
  that a head holds or has reserved does not drain it: a member has no request
  in flight, so the drain would kill it at once and abort the head mid-request.
  The relaunch is deferred, and happens at whichever comes first: the claim
  ends (the hold ends and nothing reserves it, or the gateway releases it when
  the head stops), or a `POST /rpc/ensure` arrives while no head holds the
  member (only a reservation stands), in which case the ensure drains it and
  answers with the relaunched process. Either way the member comes back with
  its current launch. The gateway relaunches the head for any change of a
  member's launch inputs ([§3.7](#37-the-gateways-half-of-a-cluster)), and that
  head stop and the start after it normally carry the change through. If the
  member's document reaches its agent only after the new head has connected,
  the member keeps its old launch until that head next stops; it is never
  killed under a head.
- `GGML_RPC_NO_RDMA=1` is set: the transport is plain TCP, and an RDMA probe
  stalls the start.
- With `rpc.cache_enabled` the member starts with `-c` and
  `LLAMA_CACHE=<config_files_dir>/rpc/<head spec id>`, a cache directory **per
  head** (the cache holds whole model tensors, so a member that serves another
  head must not reuse it). The head id becomes a path element and anything that
  could leave the directory is refused. A cache-enabled member with no
  `config_files_dir` is refused (`runtime.not_permitted`), and so is one whose
  cache volume has less than 5120 MB free (a volume whose free space cannot be
  measured does not block the start). A cache is removed in three cases only:
  when a document moves a listed member to another head (the old head's
  directory goes, unless another member still serves that head); on an
  operator's `POST /rpc/purge-cache/{specID}`; and by a **sweep** of
  `<config_files_dir>/rpc/*` that removes every member cache directory (one
  carrying the agent's `.op-rpc-member-cache` marker, so nothing else in that
  directory, such as a file-mode spec `rpc`'s config files, is ever removed)
  that no member of the current document serves and that nothing has modified
  for 7 days. This also covers caches orphaned while the agent was down. Each
  sweep touches the marker of every cache whose head a listed member serves, and
  the marker's time is what counts, so the 7 days run from the last time a
  member served the head. The marker is touched rather than the directory
  because Windows refuses to change a directory's times while another process
  (Explorer, the indexer, a virus scanner) holds it open; a touch that fails
  anyway is a Warn once per head until a touch succeeds again. The sweep runs
  off the owner goroutine on the first document and then at most once an hour,
  on document applies and on the owner's housekeeping beat; a purge tombstone
  (`.purge-<head>-<time>`) left behind by a failed removal goes once its purge
  is an hour old. A member that merely leaves the document keeps its cache:
  members are withheld for reasons that pass (a gateway restart that has not
  heard from every cluster host yet, a cluster turned off for a while), and the
  cache is what makes the next start fast.
- **Readiness is a TCP connect** to the child's port (the port speaks the ggml
  RPC protocol, not HTTP, so the agent never sends it a probe request and the
  collect loop never HTTP-probes a member). For a relay member the member is
  running only once its relay also listens, so `POST /rpc/ensure` answers 200
  exactly when the head can connect. If the member printed its startup banner
  (`Starting RPC server v<protocol>`, then a `Devices:` block) the agent reads
  the protocol version and counts the devices; a count that differs from the one
  the spec implies (the GPU rows, 1 for a CPU member) fails the start with
  `runtime.rpc_device_count_mismatch`, because a silent mismatch would shift
  every later `RPC<n>`. A build that prints no banner is not checked.
- **Idle timeout** defaults to 60 s when the spec sets none: a member that no
  head holds and no reservation covers is unloaded soon after, counted from the
  moment the head let go.
- **Co-residency:** a member is exempt from the pair matrix
  ([§5.7](#57-co-residency-mode-verdicts-and-the-derived-role)), on either side
  of a pair. VRAM and RAM admission still apply to it like any other spec.
- Nothing about a member may be reached over `/ensure/{model}`; a member id is
  not a model.

**Device backend and the device tokens.** `device_backend` (`""`/`auto`,
`cuda`, `rocm`, `vulkan`, `metal`, `sycl`; case-insensitive) names the prefix
the generic device tokens render: `CUDA`, `ROCm`, `Vulkan`, `MTL`, `SYCL`. An
explicit value maps directly. `auto` is resolved **on the agent, per spec**,
from the vendors of the spec's own GPU rows ([§3.3](#33-set_visible_devices-turning-the-gpu-list-into-an-enforcement)):
NVIDIA only `cuda`, AMD only `rocm`, Apple only `metal`, NVIDIA and AMD
`vulkan`. Since every GPU row names its vendor (#434), the agent no longer has
to approximate "the vendor of the spec's GPUs" by "the vendors of the host";
only a spec without GPUs still uses the host's vendor set (the vendors of the
GPUs the agent reported, `collector.DetectGPUCollectors`' detection before the
first reading: one vendor its native backend, several
`vulkan`, none a hard error for any token that needs a GPU prefix). A backend
that cannot drive one of the spec's GPUs is refused
(`runtime.gpu_vendor_backend_mismatch`), and so is `sycl` across vendors. An
unknown value is refused.

**Known limitation: backend enumeration order.** Where the agent renders a host
index under a backend prefix, the number is the backend's own enumeration, not
the host GPU index. CUDA matches `nvidia-smi` only with
`CUDA_DEVICE_ORDER=PCI_BUS_ID`, which the agent does not set (it would renumber
existing specs), except for a `wsl` spec (§3.8). For **Vulkan the mapping
exists**: the agent ties each card to its Vulkan ordinal through the PCI address
and, with `GGML_VK_VISIBLE_DEVICES` injected, names the devices `Vulkan0..k-1` in
declared order. Only the paths without that injection keep the caveat, on a
single-vendor host; a host with NVIDIA and AMD GPUs refuses them rather than
guess. Otherwise the operator verifies the mapping with the binary's
`--list-devices` output.

**Telemetry.** A cluster row reports, beside the ordinary fields
([§10](#10-runtime-status-volatile-and-a-full-snapshot-every-time)), `kind`,
`admission_blocked_by` and `last_error.code`, plus a block for its role:

- A **member's `rpc` block**: `held_by`/`held_since` (the head holding it),
  `reserved_until`, `protocol` and `device_count` (the count the spec implies,
  verified against the startup banner only when the build prints one),
  `bind_mismatch`, `breaches`, `cache_mb` and `stalled`. The block is merged
  from three sources: the runtime's own state, the relay's counters and the
  connection observer. `bind_mismatch` is true when **either** the runtime or
  the relay says so. `breaches` is the union of the relay's refused peers and
  the observer's unexpected peers, deduplicated by peer address (the newest
  sighting wins), the newest sixteen. Both sources keep a peer the same way:
  one entry per peer with the time it was first seen, dropped 10 minutes after
  it was last seen. `cache_mb` is the size of the member's
  cache directory, measured **off the collect loop** and reused for 60 s: the
  telemetry path never walks a large directory every sample, and a first read
  reports 0 until the first measurement lands.
- A **head's `cluster` block**: `launched` (the endpoint addresses the running
  process was started against, present while the head has a process). The
  agent records no cluster build version: the gateway knows every binary's
  version from the inventory below.

A model row carries none of these keys, so an agent without cluster specs is
byte-neutral for the gateway's decoder.

#### Holds, reservations and the member routes

A member is **claimed** while a head uses it and while the gateway has reserved
it for a head that is about to start. A claimed member is never idled out, and
admission treats it as pinned: it is not evicted to make room for a local start.
Two independent things claim a member:

- A **hold** is the head's live connection. In relay mode the relay reports it
  at the head's first byte; in direct mode the connection observer lists the
  member process's established connections and holds on an allowed head address.
  It ends when the relay session ends, or after two consecutive observer polls
  without a head connection (one empty poll can be a listing racing a
  reconnect). A hold for a member without a process is ignored, and a member's
  exit drops its hold and reservation.
- A **release** (`POST /rpc/release`, the gateway's word that the head is not
  running) ends both, and it sticks: in direct mode the observer stops counting
  every head connection it first saw at or before the release, so a half-open
  socket of a head that lost power (the rpc-server sets no keepalive, so it
  stays `ESTABLISHED` indefinitely) cannot re-take the hold on the next poll;
  only a connection first seen after the release holds again, and a hold the
  observer re-posted just before it noticed the release is withdrawn. In relay
  mode the session keeps no hold after a release until a connection becomes
  the forwarding one again (a new one, or a replacement).
- A **reservation** is armed by `POST /rpc/ensure/{specID}?reserve_seconds=N`
  once the member is running, covers the gap between the member starting and
  the head connecting, is never shortened by a later ensure, and expires on its
  own. `reserve_seconds` must be an integer from 0 to 86400, anything else is
  `400 runtime.bad_request`.

When a local start waits only because a held member occupies the room, the
waiting spec's row names that member in `admission_blocked_by`; the question is
asked as a counterfactual (would the start proceed if the held members were not
there), so a blocker that is not a held member is never named. The gateway reads
the field to decide whether to remove the cluster, head first.

| Route | Meaning | Answers |
|---|---|---|
| `POST /rpc/ensure/{specID}?reserve_seconds=N` | Start the member (through normal admission), arm the reservation | `200 {"state":"running"}` once it is TCP-ready and, for a relay member, its relay listens; `404 runtime.model_not_managed` for anything that is not an `rpc_server` spec; `503 runtime.admission_blocked`; `502 runtime.not_permitted` / `runtime.start_failed`; `504 runtime.start_timeout`; `400 runtime.bad_request` |
| `POST /rpc/release/{specID}` | End the reservation and the hold (the head is not running) | `200 {"state":"released"}` |
| `POST /rpc/stop/{specID}` | Stop the member | `200` `stopping` / `stopped`; `409 runtime.cluster_member_in_use` while it is claimed, unless `?force=1` (then the claim is dropped) |
| `POST /rpc/purge-cache/{specID}` | Remove the member's per-head cache directory. An **operator tool** on the agent router: the gateway never calls it (the agent purges on its own as described under the cache above) | `200 {"state":"purged"}`; `409 runtime.cluster_member_in_use` while claimed; `500 runtime.cache_purge_failed` |

A member whose `bind_ip` is not an address of this host (and not `0.0.0.0`) is
**not started**, in either transport: the agent records
`last_error.code = runtime.bind_mismatch` and answers ensures on the
rate-limited not-permitted path with no tight retry. It is not a terminal
verdict, because the address may appear later (a mesh coming up), and the
`bind_mismatch` flag stays in telemetry for as long as the member is listed.

#### The head guard

A cluster head starts **only** when the gateway asks for it, never on its own:

- A plain `POST /ensure/{model}`, a proxied request, `/live` or any other
  request that finds a cold head (no process, or draining) is refused with
  `503 runtime.cluster_not_ready` instead of starting it. A head that is already
  starting lets requests queue behind the start. "Cold" means **no process**,
  not "no start asked for": while the gateway's marked start still waits for
  admission (queued, nothing executed yet), an unmarked request is refused all
  the same, with `503 runtime.cluster_not_ready` and the message
  `runtime.cluster_not_ready: cluster head <spec id> is not running; the
  gateway starts its cluster`
  (`handleEnsure`'s check, `headRefusesUnmarked`); it queues only once the start
  has a process. The gateway's request path parks such a request rather than
  dispatching it, so in practice this reaches a client only through a server
  override or a relay that does not retry. An unmarked request that queued
  behind a start or a drain which then ended without a running head is answered
  the same way when the head is next looked at for admission, rather than
  starting it.
- `POST /ensure/{model}` with the header `X-OP-Cluster-Start: 1` (exactly that
  value) is the only way a cold head starts. The agent first **probes** every
  endpoint: a bare TCP connect per address, closed at once and never written to,
  retried every 500 ms until the head's startup timeout. If an endpoint never
  answers, no process is started and the answer is
  `503 runtime.cluster_member_unreachable`. The probe is skipped for a head that
  a terminal verdict or `force_stopped` already refuses.
- The ordinary start paths never start a head either: applying a document,
  admission wake-ups and the pinned or `force_running` rules all skip it. A
  pinned or `force_running` head counts as pinned for eviction, but the
  protected-floor refusal of `POST /stop/{model}` does not apply to it.
- A head **never enters the crash-loop backoff**: after a crash it rests at
  `crashed` or `start_failed` and the gateway's next cluster start is the retry
  (the gateway owns cooldown and re-orchestration). A launch-shape change drains
  a running head and leaves it down for the same reason.
- `POST /stop/{model}?if_evictable=1` (or `true`) is the **conditional stop**
  the gateway uses to remove a cluster for a blocked local start. The agent
  decides in the same owner turn as the drain: it stops the head only if its own
  eviction rule would allow it (not pinned or `force_running`, not starting, no
  request in flight, past the eviction grace), otherwise `409
  runtime.instance_busy`. A router whose manager has no such check answers 409
  as well, never an unconditional stop.

#### Exit classification and sticky verdicts

The agent reads the tail of a failed cluster process's output against a small,
explicit table of llama.cpp messages, applied only to heads and `rpc_server`
members (model specs are never classified), and attaches a stable code to
`last_error.code`. The rows are in precedence order: when the tail holds
several of the messages, the first row that matches decides, wherever in the
tail its message stands. Causes come before the errors they lead to.
llama.cpp registers an RPC device only for a member it connected to and shook
hands with, so an unreachable member, a failed handshake or a protocol
mismatch is followed by `invalid device: RPC<n>` when the head's `--device`
list names that member's device. That tail is an unreachable member
(non-terminal), or a version mismatch, never a backend mismatch. A failed
handshake or protocol mismatch also wins over a `Failed to connect` printed
with it, since the member was reached.

| Message (source) | Code | Terminal |
|---|---|---|
| `RPC not supported in this build` | `runtime.rpc_unsupported_build` | yes |
| `RPC handshake failed`, `protocol version mismatch` | `runtime.cluster_version_mismatch` | yes |
| `Failed to connect` (head) | `runtime.cluster_member_unreachable` | no |
| `invalid device: ` (head), `unknown device: ` / `No devices found` (member) | `runtime.device_backend_mismatch` | yes |

A member's banner device-count mismatch is terminal too
(`runtime.rpc_device_count_mismatch`). A **terminal** verdict is one no retry
can change, so it is reported like `not_permitted`: no backoff, no failure
count, the exit code and stderr tail kept. It applies to a start that never
became healthy; a process that was healthy and later printed one of these
messages keeps the ordinary crash handling and only gains the code. The verdict
is **sticky**: it holds against `force_running`, admission wake-ups and repeated
ensures (an ensure is answered `runtime.not_permitted` at once, without an exec)
until the spec itself changes, which clears it; a successful start clears it as
well. The specific code travels on `last_error.code`, not in the ensure's
answer.

#### The relay

Where the member host cannot or should not expose the rpc-server itself, a
member with `transport: "relay"` keeps the child on loopback and the agent runs
a byte relay on `rpc.bind_ip:rpc.port` (`internal/rpcrelay`), forwarding to the
child. It is the member's access control:

- **Allowlist before any read.** The peer's source address is checked on accept,
  before a byte is read: `rpc.head_ips` plus, when `rpc.head_domain` is set, the
  IPv4 addresses that name resolves to (re-resolved every 60 s, every 10 s while
  there is no good answer yet; a failed lookup keeps the last good set; no good
  set refuses everyone). An empty or `0.0.0.0` allowlist refuses everyone. A
  refused peer is closed and recorded as a breach. Only IPv4 is resolved, so an
  IPv6-only head is never allowed.
- **Dial on first byte.** The child is dialled only after the peer's first
  byte, so a payload-less probe (the head's pre-exec probe, the readiness check)
  never reaches the rpc-server and never takes a hold.
- **One head per member.** A newer allowed connection that delivers its first
  byte replaces the forwarding session; the hold survives the replacement and
  is reported again for the new connection, so it is taken back if the gateway
  released the member meanwhile.
  At most four sockets (counting those that have not sent a byte), a 10 s
  first-byte deadline, TCP keepalive (idle 30 s, 10 s interval, 3 probes: a
  vanished head is noticed in about a minute).
- **Stall signal.** When the head's last bytes go unanswered for 120 s,
  measured from the last client byte, the relay reports `stalled`; it clears
  when the session ends or another takes the hold.
- **Allowlist edits are live.** A changed allowlist keeps the listener and
  closes only the sessions whose peer it no longer allows: a head domain that
  resolves to one more address (several A records, a second interface) must
  not cut the running cluster. Only a changed bind or target replaces the
  relay. The head resolver reports a changed answer, and also a spec that
  **loses** its head domain while it had addresses, so sessions from the old
  head's addresses end. The relay set is derived from the runtime status after
  every sync, state change and readiness check.
- **Bind retry.** A relay that cannot bind (the address is not local yet) sets
  `bind_mismatch` and retries every 5 s; the member stays `starting` and its
  start fails with `runtime.bind_mismatch` at the startup deadline.

#### The direct-mode observer

A direct-mode member has no relay, so its holds come from observing the
member process's established connections on its bind port, polled every 2 s on
a goroutine per member (listing connections can be slow, so it never runs on the
collect loop and a poll still running is not overlapped). A connection from an
allowed head address is the hold. A connection from this host's own addresses
(the readiness probe, a local tool) is ignored. **A member on its head's own
server** (every head address loopback, `127.0.0.1`) cannot tell its head from the
agent's readiness probe by address, since both connect from loopback; there a
head connection counts only once **two consecutive polls** list the same
connection (`debounceLoopback`, agent feature `rpc_cluster_same_host`). The
probe is short-lived and never survives two polls, the head's connection is
long-lived; only the latest poll's connections are remembered, so the state stays
bounded. The hold therefore appears up to one poll later for such a member. Any **other** remote address is
a breach and never a holder, even when it is the only connection: llama.cpp
blocks a second head in the handshake and lets it take over when the first
disconnects, so a foreign peer must be reported, not mistaken for the head.
Breaches are kept for 10 minutes after the last sighting, newest sixteen. The
observer can report an intruder but cannot prevent it; the member's bind address
and the network's policy are what narrow exposure. A failed listing keeps the
last observation and is logged at Warn, once per streak of failures: while
listings fail no new hold is seen, so a member its head starts using is
unprotected once its reservation ends.

#### Loopback-only, and its exceptions

A managed process binds loopback and is reached only through the router (§4).
Clusters add exactly two exceptions, both on a member host and both limited to
the address the gateway configured: a **direct-mode member's rpc-server** binds
`rpc.bind_ip` (a mesh address, or on a LAN `0.0.0.0` or the server's LAN
address), and a **relay's listener** binds `rpc.bind_ip:rpc.port` while its
child stays on `127.0.0.1`. A relay refuses a target that is not loopback and a
bind that is not a literal IPv4 address. A head, like any model server, binds
loopback and is reached through the router. A member on the head's own server
needs neither exception: the gateway gives it `rpc.bind_ip` `127.0.0.1`,
`direct` transport and the head address `127.0.0.1` (§3.7).

#### Binary inventory

The telemetry sample carries a top-level `binaries` list: one entry per path in
the agent's local `runtime_allowed_binaries` (the gateway can never widen it),
native and `wsl://` entries alike, with `kind` (`llama_server`, `rpc_server`, `vllm` or `other`, from the file name alone,
case-insensitive, without `.exe`), `version`, `build`, `commit`,
`version_source`, `allowed` and `rpc_protocol`. Versions are derived without trusting the
gateway: only a `llama-server` or a `vllm` is executed as `<path> --version` (a native `rpc-server` is run differently, see below), with no
shell, a 10 s timeout (60 s for `vllm`, whose start-up imports a large Python stack) and a minimal environment (only what is needed to find
shared libraries, so no secret reaches the child); its `version: X (build N,
commit H)` line gives `version_source: agent`; when the run fails or prints no
such line, the path-derived version below applies instead. A `vllm` takes the
version from the **last** non-empty output line shaped like `0.11.2` or `v0.11.2` (it
prints log and warning lines around it), with no build or commit. An `rpc-server` has
no `--version`, so it never gets one of its own: it inherits the version of a `llama-server` in the same
directory (`agent`), else whatever its path says (`path`: a `b<digits>` tag as
the build, a 7 to 40 character hex segment containing at least one a-f letter as
the commit), else it has no version.

**RPC protocol (`rpc_protocol`).** Build identity does not say whether a head and
a member speak the same RPC wire protocol, so the agent also reads the protocol
version (`X.Y.Z`, the one `ggml-rpc-server` prints as `Starting RPC server vX.Y.Z`
before it initialises devices or binds its port). For every allowed **native**
`rpc-server` it runs `<path> -d CPU -H 127.0.0.1 -p <free loopback port>` (no
shell, minimal environment, `-d CPU` so no GPU is exposed as an RPC device or allocated), reads the
combined output until the banner line, kills the process at once and reports the
protocol; output without a well-formed banner yields none. The run is in its own
process group (a job object on Windows) that is killed as a whole, so a wrapper
script that does not `exec` leaves no rpc-server bound to the port behind, on the
banner, the timeout and a plain exit alike; a descendant that left the group
(`setsid`) survives the kill, so on the timeout the probe closes its end of the
output pipe and returns within the 5 s wait delay instead of waiting for that
descendant. A build that prints no `vX.Y.Z` banner yields no protocol: it either
exits at once (an older build rejecting `-d`, say) or is killed at the probe
timeout, and is retried on the backoff below (30 s doubling to 1 h). It uses the same 10 s
timeout, (path, size, mtime) cache and retry backoff as the `--version` run. A
`wsl://` `rpc-server` is never run (a process inside a distro cannot be killed
reliably through `wsl.exe`, and a WSL rpc-server is never a cluster member) and
carries no protocol. Binaries in one directory are one build, so the protocol is
paired per directory in both directions: the `rpc-server` keeps its own protocol
(and inherits version, build and commit as above), and the `llama-server` takes the
protocol the protocol-carrying `rpc-server`s of its directory agree on, none when
they report different ones (which of them its build speaks is unknown). Pairing never
crosses directories; a `llama-server` with no probed `rpc-server` beside it, and any
other kind, has no `rpc_protocol` (the field is omitted when empty, and an agent
older than 0.25.2 never sends it).

A run that yields a version is cached by
(path, size, mtime) for good. One that does not (the timeout on a loaded host,
a failed exec, output without the line) is retried for the same bytes after a
backoff, 30 s after the first failure and doubling up to an hour: a missing
version withholds every automatic cluster that needs the binary, so a
transient failure must not stick until the file changes. The inventory is
rescanned every 5 minutes on its own goroutine, off the collect loop, and
earlier when a retry is due; each sample carries the last computed result.
Entries that are not regular files are skipped: with `runtime_allow_binary_dirs`
an allowed entry may name a directory, which is not expanded. The list is sent
on the first sample after the first completed scan and then only when its hash
changes, and again, unchanged, whenever the connection to the gateway is
re-established and on the system-report cadence: a delivery is only the
transport accepting the sample, and a frame lost with its connection, or a
gateway store write that failed, would otherwise leave the gateway without it
until a binary changes. An empty list means the agent allows no binaries, and an
unchanged inventory omits the field.

**Installed binaries.** With `runtime_allow_installed_binaries` on (§3.1.4), the inventory's
entry list is the allowlist plus the install ledger's entry points under the install binaries
directory: a package's declared entry points, or for a legacy package every executable file (on
Windows only `.exe` files, and there every `.exe` of a binary package is one, also from a ZIP made
on Windows that carries no mode bits:
[Storage Servers §18](storage-servers.md#18-installed-binaries-the-local-opt-in)). An installed entry that is not also an
allowlist entry is verified against the ledger **right before** it is probed (the full
verification, on the scan's own goroutine, never on the runtime loop), and the probe runs
the very path that verified; one that fails verification is listed with `allowed: false` and no
version, its cached probe is dropped, and it is never executed. Sibling inheritance skips
`allowed: false` entries in both directions. The inventory rescans when the ledger changes, and
its retry and cache bookkeeping cover the installed paths of the last scan, so a deleted package
cannot keep the loop busy. The declared entry points of packages installed in a WSL distro
([Storage Servers §20.4](storage-servers.md#204-wsl-install-targets)) are listed as
`wsl://<distro><path>`: for a running distro after the same helper verification a start makes,
bounded to 2 min (`binaryWSLVerifyTimeout`; a cold package that needs longer is listed unallowed
until a start or the background re-verification warms its cache), then probed like an
allowlisted `wsl://` entry; for a distro that is not running, never addressed (the inventory never
boots the VM), with its last good version while the package is committed, not being deleted and
its last check did not fail (that last verdict is held in memory only, so after an agent restart
a tampered package of a stopped distro is listed allowed until its next check; a start still
verifies). Without a usable WSL configuration every such entry is listed unallowed. With the
opt-in off nothing installed is listed. A version probe that
verified just before a delete marked the package can still run during that delete: it is short,
it is not a runtime instance, and on Windows its open handle makes the removal fail, which keeps
the record for a retry ([Storage Servers §19](storage-servers.md#19-installed-packages-and-their-deletion)).

**`wsl://` rows.** A well-formed `wsl://` entry is listed with its `path` the
entry string verbatim and its kind taken from the Linux path's base name; the
gateway derives the execution mode, distro and Linux path from that string (no
extra wire field). Probing one **never boots the WSL VM**. Per scan, when at least
one well-formed entry exists, `runtime_wsl_exe` is set and the user is not refused,
the agent makes one `wsl.exe --list --running --quiet` call. Only for an entry whose
distro is listed (case-insensitive) does it call into the distro: a `stat -L -c
%s:%Y:%F` of the path (stdout only; exit status 1 means the file is missing and the
row loses its agent-run version; a path-derived `llama-server` version can remain), then `<path> --version` (combined output) under the same
`(size, mtime)` cache and retry backoff as a native entry, all through
`wsl.exe -d <distro> -u <user> --cd / --exec`. A distro that is not running, or a
failed list call, is never called: the row keeps its last good version (source
`agent`) if there is one, else the path-derived one. Any stat failure other than
status 1, or output that does not parse, is treated the same way. While a distro is
stopped, a failed version run keeps its cache entry and failure count and pushes its
retry to at least one rescan interval (5 min) out. With `runtime_wsl_exe` empty or
the user refused, `wsl://` rows are listed with `allowed: false` and never probed
(Permit refuses every WSL spec then). An `rpc-server`'s
sibling inheritance keys a `wsl://` entry by distro and the Linux directory. One
residual is accepted: the running list is read once per scan, so a distro that idles
out during a long scan (a `vllm --version` can take up to 60 s) can be started again
by a later stat of the same scan.

#### Shutdown

On shutdown `Agent.Run` stops the observer and the head resolver and waits for
them (bounded, 5 s, so a wedged connection listing cannot hold the shutdown)
before it closes the relays; both check for cancellation before they report a
hold or a changed head address, so nothing touches the relays or the runtime
after they are closed. Closing the relays ends every session and releases every
hold while the runtime is still there to hear it, and a relay sync after the
close is a no-op.

### 3.7 The gateway's half of a cluster

The gateway decides everything §3.6 receives: which spec is a head, which
servers are its members, how they are addressed, when they start and what they
are charged. The decision record is
[ADR-096](../09-architecture-decisions.md#adr-096--llamacpp-rpc-cluster-mode-the-gateway-starts-members-first-and-stays-off-the-data-path-transport-and-network-are-chosen-per-cluster);
this section is the mechanics (`internal/portal/service_cluster*.go`,
`service_rpc_members.go`, `service_binaries.go`, and in `internal/gateway`
`cluster_orchestrator.go`, `cluster_watchdog.go`, `cluster_usage.go` and
`cluster_gate.go`).

**Where a cluster is configured.** On the head's launch spec (`cluster_enabled`,
`member_mode`, `cluster_network`, `rpc_transport`, `lan_exposure_ack`,
`cluster_members` in member order, `device_backend`), which the portal edits in
the launch spec form's cluster part; on each member server's **RPC** tab (its
`rpc_member_enabled` and consent groups, its manual member specs under
`/api/portal/servers/{id}/rpc-members`, and the live member rows); on each
server's LAN address source (`lan_source`, `lan_interface_id`, `lan_address`)
and `lan_bind_only`; and on each server's **Binaries** tab
(the inventory, §3.6). The RPC tab is hidden for a file-mode agent, which
ignores the gateway's documents, member specs and RPC membership alike. The spec
PUT is a full document: a write that omits `cluster_enabled` turns the cluster
off and clears the membership, like any omitted field, so every portal path that
PUTs a spec carries the cluster fields along.

The RPC tab lists the live member rows in the portal's standard list table: name
(`display_name`, else the spec id), head server and model name (the name's
parts, `head_server` and `head_model`, so the table can sort and filter by them;
a dash when the name names no head), state, occupancy (free or held), effective
VRAM and RAM, and the spec id and the RPC protocol as columns hidden by default.
Which head a member serves is resolved for the reader, so a head the reader may
not see shows a dash in both head columns. It sorts by name until the user picks
another sort. The status stream sends its rows in no fixed order, so the tab
orders them by name, spec id and instance first: rows that tie on the sorted
column stay put between frames. A row's name falls back to its spec id until the
stream's first name lookup lands and after its names expire, so a row can move
once at those points.

**Save checks.** A head write runs the cluster checks after the request
validations, in a fixed order that is part of the API (the codes and the order
are in [HTTP API
Surface](../reference/api-surface.md#rpc-cluster-save-refusals)): the head's own
document (type `llama_cpp`, no `--flag=value` form of the scanned options,
`${RPC_SERVERS}` exactly once as the value of `--rpc` or `LLAMA_ARG_RPC`, a
device list that names the RPC devices and is parsed after them, at least one
member, not replicable, an explicit startup timeout); the member list (one entry
per server, none on the head's server, unless that server's agent is known to
declare `rpc_cluster_same_host`: then a member may run on the head's own server
and one server may carry several members of the head,
[§3.10](#310-mixed-vendor-gpu-hosts)); then rights and consent, member specs, member binaries, network and
transport, and the member GPUs. Those start with the GPU vendors: every GPU of
an automatic member is normalized under its member server's vendor rules
([§3.10](#310-mixed-vendor-gpu-hosts)), and an automatic member whose backend
cannot drive one of its GPUs is refused unless it is unchanged. Then an Apple
GPU needs a GPU budget, and a known non-NVIDIA GPU needs an estimate on an
automatic member, and `--tensor-split` on the head, unless the agent measures it
per process. **Measurability is read from the report**: a hardware report that
carries `vram_measurable` for the card ([Telemetry
§8.2.5](telemetry-usage-observability.md#825-static-hardware-inventory)) exempts
the member exactly when the list names the member's resolved backend (`rocm`
or `vulkan` on an AMD card the DRM fdinfo measurer covers, `rocm` alone on the
KFD fallback). A report without the list (an agent without
`gpu_vendor_identity`) keeps the earlier rule: a host whose telemetry OS is
`linux` (the `runtime.GOOS` of its last sample; the report's own `os` is a
platform string such as `ubuntu 24.04` and names no family), whose report lists
only AMD GPUs and whose member `device_backend` is `rocm` or `auto`, which the
KFD measurer sees. Everything else, a Windows host and a host without telemetry
included, is not measured and still needs both. On such an older report the
check reads the report, not the agent's measurer: the older agent chose its
measurer from the tools on its `PATH` (`nvidia-smi` present selected the
compute-apps measurer ahead of the KFD), while the report lists only GPUs whose
collector succeeded, so on a Linux AMD host with a leftover `nvidia-smi` that
finds no GPU the member is exempt yet not measured, and stays unknown-demand
until the operator gives an estimate. A manual member spec write re-checks only its own estimate
rule, not the `--tensor-split` rule of a head that already uses it: switching a
used spec's `device_backend` from `rocm` to `vulkan` leaves a stored head
without `--tensor-split` that a fresh save would refuse, as a later change of
the GPU set or the hardware does); last of all,
automatic members need the head binary's
version known: a commit, a build or a probed RPC protocol
(`runtime_spec.cluster_head_binary_version_unknown`). Rights are
needed on every member server the write keeps or adds; removing members, turning
the cluster off included, needs the head's rights only, as deleting the head
does: removal only frees the member host, consent protects additions. Off a
head, `${RPC_SERVERS}` and `${RPC_DEVICES}` are refused in args, env and config
file content alike. The scan of the head's args steps over option values with a
table of llama-server's value-taking options at the pinned build
(`internal/portal/llama_flags.go`), so `--alias -dev` is one option and its
value. When the membership, member mode, network, transport and head binary are
all as stored, the rights-to-network steps are skipped, so a member the caller
cannot see does not lock them out of their head (unless a manual member's spec
is gone, which runs the full checks and is refused); the one network check that
still runs is the head's own acknowledgement, so withdrawing `lan_exposure_ack`
from a direct `lan` head is refused (`runtime.cluster_lan_ack_required`) like a
missing one. A save that runs the full checks with an empty `cluster_network` or
`rpc_transport` resolves it to the default of that moment and **stores the
resolved value**, so a later NetBird change (a server losing its mesh IP, the
`Default` policy state) never flips the network or transport of a saved cluster;
it can only make the stored choice underivable. Advisory warnings never refuse a
save: `cluster_rpc_devices_not_first`, `cluster_mmdev_missing`,
`cluster_cpu_member_without_tensor_split`,
`cluster_member_shared_host_without_estimate`,
`cluster_member_budget_below_device`, `cluster_member_gpu_overlap`,
`cluster_relay_mesh_deny_by_default_off` and `cluster_member_version_unknown`; a
member the reader may not see adds none.

**Matching member binaries** (`rpcCompatibility`, `service_binaries.go`). The
contract between a head and a member is llama.cpp's RPC protocol, so a head
binary (`llama_server`) and a member binary (`rpc_server`) are compared on it
first. When both inventory rows carry an `rpc_protocol` (§3.6), it decides
alone: equal in all of `X.Y.Z` is compatible (*identical* when the build
identity matches too, else a *protocol* match), different is a **protocol
mismatch**. llama.cpp's handshake checks only that the majors are equal and
the member's minor is not above the head's, but a patch bump has inserted an
op mid-enum and shifted the op numbers, so the gateway requires full
equality. When either row lacks a protocol, the build identity decides as
before: the commit when both have one, else the build when both have one, so
equal is *identical* and different a **build mismatch**; anything else is
**unknown**. A commit `unknown` (any case) and build `0`, which a source
tarball build prints, count as absent, in the detected fields and in a
version override alike; the protocol is the binary's own and an override
does not change it. An automatic member takes, among its server's eligible
`rpc_server` rows (native, and allowed when agent-reported), a compatible one,
an identical build before a protocol match, then the first by path. A manual
member's binary is refused on a protocol mismatch (the message names both
protocols) or a build mismatch (`runtime_spec.cluster_version_mismatch`, the
message names both versions), and an unknown pair only warns
(`cluster_member_version_unknown`). The candidate listing for the head form
uses the same rule: an automatic server without a compatible binary is still
listed, not `compatible`, with `incompatible_reason` (`no_rpc_binary`,
`protocol_mismatch` with the member's protocol, `build_mismatch`,
`version_unknown`, `head_version_unknown`), and a match names its binary's
protocol ([HTTP API Surface](../reference/api-surface.md)). The protocol is
not part of the head's `generation`, so learning one relaunches nothing;
losing the one a cluster matched on alone withholds that cluster (stage 4
below), which ingest's retention keeps from happening on a transient probe
failure. The agent's runtime check stays the net
([ADR-120](../09-architecture-decisions.md#adr-120--match-rpc-cluster-binaries-on-the-probed-protocol-version)).

**Ports.** Each member gets an RPC (or relay) port from 26000–26999 on its
server: the lowest one no application port, TLS proxy port, fixed `listen_port`
or other member there uses. The range lies below every default ephemeral range
(Linux 32768–60999, Windows and macOS 49152–65535), so a model child, whose port
the kernel picks, never holds a member's port. A member that stays on its server
keeps its port. The allocator's lock is per process, so a partial unique index
on `(server_id, port)` (migration 106) turns a race between two gateway
processes into a conflict; the write allocates once more and then answers
`runtime_spec.cluster_port_exhausted`. The other direction is checked where
ports are typed: a new fixed `listen_port`, application port or TLS proxy port
equal to a member's port is refused.

**Storing a head.** Head saves, manual member spec writes and member spec
deletes run under one lock in the gateway process, so a head never claims a
member spec that is half written, being disabled or being deleted; a member
spec's row and GPU rows are one store transaction. The membership of an
existing head is written before its spec row, and a new head's spec row is
removed again when its membership is refused, so a refusal at that point (a
spec or port another process took, a member server deleted since) stores
nothing. A save that keeps a member carries its measured values over, but
rewrites the membership only while the stored measured and run values are
still the ones it read (`SetClusterMembersIf`); otherwise it reads again and
plans once more, so a rise the gateway wrote during the save is never lost. The
manual member GPU resync rewrites the membership the same way.

**Derivation.** Each server's runtime document is derived on every read from the
stored **configuration**, never from whether a member is up. For a head the
document carries the `cluster` block: one endpoint per member in member order
(`<address>:<port>`, and the member's device count: its distinct GPU keys, an
empty vendor read as the member server's legacy vendor, so a Vulkan member over
NVIDIA 0 and AMD 0 counts two; or 1 for a CPU member, which exposes its CPU
device), the transport, the
network, and `generation`, a digest of every member launch input the
endpoints do not show (binaries and versions, args, env, the cache switch,
device backends, GPU selections, bind addresses and ports; not the RPC
protocol, which a probe can learn or lose without the binary changing): whatever relaunches
a member relaunches the head, which would otherwise lose the member mid-request.
The GPU selection enters it as the indices plus `gpu_keys`, the keys of the
member's GPUs whose vendor is not its server's legacy vendor, omitted when there
are none or while the server has no legacy vendor yet (before its first
backfill, which would otherwise change the generation once for nothing): moving a member from NVIDIA 0 to AMD 0 changes the generation, while a
member with only legacy-vendor GPUs (every member before #434) hashes exactly as
before, so no existing head relaunches for the upgrade.
For a member server it carries one `rpc_server` spec per membership: the manual
spec's id, or `rpca_<head spec id>_<server id>` for an automatic member, with
`_m<n>` appended for the n-th automatic member of that head on that server by
position (n ≥ 2), so the first keeps the id it had before a server could serve
a head twice and an existing cluster's members never relaunch for the upgrade;
the binary (an automatic
member's `ggml-rpc-server` the head binary can drive (Matching member binaries
above), read on every derivation, so an inventory change moves it); `-t <threads>` for an automatic
member, the manual spec's own args and env otherwise; the GPUs with their demand
and the RAM demand, each `max(stored usage, estimate)`; a 60 s startup and a
60 s idle timeout; the generic type and the role `other`, so nothing
type-specific probes it; and the `rpc` block (head spec id, transport, bind
address and port, the head's addresses or the domain the member agent resolves,
cache switch). The
addresses follow the network: a mesh member is dialled and bound at its mesh
IPv4; a LAN member is dialled at its effective LAN address (its manual
`lan_address`, its chosen or most likely agent-reported interface, else the
`Domain` of a non-NetBird server; [Networking §12](networking-mesh.md#12-rpc-cluster-policies-op-gw-rpc)),
and binds `0.0.0.0`, or that address alone with `lan_bind_only`. A member on
the head's own server is dialled and bound on `127.0.0.1` whatever the
cluster's network, runs `direct` even in a relay cluster (nothing leaves the
host, so there is nothing to relay), and knows its head as `127.0.0.1`; the
cluster plan carries each member's own transport, so the orchestration's
stale-hold stop and the watchdog's hold handling treat such a member as direct
inside a relay cluster too. A cluster whose members all run on the head's server
needs neither the head's network identity nor the transport preconditions,
publishes no NetBird policy for those members and needs no LAN
acknowledgement. A LAN head is
recognised by its manual `lan_address`, by every IPv4 it reports when its
source is an interface or `auto` (unless it resolves to its `Domain`), or by
its `Domain`. A head's own idle timeout is derived from its
measured start and benchmark cold start like a replicable spec's, since its cold
start waits for every member.

Any member that cannot be derived **withholds the whole cluster**, the head and
every member spec derived from it, and the head's DTO names the first reason
found (`cluster_withheld_reason`). The derivation runs in stages, and the first
stage that finds a reason stops it:

1. **The membership exists**: a head with no member at all is
   `runtime.cluster_member_missing`.
2. **Features**: `runtime_config.agent_features_pending` while the `rpc_cluster`
   declaration of any agent of the cluster, the head's included, is unknown,
   else `runtime.cluster_agent_too_old` when one lacks it. A peer whose live
   declaration is unknown (after a gateway start, until it reports) counts by
   the agent version of its last telemetry: 0.18.0 or newer declares
   `rpc_cluster`, an older one is too old, and only a host without a parseable
   version stays pending. So the host that reports first after a gateway restart
   keeps its cluster instead of draining it. Then the same-host re-check: a
   server that carries a member on the head's server, or several members of the
   head, and whose agent is **known** to lack `rpc_cluster_same_host` (downgraded
   since the save) withholds the cluster as `.cluster_agent_too_old`; it would
   read the head's loopback connection as its own probe, or the second member as
   the first. An unknown declaration is left to the `rpc_cluster` check above.
3. **Each member, in member order**: `.cluster_member_missing` (its server, its
   manual spec or its position is gone), `.cluster_member_disabled` (a disabled
   manual spec, or RPC membership turned off on an automatic member's server),
   `.cluster_member_consent_withdrawn`, `.cluster_member_unmanaged` (no
   `server_agent` application on the member server), `.cluster_port_unknown`;
   each member runs all five before the next member is looked at.
4. **Binaries, over all members**: `.cluster_member_no_matching_binary` when an
   automatic member's server has no **native** `ggml-rpc-server` the head
   binary can drive (Matching member binaries above), and also when the
   **head** binary's own version is unknown (no inventory row, or one with
   neither commit nor build nor RPC protocol), since then nothing can match. A manual member takes its spec's binary and never fails here. An agent
   re-report of a binary without a probed version (a `--version` probe that
   failed or timed out, reported with no version or only what the path says)
   keeps the probed version, build and commit its inventory row already had, so
   one failed probe neither withholds the host's clusters nor moves a head's
   generation; since the inventory carries no file identity, a binary replaced
   at the same path whose probe fails keeps the old identity until a probe
   succeeds. The RPC protocol is kept the same way, for an `rpc_server` row
   only and only while its re-reported version, build and commit (after that
   retention) equal the stored row's: another identity is another binary,
   whose protocol is unknown until its probe succeeds. A protocol-less
   `llama_server` row takes the protocol its directory's `rpc_server` rows
   agree on (kept ones included; none without such a row or when they
   differ), so an agent restart whose rpc-server probe fails withholds no
   cluster that matched on the protocol alone.
5. **The head's own address** in the resolved network (the stored choice, else
   the default): `.cluster_mesh_unavailable` (in `mesh`, the head server has
   NetBird off or no tracking group) or `.cluster_address_unknown` (no mesh IP;
   in `lan`, no effective LAN address and no usable `Domain`).
6. **Each member's bind address, then its address**, in member order:
   `.cluster_lan_interface_missing` for a member with `lan_bind_only` whose
   chosen interface its agent no longer reports (it is never moved to the
   fallback), `.cluster_address_unknown` for one with `lan_bind_only` and no
   effective LAN address, then the two reasons of stage 5.
7. **Transport**: `.cluster_direct_unavailable` (direct `mesh` without the
   NetBird policy preconditions), then `.cluster_lan_ack_required` (direct `lan`
   without the head's acknowledgement).
8. **Building the member specs**: `.cluster_member_spec_invalid` (a manual
   spec's stored args or env cannot be read).

A server whose **own** agent's declaration is unknown has its whole document
held (the restart case: the gateway cannot yet tell what it runs); a remote
unknown agent only withholds that cluster from the other servers' documents, so
it cannot freeze their unrelated models. A store error during the derivation,
a failed read of the NetBird settings included, fails the document (the agent
keeps its last one) rather than withholding the cluster.

**What re-derives a document.** A head write notifies the head's server and
every former and new member server; a manual member spec write notifies its
server and every server of the cluster that uses it (a change of its GPU rows
also re-syncs the head's membership GPU rows, keeping the measured values by GPU
key, an empty vendor and the server's legacy vendor at one index being one
card); a write to a server's row, admin groups, NetBird state or binary
inventory, or a change of what its agent declares, notifies every server that
shares a cluster with it; a system settings save or a group delete re-derives
every cluster; and so does every change of the NetBird `Default` policy state a
policy pass records (a change to `enabled` first stops the direct mesh clusters,
head first, then re-derives, [Networking & Mesh
§12](networking-mesh.md#12-rpc-cluster-policies-op-gw-rpc)). None of these stops
a running head itself: they change its document, which is launch-affecting, so
the agent drains the head and leaves it down (§3.6), and the orchestration below
starts it again when it is wanted.

**Orchestration and the watchdog.** The members-first start, its bounds, the
cooldown, the terminal block and the request path are in [Runtime View
§6.9](../06-runtime-view.md#69-llamacpp-rpc-cluster-members-first-start) and
[Routing & Model Selection
§11](routing-and-model-selection.md#11-cluster-heads-the-cluster-gate). A
reconciler pass (every 30 s, at boot, and whenever a document was pushed or a
head exited) lifts a terminal block whose head document changed, and starts
every cold head that is pinned or `force_running`, or that the watchdog stopped
while it was serving requests, except one an operator stopped and, inside the
60 s boot grace, one whose servers have not all reported. It lists the kept-up
heads again only after a document was pushed, or after 5 minutes, so a fleet
without a cluster does not walk every server's specs on every pass; a head whose
spec is gone is forgotten. The orchestration's state
is in memory; a restarted gateway learns a running cluster again from the
agents' telemetry and reports `cold` until then. Its read view is the head's
`cluster_status` ([HTTP API Surface](../reference/api-surface.md)).

**Address-change notice.** Each time the orchestration keeps a plan of a `lan`
head that is not withheld, it compares it with the plan it kept before and
records every member server whose dial address changed (`relaunched: true`
while the head is formed: the address is in the head's endpoint list, so the
head's agent relaunches the head; `false` for a head that is not formed, whose
next start dials the new address) and a changed head identity (`relaunched: false`: the members' agents
apply it live). A head's first plan, a withheld plan, a reordered, added or
removed member and a `mesh` cluster record nothing. A head keeps its five
newest changes, in memory only, so a gateway restart starts empty: the notice
describes recent changes, not an audit trail. Since a running cluster is
started and stopped by nothing when one of its addresses changes, a reconciler
pass after a pushed document also reads again the plan of every `lan` head the
orchestration holds a plan of; that read only records the notice and starts,
stops or pushes nothing. The same record shows on the head's
`cluster_status.address_changes` and, per server across all its clusters, on
the server's `lan_address_changes`; the head is named there (spec id and
model) only for a caller who may see its runtime spec, and is anonymous
otherwise. The refresh keeps its own baseline of the addresses: it never
replaces the plan a running head was started with, which the watchdog follows
and a stop releases.

**Member usage.** A member's agent measures its `ggml-rpc-server` like any child
while the head holds it, and the gateway keeps the values on the membership row
(`rpc_cluster_members.ram_measured_mb`,
`rpc_cluster_member_gpus.vram_measured_mb`), not on any spec, keyed by the
member's **position** in the head's member list and its GPUs by (vendor, index)
(a server may serve one head twice, so the server no longer identifies a
member; a sample's spec id names the member it measures), by a rule per
**run** (one head process from its cluster start until it stops; its start
instant, `run_started_at`, is stamped on every membership row of the head and
every usage write names the run it read):

- A sample counts only inside a run, only from the server that owns the member,
  and only while the member reports that head's hold.
- During a run the stored value only rises, and the run's own peak is kept
  beside it (`run_peak_*`), so a gateway restart in the middle keeps both. A
  rise pushes nothing: the agent already charges `max(live, demand)`. A cluster
  start that reaches its configuration step during the run sends the member
  the document it lacks ([Runtime View
  §6.9](../06-runtime-view.md#69-llamacpp-rpc-cluster-members-first-start)).
- When a run that formed ends, its peak replaces the stored value, a lower one
  included, and the member server's document is pushed: after the head
  disconnects the member falls back to its idle footprint, and its agent no
  longer holds the value. A run that never formed replaces nothing.
- A save that changes the split (members added, removed or reordered, a member's
  GPUs, the head's args, env or GPUs) marks the kept values **stale** and ends
  the current run, so that run's peak can never replace them. A stale value is
  pushed as demand only up to the GPU's budget (else the card's memory) or the
  host's memory, so a new split that needs less can start; the stale mark clears
  when a formed run measured every part that holds a value.
- A stored peak above what the host admits makes the member's next start a
  terminal `not_permitted`; the head's `cluster_status.peaks_above_budget` names
  it (with the GPU's `gpu_vendor`), and `POST
  …/cluster-members/{serverID}/reset-usage` clears it, `?position=N` naming the
  member when the head has several on that server (without it such a reset is
  `409 runtime_spec.cluster_member_ambiguous`; [HTTP API
  Surface](../reference/api-surface.md#agent-managed-model-runtime)).

The same samples keep the session records (`rpc_sessions`): a hold opens one,
its end closes it, a restarted gateway adopts the sessions still held and closes
the others on each member server's first sample, and a member server whose
telemetry stays away past the watchdog's stale threshold has its sessions closed
at its last frame. Usage recording reads them to list a cluster request's member
hosts ([Telemetry
§8.4.4](telemetry-usage-observability.md#844-energy-attribution)); closed
sessions are pruned with the telemetry retention.

### 3.8 Execution modes: WSL2

A spec normally runs **natively**: the agent execs the binary on the host it runs
on. A spec whose **execution mode** is `wsl` runs inside a **WSL2 distribution** on
a Windows host instead (issue #381,
[ADR-101](../09-architecture-decisions.md#adr-101--wsl2-execution-mode-a-rootless-systemd-user-scope-cgroup-ram-and-vram-attributed-from-the-vm-worker-by-start-delta-with-the-remainder-charged)).
It exists because the engines worth running on a Windows AI server do not run on
Windows: vLLM says it does not support Windows natively and points to WSL, SGLang's
install documentation targets Linux with NVIDIA GPUs, and sglang-omni documents
Linux only. A WSL-managed vLLM is also what brings the decision endpoints of #373 to
a Windows host.

**Allowlisting `wsl.exe` as an ordinary binary looks like it works and breaks in
four ways**, which is why this is a mode and not a configuration recipe. The
policy checks the binary and the work dir, never the arguments, so an allowlisted
`wsl.exe` permits any command in any distro as any Linux user, root included.
Killing `wsl.exe` sends the Linux process no signal. The agent measures one pid
per instance, and `wsl.exe` is a thin client: no VRAM is ever found on it, and its
few MB of private working set count as a *real* RAM measurement, which ends the
cold-start bootstrap
([ADR-086](../09-architecture-decisions.md#adr-086--cold-start-bootstrap-measure-first-safely-with-a-guarded-ram-start-a-one-shot-vram-eviction-and-a-bounded-failure-path))
with most of the model uncharged. Together the last two defeat the VRAM and RAM
gates, the only protection co-resident models have against an OOM. **The resource
accounting is the point of the mode, not an extra**: a WSL workload that starts and
stops cleanly but is charged too little breaks the arithmetic of §5.2.

The numbers in this section were measured before the implementation, on a
Windows 11 Pro AI server with three NVIDIA GPUs (one RTX 4090, two RTX 5090) and
vLLM 0.33.0 in an Ubuntu 24.04 distro; they are why the design looks as it does.

#### The spec, its validation and its negotiation

The wire spec gains one optional block, `"execution": {"mode": "wsl", "wsl":
{"distro": "Ubuntu-24.04"}}`. It is **absent for a native spec**, so a native
spec's document, ETag included, is byte-for-byte what it was before the mode
existed. In `wsl` mode `binary` and `work_dir` are absolute **Linux** paths inside
the distro; `args`, `env`, the placeholders (§3.2), `listen_port`, the probe paths,
the timeouts, `gpus`, `ram_mb` and the instance fields keep their meaning. **The
Linux user is not a spec field**: it is the agent's own setting, so the gateway can
never choose root. Type auto-detection (§3.4) still works, because it reads the
basename of the binary, so `…/bin/vllm` resolves to `vllm`.

- **Agent parse.** `ParseConfig` drops a spec whose block it cannot run, with a
  Warn, the way it drops an unknown `kind` (`invalidExecutionReason`, beside
  `withoutInvalidKinds`): an unknown mode (falling back to native would launch it
  somewhere the gateway did not mean), a `wsl` block without a distro or with a
  distro outside `^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$` (the gateway's rule too; the
  first character is never `-`, so `wsl.exe -d` cannot read the name as an
  option), and a `wsl` spec that is an
  `rpc_server` member or a cluster head (the cluster transports bind and dial host
  addresses a process in the WSL VM does not share). `""` and `native` both read
  as native.
- **Launch shape.** `execution` is launch-affecting (§5.6): a change of mode or
  distro relaunches the generation. `sameLaunchShape` normalises an absent block,
  an explicit `native` and an empty mode to the same thing, so a gateway that starts
  sending the explicit form bounces nothing.
- **Gateway.** Migration 109 adds `agent_runtime_specs.execution_mode` (`text not
  null default 'native'`) and `wsl_distro` (`text not null default ''`) on both SQL
  dialects, and the memory store carries the two fields with the rest of the spec
  ([Data Model](../reference/data-model.md)). The spec PUT validates
  the pair as the last of the request's own shape checks and answers four new `400`s
  ([HTTP API Surface](../reference/api-surface.md)): an unknown mode, a distro that
  is not a plain name, a binary or `work_dir` that is not a Linux absolute path,
  and a `wsl` spec that is a cluster head. A native spec stores no distro, whatever
  the request carried.
- **Negotiation.** The agent declares `runtime_exec_wsl` (§7). **The gateway never
  sends a `wsl` spec to an agent that does not declare it**: an older agent ignores
  the unknown block and would run the Linux path as a native binary. Such a spec is
  left out of that agent's document (and so out of every co-residency pair). While
  the agent's features are not yet known since a gateway start, the document is
  **held** with `503 runtime_config.agent_features_pending`, as for a replicable
  spec (§7), and the ingest pushes it when the declaration arrives or changes.

#### The local policy

A `wsl` spec is judged against the **`wsl://` entries** of the two ordinary
allowlists and two settings of its own; a native allowlist entry is never
consulted for it, nor required to exist. Its binary and work dir are POSIX paths
inside the distro, which a Windows path cannot express or safely match, so they
are allowlisted in a form that carries the distro
([ADR-102](../09-architecture-decisions.md#adr-102--one-runtime-allowlist-with-wsl-entries-the-binary-inventory-and-picker-see-wsl-binaries)).
Every setting is operator-only, file or environment, never a flag and never from
the gateway ([§15](#15-configuration-reference)).

**Entry form.** `wsl://<distro>/<absolute POSIX path>`, e.g.
`wsl://Ubuntu-24.04/home/ai/vllm-env/bin/vllm`, valid in `runtime_allowed_binaries`
and in `runtime_allowed_dirs` (where a trailing `/*` keeps its §3.1.1 meaning).
The scheme is exactly lowercase `wsl://`. The distro is everything up to the first
`/` after it and must match the distro-name rule of §3.8's spec validation
(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`). The Linux path is the rest, including that
`/`; it starts with `/` and contains no NUL and no backslash, and it is compared
verbatim, like a native entry. A string that starts with `wsl://` but breaks a
rule (a Windows-style `wsl://Ubuntu-24.04\home\ai`, a bad distro) is a
**malformed `wsl://` entry**: it permits nothing, it never appears in the
inventory, and the agent logs a startup warning naming the setting and the index.
A wrong-case `WSL://…` is **not a WSL entry at all**: it is a native path (it
permits no binary, but as a `runtime_allowed_dirs` entry it still turns native
`work_dir` containment on), it (like a `wsl:/` or `wsl:x` typo) gets its own startup
warning (that it is treated as a native path, not as a WSL entry), and the inventory lists no entry whose
lowercased form starts with `wsl:` and that the parser rejects.

**A malformed dir entry fails closed.** If `runtime_allowed_dirs` holds any
malformed or look-alike entry (its lowercased form starts with `wsl:` and the
parser rejects it, including a wrong-case `WSL://…` and a `wsl:/` typo), WSL
`work_dir` containment stays on for **every** distro, as if the operator's
attempt to restrict had succeeded: each distro accepts only a `work_dir` within
its well-formed `wsl://` dir entries (plus the binary dirs with
`runtime_allow_binary_dirs`), and an empty `work_dir` stays permitted. Without
this, dropping the bad entry would leave the distro's set empty, which means any
`work_dir`. The startup warning for such a dir entry says containment stays on;
the refusal text still carries only the setting and the well-formed per-distro
count. Native containment is unchanged.

| Setting | Rule | Empty means |
|---|---|---|
| `runtime_wsl_exe` | The `wsl.exe` to launch through. | **Nothing starts** in `wsl` mode. The default is `C:\Program Files\WSL\wsl.exe` on Windows and empty elsewhere, so on a non-Windows agent every `wsl` spec is `not_permitted` ("WSL is not configured") unless an operator sets one. |
| `runtime_wsl_user` | The Linux user every `wsl.exe` call runs as (`-u`). `root` and every all-digit spelling of UID 0 (`0`, `00`, …) are refused. | **Nothing starts** in `wsl` mode. |
| `wsl://` entries in `runtime_allowed_binaries` | The spec's distro must be named by at least one well-formed entry, and `spec.binary` must equal the Linux path of an entry **for that distro**, exactly. | **Nothing starts** in `wsl` mode. The same path allowlisted for two distros permits each distro only its own. |
| `wsl://` entries in `runtime_allowed_dirs` | POSIX work-dir containment for that distro (`withinPosixDir`: `path.Clean`, then equality or a `/` boundary), with the same bare-or-trailing-`/*` subtree semantics as §3.1.1. With `runtime_allow_binary_dirs` on, `path.Dir` of each of that distro's `wsl://` binary entries joins the set. | Any absolute `work_dir` (no `wsl://` dir entry for the distro and the auto-allow contributes none), unless a malformed `wsl:` dir entry exists (then containment stays on, see above). |

`permitWSL` checks in that order: the exe, the user, the distro, the binary, then
the work dir. A `work_dir` that is set must be absolute; an empty one runs beside
the binary (`path.Dir`), as §3.1's R2 does for a native spec. The empty-list
asymmetry is §3.1's. A refusal names the setting and a count, never a path, distro
or user: the distro refusal counts the well-formed `wsl://` binary entries in the
list, the binary refusal the entries for this distro, the work-dir refusal the
`wsl://` dir entries for this distro, and each points at the `wsl://` form.
`WSLPolicy` carries only `{Exe, User}`; the allowlists are the `LocalPolicy`'s.
Besides the base names of §3.2, a `wsl` spec's `env` may not set `WSLENV`,
`WSL_UTF8` or `XDG_RUNTIME_DIR`, in any capitalisation: the launcher owns them.

**The three earlier settings are gone.** `runtime_wsl_allowed_distros`,
`runtime_wsl_allowed_binaries` and `runtime_wsl_allowed_dirs` (and their
`OP_AGENT_RUNTIME_WSL_ALLOWED_*` variables) no longer exist, because a separate
list kept a WSL binary out of the inventory and the picker. An agent whose
configuration still carries one **starts anyway** and logs one warning per removed
setting that names the replacement; it warns only when the setting holds a value (a
non-empty list, a non-list that is not `null`, or a non-empty variable), so `[]`
and `null` are silent, and a file key plus its variable give one warning. Until the
entries are moved, a `wsl` spec is refused with the text above.

#### The launch chain, and the invariant it keeps

The agent builds the whole wrapper argv itself (`buildWSLLaunch`); nothing in it
comes from the gateway except the spec's binary, args and env:

```text
wsl.exe -d <distro> -u <runtime_wsl_user> --cd <work_dir> --exec
    systemd-run --user --scope --quiet --unit=opagent-<nonce>-<instance key>-<generation>
    -- <binary> <args…>
```

**Invariant: no process that receives gateway-chosen argv or environment ever
runs as root.** The first Linux process `wsl.exe` starts inherits every variable
`WSLENV` carries, so a root wrapper would run with an environment the gateway
chose, and an `LD_PRELOAD` would then be root in the distro; the reserved-name list
does not cover it and should not have to. So the chain uses the configured user's
**own** systemd manager (`systemd-run --user --scope`), and the agent never passes
`-u root` itself. Three checks hold the line around the configured user: the policy
refuses `root` and UID 0 as the user (`wslUserRefused`), the UID lookup refuses a
user whose `id -u` is 0, and every agent helper call into a distro refuses a refused
user again (`runWSLHelperCtx`). The scope's cgroup is delegated to the user, so it
can still be read and signalled. Measured on a stock Ubuntu 24.04 image: a chain of
this shape (`wsl.exe -d <distro> --exec systemd-run --user --scope --unit=<name> --
<vllm> serve …`) worked without root with only `XDG_RUNTIME_DIR` carried through
`WSLENV`, and
`systemctl --user show <unit>.scope -p ControlGroup` returned a cgroup under
`user@<uid>.service/app.slice/` that the user could read.

**There is no shell with gateway input.** Every call is `wsl.exe … --exec`, never
the `--` form, which runs `$SHELL -c`. The one shell the agent ever starts in a
distro is its own fixed RAM-sampling script (below), with agent-built unit names
as positional arguments, never spliced into the program text.

**Every call names its working directory.** Without `--cd`, `wsl.exe` starts the
command in the translation of the caller's Windows working directory, the agent's,
which need not map into the distro at all (the drive mounts can be turned off,
below) and then fails or prints a notice on stdout. The launch passes the spec's
`work_dir`; every agent helper call (the UID lookup, the scope signals, the orphan
sweep, the RAM sampler) is `wsl.exe -d <distro> -u <runtime_wsl_user> --cd / --exec
…`, since `/` needs no translation and exists in every distro.

**The unit name** is `opagent-` plus an 8-hex-character nonce drawn once per agent
run, the instance key (§6.1; `S`, or `S#k` with the `#` written `_`) and the
generation of the spec's log, which is unique for the agent's lifetime. Anything
outside `[A-Za-z0-9_-]` becomes `_`, and the key is cut at 64 characters, because
the name reaches an argv and the sampling script. The generation makes a late stop
of a predecessor unable to reach a successor (§6); the nonce lets the orphan sweep
tell this run's units from an earlier run's.

**The UID is looked up off the owner.** `systemd-run --user` finds the user
manager's bus through `XDG_RUNTIME_DIR=/run/user/<uid>`, so a start needs the
user's UID in its distro, and asking is a `wsl.exe` call that can take seconds
(a cold VM boots). §5.5 forbids that on the owner, so the lookup
(`wsl.exe -d D -u U --cd / --exec id -u`, bounded to 10 s) runs on its own goroutine, at
most one in flight per distro, and posts its answer back. A `wsl` instance whose
distro's UID is not cached yet **waits** before admission: queued, its state
untouched, no `last_error`, nothing evicted, and the answer re-asks it. A **burst**
instance does not wait: its admission is all-or-nothing and immediate (§5.8), so it
is refused at once with `ErrInstanceNoCapacity` and the lookup still runs, so the
gateway's next attempt finds the UID cached. A failed lookup is a `start_failed`
with the generic `last_error` `runtime: could not resolve the uid of
runtime_wsl_user in the WSL distro; see the agent log` and the ordinary crash
backoff, whose retry asks again (failures are never cached). The `last_error`
names neither the distro nor the user; the agent's own Warn carries the distro and
what `wsl.exe` or `id -u` printed, and its text names the setting, not the user.
The configured user is no secret, though: the resolved command the log stream
reports (§14.7, below) shows `-d <distro>` and `-u <runtime_wsl_user>` by design,
because it is what ran. **Each `applyConfig` warms the distros its `wsl` specs
name**: for every distro named by a `wsl://` binary entry that a `wsl` spec in the document names and no earlier
document did, it starts the lookup before it admits anything, so a start usually
finds its UID already cached. A distro no spec names is never called into, because
a call into a distro starts the WSL VM: an agent whose document runs nothing in WSL
does not boot the VM at every start.

**The environment** is the spec's expanded `env` and the agent's base and GPU
variables (§3.2, §3.3), set on `wsl.exe`'s environment, plus four entries the agent
adds when the spec has not set them: `CUDA_DEVICE_ORDER=PCI_BUS_ID` whenever
`CUDA_VISIBLE_DEVICES` is present, `PYTHONUNBUFFERED=1` (the streams are pipes, so
Python would block-buffer the log), `XDG_RUNTIME_DIR=/run/user/<uid>` and
`WSL_UTF8=1` (so `wsl.exe`'s own errors, which it prints to stdout, are readable).
`WSLENV` is always the agent's: every name except the Windows base block and
`WSL_UTF8`, each with `/u` (Windows to Linux only). GPU selection carries over
unchanged: measured, a WSL distro sees the host's GPU indices and PCI bus IDs, and
`CUDA_DEVICE_ORDER=PCI_BUS_ID` with `CUDA_VISIBLE_DEVICES=1` put a vLLM's VRAM on
host index 1 and not on index 2. Secrets in `env` travel through `WSLENV` and stay
out of the argv, which `ps` inside the VM would show.

**Port, health and config files.** `${PORT}` is chosen on the Windows side, as
always, and the workload binds `127.0.0.1:${PORT}` inside the VM. The router and
the 500 ms health poll reach it from Windows at `127.0.0.1:${PORT}`, which needs
**mirrored networking** (`[wsl2]` `networkingMode=mirrored` in the Windows user's
`%UserProfile%\.wslconfig`, then `wsl --shutdown`); the operator setup requires it.
WSL's localhost forwarding in NAT mode (the default) was not reliable for a
`127.0.0.1` listener in a live test (WSL 3.0.5, Windows build 26300): Windows got
"connection refused" while the same request inside the distro got 200, so the
health poll timed out and the instance never left `starting`. With mirrored
networking the same setup answered from Windows. **A WSL spec that stays in
`starting` until `startup_timeout_seconds` elapses (`runtime.start_timeout`) while
its runtime log shows the server listening is this symptom.** Config files are written on the
Windows side as always (§3.5), and `${CONFIG_DIR}` expands to that directory's
`/mnt/<drive>/…` path inside the distro; a UNC base directory, or one whose `..`
climbs above its drive's root, is a placeholder error and so `not_permitted`. Its
message names the setting, `config_files_dir`, and not the directory, which goes to
the agent's own log as a Warn: the message travels to the gateway, and §3.1 keeps
agent-local paths out of what does.

**What the log view shows.** The runtime log is `wsl.exe`'s stdout and stderr,
which carry the Linux process's own streams. The resolved command (§14.7) reports
the `wsl.exe` path as the binary, the **whole** wrapper argv (the distro after
`-d` and `runtime_wsl_user` after `-u` included), with the operator's own secret
arguments masked at their shifted positions, the Linux work dir, and the environment including
what the launcher added (`WSLENV` among it).

#### Lifecycle mapping

The nine states, crash backoff, idle unload, pinning, instances, manual start and
stop, the drain grace (10 s) and the kill grace (5 s) all carry over unchanged
(§6, §6.1,
[ADR-095](../09-architecture-decisions.md#adr-095--manual-start-and-stop-are-transient-pin-is-the-persistent-override-and-a-stop-goes-highest-index-first-never-below-the-protected-floor)).
What differs is how each step reaches the process:

| Step | Native | `wsl` |
|---|---|---|
| Start | exec the binary | exec `wsl.exe` with the chain above |
| Terminate (graceful) | the process group on unix; on Windows a kill, or Ctrl-Break to the child's group for a `process_tree: job` spec (§3.9) | `systemctl --user kill --signal=SIGTERM <unit>.scope` in the distro |
| Kill grace expired | `killGroup`; `TerminateJobObject` for a Windows `job` spec (§3.9) | `systemctl --user kill --signal=SIGKILL <unit>.scope`, then kill `wsl.exe` as the backstop, skipped once the generation has exited |
| Exit code | the process's | `wsl.exe`'s: the workload's `WEXITSTATUS`, or the raw signal number for a death by signal; `-1` (Windows reports `4294967295`) is `wsl.exe`'s own failure |
| Memory-pressure signature (ADR-086) | SIGKILL (unix) or the last measured RAM at 90 % of the host pool | the last measured RAM at 90 % of the **VM** pool only |
| Orphan sweep | none | at the distro's first UID answer, kill every scope of another agent run (below) |

**A stop signals the scope, not the process the agent exec'd.** Killing `wsl.exe`
sends the workload no signal: the relay exits, the workload gets a SIGHUP it has
no handler for, and a child that called `setsid` survives as an orphan.
`systemctl --user kill` reaches every process in the scope's cgroup, `setsid`'d ones
included. Measured: SIGTERM to the scope reached both vLLM processes (the API
server and the EngineCore), and vLLM logged "Application shutdown complete" within
about a second. Each signal is a `wsl.exe` call of its own, so `wslControl` runs it
on a goroutine in the manager's WaitGroup, bounded to 10 s, and returns at once;
what the signal achieved shows as the generation's exit, as for a native process,
and a failed call is a Warn left to the kill-grace escalation. **The backstop is
real**: measured, killing `wsl.exe` (`Stop-Process -Force`) after vLLM answered
`/health` left no vLLM process in the distro, and the VM's GPU memory fell from
about 12 GB to the 22 MiB that is there without vLLM. It is not a graceful stop,
and an engine whose children call `setsid` could still leave orphans, which is why
the scope is the primary path.

**Exit codes.** A generation whose `wsl.exe` exited `-1` before ever passing a
health probe never ran the workload at all (no such distro, no systemd, a broken
VM), so its `last_error` says `wsl.exe could not run the workload (exit <code>);
see the runtime log` rather than blaming a process that never existed; `wsl.exe`'s
own error text is in the runtime log. A signal death returns the raw signal number, so
`exit(9)` and a SIGKILL both read as `9`, and nothing tells them apart today (§13).

**The orphan sweep.** A unit outlives its agent when the agent dies without
stopping it (a crash, a kill, a host-side update; a `wsl` child is in no Job
Object, §3.9): its workload still holds the GPU, the RAM and the
port inside the VM, invisible to the new run. So once per agent lifetime per
distro, when the distro's first UID lookup answers (the lookup the first document
whose `wsl` specs name that distro starts), the agent lists
`systemctl --user list-units --plain --no-legend --all --full 'opagent-*.scope'`
there (`--full`, so no long name is ellipsized) and SIGKILLs a scope only when its
name parses back to exactly the shape the agent builds
(`parseWSLUnitName`, the inverse of `wslUnitName`):
`opagent-<8 lowercase hex nonce>-<key>-<generation>`, with a non-empty key of at
most 64 unit-name characters and a plain decimal generation. Such a name with a
nonce other than this run's is an orphan and is killed; any other `opagent-*` unit
is not one the agent made, so it is the operator's and is left alone, and so are
scopes that are `inactive` or `failed` (they hold no process). SIGKILL, not a
graceful stop: an orphan has nobody waiting for its answers. A distro unreachable
at startup is swept as soon as a later start reaches it, and this run's units are
never touched, because each carries its nonce. A distro no `wsl` spec names is not
called into and so not swept; what an earlier run left there is swept once a
document names that distro again.

#### RAM: the scope's cgroup, and the VM's own pool

**The source is the scope's cgroup, not the pid.** On the measurement beat (§5.3)
the agent makes one `wsl.exe --exec sh -c <fixed script> sh <unit…>` call per
distro with live `wsl` generations, off the owner, all distros under one shared 2 s
deadline (`wslSampleTimeout`). The script first prints a sentinel line,
`opagent-sample v1`, because `wsl.exe` may print notices of its own on stdout ahead
of the command's output: everything before that line is ignored, and an answer
without it is no answer. It then prints, per unit, `memory.current` and
`inactive_file` from `…/user@<uid>.service/app.slice/<unit>.scope`, and the VM's
`MemTotal` and `MemAvailable` from `/proc/meminfo`. A unit's figure is
`memory.current − inactive_file`, the `docker stats` definition, so the
**inactive** page cache of the model file is not charged; active file pages are
(about 380 MiB in the measurement below, `file` minus `inactive_file`). That
active share is also counted as available in the VM's `MemAvailable`, which the
VM pool below relies on ([§11.4 of the risk
register](../11-risks-and-technical-debt.md#114-deliberate-design-acceptances)). A unit that cannot be read is absent
(its previous figure stands), and a garbled answer is no answer. The `wsl.exe` pid
reaches neither native measurer, on the beat or in the admission snapshot.

That figure is what makes the charge honest. Measured on vLLM serving
Qwen2.5-1.5B at `--gpu-memory-utilization 0.5`: the scope's `memory.current` was
8030 MiB, of which `anon` 3223 and `file` 4705, with `inactive_file` 4325 MiB of
safetensors page cache, so the agent's figure is **3705 MiB**. The processes' RSS
were 1390 (API server), 2851 (EngineCore) and 14 MiB (resource tracker), a sum of
4255 that double-counts shared pages; **the main pid alone, which is what the
native path measures, was 1390 MiB, about a third of the workload**.

**Two pools.** The **host pool** (rule 6) is unchanged: the VM's memory is host
memory, so Windows `MemAvailable` already excludes it and the measured add-back
stays valid. The **VM pool** is new, because the VM has a ceiling of its own
(`.wslconfig` `memory=`, half of the host's RAM by default), so WSL workloads can
exhaust it and meet the VM's OOM killer while the host has memory to spare:

- **The pool** is the VM's `MemAvailable` plus what the agent's scopes held **in
  the same sample**, minus `OP_AGENT_WSL_RAM_RESERVE_MB` (default 1024), floored at
  1; `0` (unconstrained) until a sample has answered. The add-back comes from the
  sample, not from the processes alive when the snapshot is built: the VM is
  sampled only by the off-owner measurement, never by the admission snapshot, so
  after a `wsl` start evicts the last idle `wsl`
  workload to make room, a live-set add-back would lose the victim's share while
  the stale `MemAvailable` never shows it back, and the start the eviction was for
  would wait for good.
- **The rule** (`ruleWSLRAM`) is rule 6's arithmetic against that pool, for a `wsl`
  candidate only, charging and evicting only `wsl` processes: a native process
  frees nothing in the VM, and a native candidate takes nothing from it. Its
  discipline is rule 6's (the bootstrap interlock, the bootstrap guess, unknown
  occupants neither charged nor drawn, idle victims in role order). It runs
  **before** the host pool, narrow before broad, as rule 3 runs before rule 6: only
  a `wsl` process can free VM RAM, so its victims are needed anyway and each also
  frees host RAM. The other order over-evicts: with a host pool of 12000 MB, a VM
  pool of 10000 MB, an older idle native process and an idle `wsl` process of
  6000 MB each, and a `wsl` candidate of 5000 MB, the host pool would draw the
  native process first and the VM pool would then still need the `wsl` one.
- **A known demand above the VM's ceiling** (`MemTotal` minus the reserve) is
  terminal, `not_permitted` with `spec X: RAM demand N MB exceeds the WSL VM RAM
  budget M MB on its own`, right after the host's own-demand refusal (a spec over
  both reports the host cause).
- **A stale VM figure cannot wedge a start.** The VM is sampled only while a `wsl`
  generation is live, so after the last one exits its figure freezes. A `wsl` start
  that begins to wait on the VM pool with no `wsl` process live
  (`Decision.WaitOnWSLVM`) asks for a VM-only sample at once (the script with no
  units), and the beat repeats it while the start keeps waiting with a queued
  request or a pin. Nothing samples a VM nobody wants anything from, so an idle VM
  is never booted by sampling. Every VM sample re-asks the RAM waiters (§5.4).

The cold-start bootstrap (ADR-086) works unchanged once a real measurement exists;
its memory-pressure classification weighs a `wsl` generation's last figure against
the VM pool it lived in.

#### VRAM: attributed from the VM worker by start delta, the remainder charged

**There is no per-process VRAM inside WSL** (NVIDIA's WSL guide lists per-process
queries as unsupported), and **Windows charges all of the VM's GPU memory to one
host process, the VM worker `vmwp`**, not `vmmem`. Measured with vLLM at
`--gpu-memory-utilization 0.5` on the 24 GB card: `vmwp` held 12318 MiB on that
adapter, and that adapter's total (13084 MiB) matched `nvidia-smi`'s
`memory.used` (13077 MiB). Its PDH instances carry the **same adapter LUIDs as
ordinary host processes**, so the LUID → PCI → index bridge of §5.3
([ADR-031](../09-architecture-decisions.md#adr-031--per-process-vram-on-windows-pdh-counters-plus-a-d3dkmt-luid-bridge))
applies to it unchanged. Read through the agent's own calls
(`PdhAddEnglishCounterW` plus `PdhGetFormattedCounterArrayW`), PDH reports **one
same-named instance per guest GPU process**: with two vLLM servers the 24 GB card
showed instances of 12318, 7432 and 22 MiB, which the measurer's existing sum by
(pid, adapter) turns into the VM's 19772 MiB, against an adapter total of 20662 MiB
that also holds about 1.1 GB of host processes. The instances carry no identity and
their order is not stable (the second server's came first), so positional
tracking is out. **WMI is never used**: it keys on the instance name and showed
7432 MiB where the VM held 19750.

**Finding the worker.** `collector.NewWSLVMWorkerPIDs` takes one Toolhelp process
snapshot and returns the pid of **every** `vmwp.exe`, without opening any process
(a worker runs under its VM's virtual account, which an unelevated agent could not
open); it is nil off Windows. Every Hyper-V VM has a worker and nothing in a
process listing tells the WSL VM's apart, so all are summed, which charges another
VM's GPU memory as WSL remainder: less free VRAM than there is, never more. The
VM's figure is read on the beat and synchronously in every admission snapshot
**only while a `wsl` generation is live** (the VRAM measurer then runs on the beat
even where no native spec declares a GPU), and just before a GPU `wsl` start's exec,
as its baseline.

**The start delta.** The engines reserve their VRAM up front as a configured
fraction of the card (vLLM's `--gpu-memory-utilization`, SGLang's
`--mem-fraction-static`), so the VM's growth across one start is that workload's
figure, provided nothing else starts in the VM meanwhile. Measured: a second vLLM at
0.3 on the same card raised the adapter total from 13084 to 20662 MiB (+7578,
against about 7.4 GB predicted), and stopping it brought it back to 13221 MiB; the
adapter level is additive and reversible. So:

- A `wsl` spec that **declares at least one GPU**, on a host where its VRAM can be
  measured (a VRAM measurer and a worker finder installed), reads the VM's figure as
  the last thing before its exec: the **baseline**. Once the exec has succeeded, a
  **start window** opens (`wslStartWindow`); a failed exec opens none.
- The window **settles** on the first measurement *dispatched after* the
  instance's first passing health probe (one already out when the probe passed may
  have caught the load midway and does not count): the VM's growth since the
  baseline, plus the credit below, floored at 0 and kept **only on the GPUs the
  spec declares**, is the instance's **attribution**. It becomes the instance's
  measured VRAM, a ready figure siblings inherit (§5.8), the resolution of its VRAM
  bootstrap, and the `vram_measured_mb` write-back, exactly as a native first
  measurement is
  ([ADR-084](../09-architecture-decisions.md#adr-084--the-effective-resource-value-is-maxmeasured-manual-the-manual-figure-is-a-floor-and-the-per-spec-vram-lock-is-retired)).
- **Starts are serialized; stops never are.** While a window is open, every `wsl`
  candidate that declares a GPU **Waits**, evicting nothing
  (`PolicySnapshot.WSLStartInFlight`, `Decision.WaitOnWSLStart`), checked right
  after the own-demand refusals and before anything that could evict; a burst
  candidate is refused with "it would wait for another WSL start to settle". A
  native candidate is not held back, and neither is a `wsl` spec with no GPU: it is
  taken to hold no VRAM, opens no window and is attributed nothing. A window that
  settles re-asks every spec that waited for it, a `force_running` one with no
  request included, but such a spec may only start into room that is free now (it
  may not evict), so two `force_running` specs that cannot run together cannot evict
  each other at load speed. The settle also re-asks every spec with a queued request
  or a pin, native ones included (`wakeAfterStart`'s narrowing, once per start): it
  changes what the start is charged, an unknown demand becoming its attribution, so
  a request that waited behind it may fit now, and nothing else would re-ask it
  while the start stays busy. A window that closes because its own process exited
  is followed by that exit's ordinary admission wake.
- **An exit during a window corrects it, it does not wait for it.** Manual stops,
  idle unloads, evictions, removals and crashes go ahead at once. The window's own
  process exiting closes it without an attribution. An attributed process exiting
  adds its attribution back as **credit**. A `wsl` process with no attribution
  exiting **voids** the window, because what it held is unknown; a void window still
  runs to its settle (the next start's delta must not catch this start's load) and
  then closes without an attribution. Starts take minutes anyway.
- **A reading that is not the VM's is never a delta's end.** The measurer answers
  nothing both when the VM holds nothing and when the read failed, so a reading
  counts as **failed** where the VM cannot be empty: no worker found while a `wsl`
  generation is live, or nothing held while a live one is attributed VRAM, and at a
  settle also nothing held at all, since a start that declares a GPU and has passed
  its probe holds its weights. A failed baseline
  opens the window **void**, and a failed settle leaves the instance with **no**
  attribution: a delta against a failed reading would credit one instance with the
  whole VM, written back as its demand floor and refused for good once it exceeds
  its budget. A failure that looks like a genuinely empty VM (at the first start,
  with nothing `wsl` live) cannot be told apart (§13).

**The remainder is what admission relies on.** Per-instance figures are best
effort: a delta can come out low (growth after the window closed, a void window)
or high. So at every admission, from that admission's own reading of the VM, the
agent computes per GPU `R(g) = VM(g) − Σ attributions charged on g`, floored at 0
(while a `wsl` generation is live; with none live the VM is not read and nothing is
charged), and rule 3 adds it to the sum of every budgeted GPU the candidate has a
known demand on (`PolicySnapshot.UnattributedVRAM`). A `wsl` generation is charged
`max(attribution, demand)` per declared GPU like any process, so with the remainder
the sum admission sees is **at least what the VM holds** on that GPU: growth after a
settle, GPU use in the VM the agent did not start, a low attribution and another
VM's memory are all covered, and admission never sees room the VM has taken. The
remainder is never a victim (evicting nothing frees it) and never part of the
own-demand refusal. A negative remainder is no credit: the attributions stand,
under ADR-084's max rule. An attribution that came out **high** over-credits only
its own instance's eviction, and the candidate it was evicted for is admitted on the
next fresh reading, after the exit.

**While a window is open**, its process has no attribution yet and is charged its
demand, while its growth since the baseline is already in the VM's figure. Left
whole in the remainder, that growth would be charged twice, and a native candidate
on a shared GPU would wait for room that exists, or, between the start's first
passing probe and its settle (when the process is no longer Starting and so is a
victim), evict the idle `wsl` model itself although the two fit together. So the
window's process has a **provisional attribution**, used against the remainder
only: the window's delta so far (from its baseline and credit), on each GPU it is
charged on, capped at that charge (`provisionalWSLAttribution`). Its charge stays
its demand, so the sum admission sees is still at least what the VM holds; whatever
it holds beyond its demand stays in the remainder until the settle attributes it. A
void window gets none.

**A failed reading falls back to this period's last good one.** A reading that is
detectably failed at admission falls back to the **last good** one rather than to
none, since charged from a failed read the remainder would vanish and the VM's VRAM
would read as free. That reading belongs to the current **period of WSL activity**,
a stretch in which at least one `wsl` generation is live: it is forgotten when the
last `wsl` generation exits (or an admission finds none live), and a measurement
that lands after its period ended does not record its reading. A later period whose
first reading fails, as a CPU-only `wsl` generation's does while its VM boots and
shows no worker yet, therefore falls back to nothing, which is what the booting VM
holds, never to an earlier period's figure. Within a period the fallback can be
older than the VM's state, for instance from before a GPU `wsl` generation exited,
and then over-charges until the next good reading ([§11.4 of the risk
register](../11-risks-and-technical-debt.md#114-deliberate-design-acceptances)).

**The VRAM bootstrap is gated per spec.** The one-shot bootstrap eviction (§5.3)
exists to capture a measurement, and a `wsl` spec's measurement needs the worker
finder as well as the VRAM measurer (`vramMeasurable`). Without the per-spec gate a
`wsl` spec on a Windows NVIDIA host, which always has the PDH measurer, would be
granted an eviction for a measurement that could never arrive. A `wsl` spec whose
VRAM cannot be measured runs on its operator estimate, and an unknown demand
follows the unknown-VRAM rules of §5.3 (alone on its GPU).

#### The portal

The runtime-spec editor shows an **execution** selector (Native / WSL) only where
it can matter: for a server whose agent declares `runtime_exec_wsl`, or for a spec
already stored as `wsl`, which must stay editable. In WSL mode it adds a **distro**
field and labels the binary and work-dir fields as Linux paths, and it warns, once
the agent's report has loaded, when the agent does not declare the feature: the
spec is saved but not pushed.

How a model runs is a property of its **runtime spec**, so it is shown in the
runtime-spec table and nowhere else: the model-mapping table carries capabilities
and speeds only. The runtime-spec table has its own **Execution** column ("Native",
or "WSL2" with the distro beneath it; an unconfigured row shows "—"). Its value is
the raw mode, so its enum filter separates native from WSL specs, and a mode a
portal build does not know yet (a later Docker mode) shows its raw name instead of
nothing. The same table's VRAM total carries the caption "VRAM attributed from the
WSL VM" once a `wsl` spec's figure has been measured, and the editor's measured-VRAM
line carries the same label when it shows a measured figure. An operator can tell
an attributed figure from a per-pid reading, and an estimate alone is never
labelled as attributed. German and English strings ship together.

The binary picker (`shared/BinaryPicker.tsx`) lists the server's inventory, WSL
rows included (see "Binary inventory" above). For the run-spec binary field its
options are the `llama_server`, `vllm` and `other` rows, keyed by `path` so the
same Linux path in two distros stays two options; a WSL option shows its Linux path
and "WSL2 · <distro>". Choosing an option sets the binary field to its `exec_path`,
the execution mode to `wsl` or `native` and, for WSL, the distro; typing a free
path changes only the binary field. The RPC-member picker never offers a WSL row,
since a `wsl` spec cannot be a cluster member. The Binaries tab has an Execution
column right after the path ("Native", or "WSL2" with the distro as caption) and
the manual-add kind select offers `vllm`. The WSL hint under the editor points at
`wsl://<Distro>/<path>` in `runtime_allowed_binaries`.

#### Log files of a `wsl` spec

A `wsl` spec's `log_files` ([§14.9](#149-log-files)) are paths as the **distro**
sees them, but the tailer runs in the Windows agent and opens Windows files. The
lexical half of the log-file policy (§3.1.3, `logFileResolution.resolveWSL`)
therefore maps each path back to the agent's side before anything is opened, and
in this version accepts exactly two kinds:

- **Inside `${CONFIG_DIR}`** (the normal case). For a `wsl` spec `${CONFIG_DIR}` is
  the agent's `config_files_dir` seen through `/mnt/<drive>` (`windowsPathToWSL`).
  A path below it is mapped back to the native instance directory and tailed with
  the native open and every native check; Windows naming rules apply to the part
  below it (`windowsNameRefused`).
- **A `/mnt/<drive>/…` path** is mapped to `<DRIVE>:\…` (`wslPathToWindows`) and
  checked against the **native** Windows entries of `runtime_allowed_log_dirs`
  (`windowsLogRoots`; a bare drive root permits nothing), because the file lives
  there.

The path must be an absolute POSIX path without a backslash or a colon (they mean
different things on the two sides). **Every other distro path is refused**
(`file_not_permitted`), even under a matching `wsl://<distro>/…` entry of
`runtime_allowed_log_dirs`: reading a file inside the distro's ext4 filesystem
from Windows would go through `\\wsl.localhost\<distro>\…`, and whether link
resolution through that share is reliable enough for the anchored open has not
been checked on a real host. Until it is, such a path fails closed rather than
skipping the check, so a `wsl://` entry in `runtime_allowed_log_dirs` currently
permits nothing; the refusal counts the `wsl://` entries naming the distro. Like
everything in this section, the mapping is lexical and unit-tested on Linux; the
tail of a `wsl` spec's log through a real `/mnt/<drive>` mount has not been run
on a Windows host.

#### Install targets in a distro

An agent 0.29.0 on Windows can install storage packages into a distro
([Storage Servers §20.4](storage-servers.md#204-wsl-install-targets),
[ADR-139](../09-architecture-decisions.md#adr-139--install-packages-run-an-sh-script-at-the-final-path-under-a-local-opt-in-are-sealed-and-snapshotted-and-are-verified-off-the-event-loop-wsl-targets-use-the-linux-agent-binary-as-a-stateless-helper)). `install_wsl_roots` names one root per distro (`wsl://<distro>/<path>`) and
`install_wsl_helpers` the **install helper** of each: the Linux build of this agent's binary,
placed inside the distro and run per step as `wsl.exe -d <distro> -u <runtime_wsl_user> --cd /
--exec <helper> install-helper <cmd>`. It keeps no state; the ledger, the snapshots and the hash
cache stay on the Windows side. Staging, pull and space reservation stay native, which is why a
WSL root needs the native install directory of its kind, and a WSL root without any native install
directory is a startup error. The roots require `runtime_wsl_exe` and a non-root
`runtime_wsl_user`, and the helper refuses to run as uid 0. Each target reports a helper status
every minute in the transfer capabilities (`ok`, `missing`, `version_mismatch`, `unavailable`,
`stopped`).

**Which calls may start the VM.** Telemetry, the helper status check, the binary inventory and
the background re-verification act only on a distro `wsl.exe --list --running` shows, so none of
them starts the WSL VM. A copy job admitted for the distro, a delete of a package there and the
start of a spec in that distro may start it, and only that distro. A distro that stops between
the running list and the next helper call is started again by that call (an accepted residual).

**Starting an installed entry point in a distro.** Under `runtime_allow_installed_binaries` a
`wsl` spec whose binary is a declared entry point of a committed package of the spec's distro is
permitted without a `wsl://` allowlist entry (`permitInstalledWSL`, `policy_local.go`). The event
loop checks only the deleting mark and that the last helper verification of the package ended at
most 30 s ago; it never calls into the distro. Otherwise the instance waits while the off-loop
check (§5.5) reconciles the distro's pending installs and has the helper verify the package, which
may start the distro. The user, work-directory and mode rules above apply unchanged; with
`runtime_allow_binary_dirs` the entry point's directory counts like an allowlisted binary's. The
spec must spell the distro **exactly** as the configured root does: the ledger keeps the
configured spelling and the lookup compares bytes, so another case is not an installed entry
point.

#### Mirror configuration in a distro

With the mirror client on ([Storage Mirror §7](storage-mirror.md#7-wsl-distros)), the
Windows agent configures pip and uv inside each distro its `install_wsl_roots` name through the
same install helper: `install-helper version` lists the helper's `features`, and only a helper
listing `mirror_env` and `mirror_config` is used for the mirror (otherwise the distro's config
state is `helper_outdated` and its install scripts and specs get no mirror environment). A helper
that also lists `mirror_env_hf` takes the Hugging Face and files variables and the `mirror-setup`
flags `--hf` and `--no-pypi`; one without it gets the pypi variables only, for install scripts
and runtime starts in that distro alike, and its setup row reports no flags
([Storage Mirror §6](storage-mirror.md#6-client-configuration)). A helper that lists
`mirror_setup_apt_oci` also reports the `mirror-setup` flags `apt`, `oci` and `docker` for the
distro's setup row (its binary writes the version 3 state), so the portal's command for that
distro carries `--apt`, `--oci` and `--docker`; without it the row's apt, oci and Docker parts
are neither offered nor compared ([Storage Mirror §8](storage-mirror.md#8-system-setup-mirror-setup)).
`install-helper mirror-config` writes the marker-owned `pip.conf` and `uv.toml` under the
running user's `$HOME` (`runtime_wsl_user`), or removes the owned ones, and answers each file's
state plus the distro's `mirror-setup` state. A distro that only runtime specs use, with no
install root, gets no mirror configuration and no mirror environment. The entries name
`127.0.0.1:<mirror_client_port>` and rely on WSL's mirrored networking mode to reach the
Windows forwarder.

**The VM-boot rule holds for the mirror.** The forwarder runs its own WSL pass every minute
and calls `mirror-config` only for a distro `wsl.exe --list --running` shows, each call bounded at
30 s; it never starts the WSL VM. A distro that is stopped when its configuration changes is
configured at the first pass after it runs again, and a WSL install or spec start that boots the
distro carries the mirror environment of that moment.

#### What the host needs

Installing and configuring WSL, the distro and the engines stays the operator's
job; the agent's README carries the setup. Everything WSL is per **Windows user**
(distros are registered per user, each user gets their own utility VM, and
`.wslconfig` is read from that user's profile), and WSL refuses LocalSystem. So in
`wsl` mode the agent runs **as the Windows user that owns the distro**, either as a
service under that account or as a plain process in that user's interactive
session, and never as LocalSystem, which is what a service gets unless configured
otherwise. Measured on Windows 11 Pro: an NSSM service running as the
distro-owning user ran `wsl.exe --exec` successfully, and after a reboot with the
service set to start automatically and nobody logged on it cold-started the VM and
ran 29 s after boot, all three GPUs visible from inside. Run interactively, the
agent lives as long as the session, and a logoff ends it with every `wsl.exe`
child. Either way the user's systemd manager has to be running, which is what
`loginctl enable-linger` is for; `.wslconfig`'s `vmIdleTimeout=-1` and
`instanceIdleTimeout=-1` keep an idle VM and distro from shutting down under a
loaded model; and model files belong in the distro's ext4 filesystem, not on
`/mnt/c`.

**The WSL boundary is not a security boundary, and the mode does not claim it is.**
A Linux process can read the Windows user's files through `/mnt/c` and, through
interop, start Windows executables as that user. A `wsl` workload therefore has the
trust level of a native binary run as the agent's account, which is acceptable only
because that account is now an unprivileged user and not LocalSystem. A dedicated
distro with `[interop] enabled=false` narrows it, and where no `wsl` spec needs its
config files through `/mnt/<drive>`, so does turning the drive mounts off
(`[automount] enabled=false`). The same holds for install scripts run in a distro: a script runs
as `runtime_wsl_user`, has the trust level of a workload run as that user, and can change what the
helper and the start check rely on inside the distro; the helper is bookkeeping, not a boundary
([Storage Servers §20](storage-servers.md#20-install-packages-descriptor-scripts-and-snapshots)).

### 3.9 The Windows process tree (`process_tree`)

A native Windows child used to be **kill-only**, and the kill reached the process the
agent exec'd and nothing beneath it. That is wrong for a launcher-shaped server:
Strata's `strata.cmd` runs `python.exe`, whose engine grandchild holds nearly all of
the model's VRAM and RAM, so a stop left the engine running and the measurement
charged the managed root almost nothing. A spec can therefore opt into a **job
object** ([ADR-111](../09-architecture-decisions.md#adr-111--strata-one-type-string-for-an-application-and-a-runtime-spec-a-main-last-gpu-placeholder-and-an-opt-in-windows-job-object-process-tree)).
**Verified on hardware (2026-11-23):** the job-mode start (suspended start, job, resume) works with `strata.cmd` as the binary; `${HOST_GPU_IDS_MAIN_LAST}` resolved to `0,1,2` for GPUs declared `2,0,1` and Strata logged a layer split across GPUs `[0, 1, 2]` (main card last); ready in 38 s; the live log shows the server's output including its JSONL `starting`/`ready` events; the agent's authenticated metrics and context probes both succeeded (context 262144); per-GPU VRAM is attributed over the whole tree (the engine is a grandchild, so per-root attribution would read about 0); a chat completion through the gateway answered. **Stop verified on hardware (2026-11-23, agent 0.21.0, 3 GPUs):** the portal's stop delivered Ctrl-Break and Strata logged `stopping` (`reason: "sigbreak"`), `draining` (0 pending, 3 s deadline) and `stopped` (`drained: true`, `cancelled_requests: 0`, `exit_code: 0`) about 2.7 s after the stop, inside the 5 s kill grace; cmd.exe then printed its localized "Terminate batch job (Y/N)?" prompt to the live log and the root exited about 0.1 s later with exit code -1, and the spec state became `stopped` (intentional stop, restarts 0). The prompt does not block the stop; its only side effects are a cosmetic log line and a root exit code of -1 instead of 0. VRAM was freed on all three GPUs within about 2 s (host totals 24.5/32.9/33.3 GB to 0.3/0.0/0.0 GB) and host RAM in use fell from 22.1 to 10.6 GB, so the engine and vision processes ended; leftover non-GPU processes (cmd.exe, python.exe) were not inspected in Task Manager. `strata.cmd` stays the documented binary and the `python.exe` fallback is not needed. **Known RAM under-count:** the spec's measured RAM (private working set summed over the job) read 7.7 GB while host RAM in use fell by about 11.5 GB at stop; pages that are not private working set (locked or mapped model pages, the file cache, driver allocations) are not counted. **Still pending:** the RAM figure against Task Manager beyond the above, Claude Code and Codex round trips, the Windows-tagged unit tests and the console-less (service) agent path. Everything else below is compiled and vetted for Windows (`GOOS=windows go vet`, `golangci-lint`); the Windows-tagged tests (`proc_job_windows_test.go`) are ones CI cannot run (§13).

**The field.** `process_tree` is `direct` (the default, today's behaviour) or `job`
(migration 113, [Data Model §4](../reference/data-model.md#4-migration-history-135-migrations)).
The gateway refuses any other value (400 `runtime_spec.process_tree_invalid`) and
pushes `"process_tree": "job"` only for a job spec, omitting it for `direct`, so every
existing document and its ETag are byte-identical. The agent reads an absent or empty
value as `direct` and drops a spec with any other value at parse time (a Warn, like an
unknown execution mode). It is **launch-affecting** (§5.6): `sameLaunchShape`
normalises `direct` to the absent spelling, so `direct` ↔ `job` relaunches and a
gateway that starts sending the explicit default does not. Job mode applies to a
**native** spec on **Windows** only. On Linux and macOS the child already runs in its
own process group (§3.1), and a `wsl` spec keeps its systemd scope (§3.8): a stored
`job` is inert there, and the portal hides the control for `wsl`.

**Negotiation.** The agent declares `runtime_process_tree_job` (§7, `Since:
"0.21.0"`) on every OS, because the features registry has no per-OS mechanism, so the
flag alone proves nothing. An operator's spec PUT that **moves** a spec into `job` (a
new spec, or a stored one whose value is not `job`) is refused with 400
`runtime_spec.process_tree_unsupported` when the gateway knows the agent cannot honour
it: the server's reported OS (stored telemetry) is not `windows`, or the agent has
declared its features since the gateway started and the flag is not among them. When
either fact is still unknown and neither known fact refuses, the save succeeds and the
runtime warnings carry `process_tree_agent_unknown` (§11.5). A re-save of a spec
already stored as `job` is not refused, whatever the agent: the portal's
Stop/Start/Pin/Clear overrides re-send the whole spec, and refusing them would lock the
operator out of the spec. Such a spec on an agent known to lack support draws
`process_tree_agent_unsupported` (§11.5) instead. The check runs last among the
operator path's refusals, so an otherwise invalid body keeps its older answer; a
benchmark writer re-saves the stored value unchecked. There is no push-time withhold:
after an agent downgrade a stored job spec runs `direct`, and the warning says so until
the operator switches it to `direct` or updates the agent.

**Start.** `startInJob` creates a job with `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`
first (so a creation failure leaves no process behind), starts the child with
`CREATE_SUSPENDED | CREATE_NEW_PROCESS_GROUP`, assigns it to the job and only then
resumes it, so no grandchild can be spawned outside the job. `os.StartProcess` closes
the primary thread handle, so the thread is found again through a ToolHelp snapshot
and resumed with `ResumeThread`. Nested jobs (Windows 8 and later) let Strata's own
job sit inside the agent's. When the agent has no console (a service), the child gets
`CREATE_NEW_CONSOLE` with a hidden window, so it has a console to receive Ctrl-Break
on. Stdio stays redirected to the generation's log writer (§14). A failure after the
start kills and reaps the child and closes the job; the manager treats it as a failed
exec (`start_failed`, then backoff).

**Stop.** The drain grace (10 s) and the kill grace (5 s) are unchanged (§6).
Terminate sends `CTRL_BREAK_EVENT` to the child's process group: on a shared console
directly (the agent is not in that group), otherwise by attaching to the child's
console (`AttachConsole`), disabling its own Ctrl handling, generating the event and
detaching, serialised by a mutex. The owner waits at most **1 s** for the delivery; a
failed or hung delivery is logged and falls straight through to the kill. The kill is
`TerminateJobObject`: the whole tree. The Strata template passes
`--shutdown-timeout 3`, because the agent has already drained in-flight requests
before it signals; the engine's own unmap may be cut short by the job kill, which
frees the VRAM immediately.

**Lifetime.** A watcher closes the job handle **as soon as the root exits**, and the
reap closes it again (`procCloser`, idempotent). Two consequences are intended:
descendants left behind when the root exits on its own die at once, with no grace;
and a grandchild that inherited the stdout pipe cannot keep the reap waiting for
ever. A mutex makes kill, close and the member listing no-ops after the close, so no
call reaches a recycled handle value. Because the agent holds the only handle, **the
tree also dies with the agent**: a crashed or killed agent closes the handle and
Windows ends every process in the job. A `direct` child, by contrast, outlives an
agent crash.

**Measurement.** A generation whose control can list its tree (`procTreeLister`,
`jobControl.pids` over `JobObjectBasicProcessIdList`) is registered with the
collector's process-tree registry at start (`collector.RegisterProcessTree`, wired
through `ManagerOptions.ProcessTrees` in `main.go`, because `internal/runtime` may not
import `internal/collector` under the frozen architecture-test allowlist) and
unregistered after the job handle closes. A measurement takes one snapshot of all
registered trees, calling each members function once outside the registry lock:

- **RAM**: a registered root is charged the summed private working set of every
  process in its tree, summed in bytes and rounded once; an unreadable member
  contributes nothing, so a root that has exited while its tree runs on is still
  charged the tree. The measurer contract is unchanged (absent, never 0; nil when
  nothing is measurable).
- **VRAM**: the per-process PDH GPU-memory rows of tree members are rewritten to the
  root before the per-GPU sum, so the engine grandchild's memory on each card lands on
  the managed spec, per GPU. nvidia-smi compute-apps rows get the same mapping on
  Windows (`nvidia_groups_windows.go`), for consistency.

A PID in no registered tree keeps its own per-PID attribution, and Linux keeps its
process-group grouping (§5.3).

**Error text.** A failed job step reads `runtime: exec <bin>: runtime: process_tree
job: <step>: <err>` in `last_error`.

### 3.10 Mixed-vendor GPU hosts

One host may carry NVIDIA **and** AMD GPUs (#434,
[ADR-122](../09-architecture-decisions.md#adr-122--mixed-vendor-gpu-hosts-vendor-index-identity-drm-fdinfo-measurement-per-spec-visibility-vulkan-ordinal-mapping-same-host-rpc-members)), used two
ways: one model per vendor side by side (a CUDA model on the NVIDIA cards, a ROCm
model on the AMD cards), or one model across both, as a single Vulkan
`llama-server` or as an RPC cluster on that one host (a CUDA head and a ROCm
`rpc-server` member, each on its native backend). The agent calls a host **mixed**
when the GPUs it reported include both an NVIDIA and an AMD card
(`GPUTopology.Mixed`; the vendors of the last-known GPU totals and the Vulkan map
it hands the runtime, so an NVIDIA-only box that merely has `rocm-smi` installed is
not mixed; only before the first GPU reading does the detection of GPU tools
stand in), widened per spec by the vendors of the spec's own GPU keys
(`GPUTopology.forSpec`: a spec naming an NVIDIA card proves the host has one,
so a first reading that missed NVIDIA behind a timed-out `nvidia-smi` cannot
make a real NVIDIA+AMD host look single-vendor to that spec's plan, its eager
refusals, its Vulkan-token checks or an RPC member's pinning), the one combination whose per-vendor numbering collides; the portal
calls it mixed when the stored hardware report lists both vendors. A mixed **Windows** host is out of
scope: the agent has no Windows AMD collector.

**Identity.** Every GPU is a GPU key, (vendor, vendor-local index) (§5.1;
*GPU key* in the [Glossary](../12-glossary.md)). The NVIDIA index is the nvidia-smi index; the AMD
index is the **KFD topology rank**, joined to rocm-smi's cards by PCI address
([Telemetry §8.2.2](telemetry-usage-observability.md#822-gpu-metrics)): rocm-smi's
`cardN` key is no longer trusted to equal it. On the AMD test VM the two agree
(rocm-smi `card0`/`card1` = KFD ranks 0/1 = PCI buses 1/2, while the DRM `card0`
there is the virtual VGA), so existing hosts are not renumbered. The PCI bus
address is the anchor the other APIs speak: DRM fdinfo, the Vulkan mapping and
Windows PDH resolve through it to the key.

**The Vulkan mapping.** With each hardware report on a host with GPUs the agent runs
`vulkaninfo` (when on `PATH`, 5 s timeout), reads every `GPU<n>:` device's PCI
address (`VK_EXT_pci_bus_info`) and type (the first section per `n` counts; a
header repeated later opens no second device, and `vulkan_device_count` is the
number of distinct ordinals), and maps each card's PCI address to its
Vulkan enumeration ordinal. CPU devices (llvmpipe) are left out of the map but
keep their ordinal, since `GGML_VK_VISIBLE_DEVICES` addresses the loader's
enumeration order; a PCI address listed twice (two Vulkan drivers for one card,
AMDVLK and RADV) makes that card's mapping unavailable rather than picking a
driver. The report carries the result (`vulkan_ordinal`, `vulkan_device_count`,
[Telemetry §8.2.5](telemetry-usage-observability.md#825-static-hardware-inventory)),
and the agent hands it to the runtime with the detected totals; `Run` seeds both
from the hardware inventory before the first runtime reconciliation, and replaces
the mapping when it re-collects an inventory that lacked GPUs telemetry sees
([Telemetry §8.2.5](telemetry-usage-observability.md#825-static-hardware-inventory)). On both
single-vendor test VMs the Vulkan order followed the PCI bus order, which is not
guaranteed in general (the loader and Mesa's device-select layer may reorder),
hence the PCI join.

**The legacy vendor.** An empty vendor means *the host's only vendor*: what an
older agent reports, what an older gateway sends and what every GPU row held after
migration 119. The **legacy vendor** of a host is the first of NVIDIA, AMD, Apple
that it has, the vendor the agent treated as "the" vendor before #434, so a host
that already had an NVIDIA and a ROCm-visible AMD card keeps exactly its meaning
(empty = NVIDIA). The agent resolves an empty vendor in a pushed document to its
legacy vendor **before** comparing or storing the document
(`resolveLegacyGPUVendors`), so an upgraded gateway that makes the same vendor
explicit pushes a spec equal to the resolved one and nothing relaunches; no model
goes offline on the upgrade. The agent reports its legacy vendor itself, as the
hardware report's `gpu_legacy_vendor` (`runtimeGPUVendor`, the same startup
detection the runtime resolves with), because the report's GPU list can be
partial: `CollectHardware` drops a GPU collector that errors (2 s budget), so a
cold `nvidia-smi` on an NVIDIA+AMD host yields an AMD-only list while the runtime
still means NVIDIA by an empty vendor. The gateway makes the vendor explicit
per server, from the **first vendor-reporting hardware report** on:
`BackfillServerGPUVendor` stores the agent's `gpu_legacy_vendor` as is in
`ai_servers.gpu_legacy_vendor` on every such report (never derived from the GPU
list when present), and rewrites that server's empty-vendor rows (its specs' GPU rows, its budgets, its
manual member specs' GPU rows, its cluster member GPU rows) to it in one
transaction; an empty row whose owner already has an explicit row of that vendor
at the same index is deleted instead (the explicit one wins). Every such report
runs the rewrite: the first one converts the legacy rows, a later one only a row
saved with an empty vendor since (e.g. while the agent's feature declaration was
unknown), so a repeated report normally rewrites nothing and pushes nothing. A report that lists
vendors but carries no `gpu_legacy_vendor` (no 0.27.0 agent sends one) falls back
to the list's first of NVIDIA, AMD, Apple, but never moves the stored vendor down
that order, so a partial report cannot turn a stored `nvidia` into `amd`. The legacy vendor is
written again on every vendor-reporting report; a vendor-less report (an older
agent) calls nothing, so it never re-derives or clears the stored legacy vendor,
and a downgraded agent keeps being sent the rows it got. When the backfill rewrote rows and the
report's GPUs list more than one vendor, it raises `ai_servers.gpu_vendor_note`: the
portal shows an informational note on the server that legacy GPU assignments were
mapped to the legacy vendor and should be reviewed, until an operator dismisses it
(`POST /api/portal/servers/{id}/gpu-vendor-note/dismiss`); it never blocks a save.
A rewrite pushes the server's document and every server sharing a cluster with
it. A GPU in a vendor-less telemetry frame resolves to the stored legacy vendor,
and a measurement of the legacy vendor also lands on a row still saved with the
empty vendor; a measurement for a key the spec has no row for is skipped.

**Saving GPU rows.** Every GPU row a save stores carries a vendor, normalized per
row ([HTTP API Surface](../reference/api-surface.md#gpu-vendors-on-gpu-rows)):
lower-cased; anything but `nvidia`, `amd`, `apple` or empty is
`runtime_spec.gpu_vendor_invalid`; for a server whose agent is **known** to lack
`gpu_vendor_identity` a non-empty vendor other than the stored legacy vendor is
`runtime_spec.gpu_vendor_unsupported`, except a (vendor, index) the saved object
already has stored (a re-save or override after a downgrade must keep working),
and the legacy vendor itself is accepted and stored as sent; an agent whose
declaration is not yet known is not refused. For a flagged agent an empty vendor
is stored as the legacy vendor. Two device-plan refusals mirror the agent's codes
at save time: `runtime_spec.gpu_vendor_backend_mismatch` (a spec, a manual member
spec or an automatic cluster member whose backend cannot drive one of its GPUs)
and `runtime_spec.vulkan_visible_devices_required` (a spec, not a member, with GPUs
that resolves to Vulkan without `set_visible_devices` in `env` mode, on a server
whose stored report lists NVIDIA and AMD GPUs). Both spare a write whose backend,
GPU set (empty and legacy vendor read as one) and injection equal the stored
object's (`refusalUnlessUnchanged`): the portal's Stop/Start/Pin overrides re-send
the whole stored spec, so a spec stored before the rule, or before its host turned
mixed, keeps saving and meets the agent's rule at launch. The agent's third code,
`runtime.vulkan_mapping_unavailable`, has no save-time mirror. The portal's
pickers list GPUs as `NVIDIA 0 · <name>` and store (vendor, index), show what
`auto` resolves to for the chosen GPUs and mark the mismatch combinations; the
hardware table shows each GPU's vendor, Vulkan ordinal and measurable backends.

**The document for an agent without the flag.** An agent that does not declare
`gpu_vendor_identity` gets the document it got before vendors existed: its GPU
rows and budgets carry no `vendor`, a row is kept only when it has an empty vendor
or the stored legacy vendor (only empty-vendor rows when none is stored), and each
index at most once, so its bare index always names the card the row means. A spec
or member whose GPU rows are all dropped is **withheld** (an empty GPU list would
run it without a VRAM reservation, invisible to admission) and leaves every
co-residency pair. While the agent's declaration is unknown, a document that
would drop a row is held, since served to a flagged agent it would take a GPU away
from a running model; a sample that changes the declaration pushes the document
again ([HTTP API Surface §5.1](../reference/api-surface.md#51-the-two-managed-runtime-gets)).

**On the agent, mixed hosts refuse instead of guessing.** The per-spec plan of
§3.3 has three stable codes, each on `last_error.code` of a `not_permitted` start
(§4.3): `runtime.gpu_vendor_backend_mismatch` (a native backend, or `sycl` across
vendors, that cannot drive one of the spec's GPUs), `runtime.vulkan_mapping_unavailable`
(a Vulkan spec whose cards have no known ordinal) and
`runtime.vulkan_visible_devices_required` (a Vulkan spec with GPUs without
`set_visible_devices` in `env` mode). On a mixed host a model spec with a refused
plan is refused **eagerly**, at start, whatever consumes the plan; on a
single-vendor host the refusal stays **lazy** (only where the plan is consumed),
which keeps every spec that worked before #434 working. On a mixed host
`${VULKAN_DEVICES}`, `${VULKAN_FIRST_DEVICE}`, and `${DEVICES}` /
`${FIRST_LOCAL_DEVICE}` where they would render Vulkan names, are refused without
the injected `GGML_VK_VISIBLE_DEVICES` (`runtime.vulkan_visible_devices_required`),
so a host index is never rendered as a Vulkan name there; `${HOST_GPU_IDS}`,
`${HOST_GPU_IDS_MAIN_LAST}`, `${CUDA_DEVICES}` and `${METAL_DEVICES}` (and their
`_FIRST_DEVICE` forms) are refused for a spec whose GPUs span both vendors.
**The window before the first hardware report:** the Vulkan mapping reaches the
runtime with the hardware report, which `Run` seeds before the boot runtime sync,
so the window is short. A single-vendor Vulkan spec launched inside it still gets
the legacy vendor's variable and host-index names (its pre-#434 behaviour); on a
mixed host it is `not_permitted` (`runtime.vulkan_mapping_unavailable`) and is
evaluated again on its next ensure or document apply 5 s or more later. An RPC
member runs the same plan: a Vulkan member on a mixed host gets the injected
variable (§3.6).

**Same-host RPC clusters.** A head's member may run on the head's own server, and
one server may carry several members of a head (an NVIDIA and an AMD member, say),
only for a server whose agent is known to declare `rpc_cluster_same_host`
(`runtime_spec.cluster_member_on_head_server` / `.cluster_member_server_twice`
otherwise). Such a member is dialled and bound on `127.0.0.1`, independent of the
cluster's `mesh`/`lan` network, runs `direct` even in a relay cluster, needs no
NetBird or LAN readiness, and gets no NetBird policy; members on other servers keep
today's addressing (§3.7). Its agent tells its head from the readiness probe by the
two-poll debounce (§3.6). Several members on one server get distinct ports (the
`(server_id, port)` uniqueness), and an automatic member's agent spec id gains
`_m<n>` from the second member of the head on that server, so existing clusters
keep their ids. Head and member (or two members) sharing one card stays the
advisory `cluster_member_gpu_overlap` warning, not a refusal. Usage, peaks and the
budget checks key a member by its **position** (migration 119 keys
`rpc_cluster_members` by `(head_spec_id, position)`), and a usage reset names it
with `?position=`. A same-host cluster whose member server's agent is known to
lack the flag (downgraded since the save) is withheld
(`runtime.cluster_agent_too_old`).

**Upgrading a host that already reports both vendors.** "No upgrade order is
needed" ([§7.1](#71-agent-versioning)) holds for the legacy vendor and the GPU rows; it does not mean that
every spec on a host whose agent already detected an NVIDIA **and** a
ROCm-visible AMD card keeps running unchanged, because on such a host the
refusals of this section apply eagerly from the 0.27.0 agent's first start:
- an explicit `vulkan` spec with GPUs but **without** `set_visible_devices` in
  `env` mode goes `not_permitted` (`runtime.vulkan_visible_devices_required`),
  and one with it whose cards have no Vulkan ordinal (no `vulkaninfo` on the host,
  a card missing from its output or listed twice) goes `not_permitted`
  (`runtime.vulkan_mapping_unavailable`); the operator enables env-mode
  visibility, or installs `vulkaninfo`;
- an `auto` spec whose GPUs are all of one vendor switches from Vulkan to that
  vendor's native backend (`cuda`/`rocm`) at its next start, so its child gets
  `CUDA_VISIBLE_DEVICES`/`ROCR_VISIBLE_DEVICES` and native device names;
- a hand-set `GGML_VK_VISIBLE_DEVICES` in the env of a spec with
  `set_visible_devices` is refused when the agent starts the spec, not only when
  the spec is next saved in the portal;
- a host with both GPU tools on `PATH` (`nvidia-smi` and `rocm-smi`) but cards
  of one vendor changes too: before #434 its `auto` specs resolved to Vulkan
  from the tool detection; now `auto` resolves to the native backend of the
  vendor the spec's GPUs resolve to, and for legacy or backfilled rows that is
  the agent's legacy vendor (the first detected tool of nvidia, amd, apple).
  On a host with AMD cards and a stray `nvidia-smi` on `PATH` the legacy vendor
  is therefore nvidia: `auto` over legacy rows becomes `cuda`, and explicit
  Vulkan specs are refused as on a mixed host. The operator removes the stray
  tool or picks the AMD cards explicitly;
- a literal `--device VulkanN` in a spec's args (numbered against the unfiltered
  enumeration) must be rewritten to `${VULKAN_DEVICES}`/`${DEVICES}` or to
  `Vulkan0..k-1` in declared order, on every host (§3.3).
Check such hosts' specs before upgrading their agent; the portal's save-time
codes name the same conditions.

**What is verified and what is not.** The measurers, the Vulkan mapping and
`GGML_VK_VISIBLE_DEVICES` (including `1,0` keeping the listed order) were checked
on two single-vendor test VMs, the AMD test VM and the NVIDIA test VM (§5.3). **No
mixed host has been verified yet**: a real CUDA + ROCm + Vulkan run, the Vulkan
enumeration order on such a host and a same-host cluster on real hardware are
outstanding ([§11.1](../11-risks-and-technical-debt.md#111-operational-risks)).

## 4. One router port per AI server

The agent listens on a single HTTP port, reads the `model` field out of each
request body, ensures the matching child process is running, and reverse-proxies
to it. Child model servers bind loopback only and are reachable exclusively
through the router. The one exception is a cluster member's rpc-server (or its
relay), which listens on its configured address
([§3.6](#loopback-only-and-its-exceptions)).

This was chosen so that routing, the TLS proxy and the firewall/mesh surface all
stay unchanged: the gateway sees exactly one `Application` row. The accepted
trade-offs are double forwarding of every request and the agent being a single
point of failure for that server's managed models. The rejected alternative —
one gateway-visible application per model process — would multiply rows, ports
and mesh surface per model.

### 4.1 Control routes

Eight fixed GET-only routes (the eighth, `GET /realtime/{model}`, since 0.20.0, is the one that upgrades), three POST routes and the member routes `POST /rpc/{action}/{specID}` (since 0.18.0, [§3.6](#holds-reservations-and-the-member-routes)) (the `/upstream` passthrough counts
once per allowlisted endpoint: `/props`, since 0.11.0 `/v1/audio/voices` and since 0.13.0
`/v1/models`; the second POST route, `/live/{model}`, since 0.12.0, is the one that streams a
request body rather than controlling anything; the third, `/stop/{model}`, since 0.17.0, drains
one instance); any other method on those paths falls through to model routing.

| Route | Answers | Blocks during a load? |
|---|---|---|
| `GET /health`, `GET /v1/health` | `200 {"status":"ok"}` as soon as the listener is bound, with nothing loaded. Never touches the process manager. | Never |
| `GET /running` | llama-swap's shape, `{"running":[{"model":"<upstream>","state":"ready"}]}` — **only** instances in state `running`, each by its instance address (`m`, `m#1`, …, [§4.8](#48-instance-addresses-and-the-in-place-model-rewrite)), so a spec that never replicates is listed exactly as before. | Never |
| `GET /v1/models` | OpenAI's shape, listing **every** managed spec including cold ones — **once, by its base name**, however many instances it runs (only the instance-0 rows, which every spec has, are listed: an instance is a process of a model, not a model of its own). | Never |
| `GET /upstream/{model}/props` | The allowlisted upstream passthrough (issue #58): `model` is decomposed from the path by prefix/suffix, not segment matching, since an upstream id may itself contain `/`; resolved by the manager's address rule (`ResolveAddress`, [§4.8](#48-instance-addresses-and-the-in-place-model-rewrite)) and then to the running row of the instance it names in `Status()` — a read-only lookup: a managed match that is not currently `running` gets `runtime.model_not_running` (§4.3) rather than starting one, and an instance address whose reading moved between the two owner turns is refused with `409 runtime.instance_no_capacity`. For an instance address the forwarded query's `model=` value becomes the base name (`upstreamChildQuery`). Request headers minus the hop-by-hop set forward verbatim, so the runtime-spec token rides `Authorization`/a custom header exactly as it does for inference; the outbound path is always exactly `/props`, and the response is relayed unmodified. | Never — and never keeps a child alive either: no `inFlight`/`lastUsed` touch. |
| `GET /upstream/{model}/v1/audio/voices` | The second endpoint on the same `/upstream` allowlist (issue #251, the `runtime_voices` feature, `Since: "0.11.0"`): an audio.cpp child's voice listing, with the passthrough's whole shape — `model` decomposed by prefix/suffix, resolved by `ResolveAddress` and that instance's running row in `Status()` (as for `/props`), **never starts a child**, a managed-but-cold match answers `runtime.model_not_running`, headers minus the hop-by-hop set forward verbatim (the spec's token rides as for `/props`), response relayed unmodified. Two differences from `/props`: the outbound path is exactly `/v1/audio/voices`, and the **inbound query string is not forwarded** (audio.cpp ignores `?model=` and lists the voices of the model it has loaded, so the request's model only selects the child). | Never — and never keeps a child alive either: no `inFlight`/`lastUsed` touch. |
| `GET /upstream/{model}/v1/models` | The allowlist's third endpoint (issue #282, the `runtime_model_params` feature, `Since: "0.13.0"`): an audio.cpp child's model listing, with the passthrough's whole shape — `model` decomposed by prefix/suffix, resolved by `ResolveAddress` and that instance's running row in `Status()` (as for `/props`), **never starts a child**, a managed-but-cold match answers `runtime.model_not_running`, headers minus the hop-by-hop set forward verbatim (the spec's token rides as for `/props`), response relayed unmodified. Unlike the voices read it **forwards the inbound query string** (`forwardQuery`), because audio.cpp adds each model's declared request `params` array only when asked with `?include_params=true`; the outbound path is exactly `/v1/models`. **Not** the router's own `GET /v1/models` control route above, which lists the managed specs and answers for the router itself. | Never — and never keeps a child alive either: no `inFlight`/`lastUsed` touch. |
| `POST /ensure/{model}` | Starts the managed child for `model` — for an instance address `m#k`, that instance, created on demand when its spec allows it ([§6.1](#61-one-lifecycle-per-instance)) — and forwards nothing: `200 {"status":"running"}` once it is healthy, or the §4.3 code `EnsureRunning` failed with — `runtime.model_not_managed` (404, also for an empty model), `runtime.admission_blocked` (503), `runtime.start_timeout` (504), `runtime.start_failed` or `runtime.not_permitted` (502), `runtime.instance_no_capacity` / `runtime.instance_demand_unknown` (409) for a burst instance that does not fit into free room or whose demand is not measured yet ([§5.8](#58-instances-of-one-spec-siblings-burst-capacity-and-the-protected-floor)), or `runtime.upstream_gone` (502) for any other failure, such as the manager shutting down. It is the only route that may start a **burst** instance, which is how the gateway's scaler adds capacity. A **cold cluster head** is refused here with `503 runtime.cluster_not_ready` unless the request carries the header `X-OP-Cluster-Start: 1`, which probes the members and starts it (or answers `503 runtime.cluster_member_unreachable`, [§3.6](#the-head-guard)). Bodiless: the gateway sends no body, and any body a caller sends anyway is read and discarded, never forwarded, so the router notices a caller that leaves; one over the 32 MiB body bound gets `413 runtime.request_too_large` before anything starts. `model` is the decoded path after `/ensure/`, so an id containing `/` works ([ADR-046](../09-architecture-decisions.md#adr-046--a-request-scoped-router-ensure-route-start-a-managed-child-without-forwarding-a-request)). | Yes, for the start it asked for, and that is the route: one call that holds until the child is healthy or its start failed, with no heartbeat (§4.4). It counts as a use, like an inference request. |
| `POST /stop/{model}` | Begins a graceful drain of **one** instance — `m` for instance 0, `m#k` for instance k, resolved by `ResolveAddress` ([§4.8](#48-instance-addresses-and-the-in-place-model-rewrite)) — and persists nothing (the `runtime_stop` feature, `Since: "0.17.0"`): `200 {"state":"stopping"}` when the drain began or was already running, `200 {"state":"stopped"}` when the instance has no process (so a repeat is idempotent, and an allowed instance that does not exist is not created), `404 runtime.model_not_managed` for an address that is not managed (also an empty model, or a spec the last push removed), `409 runtime.instance_protected` for an instance inside the protected floor, `409 runtime.instance_not_highest` while a higher instance of the spec has a process (an instance already draining is answered `stopping` regardless), or `502 runtime.upstream_gone` for any other failure (the manager shutting down, the request's context ending). The checks run in that order, so a refusal wins over the idempotent answers: a protected instance is refused even with no process. An instance of a `force_stopped` spec is answered from its process alone (`stopping` while the push's drain runs, `stopped` after), with neither refusal. A stop that is not refused also answers every request queued on the instance at that moment, a starting instance's ensure included: `409 runtime.instance_no_capacity` for a burst instance, `503 runtime.admission_blocked` for instance 0. `?if_evictable=1` makes it the gateway's conditional cluster-head stop: `409 runtime.instance_busy` when the agent's own eviction rule would not evict the head ([§3.6](#the-head-guard)). Bodiless like `/ensure`: any body is read and discarded, one over the 32 MiB bound gets `413 runtime.request_too_large`, and `model` is the decoded path after `/stop/` (the `#` percent-encoded). | Never: it answers as soon as the drain has begun; `Status()` and telemetry report the exit. |
| `POST /rpc/{action}/{specID}` | The RPC cluster member routes (the `rpc_cluster` feature, `Since: "0.18.0"`); `action` is `ensure`, `release`, `stop` or `purge-cache`: start a member and arm a reservation, end it, stop a member, purge its cache. Addressed by **spec id** and never by model, answering `404 runtime.model_not_managed` for anything but an `rpc_server` spec. Answers and codes are in [§3.6](#holds-reservations-and-the-member-routes). | `ensure` for the start it asked for (held until the member is TCP-ready, and until the relay listens for a relay member); the others never. |
| `POST /live/{model}` | Relays a **full-duplex, chunked** request body to the managed child's streaming transcription endpoint (issue #266, the `fullduplex_proxy` feature, `Since: "0.12.0"`, [ADR-072](../09-architecture-decisions.md#adr-072--live-transcription-a-ticket-gated-websocket-carries-the-browsers-pcm-to-the-gateway-which-relays-it-full-duplex-through-a-new-agent-livemodel-route-and-bills-the-input-audio-it-counted-on-a-clean-end-of-input)): starts the child like an inference request (`EnsureServing`, so a burst instance that is not up answers `409 runtime.instance_no_capacity`, §4.8, and the §4.3 codes apply: `runtime.model_not_managed` 404 for an unmanaged or empty model, `runtime.admission_blocked` 503, `runtime.start_timeout` 504, `runtime.start_failed`/`runtime.not_permitted` 502), then streams the inbound body to `{child}/v1/audio/transcriptions/live` and relays the child's SSE back, flushed per write. `model` is the decoded path after `/live/`, so an id containing `/` works and the router **never reads the body to route it**. The child's query is the inbound `sample_rate`/`channels`/`sample_format`/`language` plus `model=<path model>`, which is authoritative (a stray inbound `model=` is overwritten). `502 runtime.upstream_gone` for an unreachable child. No heartbeat and no lazy 200: the child's own status and headers are the response (§4.4). | Yes for the start, then it **holds the child admitted for the whole session** (`release()` runs exactly once, when the relay ends). |
| `GET /realtime/{model}` | The **WebSocket relay** (the `realtime_proxy` feature, `Since: "0.20.0"`, [ADR-104](../09-architecture-decisions.md#adr-104--v1realtime-a-websocket-relayed-through-a-new-agent-realtimemodel-route-that-holds-the-spec-admitted-for-the-session-meters-one-usage-row-and-is-served-only-by-an-agent-that-declared-realtime_proxy), [§4.5](#45-one-protocol-upgrade-the-realtime-websocket--and-what-the-rest-costs)): validates the handshake first (`400 runtime.realtime_upgrade_required`, `403 runtime.realtime_origin_forbidden`), then ensures the spec like an inference request (the §4.3 codes apply), dials the child's `/v1/realtime` with `model` rewritten (`502 runtime.upstream_gone` for a failed dial, before the upgrade), upgrades the client and relays frames both ways with their message type. 4 MiB per message (close code 1009 beyond it), a 15-minute idle limit (1008 `idle_timeout`), close codes mirrored, and 1001 when the router closes, unbinds or rebinds. `model` is the decoded path after `/realtime/`; an `m#k` instance address works. | Yes for the start, then it **holds the child admitted for the whole session** (`release()` runs exactly once, when the session ends). |

**The health endpoints are load-bearing, not a formality.** Reachability means
"the router accepts requests", never "a model is warm". Making the health check
"more honest" by reporting model readiness produces a server that drops out of
routing on its first cold load (§2) and can never come back. Monitoring and UI
must not read a 200 as evidence that any model process exists.

`/running` is kept in llama-swap's shape deliberately, so the gateway's existing
`LoadedModelsFormat: "llama_swap"` detection works unchanged — and it is a
second, independent source of loaded-state truth beside telemetry, not
redundant with it.

**The gateway reads `/running` and `/upstream/{model}/props` itself for a
`server_agent` application**, through the resolvers of
[§3.4](#34-runtime-server-kind-and-per-kind-probe-path-derivation), because
the portal stores the application's own probe fields empty. `GET /running`
answers the speed benchmark's cold check
([§11.9](#119-manual-runs-on-an-images-only-mapping)), the residency check the
Load and the VRAM run share
([§11.6](#116-the-vram-benchmark-load-one-model-alone-and-measure-what-it-costs))
and the model warmer's skip-if-loaded check. `GET /upstream/{model}/props`
answers the context-size read of the speed benchmark and of the standalone
context probe (`startContextProbe`), beside app health's `{model}` pass
([§10](#10-runtime-status-volatile-and-a-full-snapshot-every-time)). That
makes the benchmark a second consumer of
[ADR-037](../09-architecture-decisions.md#adr-037--the-runtime-router-grows-a-get-only-per-model-props-passthrough-the-gateway-probes-through-it-with-the-specs-token)'s
passthrough, on the same terms: it attaches the mapping's own
`routing.SpecUpstreamAuth` credential, and it asks only an agent that
declares `runtime_upstream_props`. Both skip a mapping whose spec type serves
no `/props` (`routing.EffectiveMappingContextProbePath`,
[§3.4](#34-runtime-server-kind-and-per-kind-probe-path-derivation)). None of these reads starts a child or
writes the loaded-model registry: `/running` is a status read, and the router
answers `/upstream/{model}/props` for a cold child with
`runtime.model_not_running` (§4.3).

**`/upstream/{model}/props` is the router's first path-parameter dispatch —
a new contract BESIDE §4.2's byte-for-byte body dispatch, not a change to
it.** A `GET` on the path whose suffix is anything other than an allowlisted
endpoint is refused outright (`runtime.upstream_endpoint_not_allowed`, §4.3): the
allowlist is a fixed table, never a generic reverse proxy. It held exactly one
endpoint, `/props`, until issue #251 added a second, `/v1/audio/voices`, and issue #282 a
third, `/v1/models`; each
table entry carries its own `forwardQuery`, true for `/props` (llama.cpp reads
e.g. `?model=`) and for the models read (audio.cpp reads `?include_params=true`) and false for
the voices read, which is why the three share one
`serveUpstream` handler and one read-only relay (`relayToRunningChild`) and still
differ in the outbound query. A non-`GET` on the same path falls through to the
ordinary model-routed proxy, same as any other method on the other control routes
above (the existing M9 rule) — there is no separate method check inside this
handler.

**The voices route exists because audio.cpp lists voices only for a model it has
loaded, and the child listens on a loopback port the gateway cannot reach**
([ADR-067](../09-architecture-decisions.md#adr-067--a-persistent-per-mapping-cache-first-used-for-tts-voices-fetched-while-the-model-is-loaded-change-detected-and-read-by-a-picker-and-a-fail-open-routing-filter)).
It is the same read-only, never-start read as `/props`: asking for the voices of a
cold child answers `404 runtime.model_not_running`, which the gateway's agent-child
voices pass (`probeAgentVoices`, in app health) treats as **"no voices this tick"** —
it keeps the row already cached and backs off for that mapping — and never as a reason
to boot the child. The pass asks only for a mapping whose model the agent reports
loaded, whose spec is of kind `audio_cpp` and which is a speech model (a clone model
included since [ADR-075](../09-architecture-decisions.md#adr-075--offering-a-configured-voice-clone-speech-model-the-gateway-fetches-a-clone-models-preset-voices-a-non-empty-cached-list-is-the-offer-signal-for-both-portal-pickers-a-fail-closed-and-covers-mixed-names-and-streaming-for-clone-stays-deferred): its configured presets are listed, and one with none
lists nothing; §7 has the flag it is gated on), attaches the mapping's own `routing.SpecUpstreamAuth` credential
as `/props` does, and reaches the route with the endpoint
`<router>/upstream/<model>` to which its lister appends `/v1/audio/voices`. The
response is the child's own `{"voices": [...]}`, relayed unmodified.

**The models route exists because audio.cpp states a model's request parameters only in its
own model listing, and the child listens on a loopback port the gateway cannot reach**
([ADR-074](../09-architecture-decisions.md#adr-074--portal-speech-language-a-per-thread-composer-control-injected-as-a-top-level-language-gated-by-a-cached-include_params-fact-with-a-fail-closed-agent-v1models-passthrough)).
`GET /upstream/{model}/v1/models?include_params=true` is the same read-only, never-start read as
the other two, and what it returns is the child's own listing with each entry's `params` array
(`name`, `type`, `default`, `required`), relayed unmodified. The gateway reads one thing out of
it, the `language` param (whether the model declares it and the default it states), and caches
it as the `speech_language` fact. The agent's own collector, telemetry sample and ingest are
**unchanged**: the agent already reads `/v1/models` for the capability verdicts and reports
those yes/no verdicts by telemetry, but a default language is a string and the verdict wire is
yes/no by design, so the agent only gained a route and the gateway pulls the fact itself. The
gateway side is folded into the voices pass (`probeAgentVoices`): the same eligible set (a
running audio.cpp child whose stored verdicts make it a speech model, observed loaded), the
mapping's own `routing.SpecUpstreamAuth` credential, and a back-off of its own
(`speechParamsBackoff`) when the pull fails: a child the router finds cold (`404
runtime.model_not_running`) keeps the last row on file, is not asked again every tick and is
never started. §7 has the flag it is gated on, checked **separately** from `runtime_voices`.

**`POST /ensure/{model}` is the one control route that starts a child**, and it
starts it without forwarding a request
([ADR-046](../09-architecture-decisions.md#adr-046--a-request-scoped-router-ensure-route-start-a-managed-child-without-forwarding-a-request)).
The gateway sends it for the Load and the VRAM probe of an images-only mapping
([§11.9](#119-manual-runs-on-an-images-only-mapping)),
whose child has no chat endpoint to load it through. The handler calls
`EnsureRunning` on the request's context. On success it calls
`release()` at once and then, only if the client is still connected, refreshes
the write deadline and writes the 200, so `release()` runs exactly once on this
path as on every other (§4.4). The agent waits up to the spec's
`startup_timeout_seconds`, plus `admission_wait_timeout_seconds` when that is
above 0; at 0 the wait lasts until the client disconnects, so the gateway's
deadline is the bound. A caller that disconnects while still queued drops its
place, and nothing starts: the handler reads any body to its end first and
discards it, because only then does net/http watch the connection for the
caller leaving. A start already under way still comes up, with
`lastUsed` set and nothing in flight, so the idle policy then applies as after
any inference request. The gateway's call has no body on purpose: an agent that
predates the route hands the request to model routing, which answers 404
`runtime.model_not_managed` for a body that names no model before it calls
`EnsureRunning` (§4.2), so the route starts nothing there. The gateway sends it
only to an agent that declares `runtime_ensure` (§7).

**`POST /stop/{model}` is the operator's transient stop of one instance**, the
agent half of the portal's live-status Stop action
([§11.11](#1111-instances-in-the-portal-and-the-effective-idle-timeout)). The
handler calls `Manager.Stop`, an owner command that resolves the address and
decides its answer in one owner turn, so no start or exit slips in between the
checks and the drain. The drain is the one every other stop uses (`beginDrain`:
an idle unload, an eviction, a push), so in-flight requests finish within the
drain grace before the process is signalled, and what follows is the ordinary
exit ([§6.1](#61-one-lifecycle-per-instance)). **Nothing is persisted** — no
admin state, no pin, nothing in the runtime-config document — so demand may
start the instance again: a request that queues on instance 0 while it drains
starts it when it exits, and so does a later request for instance 0 or a later
ensure for any instance, exactly as after an idle unload (a plain request never
starts a burst instance, §4.8). The persistent way to keep a spec down stays the
pushed `force_stopped`. **What was already queued when the stop arrived is
answered by the stop**, not left to wait: the ensure a starting instance is
loading for (the portal's Play, the gateway's scaler), or a request waiting out
a crash-loop backoff or an admission. Left queued, such a request would want the
instance up again the moment its process exits, so a stop of a starting
instance would end in a second model load and a running instance. A burst
instance's requests get `409 runtime.instance_no_capacity`, the code the gateway
already re-places a plain request on and a manual start reports; instance 0's
get `503 runtime.admission_blocked`, which the gateway does not resend. A burst
instance queues nothing while it drains (§4.8), so a stopped one is always
retired. Two
refusals keep the stop from fighting the agent's own rules: an instance inside
the protected floor (`ProtectedCount`, [§5.8](#58-instances-of-one-spec-siblings-burst-capacity-and-the-protected-floor))
is refused, process or not, because the agent wants it up with no request and
would start it again at once; and an instance is refused while a higher sibling
still has a process (starting, running or draining), because the highest index
leaves first, as in the idle unload. The route is a separate, optional part of
the router's view of the manager (`stopPort`), so a manager without it answers
`404 runtime.model_not_managed`. The gateway's call has no body, so an agent
that predates the route hands it to model routing, which answers 404
`runtime.model_not_managed` for a body that names no model and stops nothing
(§4.2); the gateway sends it only to an agent that declares `runtime_stop` (§7).

**`POST /live/{model}` is the one route that streams its request body, and it is routed
on the path precisely so it never has to buffer it**
([ADR-072](../09-architecture-decisions.md#adr-072--live-transcription-a-ticket-gated-websocket-carries-the-browsers-pcm-to-the-gateway-which-relays-it-full-duplex-through-a-new-agent-livemodel-route-and-bills-the-input-audio-it-counted-on-a-clean-end-of-input), issue #266). Model routing (§4.2) buffers the body because it must read `model`
and `stream` out of it before it knows where to send the request; a live transcription's body is an
audio upload that never ends until the user stops speaking, so buffering it would defeat the feature. The
route is modelled on `/ensure/{model}`: the model comes from the decoded path, `EnsureServing` (since 0.16.0; `EnsureRunning` before, the same for every instance but a burst one, §4.8) admits
and, if needed, cold-starts the child, and what follows differs in three ways. The handler **defers
`release()`** after a successful admission, because the admission must be held for the whole relay
(`/ensure` forwards nothing and releases at once). It calls
`http.NewResponseController(w).EnableFullDuplex()` so the server may write the response while it is
still reading the request body on the one HTTP/1.1 connection (an error from it is tolerated: a writer
that cannot do it is no worse off than before). That call is the handler's **first statement**, ahead of
the model guard and the admission, and the order matters: on a connection that is not full-duplex,
net/http drains up to about 256 KiB of the unread request body before it writes **any** response, a
refusal included, so a refusal written while full duplex was still off would reach a client only after it
had streamed seconds of audio into the void. With the call first, a `404 runtime.model_not_managed`, a
`503`, `504` or `502` start refusal and a non-2xx from the child all reach the client promptly. And it hands the inbound `r.Body` itself to the child
request with **no declared length**, so the transport sends it chunked in a background goroutine and
returns the response as soon as the child's headers arrive; the inbound `Accept-Encoding` is stripped as on
every proxy path, so the relayed SSE is the decoded body. The existing buffering `serveProxy` is
unchanged; `/live` is the new, non-buffering path beside it. No protocol upgrade is involved on this route (§4.5): the
browser's WebSocket ends at the gateway (whose handler loops it back to the gateway's own bearer endpoint, [ADR-073](../09-architecture-decisions.md#adr-073--portal-live-transcription-loops-back-through-the-public-v1audiotranscriptionslive-one-canonical-relay-that-resolves-admits-guards-and-bills-once)),
and this leg, from that endpoint to the router, is a plain chunked POST.

Which hop `EnableFullDuplex` governs is the load-bearing question, and §4.7 has the answer: in
production the agent's TLS proxy serves this router **in-process** with the same `(w, r)`, so the router's
own call enables full duplex on the real gateway-facing connection, and the dialed fallback enables it per
request too, so **both ways in are full-duplex**. The gateway sends the route only to an
agent that declared `fullduplex_proxy` (§7). An older router has no such route and answers `/live/...`
with the same `404 runtime.model_not_managed` it gives an unmanaged model (the body names no model), which
no later signal can tell from a genuine unknown, so the flag is the only evidence there is.

### 4.2 Model routing

Every other request is routed on a `model` field in a JSON request body — or,
from 0.9.0, in the `model` **part** of a `multipart/form-data` body (the bullet
on the multipart branch below).

- **Request bodies are buffered** (bounded at 32 MiB; over that is
  `413 runtime.request_too_large`) because the router must read `model` and
  `stream` before it knows where to send the request. The one exception is
  `POST /live/{model}` (§4.1), which is routed on the path and streams its body.
  **Responses are never
  buffered** — `httputil.ReverseProxy` with `FlushInterval: -1` on the plain
  path, a hand-rolled splice loop flushing after every write on the streaming
  path.
- The `model` value resolves against the mapping's **`app_model_name`** — or names
  one instance of it, `m#k` ([§4.8](#48-instance-addresses-and-the-in-place-model-rewrite)) — because
  that is what the gateway actually sends upstream (`resolver.go` sets
  `ProviderModel = mapping.AppModelName`) — not the portal-facing gateway model
  name. Matching the wrong one of the two produces a 404 for every request.
- Two specs claiming the same `upstream_model` are logged at Warn naming both
  spec ids when the index is rebuilt. Which one wins is not a contract.
- A request with **no body, a non-JSON body, or a body naming no managed
  model** gets `404 runtime.model_not_managed`, before anything is started. See
  §4.5 for what that means for websocket-serving model servers, and §4.1 for why
  it makes `POST /ensure/{model}` harmless on an agent that predates the route.
- **A `multipart/form-data` body is routed on its `model` part, and always takes
  the plain proxy** (agent 0.9.0, feature `multipart_proxy`, §7). It exists for
  the gateway's image **edit** (`POST /v1/images/edits`, [API Compatibility &
  Inference §3.5](compatibility-and-inference.md#35-openai-images-edits)), whose
  body is a multipart form rather than one JSON value, and it serves the audio
  **transcription** (`POST /v1/audio/transcriptions`, [§3.7](compatibility-and-inference.md#37-openai-audio-transcriptions))
  without any change: the router reads the model from the form and never looks at the
  path, and a transcription's response is a plain JSON document it relays untouched
  (the gateway, not the router, buffers it to read the billable duration). A multipart `Content-Type`
  commits the request to this branch: a JSON body under it is **not** read as JSON,
  and a type that does not parse at all takes the JSON default as before. The
  router has already buffered the body (32 MiB, above), and it finds the model
  with the **same** `mime/multipart.Reader` the gateway's own form parser uses and
  the same notion of a model part (`FormName() == "model"` — a part whose
  disposition is `attachment`, or `model`-shaped text in a preamble, an epilogue or
  another part's body, is not the model): a hand-rolled text scan would let the
  two sides disagree about *which* model, and the disagreement would be an
  allowlist bypass. It mirrors the gateway's other rules on that part so there is
  one answer to "which model": it walks the **whole** body, refuses a second
  `model` part, a model over 1 MiB and a part it cannot read, and does not trim the
  value (the gateway compares and rewrites the untrimmed one). It **never** takes
  the stream proxy — a multipart request has no `stream` notion and the field is
  never read — so the child's response keeps its own `Content-Type` and no SSE
  headers. The relay hands the child the client's bytes and `Content-Type`
  (boundary included) untouched. A missing, empty or malformed `model`, a missing
  or invalid boundary, and a JSON body under a multipart type all answer the same
  `404 runtime.model_not_managed` before anything is started. It is deliberately
  **not a whole-body validator**: it agrees with the gateway on the model for every
  body the gateway accepts, and does not re-validate parts it does not read (the
  gateway, which reads the prompt and image, has already refused a truncated one).
  The `model` value is the mapping's **`app_model_name`**, like the JSON path's —
  the gateway rewrites the form's `model` field to it before relaying, §7.
- **The router is a catch-all: it forwards `/v1/responses` and `/v1/messages`
  exactly like any other path**, routing purely on the body's top-level
  `model` field — it has no notion of Codex or Claude Code, and no notion of
  the endpoint-mode feature ([Compatibility & Inference
  §6](compatibility-and-inference.md#6-endpoint-modes-and-native-passthrough)).
  The gateway decides *disabled* / *translate* / *passthrough* entirely on its
  own side, before ever dispatching to this router — see §7.1 for why that
  keeps this feature out of the agent wire protocol altogether.

### 4.3 Stable error codes

One mapping produces both HTTP statuses and in-stream SSE error frames. The
envelope is the gateway's own `{"error":{"code","message"}}` shape, reproduced by
the agent, which imports nothing from the gateway — the same mirroring `ws.go`
already does. There is deliberately no `request_id`: the agent has no
request-id concept.

| Code | Status | Meaning |
|---|---|---|
| `runtime.model_not_managed` | 404 | No active launch spec for this model — including an instance address `m#k` its spec does not allow (not replicable, k at or above `max_instances`, k above 63, §4.8). |
| `runtime.model_not_running` | 404 | Managed but not currently running — `/upstream/{model}/props`, `/upstream/{model}/v1/audio/voices` and `/upstream/{model}/v1/models` (§4.1) never start a child, so a cold match gets this instead of a boot. For the voices and the models read it is the gateway's "no voices (or no language fact) this tick", not an error to act on. |
| `runtime.start_failed` | 502 | The process exited or never became healthy. |
| `runtime.start_timeout` | 504 | `startup_timeout_seconds` elapsed — kept distinct from `start_failed` because it is a different diagnosis. |
| `runtime.admission_blocked` | 503 | No slot freed within the wait window — or a request that was queued on instance 0 when `POST /stop/{model}` stopped it (§4.1). |
| `runtime.not_permitted` | 502 | Agent-local policy refused the binary, the directory or a placeholder — a configuration error, explicitly **not** transient. |
| `runtime.request_too_large` | 413 | Body over the router's limit. |
| `runtime.instance_no_capacity` | 409 | A **burst** instance (§5.8) that cannot run here right now: an ensure of one that does not fit into free room (nothing is evicted for it, nothing queues) or that is draining, a plain request naming one that is neither running nor starting (§4.8: only an ensure starts burst capacity), a request whose instance address moved while it was admitted, or a request that was queued on a burst instance when `POST /stop/{model}` stopped it (§4.1). Not an error to act on: the gateway re-selects or tries another host. |
| `runtime.instance_demand_unknown` | 409 | An ensure of a burst instance whose demand is still unknown — no declared estimate and no sibling measured since it became ready (§5.8). Normally resolves within seconds of the first instance being ready; the gateway's scaler waits 5 s before asking that host again. |
| `runtime.instance_protected` | 409 | `POST /stop/{model}` named an instance inside its spec's protected floor (`min_instances` of a replicable spec, or the one instance a pinned or `force_running` spec keeps, §5.8). The agent would start it again at once; the way out is the spec's own settings (clear the override, lower `min_instances`, unpin), not a stop. |
| `runtime.instance_not_highest` | 409 | `POST /stop/{model}` named an instance while a sibling with a higher index still has a process. The highest index leaves first (§6.1); stop that one first. |
| `runtime.cluster_not_ready` | 503 | A request, or an `/ensure` without `X-OP-Cluster-Start: 1`, found a cold cluster head (§3.6). Only the gateway's cluster start brings a head up; it forms the cluster and retries. |
| `runtime.cluster_member_unreachable` | 503 | The cluster start's pre-exec probe could not connect to a member endpoint within the head's startup timeout, so nothing was started (§3.6). Also the `last_error.code` of a head that printed `Failed to connect`. |
| `runtime.cluster_member_in_use` | 409 | `POST /rpc/stop/{specID}` or `/rpc/purge-cache/{specID}` named a member a head holds or has reserved; `?force=1` stops it anyway (§3.6). |
| `runtime.instance_busy` | 409 | `POST /stop/{model}?if_evictable=1` named a head the agent's eviction rule would not evict (pinned or `force_running`, starting, in flight, inside the eviction grace), or reached a router without that check (§3.6). |
| `runtime.cache_purge_failed` | 500 | The member's cache directory could not be removed (§3.6). |
| `runtime.bad_request` | 400 | `reserve_seconds` of `POST /rpc/ensure` is not an integer from 0 to 86400. |
| `runtime.upstream_endpoint_not_allowed` | 404 | `/upstream/{model}/…` requested a suffix other than `/props`, `/v1/audio/voices` or `/v1/models` — the passthrough allowlist (§4.1) is exactly those three endpoints. A router from 0.7.0 on that predates 0.13.0 answers this for `/v1/models` (and one that predates 0.11.0 for `/v1/audio/voices`). |
| `runtime.upstream_gone` | 502 | The child died during the request — **and the fallthrough** for a raw connection failure, a non-2xx the router could not forward, or the manager-closed sentinel. |

Five further codes never appear as an HTTP answer. They travel on
`last_error.code` in telemetry ([§10](#10-runtime-status-volatile-and-a-full-snapshot-every-time)),
because the ensure that hits a failed cluster process answers the ordinary
`runtime.not_permitted` or `runtime.start_failed`:
`runtime.device_backend_mismatch`, `runtime.rpc_device_count_mismatch`,
`runtime.rpc_unsupported_build`, `runtime.cluster_version_mismatch` (all terminal,
[§3.6](#exit-classification-and-sticky-verdicts)) and `runtime.bind_mismatch` (not
terminal, §3.6). Three more ride `last_error.code` of a `not_permitted` start the
per-spec device plan refused ([§3.3](#33-set_visible_devices-turning-the-gpu-list-into-an-enforcement),
[§3.10](#310-mixed-vendor-gpu-hosts)): `runtime.gpu_vendor_backend_mismatch` (the
`device_backend` cannot drive one of the spec's GPUs), `runtime.vulkan_mapping_unavailable`
(a Vulkan spec or member on a host with NVIDIA and AMD GPUs whose cards have no
known Vulkan ordinal) and `runtime.vulkan_visible_devices_required` (a Vulkan spec,
or a Vulkan device token, on such a host without the injected
`GGML_VK_VISIBLE_DEVICES`).

Collapsing or renaming any of these destroys the distinction between a
misconfiguration, a slow load and a crash. The fallthrough to
`runtime.upstream_gone` is the part a reader cannot infer from the enumerated
list.

### 4.4 Streaming: heartbeats and the lazy 200

For a `"stream": true` request the router emits `: keepalive` SSE comment lines
at the heartbeat interval (10 s) during any silent window, then splices the
child's stream through verbatim. Heartbeats span **three** phases on one
continuous ticker — admission and cold start, the upstream round trip, and the
wait for the child's first body byte (time-to-first-token for an already-warm
child) — and stop for good the instant real bytes flow. Covering only the
admission phase leaves a warm-but-slow model looking dead to the client.

`POST /ensure/{model}` (§4.1) gets no heartbeat at all. It is not a stream, and
a heartbeat would commit a 200 before the outcome is known, which is the one
thing its caller reads. It is one silent call instead. That is safe as long as
no hop between the gateway and the router arms an idle or read timer shorter
than the wait, and none of the bundled hops does: not the gateway's transport,
not the agent's TLS proxy, not the router's own server. The non-streaming proxy
path holds a cold start the same way. A proxy an operator adds in between cuts
either call when its timeout is shorter
([Risks §11.1](../11-risks-and-technical-debt.md#111-operational-risks)).

`POST /live/{model}` (§4.1) is not heartbeated either, for a different reason: it
is a pure splice of the child's own SSE, the child's status and headers are the
response, and the cold start it holds happens **before** the first response byte
exactly as for `/ensure`, so a live session is subject to the same rule that no hop
in front of the agent may arm a shorter idle timer than the load takes.

`Accept-Encoding` is stripped from the outbound request so the transport can
negotiate and transparently decompress; forwarding it would splice gzip bytes
out under SSE headers.

**The 200 plus SSE headers are committed lazily and idempotently** — on the
first heartbeat tick or the first real byte, whichever comes first — never at
the top of the handler. An earlier implementation committed eagerly, which
buried every fast pre-forward failure inside a `data:` frame discoverable only
by an SSE-aware client; `runtime.model_not_managed`, the single most common
misconfiguration this router emits, became invisible to ordinary clients. Under
lazy commit a streaming request naming an unmanaged model gets a real 404 with
`Content-Type: application/json`.

The accepted trade-off is therefore **scoped, not blanket**:

- **Before commit:** a failure is a genuine HTTP status via the same code
  mapping the non-streaming path uses. A **non-2xx from an already-admitted
  child** is forwarded verbatim — its status, its headers minus hop-by-hop, its
  body, flushed per write — because a 400 for context length or a 422 for a bad
  tool schema is the model server's own legitimate answer, not a router failure.
- **After commit:** a later failure can only be a terminal SSE frame
  `data: {"error":{"code":…,"message":…}}` carrying the same stable code — the
  shape the gateway's own translate path already uses for mid-stream failures.
  What is genuinely lost is the child's real response headers. On the
  gateway's native passthrough an Anthropic Messages or Responses client cannot
  read that frame, so the gateway translates it into the client flavor's own
  error event (`event: error`, and for Responses also `response.failed`) and
  records the request as failed under the agent's code ([API Compatibility &
  Inference §7.3](compatibility-and-inference.md#73-an-agents-in-stream-failure-on-the-native-passthrough)).

Four properties of the proxy paths are each one edit from a leaked request slot
or a pinned model process:

1. **The wait for the admission outcome must never be abandoned on the caller's
   context cancellation.** Admission can succeed in the very instant the
   caller's context fires; abandoning the wait drops the `release()` for a spec
   that did start, leaving it permanently un-evictable and never
   idle-unloadable. Only the *post*-admission waits may abandon, because by then
   the release is deferred and the child's body can simply be closed.
2. **The router must close the child's response body itself** the moment it
   observes its own inbound context is done — in both the first-byte wait and
   the splice. Cancelling the downstream request does **not** promptly unblock an
   in-flight `Read` on the child's body, because that hop's `RoundTrip` has
   already returned; verified empirically in the two-hop
   client → router → child topology.
3. **`release()` is called exactly once on every path** — success, client
   disconnect mid-stream, upstream non-2xx, upstream crash. The manager's own
   release closure carries a `sync.Once` that silently absorbs a caller-side
   double release, so the property can only be checked from outside the manager.
   A client disconnect during the splice is reported as no error at all; there
   is nobody left to report to.
4. **A write deadline (30 s) is refreshed before every write to the downstream
   client** on both paths — the lazy commit, each heartbeat, every spliced
   chunk, the verbatim non-2xx forward, and the plain path via a wrapper around
   the response writer. Without it a stalled downstream reader pins the copy
   goroutine and its `release()` indefinitely. The tests prove the wiring, not
   that a genuinely stalled TCP peer is freed end to end.

### 4.5 One protocol upgrade, the realtime WebSocket — and what the rest costs

**The router proxies exactly one protocol upgrade, `GET /realtime/{model}`
(below). Every other route still refuses one, and two independent mechanisms
keep it that way.** Both must stay; each looks redundant beside the other. The
realtime route is not an exception to either: it never runs through a
`deadlineWriter` and never through `httputil.ReverseProxy`, it hands
`coder/websocket` the server's own writer and carries its own bounds.

- `deadlineWriter.Hijack` returns `http.ErrNotSupported`. This is *required*
  because `deadlineWriter` declares `Unwrap() http.ResponseWriter` (so
  `http.NewResponseController` can reach the real writer for
  `SetWriteDeadline`), and `http.ResponseController` walks the `Unwrap` chain for
  **every** optional method — `Hijack` included — so `httputil.ReverseProxy`
  would reach it that way for a 101 response. A successful hijack blocks on the
  raw connection with no write deadline (the wrapper is out of the picture), no
  request-context cancellation, and no rescue from `Server.Close` (hijacked
  connections are untracked), so the deferred `release()` never runs and **that
  spec becomes permanently un-evictable, holding its VRAM for the agent's
  lifetime**.
- `servePlainProxy` deletes `Connection` and `Upgrade` from the outbound
  request. This is *not* hop-by-hop hygiene — `ReverseProxy` strips hop-by-hop
  headers and then deliberately re-adds those two for an upgrade-shaped request.
  Its contribution is that the router never *offers* a switch it cannot honour,
  so a compliant child is never invited to switch and then abandoned.

Relatedly, `io.ReaderFrom` is deliberately **not** forwarded by
`deadlineWriter`: promoting `ReadFrom` would let `io.Copy` bypass `Write` and
with it the per-write deadline refresh that is the wrapper's whole purpose. Note
the asymmetry — for `io.ReaderFrom`, not declaring the method suffices; for
`http.Hijacker` it does not, because `Unwrap` promotes it.

**`GET /realtime/{model}` (the `realtime_proxy` feature, `Since: "0.20.0"`,
[ADR-104](../09-architecture-decisions.md#adr-104--v1realtime-a-websocket-relayed-through-a-new-agent-realtimemodel-route-that-holds-the-spec-admitted-for-the-session-meters-one-usage-row-and-is-served-only-by-an-agent-that-declared-realtime_proxy)).** A WebSocket relay to a managed
child's `/v1/realtime` (sglang-omni started with `--enable-realtime`). The gateway's
`/v1/realtime` is its only client. The rules:

- **The handshake is validated before anything is admitted:** HTTP/1.1 or later with
  `Connection: upgrade` and `Upgrade: websocket`, `Sec-WebSocket-Version` 13, exactly
  one `Sec-WebSocket-Key` that decodes to 16 bytes, and an `Origin` that is absent or
  equal to `Host`. A malformed handshake is `400 runtime.realtime_upgrade_required`, a
  foreign `Origin` is `403 runtime.realtime_origin_forbidden`. The gateway sends no
  `Origin`, so the check stops a browser page from reaching an agent router directly.
- **The model is in the path**, as for `/live`, and `m#k` instance addresses work the
  same way (§4.8): the route ensures the spec like an inference request
  (`EnsureServing`, so the §4.3 codes apply) and **holds it admitted for the whole
  session**; `release()` runs exactly once, when the session ends.
- **The child is dialed at `ws://…/v1/realtime`** with `model` rewritten to the child's
  own model name (the inbound query is carried, its `model` replaced). A failed dial is
  `502 runtime.upstream_gone` **before** the client's upgrade, so a refusal is still a
  plain HTTP answer.
- **Frames are relayed both ways and keep their message type.** One message is bounded
  at **4 MiB**: a larger one ends the session with close code 1009 on both sides, and
  nothing larger is buffered. A session with no message in either direction for **15
  minutes** ends with 1008 and the reason `idle_timeout` (pings do not count); the
  child normally times a silent session out first, and the bound exists so a peer gone
  without a FIN cannot hold the admission for good.
- **Close codes and reasons are mirrored.** When the first thing the router sees is a
  failed write, it waits up to 1 s for the other end's own read, so the code the closer
  really sent wins over a synthesized one. A close with no status (1005) is relayed as
  an empty close frame.
- **The router's own end of a session is 1001.** `router.Close`, an unbind and a rebind
  to another port (which retires the old router) close every open session with 1001,
  waiting at most 2 s for the close handshakes, after `routerMu` is released and before
  the manager closes. A hijacked connection is invisible to `http.Server.Close`, which
  is why the router tracks its sessions itself. A router that is closing answers a new
  handshake `502 runtime.upstream_gone`.
- **The `deadlineWriter.Hijack` ban stays in force for every other route**, and so does
  the `Connection`/`Upgrade` strip of `servePlainProxy`.

**The operator-visible consequence for every other server stays: a WebSocket-first
model server is not served through a `server_agent` application, except for
`/v1/realtime` as above.** A WebSocket handshake to any other path is a bodiless
GET, so it is rejected at the front door with `404 runtime.model_not_managed` —
the HTTP/JSON endpoints of such a server work, its socket endpoints do not
(text-generation-webui's and koboldcpp's streaming sockets are the concrete
cases). This is a design boundary, not a missing feature: a generic upgrade would
need what the realtime route builds for itself — an in-flight model for long-lived
connections, an idle-based bound on the raw connection and a drain that closes
hijacked connections — for every route, and it is not a re-added `Hijack`. Recorded
in §13, which also lists the realtime route's residuals.

One residual risk is accepted rather than fixed: **a child that answers `101`
unsolicited leaks its raw connection.** Verified against the Go 1.26.5 source,
*every* early return in `httputil.ReverseProxy`'s `handleUpgradeResponse` —
invalid protocol, the upgrade-token mismatch, a non-writable body, an
`ErrNotSupported` hijack — returns before `defer res.Body.Close()` is installed.
The header strip only changes which branch the 101 leaves through. The trade is
deliberate: a leaked TCP connection to a local child, instead of a permanently
pinned `release()` and an un-evictable spec.

### 4.6 The bind host is operator-controlled

**The router authenticates nothing.** The gateway supplies the router's *port*
(`router_listen`, derived from the `server_agent` application's `Port`); the bind
host never comes from the gateway. Resolution order:

1. the explicit `runtime_router_bind` / `OP_AGENT_RUNTIME_ROUTER_BIND` setting;
2. else the agent's mesh identity derived from the installed leaf certificate in
   `cert_dir` (the same derivation `internal/proxy` uses for the TLS proxy,
   exported so the runtime package need not import the proxy or config packages);
3. else **all interfaces**, logged at Warn naming the setting that would
   restrict it.

The derivation in step 2 tests one thing only: whether `cert_dir` holds a
loadable leaf certificate with a usable SAN. `DeriveBindHost` takes the
directory as its single argument and **never consults `cert_mode`** — so a
`cert_dir` left populated after the mode was switched back to `"off"` still
derives an address, which is worth knowing when the router turns out to be
bound somewhere narrower than expected. The portal's generated agent config
ships `cert_mode: "off"` with an **empty `cert_dir`**, and that empty directory
— not the mode — is why **the shipped default always falls through to all
interfaces.** Deriving a mesh address is the unusual case, not the default. An
operator who does not want an unauthenticated inference port on every interface
must set the value explicitly (the mesh IP, or `127.0.0.1`).

**The resolution runs once, at process start.** `main.go` resolves the bind host
before the runtime driver is built (`runtimeBindHost := cfg.RuntimeRouterBindHost`,
falling back to `proxy.DeriveBindHost(cfg.CertDir)`) and the driver stores the
result, so an agent that boots before its first leaf is installed binds all
interfaces until it is restarted, however many certificates arrive afterwards, and
a renewed certificate with a different SAN does not move the router. The every-sync
`StartRouter` described below re-binds `d.bindHost` — the value stored at
construction — so it retries a failed *bind*, it never re-derives the *host*.

Binding all interfaces is also the only way "router behind the agent's own proxy
listener, loopback only" is expressible as *unavailable*: that deployment needs
the explicit setting.

The router listener is (re)started on **every** feature-active sync, ahead of
the applied short-circuit, not only when the config changed. `StartRouter` is
idempotent in the desired state, so this costs nothing — and it is the only
thing that ever retries a bind that failed once, for example a port still held
by a previous process at boot. Symmetrically, after `Close` a late in-flight
sync must not resurrect the listener.

### 4.7 The router has two ways in, and only one of them is a socket

Under `cert_mode=proxy` the mesh listener above is *not* how the gateway
reaches this router. The gateway publishes the agent's TLS-proxy route for the
`server_agent` application with a hard-wired `http://127.0.0.1:<app.Port>`
upstream, while §4.6's derivation binds the router on the agent's **mesh
identity** instead — so the dial had nothing to reach and every proxied
request was a `502`. The agent-side fix keeps the proxy terminating TLS exactly
as before and hands the request to the router's `http.Handler` **in process**
whenever the route's upstream is a loopback target on the router's currently
published port. See
[`certificates-tls.md` §6](certificates-tls.md#6-the-agent-side-tls-terminating-reverse-proxy-cert_modeproxy)
for the proxy half and the predicate that guards it.

Two properties of the publish site (`runtime.Driver.publishLocalRouter`,
`local_router.go`) are load-bearing:

- **One router instance serves both paths.** One `http.Transport`, one
  connection pool to the managed children. Two instances would silently split
  keep-alives and double the pool.
- **The publish happens *before* `net.Listen`**, and a failed bind does not
  retract it. This is a deliberate departure from "the router is up exactly
  when its listener is up": the socket is one of two ways in, and the other
  does not need it, so a mesh bind that fails still leaves the proxied path
  serving. Consequently the clear lives in `Close` (and in `StartRouter(0)`,
  which means *no `server_agent` application*), **not** in `stopRouterLocked`
  — `StartRouter` calls that on every 60 s retry, where clearing would blink
  the in-process path off once a minute for as long as a bind kept failing.
  A retry also **reuses** the already-published handler rather than building a
  fresh router, so the connection pool survives it.

The port and the handler live in **one** reference swapped atomically, so a
reader can never observe a fresh port beside a stale handler. `StartRouter(0)`
clears it, which is what lets a disabled runtime fall back cleanly to the
dialled upstream's pre-existing semantics.

Note the consequence for `runtime_router_bind`: after this change a loopback
override is no longer needed to make the *proxied* path work, and it is no
longer free — it confines the router to loopback, so an application routed as
plain `http` to that same port becomes unreachable from the gateway. The agent
says so at Warn on startup when it sees that combination.

**Both ways in are full-duplex.** `POST /live/{model}` (§4.1) needs full duplex enabled on the
connection its response writer belongs to, and a writer belongs to exactly one connection, so each door a
request can come through has to enable it on its own connection
([ADR-072](../09-architecture-decisions.md#adr-072--live-transcription-a-ticket-gated-websocket-carries-the-browsers-pcm-to-the-gateway-which-relays-it-full-duplex-through-a-new-agent-livemodel-route-and-bills-the-input-audio-it-counted-on-a-clean-end-of-input)). On the **in-process** path the router is handed the TLS proxy's own `(w, r)`
(`localFirst`, `local_upstream.go`), so the router's call (the first statement of `serveLive`) enables
full duplex on the real gateway-facing connection; that is the production path. The **dialed**
`httputil.ReverseProxy` (`newReverseProxy`, `FlushInterval: -1`) is the fallback used while the router's
port is unresolvable (just after an agent or router restart, on the roughly 60 s runtime cadence). It is
returned as a handler that calls `EnableFullDuplex` **per request** before it delegates to the proxy, so
that hop is full-duplex as well, and the router behind it enables it again on its own connection. The wrap
is not optional: without it net/http drains up to about 256 KiB of the inbound body before the
`ReverseProxy` writes a response, and on the dialed `/live` path those bytes would be consumed by the server
loop and **never forwarded to the child** while the session still completed normally, so the gateway would
bill audio the child never transcribed
([ADR-041](../09-architecture-decisions.md#adr-041--a-billable-measure-is-a-unit-quantity-pair-never-a-scalar)). The call is harmless for the buffered routes, whose handlers have read the whole
body and have nothing left to drain.

Both ways in are **proved, not assumed**, by an interleave test each: the delta of the first audio chunk must
reach the client **before** it writes the second chunk, and a relay that buffers or drains the body
deadlocks and fails the bounded timeouts. `TestLiveFullDuplexInterleavesThroughProxyAndRouter` wires a real
proxy `Manager` with `SetLocalUpstream` to the router exactly as `main.go` does (the in-process path), and
`TestManagerDialledPathInterleavesFullDuplex` runs a real proxy `Manager` with no local upstream, forced to
dial. A refusal is covered too: `TestRouterLiveRefusalDoesNotDrainStreamedBody` asserts that a `404` is
flushed after the server has read about one header-sized buffer, not 256 KiB, of an endless streamed body.

### 4.8 Instance addresses and the in-place model rewrite

A spec that opts in (`replicable`, agent 0.16.0, the `runtime_instances` feature,
§7) may run **several processes of itself**, each one an *instance* with its own
port, its own admission identity, its own lifecycle and its own measurements
([ADR-090](../09-architecture-decisions.md#adr-090--model-instances-are-gateway-named-addresses-m-for-instance-0-mk-for-instance-k-and-the-agent-rewrites-the-child-model-in-place)).
A spec that does not opt in has exactly one, instance 0, and everything below
collapses to the behaviour of the sections above. Three names exist for one
instance, and they are deliberately different:

| Name | Form | Where it is used |
|---|---|---|
| **Instance address** | `m` for k = 0, `m#k` for k ≥ 1 (m is the spec's `upstream_model`) | The model name the gateway sends upstream, the `/ensure`, `/live` and `/upstream` path model, `/running`, `loaded_models` and the status row's `model`. Instance 0's address is byte-for-byte the name every spec has always had. |
| **Agent instance key** | `S` for k = 0, `S#k` for k ≥ 1 (S is the spec id) | The manager's state map, the admission identity (`RunningProc.SpecID`), `${CONFIG_DIR}` and the config-file directory. |
| **Gateway instance key** | `<mapping_id>#<k>` for **every** k, 0 included | Gateway-side per-instance slots (the in-flight count the capacity filter compares with `instance_parallelism`, the live slot). The routing `RouteID` stays the mapping id, so usage, metrics and scoring keep keying by mapping. |

`k` is a plain decimal from 1 to 63 — no sign, no leading zero, nothing else
(`ParseInstanceAddress`, `MaxInstanceIndex = 63` in
`server-agent/internal/runtime/instance.go`, mirrored as
`routing.MaxInstanceIndex` because the agent module imports nothing from the
gateway), so a spec has at most 64 instances. `InstanceAddress`,
`InstanceKey`, `InstanceBase`, `ProtectedCount`, `InstanceAllowed` and
`IsBurst` are pure functions in that file, shared by the router, the manager and
their tests.

**One resolution rule, in one place.** `Manager.ResolveAddress` (served on the
owner goroutine as `owner.resolveAddress`) is what the router and both ensures
(`EnsureRunning`, `EnsureServing`) read a model name with:

1. An **exact** match on a managed `upstream_model` wins first and is instance 0.
   A real model whose name merely contains `#` (`foo#2`) therefore keeps routing
   literally, even when `foo` is a replicable spec — the scaler skips an index
   whose address is another mapping's literal upstream name for the same reason
   (ADR-092).
2. Otherwise the name is split at its **last** `#`; it is managed only when the
   base is a managed, still-desired spec whose `InstanceAllowed` admits k: the
   spec is replicable, k ≤ 63, and k < `max_instances` when that is set (the cap
   counts instance 0, so `max_instances = 4` allows k = 0…3).

Anything else — `m#k` for a spec that is not replicable, a k above the cap, a
suffix that is not a plain index — is `404 runtime.model_not_managed`, exactly
like an unknown model. A spec id that contains `#` is dropped with a Warn by both
`ParseConfig` and `applyConfig` (`reservedSpecID`), so no other spec's state can
ever sit under an instance key. The gateway never issues one (its ids are
`rspec_` plus hex).

**The child always sees the base name.** Every instance is launched from the
same spec: `${MODEL}` expands to `m`, never `m#k` (`specForInstance` shares
`UpstreamModel`), so the router hands an instance's child `m` in place of the
address on every route:

- **JSON body** — `rewriteModelField` splices the new value into the place of the
  old one: the keys keep their order, the numbers their digits (`1.50` stays
  `1.50`), the strings their escapes and the body its spacing. Every top-level
  key that `encoding/json` would read as the model (any letter case) is
  rewritten, so whichever one the router routed on, no instance address is left
  for the child to read; a body with no top-level model string is refused. A
  child that hashes, signs or caches a request body sees for instance k the
  bytes instance 0 would have seen — the reason the body is not re-serialized.
- **`multipart/form-data`** — `rebuildMultipartModel` re-encodes the form with the
  `model` part replaced and every other part copied raw.
- **`/live/{model}`** — the child query's `model=` carries the base name.
- **`/upstream/{model}/…`** — the relay reaches exactly that instance's running
  row, and `upstreamChildQuery` replaces the value of each `model` parameter of a
  forwarded query with `url.QueryEscape(base)`, every other byte as sent.

Instance 0 is never rewritten, and a name that does not even parse as an instance
address is read without an owner round trip (`readAddress`), so every request of
a spec that never replicates costs the owner exactly what it did before instances
existed. Reading an address and admitting the request are two owner turns, and a
config push can land between them, so a resolved address is read **again** after
admission (`addressMoved`); a reading that moved releases the admission and
answers `409 runtime.instance_no_capacity`, which the gateway re-selects on
(the same holds for an `/upstream` read).

**A plain request never starts burst capacity.** Requests the router forwards —
JSON, streamed, multipart and `/live` — are admitted with `Manager.EnsureServing`,
which is `EnsureRunning` with one exception decided on the owner goroutine in the
same turn that resolves the address: a request naming a **burst** instance
(`IsBurst`, §5.8) that is neither running nor starting is refused at once with
`409 runtime.instance_no_capacity`, and nothing is created or started. A starting
one has the request wait for that start; a running one serves it. A burst
instance resting at a failure (`crashed`, `start_failed`, `not_permitted`) is
retired by that refusal, and a draining one is left to its exit. Only
`POST /ensure/{model}` (`EnsureRunning`) creates and starts a burst instance —
that is how the gateway's scaler adds capacity on purpose, after deciding a model
load on this host is worth it. A plain request names `m#k` only because the
gateway saw it up a moment ago; starting it on the request path would add
capacity nobody decided on and make the request wait out a cold start, where the
refusal lets the gateway re-select a running instance at once. Instance 0 and the
protected instances are baseline capacity and behave exactly as before.

`/running` and `loaded_models` list running **instance addresses**; `/v1/models`
lists every spec **once, by its base name**; the agent's own probes of a child
(context size, capabilities, metrics) send the base model (`runtime.InstanceBase`)
and cache per instance key.

## 5. Admission control

### 5.1 The per-GPU data model

VRAM demand is **per GPU, not per spec**, because a tensor-parallel model may
span GPUs unevenly. **Host RAM is the opposite and a second axis:** one process
backs one instance of a spec, whatever GPUs it spans, and every instance runs the
same model from the same spec, so RAM is a single spec-level scalar — the demand
of **one** instance, charged once per instance admitted (§5.8), and for a
replicable spec the largest figure any of its instances measured — and a
**host-scoped** quantity, never a column of the per-GPU rows
([ADR-085](../09-architecture-decisions.md#adr-085--ram-is-a-co-equal-host-scoped-admission-axis-one-host-wide-pool-on-live-available-memory)).
Every VRAM and RAM figure in this feature is **megabytes**; live GPU and host
telemetry report bytes and must be converted at the boundary. Full column detail
is in [Data Model](../reference/data-model.md); the semantics that matter here:

| Field | Owner | Meaning |
|---|---|---|
| `agent_runtime_spec_gpus.vram_estimate_mb` | Operator (portal) | Declared demand for this spec on this GPU (its GPU key, below). A **floor** (see below). |
| `agent_runtime_spec_gpus.vram_measured_mb` | Agent | Measured actual usage, written back through telemetry. **Always ignored on a portal write** — `PutRuntimeSpec` copies each GPU's stored measured value forward. |
| `agent_runtime_specs.ram_estimate_mb` | Operator (portal) | Declared host-RAM demand of the whole spec: one number, not per GPU. A **floor**; `0` = unknown. |
| `agent_runtime_specs.ram_measured_mb` | Agent | The managed child's measured resident RAM (RSS; the private working set on Windows, summed over the job's processes for a `process_tree: job` spec, §3.9), written back through telemetry. **Never clobbered by an operator upsert** — the store's update list does not touch it, and the portal's own response keeps the stored value. |
| `ai_server_gpu_budgets.budget_mb` | Operator | The ceiling for that GPU on that server. **`0` means "no budget set" and is unconstrained**, identical to an absent row — see §5.2 — **except that the agent fills in a budget the operator did not set from the GPU's detected total memory** (below). |
| `ai_servers.runtime_max_processes` | Operator | Concurrent managed processes; `0` = unlimited. |

**Every per-GPU figure is keyed by the GPU key, (vendor, vendor-local index)**,
not by the index alone (#434, [§3.10](#310-mixed-vendor-gpu-hosts)): NVIDIA 0
and AMD 0 are two cards. The vendor is `nvidia`, `amd` or `apple`; the index is
the nvidia-smi index (the CUDA ordinal), the AMD KFD topology rank (the ROCr
ordinal `ROCR_VISIBLE_DEVICES` addresses) or Apple's 0. The agent keys every
map on it (`runtime.GPUKey`: spec GPUs, budgets, detected totals, measurements,
the admission sums), the gateway too (`routing.GPUKey`, the `gpu_vendor`
columns), and humans read it as `NVIDIA 0`, `AMD 1`, `Apple 0`. An empty vendor
is the legacy *the host's only vendor* and resolves to the host's legacy vendor
on both sides. Keying the detected totals by it also ended a latent bug: two
vendors' card 0 overwrote each other's total, and with it the detected budget.

The split of ownership is the load-bearing rule of the whole budget feature: a
future PUT handler that starts trusting `vram_measured_mb` (or a RAM measurement)
from the request lets a UI round-trip erase real measurements, after which the
agent's admission arithmetic uses estimates it has already disproved.

**The effective value is `max(measured, manual)`, on both axes.** The operator's
figure is a **floor**, the agent's measurement raises it when reality is higher,
and nothing ever reserves less than the larger of the two
([ADR-084](../09-architecture-decisions.md#adr-084--the-effective-resource-value-is-maxmeasured-manual-the-manual-figure-is-a-floor-and-the-per-spec-vram-lock-is-retired)).
The document the agent receives carries, per GPU, `vram_mb = max(measured,
estimate)` and, for the spec, `ram_mb = max(measured, estimate)`, with `0`
meaning *unknown* (never omitted, never null): a measured `0` falls through to
the estimate, an estimate of `0` yields the measurement, and both `0` stays `0`,
which the agent routes to the cold-start bootstrap
([§5.3](#53-unknown-vram-resolves-itself-by-measurement)). The agent applies the
same rule once more to what it already has running: a process is charged
`max(live reading, pushed demand)` per GPU and for RAM, so a transient dip of a
live reading below the pushed demand never lowers a reservation. The portal's
table applies the identical rule to the identical stored figures (the per-GPU
cell, a **VRAM total** that sums them, and a **RAM** column), so it cannot show a
number that disagrees with what admission used.

**Budgets exist by default, detected from the hardware.** The per-GPU arithmetic
used to run only for a GPU an operator had saved a budget for, which in practice
meant it was off. The agent now derives each GPU's budget from the device's
total memory (`sample.GPU.MemTotalBytes`, converted to MB), minus the optional
`OP_AGENT_VRAM_HEADROOM_MB`, floored at 1 MB: a **positive operator budget wins
verbatim** (no headroom, no clamp to the hardware), a row of `0` or less counts
as "none set" and is replaced, and a GPU the agent cannot read keeps the old
unconstrained behaviour. The `<= 0` interpretation itself still lives only in
`Admit` (§5.2). Unified-memory GPUs are skipped, per GPU by its key's vendor so a
card of another vendor on the same host keeps its detected budget (an Apple GPU's
reported "total" is the memory it has allocated at that instant, not a ceiling),
and the same
risk applies to an AMD APU, whose reported VRAM may be a BIOS carve-out; a
positive operator budget is the escape hatch for both
([ADR-083](../09-architecture-decisions.md#adr-083--resource-accounting-is-on-by-default-vram-budgets-auto-detect-from-device-totals-and-an-operator-budget-overrides)).
The collect loop **pushes** the totals and the live available RAM to the owner
once per cycle, and `Run` seeds the totals from the hardware inventory before
the first runtime reconciliation, so the specs admitted at boot already see
them. Enabling this is a behavioural change on existing hosts (a spec larger than
its card is now refused rather than started), and the boot window and the RAM
pool's missing seed are recorded in
[§11.4](../11-risks-and-technical-debt.md#114-deliberate-design-acceptances).

> **The measurement loop is closed and one-way, and removing the lock that used
> to break it moved the lever to the budget.** The agent measures its own child,
> the write-back stores it, the document above serves `max(measured, estimate)`
> back **as the spec's own declared demand**, and §5.2's rule 3 answers a demand
> exceeding its GPU's budget *on its own* with a **terminal** `not_permitted`. A
> 24 GB card budgeted at 20000 MB for headroom, an 18000 MB estimate that served
> fine, and one 22000 MB measurement — llama.cpp with a large KV cache — is the
> entire scenario: from then on every start of a model that had been working is
> refused, with no operator action having occurred.
>
> An earlier design gave the operator a per-spec `vram_locked` flag that served
> the estimate instead of the measurement. It was removed
> (migration 97, [ADR-084](../09-architecture-decisions.md#adr-084--the-effective-resource-value-is-maxmeasured-manual-the-manual-figure-is-a-floor-and-the-per-spec-vram-lock-is-retired))
> because it was also a way to **under-reserve**: an estimate below reality was
> served in place of the measurement that disproved it, and two models that did
> not fit together were admitted side by side. What an operator can no longer do
> is cap the effective VRAM *below* a measurement; the lever is the **budget**,
> which is used verbatim whether it is the detected one or an operator's, and
> which may be set above the card. The refusal itself is unchanged and honest —
> the defect was never the refusal, it was the absent lever. **Rejected, and
> still rejected:** an operator-facing "reset the measured value to 0" button
> (it escapes the trap exactly once and re-arms within one measurement beat), and
> treating a measured breach as non-terminal (the agent cannot tell a measured
> demand from a declared one — the wire carries one number by design — so
> inferring it would mean either running a process the operator's budget says
> does not fit, or silently discarding the measurement).

### 5.2 The three gates

A spec `S` may start alongside the running set `R` only if **all three** hold,
and — where the host's available RAM is known — a fourth veto that RAM accounting
added after the list. (The section keeps its "three gates" title because other
chapters link to it by that name.) Rule numbers in this chapter follow
`Admit`'s own: 1 matrix, 2 process limit, 3 per-GPU arithmetic, **4 and 5 the
two unknown-VRAM halves of §5.3**, and **6 the host-RAM pool**.

1. **Co-residency (the pair rule, still called "the matrix" in the code)** —
   every pair `(S, r)`, `r ∈ R`, is **effectively allowed**. The agent does not
   know how that was decided: the gateway computes the effective allowed-pair
   list from the server's co-residency mode and the operator's explicit verdicts
   ([§5.7](#57-co-residency-mode-verdicts-and-the-derived-role),
   [ADR-087](../09-architecture-decisions.md#adr-087--co-residency-is-a-per-server-mode-plus-a-tri-state-pair-verdict-opt-out-by-default-existing-servers-stay-opt-in))
   and pushes it as `coresident`, and a pair that is not on it is not permitted.
   Under the default `opt_out` mode that is nearly every pair, so this rule
   rarely fires and the arithmetic below does the work; under
   `opt_in` it is the original default-deny list (a pair is co-resident only
   when an operator opened it, exactly llama-swap's behaviour); under either, an
   explicit `forbid` takes a pair off the list. The code keeps its old names for
   it (`ruleMatrix`, `PolicySnapshot.Allowed`, the wire message `not permitted
   by the co-residency matrix`), so a "closed cell" or "closed matrix" in this
   chapter means *a pair that is not effectively allowed*. **This rule is
   checked over every running spec regardless of GPU overlap.** Two specs pinned
   to disjoint cards still need their pair allowed, and without it starting one
   evicts the other even though they never share a GPU. Rule 3 below is the
   *only* rule that asks which GPUs a spec touches; reading its "GPUs no common
   spec touches do not compete" as a general exemption is the misreading this
   rule attracts, and a real operator hit it — they concluded two models on
   separate GPUs needed no permission and could not be granted one. (Under
   `opt_out` the question rarely comes up, since no permission is needed; the
   editor's hint states what *default* currently means, §11.5.)
2. **Process limit** — `|R| + 1 ≤ runtime_max_processes` (`0` = unlimited).
3. **Per-GPU arithmetic** — for every GPU `g` that `S` touches *and that has a
   budget* (`budget(g) > 0`; an absent row or a `0` is unconstrained and not
   gated at all — and since the agent fills in the detected device total for a
   GPU whose budget the operator did not set, §5.1, most GPUs now have one), the
   sum of VRAM demand over `S` and every `r ∈ R` that also touches `g` is within
   `budget(g)`. GPUs no common spec touches do not compete, and a running
   process is charged only its usage **on the index being checked** — never the
   sum of its whole GPU map, which would produce spurious evictions on multi-GPU
   hosts.

**Rule 6, the host-RAM arithmetic, is the fourth veto** and the host-wide analogue
of rule 3
([ADR-085](../09-architecture-decisions.md#adr-085--ram-is-a-co-equal-host-scoped-admission-axis-one-host-wide-pool-on-live-available-memory)).
RAM is a host resource, so there is **one** sum, not one per GPU: `S`'s RAM charge
plus the RAM of every `r ∈ R` must fit the one **host-RAM budget**,
`(MemAvailable + Σ running managed processes' measured RAM) − reserve`
(`OP_AGENT_HOST_RAM_RESERVE_MB`, default 2048). A process is charged
`max(live reading, pushed demand)`; a budget of `0` (no hardware sample yet) is
unconstrained and the rule is skipped, exactly the sentinel a per-GPU budget
uses. The add-back of what the managed processes already hold is not decoration:
`MemAvailable` already excludes their resident memory, so the plain
`MemAvailable − reserve` would charge them twice, capping the managed set at
roughly half the host and evicting for starts that fit. Because the pool is built
from the **live** available memory, a co-located workload the agent does not
manage (a container stack on the same host) lowers it on the next sample with
nothing to reconfigure. Its victims and its wake are
[§5.4](#54-eviction-queueing-and-drain). A `wsl` candidate must also fit the WSL
VM's own RAM pool, which is checked just before this one, and rule 3's per-GPU sum
also carries the WSL VM's unattributed VRAM; both are
[§3.8](#38-execution-modes-wsl2).

**The pair rule and the arithmetic are not redundant.** The pair rule expresses
operator *intent* and covers the constraints nobody computes — PCIe bandwidth and
CPU contention, plus the operator's own view of which models belong on one host —
none of which is per-GPU, which is exactly why the rule is not per-GPU either.
(It used to name system RAM here as the thing nobody can compute, and that
justification is **superseded**: host RAM is now computed and vetoed by rule 6,
and since
[ADR-087](../09-architecture-decisions.md#adr-087--co-residency-is-a-per-server-mode-plus-a-tri-state-pair-verdict-opt-out-by-default-existing-servers-stay-opt-in)
the rule's default follows it. A new server is
`opt_out`, so resource fit is the primary gate and the list is the exception,
where it used to be the primary gate behind a default of "forbidden".) The
arithmetic is the *veto*: an allowed pair, however it came to be allowed, is not
a guarantee that the two fit (under `opt_out` it is not even something the
operator said), so three pairwise-compatible models can still jointly exceed VRAM
or host RAM, and the arithmetic is what stops them.

Because an eviction looks the same whichever gate caused it, diagnosing "why did
my model get evicted" requires checking the pair rule and the arithmetic, and,
for *which* of several idle models was chosen, the role order and the grace
window ([§5.4](#54-eviction-queueing-and-drain)). The
mirror-image question has one extra answer, and that one says so itself: a spec
that sits waiting while an **idle** process occupies its card is not
necessarily a stuck decision — if the waiting spec's own `vram_estimate_mb` is
`0`, that is §5.3's precedence declining to evict a correctly-configured
neighbour, and filling the estimate in is the fix. That case is the one `Wait`
that writes a `last_error` (naming the occupant and the card, see §5.3); every
other `Wait` leaves the spec queued silently, so a waiting spec with no reason
string is waiting for something that resolves on its own.

Four zero-values mean "no constraint" or "unknown", not "zero": `max_processes
== 0` is unlimited, a spec GPU entry with `vram_mb == 0` means *unknown* demand
and routes to §5.3 rather than to the arithmetic, a spec's `ram_mb == 0` is the
same *unknown* on the RAM axis (it routes to the cold-start bootstrap, never to
"needs no RAM"), and `budget_mb == 0` means "no budget for this GPU" —
**unconstrained, identical to a GPU with no budget row at all**, in `Admit`'s
eyes (the agent's snapshot builder replaces such a row with the detected device
total where it can read one, §5.1; the host-RAM budget has the same sentinel and
is `0` only before the first hardware sample). Reading any of them as a literal
zero turns an unconfigured field into a hard refusal of every start.

> **A budget of `0` and an absent budget row must stay indistinguishable, and
> that is easy to break.** `0` is reachable operator input, not a hypothetical:
> the portal's write validation rejects only *negative* values, the limits form
> seeds a brand-new budget row at `0` MB when telemetry offers no total-memory
> figure, and clearing the MB field yields `0` too. The meaning is defined by
> the data model — the doc comment on `routing.ServerGPUBudget.BudgetMB` — and
> honoured on the far side of the wire by the agent: `Admit` skips any GPU index
> whose budget is `<= 0`, so an operator who zeroes a budget gets what a card
> with no row gets — the detected device total where the agent can read one
> (§5.1), unconstrained where it cannot — and never `not_permitted` for every
> model on that card. The two comments name each other deliberately; change one
> and the other must change in the same commit (and the auto-detect that now
> fills a budget the operator did not set belongs to that same pair, in
> `owner.buildSnapshot`, never in `Admit`).
> The check lives in `Admit` rather than in `owner.buildSnapshot`, where the
> budget map is built, because `PolicySnapshot.Budgets` is an exported field any
> caller can populate: filtering at one producer would leave every other
> producer free to reintroduce the divergence, while filtering at the single
> place that *interprets* a budget cannot be bypassed. (The portal's matrix
> once carried an advisory per-cell VRAM tooltip that followed the same rule, a
> `0` rendering as a bare sum and never as an over-budget warning for a ceiling
> the agent does not enforce; it was dropped with the matrix, §11.5.)
>
> **Do not "fix" a future recurrence by making the portal reject `0`.** That
> would turn a row an operator cleared to zero into an error rather than a
> no-op, and would leave the gateway and the agent disagreeing about a value the
> store already persists.

`Admit` evaluates in a fixed order, and the order is deliberate. A candidate
whose *own* demand exceeds one of its own budgets is refused **first**, ahead of
every rule that reads the running set at all, because that is the one verdict no
running set can change; then an unknown VRAM demand on *either* side of the pair
(§5.3), contested with a *pinned* process, short-circuits; then matrix
incompatibility and both unknown-VRAM rules are collected against the original
running set; the per-GPU budget is evaluated with those evictions notionally
already removed; **the host-RAM pool is evaluated next**, the same way, with the
evictions already queued by every earlier rule notionally gone (so a victim that
rule 3 or rule 5 already drains is neither charged twice nor drawn again, and a
VRAM victim that also holds the RAM we need is not joined by a second, innocent
one); **the process-count limit runs last** and asks only for as many
*additional* victims as the earlier rules have not already supplied. Reversing
the last two over-evicts, and the already-counted chaining is the only thing
preventing double eviction.

**Only one of the two unknown-VRAM rules proposes victims**, and that is the
precedence in §5.3 and
[ADR-032](../09-architecture-decisions.md#adr-032--known-vram-demand-outranks-unknown-the-unknown-side-blocks-never-evicts):
*known demand beats unknown demand*. The occupant-side rule
evicts (an idle occupant whose own demand is unknown); the candidate-side rule
only **blocks** — a candidate whose own demand is unknown may insist on having
its cards to itself, but never by drain-stopping an occupant whose estimate is
filled in, and that block stands even where the matrix or the arithmetic would
have evicted that occupant anyway. Two consequences for anyone reading `Admit`:
the two rules can no longer name the same victim (they did whenever both sides
were unknown, and the spec-id-keyed victim map was what made the overlap
harmless), and a `Wait` no longer implies that every idle victim was exhausted.

**The occupant-side unknown-VRAM rule's placement is pinned by tests**, not by
its comment alone. Collected *after* the arithmetic, it makes the arithmetic
evict a bystander: an unknown occupant contributes `0` to the sum and releases
`0` when evicted, so the sum never comes down and the loop drain-stops the next
idle process on the card instead — one that rule 5 was about to free anyway.
Collected *after* the process-count limit, it makes that limit evict a second
process for a slot that was already coming free. Both re-orderings compile and
leave every other admission test green.

Two guards read as trivial and are not:

- **The candidate is filtered out of the effective running set once, up front,
  ahead of all rules.** The gateway's `coresident` list never pairs a spec with
  itself, so an already-running instance reads as matrix-incompatible with
  itself; rule 3 would double-book one physical process as two; rule 2 would
  count it toward the limit and then offer it as a victim for the count it
  created. Removing this one line reintroduces the same destructive bug through
  four separate paths.
- **A candidate whose own known RAM demand exceeds the whole host-RAM pool also
  fails terminally**, with `not_permitted` and `spec X: RAM demand 70000 MB
  exceeds the host RAM budget 52000 MB on its own` (the figure the message prints,
  and the one the demand is compared with, is the generous **ceiling** described
  below — the whole capacity the managed pool could offer — not the conservative
  admission budget the arithmetic uses) — rule 3's own-demand refusal
  on the host-wide axis, hoisted to the same early position behind the per-GPU
  one (a spec over *both* keeps reporting the VRAM cause it always has). It
  differs from the per-GPU rule in **what it compares against**: a GPU budget is
  a fixed device total, but this pool is rebuilt from a live sample, so the
  budget is transiently *too low* while a process is still loading and for a
  sample or two after one exits — the state in which the beneficiary of an
  eviction is re-admitted — and refusing there turned a legitimate eviction into
  a durable error that no later sample could take back. The refusal therefore
  compares against a **ceiling**, the same pool read generously (a process with
  no reading counts at its demand floor, and the RAM of a process that exited
  within the last two samples counts as already back). A demand between the
  budget and the ceiling falls through to the arithmetic, which evicts idle
  holders or `Wait`s and is re-asked on the next sample (§5.4). The ceiling's
  credit never enters the budget, so it can make a refusal less eager and can
  never admit something that does not fit. Like the per-GPU case it is a report,
  not a verdict (re-evaluated every 5 s), and it is skipped for an *unknown*
  demand (`ram_mb == 0`), which belongs to the cold-start bootstrap (§5.3).
- **A candidate whose own demand on one GPU already exceeds that GPU's budget
  fails terminally**, with `not_permitted` plus a disambiguating message such as
  `spec X: gpu 0 demand 9000 MB exceeds budget 8000 MB on its own` — not `Wait`.
  No eviction anywhere can make it fit, so waiting would queue the request until
  its admission timeout for a pure configuration error. `not_permitted` was
  *reused* rather than adding a new state, because a state value the portal does
  not know renders as nothing; the message is what tells this cause apart from
  the other two that share the state (a local-policy refusal of the
  binary/directory, and the closed-matrix case in §5.3) — and, now, the
  host-RAM refusal above.
  **This check runs before the unknown-VRAM short-circuit because it was being
  shadowed by it.** Executed on both revisions: candidate demand 9000 MB against
  an 8000 MB budget, plus a pinned occupant of unknown demand on the same card,
  reported `pending_vram_unknown` with an empty message — inviting the operator
  to go fill in a *different* spec's estimate, which cannot make 9000 MB fit
  under 8000 MB. The permanent cause has to outrank the resolvable one, and this
  one reads only the spec and the budget map, never the running set, so putting
  it first cannot disturb any other rule's inputs.

Co-residency pairs travel in **wire order** while the policy's allowed set is
canonical (`a ≤ b`, via `PairKey`). Building the lookup map by hand from the raw
pairs — the obvious two-line thing to do — yields a silently one-directional
map: the pair reads as missing exactly when the wire named the two ids in the
other order, presenting as a random, hard-to-reproduce matrix failure.
`Config.AllowedPairs()` exists solely to make that impossible.

### 5.3 Unknown VRAM resolves itself by measurement

A spec whose demand on a GPU is unknown may start only **alone** on that GPU;
otherwise it sits in `pending_vram_unknown` with the reason visible in the
portal. **The rule is symmetric in *subject* — it is the unknown demand that
makes a card unshareable, on whichever side of the pair it sits — and
deliberately asymmetric in *outcome*: known demand beats unknown demand, so
only the side that has a real number may evict to get the card.** An
already-running process with an unknown demand of its *own* blocks a new
candidate on **every card it holds**, exactly the way an unknown candidate is
blocked on every card it wants, whatever that candidate declares for itself:
that occupant is evicted if it is idle, yields `Wait` if it is busy or still
loading, and yields the terminal `pending_vram_unknown` if it is pinned. The
other direction gets **no eviction at all**: a candidate whose own demand is
unknown waits for an occupant of known demand that could still leave, and
reports the same terminal for one that never can.

**Both halves of that symmetry are whole-process, and the contention between
them is per-GPU.** "Unknown" is a property of the process — one unknown card
makes its whole footprint unaccounted — while what makes it *this* candidate's
problem is holding one of the candidate's cards. Scoping the occupant half
per-card instead (unknown *at the index the candidate wants*) reads as the
tighter rule and reopens the hole: an occupant of `{gpu 0: unknown, gpu 1:
5000}` was admitted only on the promise of running **alone on both** cards, so a
candidate let onto gpu 1 — where that occupant's figure happens to be known —
revokes one card of the aloneness the rule had just granted. Measured on the
per-card version: `OK` with that occupant idle, busy **and** pinned. An occupant
holding no card the candidate wants stays ignored either way; widening *that*
half to "any unknown process anywhere" would evict half the host on every start.

**Known demand beats unknown demand, as a total order
([ADR-032](../09-architecture-decisions.md#adr-032--known-vram-demand-outranks-unknown-the-unknown-side-blocks-never-evicts))
— and the outcome-symmetric version it replaced did not converge.** The occupant-side
rule evicts an unknown-demand occupant on behalf of a known-demand candidate,
so as long as the candidate-side rule also evicted a *known*-demand occupant,
one mixed pair contesting one card evicted in **both directions**. Executed on
both revisions, one card, both processes idle, the pair open and no budget at
all: candidate `a` (unknown demand) answered `Evict [b]` while candidate `b`
(known demand) answered `Evict [a]`, so a host alternating requests between the
two paid a cold load for every single request, forever, with no state in
between that either request could be served from. The candidate-side rule
therefore keeps the aloneness demand and gives up the eviction: an
unknown-demand spec may still refuse to share its cards — that is what "may
start only alone" means — but it may no longer drain-stop a spec whose estimate
someone filled in to get them. The order is total, so it converges, and the
side that loses is always the misconfigured one. **The block is
unconditional**: a closed matrix cell (rule 1) or an overflowing sibling budget
(rule 3) does supply an independent reason to evict that same occupant, and
honouring the order only where no such reason exists would leave those pairs
evicting in both directions too — the same defect, one rule over. What it costs
is a `Wait` returned while an idle victim was plainly available: `Decision`'s
own doc comment had to be corrected for it, because `Wait` no longer means
"nothing *can* be evicted to help" but "nothing *may* be". How long such a
wait can last is the terminal-reason paragraph below.

**The tie is not decided and still thrashes.** Nothing in the order ranks two
specs that are *both* of unknown demand, so those still evict each other in
both directions exactly as before — unchanged, not fixed. It is a recorded
acceptance
([§11.4](../11-risks-and-technical-debt.md#114-deliberate-design-acceptances)):
filling in either spec's estimate turns it into the mixed case, which
converges.

**One guarded exception: a spec that has never been measured may evict once, to
be measured
([ADR-086](../09-architecture-decisions.md#adr-086--cold-start-bootstrap-measure-first-safely-with-a-guarded-ram-start-a-one-shot-vram-eviction-and-a-bounded-failure-path)).**
The order above is right in steady state and strands exactly one kind of spec:
one that has *never* been measured. While any known-demand occupant holds its
card it can never run alone, so it can never capture the first measurement that
would move it out of the unknown class, and the `Wait` the order produces need
not ever resolve. So the first time such a spec is admitted, rule 4 treats a
known-demand occupant of its cards the way rule 5 treats an unknown one: **evict
it if it is idle, block on it otherwise** (a pinned occupant already
short-circuits earlier, and a toucher of unknown demand stays rule 5's
subject), so the candidate gets its cards to itself and is measured. After that
the spec has a number and everything above applies unchanged. Three properties
keep the exception from reintroducing the thrash the order closed:

- **It fires at most once per spec, and the marker is burned early.**
  `specState.vramBootstrapDone` is set **when the eviction is issued**, before
  the victim has drained (so a re-entrant admission cannot spend it twice), and
  by **any** real measurement. It is deliberately **not cleared on exit** — the
  opposite of the per-process measurement, which stops being true when the
  process does — because a shot once spent must stay spent across restarts, or
  every exit would re-arm it and the alternating cold loads would come back one
  restart at a time. It resets only when the spec is removed and re-added; an
  in-place config edit keeps it. A bootstrap blocked by a toucher that cannot be
  evicted (busy, still loading) spends nothing: the decision is a plain `Wait`
  and the shot is still there for when the neighbour is idle.
- **It needs a measurer.** The exception exists only to capture a measurement,
  and measurement exists only for NVIDIA and for AMD on Linux (below). On an
  Apple-silicon, GPU-less, AMD-on-Windows or non-ROCm AMD host no number could
  ever arrive, and this section is explicit that an
  unknown-demand spec there simply waits behind a busy or pinned holder;
  evicting a working model for a spec that can never be measured is exactly the
  regression the order exists to prevent. So a host with no VRAM measurer never
  grants the shot. The question is asked **per spec** (`vramMeasurable`): a `wsl`
  spec's figure is the WSL VM's, so it also needs the VM worker finder
  ([§3.8](#38-execution-modes-wsl2)), and a Windows NVIDIA host, which always has
  the PDH measurer, would otherwise grant a `wsl` spec an eviction for a measurement
  that could never arrive.
- **It only ever evicts what is evictable.** The same idle, unpinned,
  not-still-loading, nothing-in-flight rule that governs every victim applies.

On an NVIDIA host the agent then measures actual usage of **its own
child PIDs** — exact because the agent knows which PIDs are its children — and
writes the measurement back to the gateway. (A `wsl` generation is the exception:
its pid is `wsl.exe`, which holds nothing, and its figure is its share of the WSL
VM's, [§3.8](#38-execution-modes-wsl2).) There "unknown" is a self-resolving
transient, not a permanent hole in the OOM protection. *How* it measures is
platform-specific: `nvidia-smi --query-compute-apps=pid,gpu_uuid,used_memory`
everywhere except Windows, and PDH performance counters on Windows, where that
query reports nothing usable at all (both are described below).

**What makes it self-resolving is a measurement of a process that is merely
RUNNING**, and for a while nothing took one. The measurer was consulted from
exactly one place — the admission snapshot — whose PID list is built from the
specs that *already* have a live process, so the spec being admitted is never
in its own list and a server whose specs are all up never builds another
snapshot at all. A server with one managed spec invoked the measurer once,
with an empty PID list, and never again; `vram_measured_mb` stayed `0` for the
life of the deployment and the whole write-back chain behind it never ran. So
the invitation to leave `vram_estimate_mb` at `0` and let measurement take
over was, in practice, an invitation into the unknown-demand class for good.
Measurement is now also dispatched from the owner's housekeeping beat and the
moment a child first passes a health probe — the point where a model server
has finished mapping its weights, so the first number is already the
meaningful one.

**VRAM measurement exists for NVIDIA and for AMD on Linux (host RAM is measured on
every platform, §5.1), and which measurers run is decided per platform.** The
measurer answers `pid → GPU key → MiB` (§5.1). `main.go` installs
`collector.NewVRAMMeasurer()` — a build-tag split (`measurer_other.go` /
`measurer_fallback_linux.go` / `measurer_fallback_other.go` / `measurer_windows.go`),
not a `runtime.GOOS` branch — which yields, on **Linux**, a **composite**: the NVIDIA
compute-apps measurer when `nvidia-smi` is on PATH **and**, beside it, one AMD
measurer, and merges their answers per pid ([ADR-122](../09-architecture-decisions.md#adr-122--mixed-vendor-gpu-hosts-vendor-index-identity-drm-fdinfo-measurement-per-spec-visibility-vulkan-ordinal-mapping-same-host-rpc-members)).
The keys carry the vendor, so they never collide: a mixed NVIDIA + AMD host measures
both vendors at once, and one vendor answering nothing (an `nvidia-smi` timeout)
costs the other nothing. On other non-Windows hosts it is the compute-apps measurer
or nil, and on Windows the PDH measurer or nil (NVIDIA only; the agent has no
Windows AMD collector).

The **AMD measurer** is chosen once at start by a **self-probe**: the agent opens the
first amdgpu render node it may open (`/dev/dri/renderD*` whose
`/sys/class/drm/<node>/device/driver` is `amdgpu`), reads its own
`/proc/self/fdinfo/<fd>` and checks for a parseable `drm-memory-vram`. Present, it
installs the **DRM fdinfo measurer** (`drm_fdinfo.go`, `drm_fdinfo_linux.go`), else
the **KFD measurer**, else none. The fdinfo measurer scans `/proc` for every pid
whose process group a managed process leads (the same group boundary as the
NVIDIA and KFD attribution), reads the `fdinfo` of only those fds whose link target
lies under `/dev/dri/`, keeps the `drm-driver: amdgpu` clients with a parseable
`drm-pdev` and `drm-client-id`, **de-duplicates them by (`drm-pdev`,
`drm-client-id`) across every fd and pid of the group** (a Vulkan process holds
several fds on one render node with one client id, and a forked worker inherits
its leader's fds; summing per fd would double count), sums `drm-memory-vram` per
`drm-pdev`, truncates KiB to MiB, and maps each PCI address to the AMD index
through the AMD collector's published PCI join (Telemetry §8.2.2). A card below
the **8 MiB noise floor** is dropped (a Vulkan or HIP runtime opens every render
node, and the stray entries on a card a process merely opened carry a few KiB of
VRAM); dropped means *not measured*, so the estimate stays, never a measured 0. A
PCI address the join does not cover is dropped too, never guessed, and a pid whose
fds cannot be read contributes nothing. DRM fdinfo covers **ROCm/HIP and Vulkan**
allocations alike. The **KFD measurer** (`kfd_measurer.go`) is the fallback for a
kernel whose amdgpu fdinfo lacks `drm-memory-vram`: it reads the amdgpu compute
driver's per-process counter `/sys/class/kfd/kfd/proc/<pid>/vram_<gpu_id>` (bytes) —
a world-readable sysfs file, no subprocess — maps each `gpu_id` to its rank among
the KFD topology's GPU nodes in numeric node order (the CPU node, `gpu_id 0`, is
skipped), attributes through the process-group leader, sums and floors to MiB, and
sees ROCm/HIP allocations only. The two read the same allocations, so a KFD figure
is never added to an fdinfo one. **Both AMD measurers answer only while the AMD
collector's PCI join is published** (read at every call): the AMD index is the KFD
rank joined to the rocm-smi card by PCI address, and without a complete join an
AMD index would be a guess, so nothing is measured on AMD and nothing is reported
measurable. KFD reads about 130 MiB more than fdinfo for one ROCm process (3593
against 3462 MiB raw fdinfo on the AMD test VM); the under-read is accepted, since fdinfo is the
one source that also covers Vulkan, and §5.1's `max(measured, estimate)` and the
run-peak history absorb it.

**Measurability is reported, not assumed.** The measurer also answers, per vendor,
which backends it sees (`cuda` and `vulkan` for NVIDIA's compute-apps and PDH,
which list a Vulkan process too; `rocm` and `vulkan` for fdinfo; `rocm` for KFD),
and the hardware report carries that per GPU as `vram_measurable`
([Telemetry §8.2.5](telemetry-usage-observability.md#825-static-hardware-inventory)),
evaluated on every report because the AMD part follows the PCI join. The portal
reads it for its RPC-member estimate and `--tensor-split` exemptions (§3.7).

Verified on two single-vendor test VMs (2026-11-27): on the AMD test VM (two
Radeon RX 6800, kernel 6.8, Mesa RADV) a HIP llama-server measured 3461 MiB (the raw
fdinfo reading of 3462 MiB under the agent's truncating KiB→MiB conversion) and a
Vulkan one 3323 MiB on the card it used, with no double count and the other card
absent below the noise floor; on the NVIDIA test VM (two RTX 2080 Ti, proprietary
driver, which exposes no fdinfo memory keys) a CUDA run measured 8052 MiB
(`nvidia-smi`: 8056). A Vulkan run there **without** `GGML_VK_VISIBLE_DEVICES`
measured 7874 MiB on its card plus a stray 8 MiB context on the other one, which
compute-apps reports (it has no noise floor; behaviour that predates #434); with
the variable injected that context does not occur.

An Apple unified-memory host, a host with no GPU, AMD on Windows and an AMD card
outside the PCI join install **no** measurer for it (or measure nothing) and never
write a measurement back. On those hosts the operator's
`vram_estimate_mb` is the only number there will ever be. The rule above still applies — a spec left at the default `0` waits
while a pinned or busy spec holds one of its GPUs — but nothing resolves it
except the other spec becoming evictable or the operator filling the estimate
in. Waiting for the measurement to arrive is waiting for something that will
not happen (§13).

**That wait now has a deliberate way out: the VRAM benchmark
([§11.6](#116-the-vram-benchmark-load-one-model-alone-and-measure-what-it-costs)).**
It loads one model **alone** on its server — draining every managed spec on the
box, *the target included* — and reports two numbers per GPU side by side: the
agent's own per-process measurement where a measurer exists, and the **per-GPU
total delta** (used-after minus used-before), which is the only figure that
will ever exist on the host classes named above. It is the answer to "how do I
resolve an unknown demand on purpose?", and it is a **report**: it writes
neither `vram_measured_mb` nor `vram_estimate_mb`, because the ownership split
in §5.1 is the load-bearing rule of this whole feature. The operator applies
the number to their own field.

**Fail-open was explicitly rejected**: letting an unknown-demand spec start
anyway hollows out exactly the protection the VRAM budget exists for, and
removes the pressure that makes the measurement self-heal. Measurement
capability is deliberately *not* a negotiated feature flag — flags negotiate
protocol, not hardware — an agent with no measurement path simply omits the
field.

On **native Linux**, compute-app rows are attributed to the process group
created for each managed runtime, whose group ID is the root PID (§3.1).
The collector resolves each GPU-owning PID's group before checking the UUID
cache, then sums all group members per GPU under that root PID. This includes
vLLM's EngineCore workers even when the API process holds no GPU memory, and
keeps separately managed runtimes isolated. Exited or inaccessible PIDs are
omitted rather than assigned a guessed owner. Processes that detach into a
different group remain outside this boundary, matching native group termination.
On **Windows**, a spec with `process_tree: job` gets the counterpart: PDH rows of
every process in its job are attributed to the job's root PID before the per-GPU sum,
and its RAM is the summed private working set of the job's processes
([§3.9](#39-the-windows-process-tree-process_tree)). Every other process, on every
platform, keeps its existing per-PID attribution. No gateway setting is involved.

The **compute-apps** measurer (every non-Windows host) resolves GPU UUID →
index from a cached `--query-gpu=index,uuid` mapping, re-fetched only on the
first call or when a *wanted* PID's UUID is missing from the cache (a card
added, removed or reindexed), so the steady state spawns one subprocess per
measurement rather than two. An unknown UUID is skipped, never guessed.

**On Windows that query measures nothing, and this document used to claim
otherwise.** Under the **WDDM** driver model the OS, not the NVIDIA driver, owns
GPU memory, so `nvidia-smi --query-compute-apps=pid,gpu_uuid,used_memory`
answers `[N/A]` for `used_memory` on every compute app. Only the **TCC** driver
model restores per-process reporting, and TCC turns off the adapter's display
output and is unavailable on most GeForce parts — not something an operator of a
workstation-class AI server can switch on. So this section described a whole
host class as self-resolving when nothing on it ever resolved.

**And the failure was worse than a missing number.** `naInt("[N/A]")` is `0`, so
the compute-apps measurer returned a **non-nil** `map[pid]map[gpuIndex]0`, and
`buildSnapshot` reads `if v, ok := byGPU[g.Key()]; ok` — a present key is
authoritative. Every managed process on every Windows host was therefore charged
**0 MB**, each GPU's budget read as entirely free however much was resident, and
co-residency admission lost exactly the OOM protection it exists for. The
estimate was never consulted, so filling one in changed nothing. Two guards now
stand where there were none:

- **The compute-apps measurer is never installed on Windows.** The platform
  selector there offers PDH *or nothing* (`collector/measurer_windows.go`), and
  nothing is strictly safer than a measured zero: no measurer means the manager
  falls back to the operator's estimate, while a measured `0` overrode it.
- **A measured `<= 0` no longer overrides an estimate, on any platform.**
  `realMeasurement` (`runtime/manager.go`) keeps only strictly positive
  entries and reports "nothing measured" when none remain — applied **per GPU
  index**, so one unanswered index cannot discard a real number measured on its
  sibling. It is the same `<= 0` rule the gateway's ingest already applies at
  the far end of the same loop (`if g.VRAMMeasuredMB <= 0 { continue }`),
  brought to the one place that lacked it; a measured `0` means *unknown*,
  exactly as a spec's own `vram_mb: 0` does (§5.1).

**What Windows measures instead: PDH performance counters, plus a
LUID → PCI → GPU-index bridge.** Three steps, because no single interface
carries both a PID and the GPU index specs and budgets are written in terms of:

1. **`\GPU Process Memory(*)\Dedicated Usage`** (pdh.dll) → bytes per PID per
   adapter. This is the figure Task Manager's per-process GPU-memory column
   shows, and unlike the `nvidia-smi` query it works under WDDM. Instance names
   are `pid_<PID>_luid_0x<HighPart>_0x<LowPart>_phys_<N>` — the **high part
   comes first**, which is a measured fact and not a documented one. The counter
   is added through `PdhAddEnglishCounterW`, because performance-object and
   counter names are localized on Windows and the localized API would need the
   German (or Japanese, …) spelling of both halves. **One
   `PdhCollectQueryData`** suffices: the counter behaves as a raw gauge, so
   there is no second sample and no settling sleep. A process holds VRAM on
   several physical segments of the same adapter, so the `phys_<N>` segments are
   summed away and only the per-adapter total is kept.
2. **Adapter LUID → PCI address** via the gdi32 exports
   `D3DKMTOpenAdapterFromLuid` and
   `D3DKMTQueryAdapterInfo(KMTQAITYPE_ADAPTERADDRESS)`, which are user-mode
   callable from the unprivileged agent. The address is compared as three
   numbers, never as text: `nvidia-smi` prints `00000000:21:00.0` in **hex**
   while `D3DKMT_ADAPTERADDRESS` reports the same location as decimal ints, so a
   textual join would silently never match (bus `0x21` vs bus `33`).
3. **PCI address → GPU index** via `nvidia-smi --query-gpu=index,pci.bus_id`.
   The PCI address is the *only* identifier the two sides share — compute-apps'
   GPU UUID is unavailable from D3DKMT, and D3DKMT's LUID is unavailable from
   `nvidia-smi`.

Steps 2 and 3 describe the host's fixed topology, so the LUID → index bridge is
cached across measurement cycles, both halves of it. In the steady state a
measurement is therefore **one PDH read and no subprocess at all**. The rules
for the **negative** half are the load-bearing part, because a LUID written off
there can no longer trigger the re-fetch that is its only escape: only a
**durable verdict** may enter it, and three findings qualify — D3DKMT
*refusing* to open the adapter (`STATUS_INVALID_PARAMETER` from
`D3DKMTOpenAdapterFromLuid`, a property of the adapter), an address the adapter
*did* report that no PCI bus could hold (a completed, repeatable reading — see
the plausibility gate below), and a **fresh and complete** `nvidia-smi` reading
that has no GPU at the adapter's PCI address (a property of the host's
topology). Everything else is the *absence* of an answer and is retried next
cycle, on **both** sides of the bridge:

- `nvidia-smi` failing, timing out, or answering with rows missing. An earlier
  revision asked only whether `nvidia-smi` had ever answered, so on a warm
  cache a single 2 s timeout wrote a perfectly good GPU off for the life of the
  process.
- A **transient** D3DKMT failure: `STATUS_DEVICE_REMOVED` from a TDR or driver
  reset, `STATUS_NO_MEMORY` under momentary pressure, or *any* failure of the
  address query — that query runs on a handle the open call has already
  produced, so the adapter has answered for its identity and what a failure
  there can mean instead is a wrong `KMTQUERYADAPTERINFOTYPE` literal or mirror
  struct, a defect in every adapter's probe alike (the compile-time layout
  assertions are what guard that, and a negative-cache entry would hide it).
  The rule is therefore an **allowlist**: a status nobody has classified is
  retried, not written off. `STATUS_NOT_SUPPORTED` is deliberately outside it
  even though "this adapter has no address to report" is a plausible reading —
  the two mistakes cost different amounts, three syscalls a cycle against a
  real GPU losing its measurement until the agent restarts.

One further refusal belongs to the same discipline:
`D3DKMT_ADAPTERADDRESS` reports no PCI **domain**, so two cards in different
PCI segments collapse onto one join key — an address claimed twice is *removed*
rather than resolved to whichever row came last, and both adapters fall back to
the operator's estimate.

Failure is always fail-soft and never a wrong number, and the blast radius
differs by which half failed. A **PDH** error — the query, the counter add, the
sizing call — yields `nil` for the whole cycle (logged at debug, like the other
optional collectors), which the manager already reads as "nothing measured". A
**D3DKMT** error costs only its own adapter: that LUID is skipped and the
remaining ones are still measured, and the cycle yields `nil` only when *no*
adapter resolved at all. An unresolvable adapter is skipped rather than charged
to a guessed index 0, and — per the allowlist above — a transient failure is
asked again on the next cycle rather than remembered. The one subprocess the
chain can spawn is bounded by the same 2 s deadline the compute-apps measurer
uses, for the same reason: the admission-time measurement runs on the serialized
owner goroutine (§5.5).

**Where the numbers in the paragraphs above come from.** The chain was proven
end to end on the operator's 3-GPU Windows host (driver 610.62) with a
standalone probe, and the numbers are worth recording because they are why the
design looks as it does: per-GPU totals came within **0.04–0.8 %** of
`nvidia-smi --query-gpu=memory.used`; the LUID→index attribution agreed with
`nvidia-smi`'s own PID→GPU mapping for **15 of 15** PIDs; a single collection
already returned non-zero values (hence one `PdhCollectQueryData`); and one
adapter LUID (`0x0_0x16026`) failed `D3DKMTOpenAdapterFromLuid` with
`STATUS_INVALID_PARAMETER` and was retried once per counter instance — six
wasted syscalls per cycle for an answer that cannot change, which is why a
refusal is cached. The operator's own model spans all three cards, so the
per-adapter split is a requirement rather than a nicety. **Nothing here detects
VRAM spillover into host memory**: the neighbouring `Shared Usage` and
`Non Local Usage` counters read *identically* (4694 MiB) on all three GPUs of
that host, so they are not per-adapter figures, and only `Dedicated Usage` is
read.

**The same chain also reads the WSL VM's worker, `vmwp`.** Windows charges all of
a WSL2 VM's GPU memory to that one host process, as one same-named PDH instance per
guest GPU process, and its instances carry the host's adapter LUIDs, so the
measurer's existing sum by (pid, adapter) and the LUID → index bridge give the VM's
per-GPU figure with no change to the measurer. While a `wsl` generation is live the
manager adds the pids of every `vmwp.exe` (found by one Toolhelp snapshot,
`collector.NewWSLVMWorkerPIDs`, installed with `Manager.SetWSLVMPIDs`) to the
pids it asks about, on the beat and at admission; the `wsl.exe` pids themselves are
never asked. How that figure is attributed to workloads, and how the rest is
charged, is [§3.8](#38-execution-modes-wsl2). It is read through the PDH array API
only: WMI keys on the instance name and shows one of the same-named instances.

**The Windows code is split so that CI can test the half that can be wrong.**
Every grammar, all the arithmetic and the whole cache-decision logic live in
`collector/nvidia_pdh.go`, which carries **no build tag** and is unit-tested on
Linux; only the syscalls sit behind `//go:build windows` in
`nvidia_pdh_windows.go`, where they are pinned by compile-time struct-layout
assertions and reviewed rather than tested. CI runs on `ubuntu-latest` and
neither builds nor vets for Windows, which is the reason for the split and a
standing risk in its own right
([§11.3](../11-risks-and-technical-debt.md#113-testing-blind-spots-to-remember)).

**The recurring measurement runs OFF the owner goroutine; the admission-time
one still runs on it.** That split is deliberate, and it is what let
measurement become recurring at all. The owner (§5.5) is the single serialized
owner of all state and also answers `Status()` for the 1 s telemetry tick and
every `EnsureRunning` over an unbuffered channel, so a subprocess spawn on it
is a stall for all of them. An admission can afford that because it is
occasional — the UUID cache above exists because even *that* was worth
reducing. A beat cannot, because the cost stops being occasional and becomes
constant. So the beat's dispatch does only the part that needs owner state
(reading the live generation set) and hands the subprocess to its own
goroutine, whose result returns as an ordinary command; at most one
measurement is ever outstanding, so a measurer slower than the beat skips
beats instead of accumulating subprocesses. The admission-time call stays
synchronous on purpose: that is the arithmetic deciding whether one more
process may share a GPU, and a spec started since the last beat would
otherwise be charged its operator *estimate* — an estimate understating
reality is exactly how a co-resident pair reaches an OOM.

A returning measurement is matched to the **generation** it was taken for (the
`*runningProc`, not the PID) before it is recorded: a subprocess takes real
time, in which a spec can exit, restart or be reconfigured, and the OS recycles
PIDs. A target the measurer says nothing about keeps its previous value —
`nvidia-smi` not listing a PID for one cycle is a transient, not evidence that
a process stopped using VRAM. Only an actual exit clears it.

An installed measurer **must bound its own runtime**: nothing interrupts it,
and `Close` waits for an in-flight one. The shipped measurer uses a 2 s context
deadline covering both possible subprocess spawns.

**On a host with no measurer installed none of this exists**: the dispatch
returns before spawning or allocating anything, which is what keeps every AMD,
Apple and CPU-only deployment byte-for-byte unchanged.

`pending_vram_unknown` as a *terminal* reason is reserved for a holder that can
never leave — a **pinned** process on the contested GPU. Any other occupant
yields `Wait`, which is the honest shape but not always a short one. A busy
occupant drains. An idle occupant of known demand — the one the order above
forbids evicting — is unloaded by the idle scan (§6) **if** its
`idle_timeout_seconds` is positive; `0` there means *never unload*, so an idle,
unpinned, never-again-requested occupant keeps the card until the operator
fills the candidate's estimate in (or, on an NVIDIA host, a measurement lands),
and the candidate's requests queue to their
`admission_wait_timeout_seconds` meanwhile. It is not reported as terminal
because none of the three ways out is closed. That wait is the accepted price
of "known demand beats unknown demand": the alternative is the unknown-demand
spec drain-stopping the configured one, which is the non-converging behaviour
above.

**So this one `Wait` says why, and it is the only one that does.** `Wait` is
otherwise the manager's silent branch — the spec stays queued, its state is
untouched, no `last_error` is written — which is right for a wait that resolves
itself: a busy neighbour finishes, a queued victim drains. The precedence wait
need not resolve at all, and a spec that will never start while nothing
anywhere says why is not an acceptable outcome, so `Admit` attaches a message
to *that* decision and the manager records it as the candidate's `last_error`:
`spec X: its own demand on gpu 0 is unknown, so it waits for spec Y to leave
gpu 0 rather than evicting it`. Both cards are named because they need not be
the same one (rule 4 demands aloneness on *every* card the candidate wants),
and the occupant is chosen by lowest spec id — `Running` arrives in Go map
order, and an operator-facing string must not name a different spec on every
admission. The portal renders `last_error` in an always-visible column, so
this is where the stall becomes visible. Scope is deliberate: **an ordinary
`Wait` still records nothing**, because a warning on every contested start is
how a diagnostic stops being read. Neither the state nor the failure count
moves either — nothing was attempted, so this is not a failed start — and a
successful start clears it, like every other reason string. Retried requests
re-derive the identical message and leave the original timestamp alone, so
`last_error.at` reads as *since when*, not *last asked*.

**A terminal reason must name a cause that resolving it actually unblocks**,
and two things follow from that.

- **The occupant case carries a message, and it names the other spec.** The
  candidate case does not need one: the estimate to fill in belongs to the spec
  already displaying the state. The occupant case is the opposite — the spec in
  `pending_vram_unknown` is the one with a usable estimate, while the unfilled
  field is on the pinned spec beside it — so the reason travels with
  `spec X: gpu 1 is held by pinned spec Y, whose own demand on gpu 0 is unknown`
  as the spec's `last_error`. Without it the portal shows a spec waiting for
  VRAM and nothing anywhere says whose number is missing; on a host with no
  measurer (below) filling that number in is the *only* way out.
- **A closed co-residency cell is reported as itself, not as a missing VRAM
  number.** If the pinned occupant is one the matrix does not let this candidate
  sit beside anyway, filling in its estimate resolves nothing — rule 1 refuses
  the pair whatever the numbers say. That case is therefore `not_permitted` with
  `spec X: gpu 0 is held by pinned spec Y, and that pair is not permitted by the
  co-residency matrix`: still terminal (a pinned occupant can neither be evicted
  nor drain, so `Wait` would queue every request to its admission timeout for a
  block that never lifts), but naming the cause an operator can act on. Where
  several pinned occupants qualify, a closed cell outranks an open one and
  equal-precedence occupants break on the lowest spec id — the snapshot's
  running list arrives in map order, and a message that named a different spec
  on every admission would be worse than none. The **candidate**-side terminal
  deliberately keeps its older shape (`pending_vram_unknown` even behind a
  closed cell); revising that is a separate decision about a behaviour that
  predates the occupant rule.

> **The occupant half of that symmetry was missing, and it made "alone on that
> GPU" a promise that expired the instant it was granted.** Both unknown-VRAM
> checks keyed on the *candidate*, while the per-GPU arithmetic charges a
> running process whatever its VRAM map holds for the index being checked — and
> for a process of unknown demand that is `0` **with the key present**, which
> per §5.1 means *unknown*, never a zero-cost claim. So the spec that had just
> been granted a card to itself was charged nothing on it, and the very next
> admission placed a second process on the same card regardless of how large
> the first really was, and regardless of whether it was idle, **busy, or
> pinned**. Measured against `Admit` before the fix: an occupant of unknown
> demand produced `OK` with an empty evict list in all three of those cases,
> where the same occupant declaring 6000 MB produced an eviction. Two processes
> sharing a card with no accounting for either is precisely the OOM the budget
> exists to prevent. It was never a deliberate asymmetry: this section already
> accepts that an unknown-demand *spec* waits behind a pinned or busy holder,
> and that is only coherent if the reverse holds too.
>
> **It is an explicit rule, not a bigger number in the arithmetic.** Charging an
> unknown occupant the whole budget looks like the smaller change and does not
> work: the arithmetic's eviction loop releases a victim by subtracting that
> same `0`, so evicting the unknown occupant never reduces the sum. That
> version evicts every idle process on the card, still finds itself over budget,
> and answers `Wait` — destroying running work **and** blocking the candidate.
> Charge and release would both have to be made consistent, which means
> inventing a VRAM figure for a process nobody has measured. Naming the
> contention needs no number at all.
>
> **Terminal is a report, not a permanent verdict — but what lifts it is
> host-dependent, and on most hosts it is only the operator.** A pinned
> occupant's `pending_vram_unknown` is re-evaluated once
> `notPermittedRetryInterval` elapses, and unlike a candidate that cannot start,
> a pinned occupant *is* running — so **where a measurer is installed** the
> housekeeping beat measures it and the block clears with nothing evicted. That
> is the NVIDIA case and the AMD Linux case for ROCm/HIP builds only: for a
> Vulkan build on AMD (which the KFD measurer cannot see), on AMD Windows,
> Apple-silicon and GPU-less hosts nothing measures the occupant, so nothing but
> an operator filling the estimate in will ever clear it, and the re-evaluation
> loop simply re-confirms the same block every five seconds. Do not read
> "terminal is not permanent" as a property of the state — it is a property of
> the host, which is why the message has to name the spec whose estimate is
> missing.

**The RAM axis has the same unknown, and resolves it differently: it starts and
measures, and pre-evicts only under pressure.** A spec of unknown RAM demand
(`ram_mb == 0`, nothing measured) is not blocked behind an occupant, because RAM
has no "alone on the card" rule to apply and its measurement needs no eviction.
Instead the candidate is charged a **conservative first guess**
(`OP_AGENT_RAM_BOOTSTRAP_GUESS_MB`, default 4096, `0` = off) in rule 6's host-RAM
arithmetic, in place of the nothing it would otherwise contribute:

- **With headroom** it fits, and the spec **starts and is measured with no
  eviction**, so default-on accounting does not churn the host on every new spec's
  first start.
- **When the host is too tight for the guess**, idle processes are drained
  host-wide, in the role-aware order of §5.4, just enough to fit it; if nothing
  idle (and outside the grace window) can make room the start **waits**. It never
  blind-starts when tight.
- **The guess never refuses.** A *known* demand above the whole pool is terminal
  (§5.2); a number nobody measured cannot durably refuse a spec, so a guess larger
  than the pool simply waits until an operator supplies `ram_estimate_mb` or lowers
  the knob.
- **While a bootstrap is in flight, no other RAM admission proceeds.** A managed
  process whose declared RAM is unknown and which has no measurement yet is
  *unaccounted*: rule 6 charges it nothing and the host sample has not caught up
  with what it is allocating, so a second admission that took the apparently free
  RAM mid-window is exactly how the bootstrap would cause the host-level
  out-of-memory it exists to prevent. `Admit` therefore answers every other RAM
  admission `Wait` (evicting nothing; the next hardware sample re-asks it, §5.4)
  until the bootstrap settles. The flag is computed fresh from authoritative owner
  state on every snapshot, never stored, and **always clears**: with a RAM
  measurer, when the process is measured (or exits, or an operator fills the
  estimate in); on a host with none it is bounded by the `starting` state, since a
  healthy process's resident RAM has already lowered the live available memory the
  pool is built from. Setting the guess to `0` turns off the first-guess *charge*,
  not this interlock.

The failure and termination side of both bootstraps is
[§6](#6-process-lifecycle).

### 5.4 Eviction, queueing and drain

When admission is blocked, the policy proposes victims: **only processes
currently serving no request, not still loading and not used within the grace
window, never a `pinned` spec** (`!Pinned && !Starting && InFlight == 0 &&
now − LastUsed > grace`), and among those **the candidate's own role first, then
oldest-`last_used`**, both described below
([ADR-089](../09-architecture-decisions.md#adr-089--eviction-is-role-aware-and-grace-protected-and-co-residency-rides-the-unchanged-wire-list-so-an-older-agent-stays-correct)).
Ties break on ascending spec id — not determinism
theatre: the victim set is accumulated in a map (Go randomises map iteration
order per run) and `sort.Slice` is not stable, so without the tie-break the
same snapshot evicts different processes on different runs, a non-reproducible
failure single-run testing cannot detect.

**A recently used model is not evictable: the grace window.** `InFlight == 0`
says a process is idle this instant, not that it is finished, and a bursty
pipeline leaves its models idle between requests: a voice chat's transcription
and synthesis models both sit idle between turns, and a start that happens to
need the room must not take one of them in the gap. A process whose `last_used`
is within the grace window of now therefore counts as in use, never a victim
however hard the pressure, and when the only way to make room is such a process
the admission **waits**, exactly as it does behind a busy one (and, like it,
never returns a partial eviction list). The window is
`OP_AGENT_EVICTION_GRACE_SECONDS` (default **30**, `0` = off, at most `86400`,
env-only, [§15](#15-configuration-reference)); it is operator-owned and the
gateway never supplies it. It is applied at **one** place, `admission.evictable`,
that every rule which can name a victim asks (the pair rule, the unknown-VRAM
occupant rule and the one-shot VRAM bootstrap eviction, the per-GPU rule, the
host-RAM rule, the process limit) and by the cold-start escalation's own pick
([§6](#6-process-lifecycle)), so a rule added later inherits it. The comparison
is strict (evictable only when `now − last_used` is *greater* than the window,
so a process used exactly one window ago is still protected); a process that has
never served has a zero `last_used` and carries no protection, because the window
protects *use*, not mere residency; and a snapshot that sets a window but no
clock fails closed, with nothing evictable. `last_used` is stamped when a request
is admitted to a running spec, when one is released, and when a finished start
serves its queued waiters. The window only ever delays an eviction and never
adds one. It governs the agent's own admission eviction and nothing else:
`force_stopped`, a benchmark's stop-all, the per-spec idle timeout
(`idle_timeout_seconds`, a separate housekeeping unload) and a spec removed by
`Apply` do not consult it.

**Victims are ordered same-role first, then least recently used.** Where a
resource rule draws victims to make room (the per-GPU rule, the host-RAM rule,
the process limit), the evictable candidates are sorted by `(role == the
candidate's role ? 0 : 1, last_used ascending, spec id)` (`orderVictims`). A new
transcription model therefore evicts the idle transcription model before the
synthesis model a voice chat still needs, keeping one model of each role alive
(the role swap), and it reaches into another role only when its own kind does
not free enough, so a large model can still displace idle speech and image
models under real pressure. Both sides of the comparison are the spec's `role`
([§5.7](#57-co-residency-mode-verdicts-and-the-derived-role)) after `roleOf` has
folded an absent one into `other`; with no roles on the wire (an agent behind an
older gateway, a hand-written file-mode document) every spec is `other`, the
comparison is always "same role", and the order is exactly the plain oldest-first
it replaced. The order changes only **which** idle victim comes first, never
**whether** one is evictable. A victim the pair rule or an unknown-VRAM rule
*requires* is not chosen and is not ordered, and the final `Evict` list is
reported oldest-first, which is only the order the set is drained in.

**RAM victims are drawn host-wide, by the same rule.** A per-GPU rule evicts only
the processes that touch the contested card; the host-RAM pool (§5.2, rule 6) is
one pool for the whole host, so when the candidate's charge plus every running
process's RAM exceeds it, **any** idle process is a candidate victim — idle meaning
the same thing as everywhere else: unpinned, not still loading, nothing in flight,
outside the grace window — taken in the role-aware order above (same role first,
then **oldest `last_used`**, lowest spec id on a tie) until the sum fits.
A process an earlier rule has already queued is skipped rather than charged twice
or drawn again, and one whose RAM is unknown contributes nothing and is not drawn
(draining it would free nothing the arithmetic can count). If the idle ones cannot
make the candidate fit, the whole decision is `Wait`, never a partial list.

**A process that has not yet passed a health probe is never an eviction
victim.** "Serving no request" alone reads a still-loading process as idle,
when it is in fact the most expensive thing on the host *and* has a request
queued on it. Two concurrent requests for two models that cannot co-reside then
evict each other while loading, forever: each eviction frees the slot the other
immediately takes, no request ever progresses, and every iteration is a model
server beginning to map a model file and then being killed. It is unbounded
rather than self-limiting, because `admission_wait_timeout_seconds` bounds the
*duration* of the storm and never its rate. With the clause, each exec buys at
least one served request: the loser Waits (bounded by `startup_timeout_seconds`,
which is what actually bounds `starting`), the winner finishes loading and
serves, and only then becomes evictable. This is **not** the same guard as
`pinned`: `pinned` is permanent, while `starting` is a state every process
passes through exactly once per generation and always leaves — healthy, start
timeout, or exit. An unpinned winner that came up with no request of its own
— a `force_running` spec, or an on-demand start whose callers all left while
it loaded — is evictable the moment it is healthy, and no release follows, so a
loser with a queued request, or a pinned one, is retried when that start
finishes (below).

**A spec evicted *for* another spec's queued request gives that spec first
refusal on the freed slot.** The victim records who it was drained for, and
when its process finally exits those specs are admitted *by name* before the
victim may re-admit itself. Without it the fix above trades a busy loop for
starvation: sustained traffic for the victim's own model can keep re-taking the
slot its eviction paid for, one full model load per cycle. A bare reordering of
the two admission attempts is not sufficient, because the general wake pass
reaches the victim too, in randomised map order; only the explicit by-name step
orders the two.

Every other admission retry runs **oldest-queued-request-first**, and covers
every spec that *wants* to be up rather than only those with a queued request —
a `pinned` or `force_running` spec has no waiter at all, so a wake keyed on
"has a pending request" would leave it Stopped after a `Wait` until some
unrelated config `Apply` happened to retry it.

**The retry when a start finishes is the one exception: it covers queued
requests and pinned specs only** (`wakeAfterStart`, `manager.go`). A spec with
a queued request comes up busy unless all its callers left while it loaded,
and a pinned one is never evicted, so each exec this retry causes is for a
queued request or a pinned spec, and the retry cannot loop without traffic. A
`force_running` spec without a waiter is retried at the next release, exit or
config `Apply`: two such specs that may not run together would otherwise evict
each other at load speed, with no traffic at all. The retry runs after the
start has served its own waiters, so a start that had them is busy when it
decides, and a request queued for another spec waits for their release. An
agent before 0.8.1 runs no retry there: a request queued behind an unpinned
start without a waiter of its own waits for an unrelated release, exit or
`Apply`, and fails at its `admission_wait_timeout_seconds` if none comes
first, or waits until one comes or its caller gives up when that is `0`; a
pinned spec behind such a start stays `stopped` until one comes.

**A fresh hardware sample wakes the specs waiting on RAM, and only those.** The
host-RAM pool is built from the live available memory, so a start refused for
lack of RAM can fit on the very next sample with no release, exit or `Apply` in
between. The case that matters most is the **beneficiary of a RAM eviction**: it
is re-admitted when its victim exits, against the previous sample, which has not
yet seen the freed memory (the victim's add-back is gone from the pool while
`MemAvailable` has not yet risen), so its budget is still tight. Without a wake it
then waited for an unrelated event or its whole admission timeout. The collect
loop's `SetHostInfo` therefore posts a coalescing, non-blocking token on a
buffered(1) channel of its own — the loop samples about once a second and must
never wait on the owner, and a burst of samples is one wake — and the owner
re-asks, on its own goroutine, the specs whose last verdict was a `Wait` the RAM
pool contributed to (`Decision.WaitOnRAM`, recorded as `waitingOnRAM`) **and**
that the finished-start retry above could retry (a queued request, or pinned). The
selection is the point. Evaluating admission calls the installed VRAM measurer,
a subprocess on an NVIDIA host, so waking every queued spec on every sample would
run it once a second for as long as anything waits behind a busy neighbour; a
`force_running` spec with no waiter stays with the next release, exit or `Apply`,
for the reason the finished-start retry is narrowed. A spec that **is** waiting on
RAM costs one evaluation per sample, and nothing else is woken. A *terminal*
RAM refusal is not a waiter and is not woken: it is a report, re-evaluated every
5 s (§5.2).

**A start blocked only by the grace window is woken when the window expires, and
that wake is the owner's own.** Every other `Wait` resolves because something
happens: a release, an exit, an `Apply`, a finished start, a hardware sample. A
wait caused by grace alone is the one that resolves with nothing happening to any
process, by the mere passing of time, and nothing would wake it: the release that
stamped the victim's `last_used` fired before the window opened, the housekeeping
beat only scans and measures, and the host-sample wake re-asks RAM waiters only.
At the production admission wait of `0` it would hang until its caller gave up.
`Admit` therefore marks such a decision `WaitOnGrace`, and only when the window is
the *sole* reason: it re-runs the same admission against the same snapshot with the
window off and asks whether that would have proceeded (an `OK` or an `Evict`), so a
hard blocker, or simply too little idle room even without grace, leaves it false and
schedules nothing. The owner keeps **one** timer (`graceTimer`), armed at the
earliest `last_used + grace` among the processes currently protected plus a 5 ms
slack (the bound is strict, so a wake at the exact instant would find the victim
still protected and merely reschedule), and on firing re-asks only the specs
whose last verdict was `WaitOnGrace` **and** that the finished-start retry above
could retry (a queued request, or pinned): the same storm guard as the RAM wake, so
two `force_running` specs that may not run together cannot evict each other off a
bare timer. One timer rather than one per spec, because every such start's next
chance is the same earliest expiry. `admitAndStart` reconciles it on every path
through a deferred call (a cheap one-scan no-op when nothing is grace-blocked),
the fired handler clears the handle with `cancelTimer` so a replacement armed in
between cannot be orphaned, and `handleClose` cancels it so it never outlives the
owner. The cost is the one stated above: the start waits out the window while an
idle victim is in plain sight. A spec that waits on the matrix, a busy
neighbour, the process limit or a VRAM/RAM budget is never woken by a grace expiry.

**`Admit` never returns a partial eviction list.** If any blocker anywhere in
the pipeline is non-evictable — busy, or pinned outside the unknown-VRAM
short-circuit — the whole decision becomes `Wait` with an empty evict set,
because evicting only some blockers destroys running work for no admission gain.

If everything blocking the candidate is busy, pinned, still loading or used
within the grace window, the request **queues** and is re-evaluated on every
release, exit, config `Apply` and finished start — and, for a wait the host-RAM
pool contributed to, on every hardware sample (below), and for a wait the grace
window alone caused, when that window expires (below) — failing at the spec's
`admission_wait_timeout_seconds` with `runtime.admission_blocked`. `0` means wait
until the client disconnects — the same semantics as the gateway's
`admission_queue_timeout_seconds`, and the reason `0` must not be read as "no
wait". The timer is owner-scheduled per waiter, not a caller-side context
deadline, because only the owner resolves an upstream model name to a spec and
therefore knows which spec's timeout applies.

**Every waiter's admission timer is cancelled the moment its target enters
`starting`, and is not re-armed against the startup deadline.** Otherwise the
admission timer keeps running through the child's startup and returns
`admission_blocked` mid-start to a caller that should have been waiting out
`startup_timeout_seconds` — the classic double-counting bug where a request
fails at the shorter of two timeouts covering adjacent phases. The guard is on
`state == starting` specifically, never on "a process exists": a draining
generation also has a live process and there **no** other bound exists, so a
request queued while its spec drained would run to its HTTP context deadline
instead of getting a bounded refusal. A dying generation has been *de-admitted*,
not admitted, so its waiters are once again waiting for a slot.

**Every stop drains.** The spec moves to `draining` immediately so routing and
the loaded-models list stop selecting it, then the manager waits for in-flight
to reach zero up to the drain grace (10 s) — checked event-driven on every
request release, not by polling, so a release that brings it to zero proceeds at
once instead of waiting out the grace — then SIGTERM to the process group, then
SIGKILL after the kill grace (5 s). The startup-timeout path kills through the
same helper. State-before-signal is what keeps new requests off a process that
is about to die; a polled drain wait would silently add up to a full grace
period to every eviction.

Real model servers routinely outlast SIGTERM by seconds while finishing
in-flight generations, so the SIGKILL escalation is the path that normally ends
a child, not an exceptional one.

**No code path may remove a spec or a queued waiter without resolving that
waiter's reply channel.** Three leaks of this shape were found and fixed — a
caller's context cancelling while queued, a spec removed by `Apply`, and both
spec-deletion sites needing an explicit fail-pending with `ErrModelNotManaged`.
Each hangs a request forever with no log line and no metric; the general rule is
the only thing preventing a fourth.

### 5.5 One serialized owner

**All admission decisions run through a single goroutine — never a mutex around
scattered checks.** Computing "does it still fit" and actually starting the
process must be one indivisible operation, because two concurrent requests each
independently concluding "still fits" and both starting is the single most
severe defect available in this feature: it defeats every VRAM budget at once.

That goroutine owns every mutable field (the spec map, the upstream index, the
allowed-pair set, the applied config, the closing/stopped flags) and is reached
only through an unbuffered command channel carrying small typed commands, each
with its own buffered reply channel. There is no mutex anywhere in the manager.
Correctness arguments are therefore about command *ordering*, not lock ordering,
and any new state must be reached the same way — a mutex-guarded side field
defeats the model.

**Work that blocks belongs on a side goroutine that posts a command back**, and
the VRAM measurement is the worked example (§5.3): the owner reads the live
generation set, the subprocess runs elsewhere, and the answer arrives as an
ordinary command carrying the `*runningProc` it was taken for, so a result for
a superseded generation is discarded exactly like every other late report. That
shape is what keeps `Status()` non-blocking — a deliberate property, since the
telemetry loop reads it every second and a stalled owner makes the whole agent
look wedged. The hardware sample travels the other way by the same rule: the
collect loop **pushes** the device totals and live available RAM through an atomic
pointer (`SetHostInfo`) and a coalescing wake token, so the admission snapshot
reads a cached value, never polls hardware, and the owner loads the sample
**once** per snapshot so the VRAM and RAM budgets of one admission come from the
same sample.

The verification of an installed binary is the second worked example (§3.1.4).
Hashing a package of up to 200,000 files can take seconds, so the owner does only
the entry point's `Lstat` and the deleting mark; the walk, and on a cold cache
the hash, run on a goroutine (`requestInstalledVerify`) whose answer arrives as
`cmdInstalledVerified`. Unlike the measurement, that goroutine is not counted in
the manager's WaitGroup: a cold check cannot be cancelled and `Close` must not
wait for a multi-GB hash, so its answer is simply dropped by `postCmd` once the
owner has stopped. The instance it was asked for waits in the meantime, held
before admission with its state untouched, and the answer's wake re-asks it, so
the entry-point check that permits it runs in the same turn as its
`exec.Cmd.Start()`.

The ordering that guarantees at most one process per instance key — the spec
id `S` for instance 0, `S#k` for instance k ≥ 1 (§4.8, §6.1), so a replicable
spec runs one process per instance and never two for the same instance: inside
the owner, `admitAndStart` runs Permit → `Admit` → mark victims draining or the
target starting → `exec.Cmd.Start()` **synchronously**, and only afterwards
spawns the health-poll and exit-wait goroutines, once the new generation is
already recorded. A second concurrent attempt for the same instance key then sees
a non-nil current process and no-ops. Moving the blocking `exec.Start` off the
owner goroutine looks like an obvious latency win and silently permits two
children for one instance key.

The admission *policy* is a pure function over a snapshot —
`Admit(PolicySnapshot, Spec) Decision` has no clocks, no I/O, no goroutines, no
logging — which is why the entire rule set is exhaustively table-testable
without spawning a process. Anything that needs a clock or a syscall belongs in
the manager, not the policy.

Only request **forwarding** is concurrent; it touches in-flight counters and
never the state machine. `Status()` and `LoadedModels()` are answered on the
same command channel but interleaved with — never behind — a pending admission
or start, so the router's non-blocking endpoints stay non-blocking.

### 5.6 What a pushed config applies, and what it does not

A spec's own **launch definition** is reconciled on every push: if a
launch-affecting field of a running spec changes, its child is relaunched (see
below). The **admission arithmetic** (per-GPU budgets, co-residency,
`runtime_max_processes`) is not: it is evaluated only when a request arrives for
a spec that is **not currently running**, plus a re-attempt for queued waiters
when a release or an exit frees resources, when a changed document is applied
and when a start finishes, and nothing re-evaluates it for processes already
up. So:

| A pushed configuration change | Effect |
|---|---|
| Spec removed from the document | **Applied immediately** — the spec drains. |
| `admin_state` set to `force_stopped` | **Applied immediately** — a running child drains. |
| A **launch-affecting** field of a running spec changes (`binary`, `args`, `env`, `config_files` — the files the agent writes before the exec and the child reads at startup, so a content edit relaunches — `work_dir`, the GPU **index** set, `set_visible_devices`, `visible_devices_mode`, `listen_port`, `process_tree` (`direct` and an absent value are the same launch, [§3.9](#39-the-windows-process-tree-process_tree)), the `${API_TOKEN}` material, or `upstream_model` — which a `${MODEL}` placeholder can substitute into the command, so any change to it relaunches) | **Applied immediately** — the child drains (in-flight requests finish first, up to the drain grace) and relaunches with the new shape. A pinned/force-running child comes back at once; an on-demand one on its next request. |
| A **metadata-only** field changes (idle timeout, admission-wait timeout, `pinned`, `admin_state` `force_running`, the health/probe paths, `api_token_header` (read only by the agent's own child probes, §3.2), startup/health timeouts, the reported runtime `type`, the client-facing model name, **the spec's `role`, or a GPU row's `vram_mb` or the spec's `ram_mb`** — admission inputs (the role orders eviction), not launch inputs; the gateway pushes each demand as `max(measured, estimate)`, so a fresh measurement alone changes the document without relaunching a healthy child, and a verdict change that moves the derived role does the same) | **Applied in place** — no relaunch; the next event that needs it reads it from the stored spec (an admission-arithmetic input such as `vram_mb` or `ram_mb` binds at the next start, per the not-retroactive rule below). |
| A spec's `log_files` change (#430, [§14.9](#149-log-files)), or a change of the gateway's `runtime_log_files` declaration, which gates them (§7) | **Applied at the next generation start** — no relaunch (`sameLaunchShape` strips `LogFiles`): the child neither sees nor needs the list, which only says what the agent tails. The tailers of a running generation are not re-armed; the next start resolves the new list (`prepareLogFiles`). |
| Lowered per-GPU VRAM budget | **Not retroactive.** Binds at the next start. |
| Removed or newly forbidden co-residency pair (an explicit `forbid`, or a mode switch that closes pairs) | **Not retroactive.** Binds at the next start. |
| Lowered `runtime_max_processes` | **Not retroactive.** Binds at the next start. |

The launch-vs-metadata split is the complement of the fields the agent bakes
into the child at exec time: a change is launch-affecting unless the field is
one the agent reads live from the stored spec or only at the next start, so a
newly added spec field defaults to forcing a relaunch rather than being silently
ignored (`sameLaunchShape`, `manager.go`).

An operator who lowers a **budget** to reclaim VRAM and sees nothing happen will
conclude the setting is broken. Operator guidance: to make a tightened limit
take effect now, force-stop the running spec — which *is* applied on push — or
accept that it binds when the process next stops for another reason. (A change
to the spec's own launch definition, by contrast, relaunches on its own.)

Applying a document resets a spec's terminal or backoff state **only for specs
whose own spec document actually changed** (compared field-wise), and `Apply`
short-circuits entirely when the incoming ETag equals the applied one. A blanket
"config changed, re-evaluate everything" reset would give an operator a way to
defeat crash-loop protection by touching an unrelated spec.

The applied document's ETag is **reported upward**, so a gateway that wrote an
override can wait for the fact instead of guessing at a delay — including which
of the rows above have therefore taken effect and which are waiting for a next
start. What the acknowledgement promises, and the three cases in which an agent
acknowledges nothing, are
[§7.2](#72-the-applied-document-acknowledgement).

### 5.7 Co-residency mode, verdicts and the derived role

The pair rule (§5.2, rule 1) reads exactly one thing, the **allowed-pair list** the
agent is pushed. What that list *means* is decided gateway-side, from inputs the
agent never sees
([ADR-087](../09-architecture-decisions.md#adr-087--co-residency-is-a-per-server-mode-plus-a-tri-state-pair-verdict-opt-out-by-default-existing-servers-stay-opt-in),
[ADR-088](../09-architecture-decisions.md#adr-088--a-model-has-one-derived-role-one-value-is-both-the-editor-group-and-the-eviction-type),
[ADR-089](../09-architecture-decisions.md#adr-089--eviction-is-role-aware-and-grace-protected-and-co-residency-rides-the-unchanged-wire-list-so-an-older-agent-stays-correct)).

**The mode and the verdict.** Each `server_agent` application (so each server) has
a **co-residency mode**, `opt_out` or `opt_in`, and each unordered pair of its
mappings has at most one **explicit verdict**, `allow` or `forbid`. A pair with no
row is in the third state, *default*. The effective co-residency of a pair is the
explicit verdict when there is one, else `opt_out → allow`, `opt_in → deny`:

| Mode | Pair with no row | Pair `allow` | Pair `forbid` |
|---|---|---|---|
| `opt_out` (a new application) | allowed | allowed | **not** allowed |
| `opt_in` (every application that existed at the upgrade) | not allowed | allowed | not allowed |

A mode switch changes only the first column, so it is **lossless**: no explicit row
is read, rewritten or dropped. Storage is `applications.coresidency_mode`
(migration 99) and `agent_coresidency_rules.verdict` (migration 98, every old row
backfilled to `allow`), see
[Data Model §4](../reference/data-model.md#co-residency-mode-and-per-pair-verdicts).
Pairs are symmetric (stored once, `mapping_a_id < mapping_b_id`) and irreflexive.
The upgrade moved every existing application to `opt_in`, which is the old
behaviour exactly, so no running server changed until its operator flipped the
mode; only an application created afterwards starts `opt_out`.

**The effective list is computed, never stored, and travels on the old field.**
`AgentRuntimeConfig` builds it on every document build
(`effectiveAllowedPairs`): over the pairs of **enabled** specs only, an explicit row
decides and a pair with no row follows the mode, and every pair that comes out
allowed is *enumerated*, the `opt_out` defaults included. The result goes into the
unchanged `coresident` field (spec ids, `[][2]string`), ordered by ascending
mapping id with the spec of the lower mapping id first, which is the orientation
the old per-row translation produced, so an `opt_in` application's list is what it
was before modes existed. It is enumerated rather than signalled because of the
mixed fleet: an agent that predates modes reads only the plain list, and an
`opt_out` it could not see would degrade, on that agent, to "nothing may
co-locate". A newer agent receives the same list, so neither needs the mode or the
verdicts, which stay in the gateway database, and the runtime-config document stays
one shared, non-feature-gated document per server. Anything not unmistakably
permissive is not allowed (a mode other than `opt_out` acts as `opt_in`, a verdict
other than `allow` as `forbid`), and a failed read of the mode or of the rows fails
the whole build, so the agent keeps its last known-good document instead of acting
on a guessed mode. The price of
enumerating is that the list grows with the square of the enabled specs under
`opt_out`: 190 pairs at twenty, 4,950 at a hundred.

**The write.** The portal's co-residency document is `{mode, pairs:[{a, b,
verdict}]}`. `SetCoResidency` validates everything before any store call (mode,
every verdict, distinct ids, both ids this application's own mappings, duplicates
after canonical sorting whatever their verdicts), then writes the mode when the
request names one (an empty `mode` leaves the stored one alone) and replaces the
whole set of explicit pairs. `SetCoResidencyMode` does not bump an `updated_at`, so
the service notifies the agent itself after the writes
([ADR-028](../09-architecture-decisions.md#adr-028--runtime-config-notifications-are-gated-by-write-scope-not-by-changed-field)).
Two properties are recorded as deliberate acceptances in
[§11.4](../11-risks-and-technical-debt.md#114-deliberate-design-acceptances): the mode
and the pairs are two store writes and not one transaction, and the pairs are a
**full replace**, so a mode-only PUT erases every explicit verdict and a client
that wants to switch the mode must re-send the pairs it read. A changed pair binds
at the next start (§5.6).

**The derived role.** A model has one role, `asr`, `tts`, `image`, `embedding`,
`reranker`, `chat` or `other`, derived by `routing.DeriveRole` from the model's
capability verdicts and its effective runtime type, **first match wins**:

| # | Evidence | Role |
|---|---|---|
| 1 | `transcription` is yes | `asr` |
| 2 | `speech` is yes | `tts` |
| 3 | `image` or `image_edit` is yes | `image` |
| 4 | `embedding` is yes | `embedding` |
| 5 | `rerank` is yes | `reranker` |
| 6a | none of the above, and the type is `stable_diffusion_cpp` | `image` |
| 6b | none of the above, and the type is `vllm`, `llama_cpp`, `tgi`, `ollama` or `sglang` | `chat` |
| 7 | any chat-only capability (`vision`, `video`, `audio`, `tools`, `mtp`) is yes | `chat` |
| 8 | otherwise (a `custom` launcher with no verdicts, a bare `audio_cpp` or `sglang_omni` server, a `vllm_sr` worker, to which the gateway routes decisions only) | `other` |

Capabilities outrank the type because they are specific and the type is not (an
operator's `embedding` verdict on a `vllm` server is how that model becomes an
embedding model); a model that both transcribes and synthesises is `asr`;
`audio_cpp` and `sglang_omni` are deliberately no type fallback, because one server hosts asr, tts or chat
and the type cannot say which, and `vllm_sr` is none because the gateway routes no chat to it. `embedding` and `rerank` are capabilities of their
own, **operator-stated** on the mapping form (no probe; no reserved verdict, so a
manual `no` is selectable), and gate no route, since the gateway serves no
embeddings endpoint. The role is derived on every read and **never stored**, so a
verdict change moves it with no migration and moves the pushed document's ETag.

**One value, three carriers.** The portal's model catalog carries `ModelDTO.role`
(per name: the best-ranked role among a name's mappings, a group's best-ranked
offerable member, an alias's target); the runtime spec the portal reads and writes
carries a read-only `RuntimeSpecDTO.role` (per spec, absent from the PUT request);
and each spec in the pushed document carries `role`, derived from the **resolved**
type and one batched capability read for every enabled spec. The editor groups by
the per-spec value and the agent evicts by the pushed one, so the two cannot
diverge. On the agent the role is `runtime.Spec.Role` (`role,omitempty`), read only
through `roleOf` (trimmed, lower-cased, an empty one folded into `other`, any other
string passing through as a group of its own), and it is an admission input, never a
launch input (`sameLaunchShape` ignores it, so a role change relaunches nothing). A
hand-written file-mode spec may declare it or omit it, and the upward report echoes
it only when present.

### 5.8 Instances of one spec: siblings, burst capacity and the protected floor

Every instance (§4.8) is an ordinary occupant of its own: `RunningProc.SpecID`
is the instance key, so the self-filter, the victim set and `Decision.Evict` all
speak in instance keys, each instance's VRAM and RAM are **summed** like any
other process's, and each counts toward `max_processes`. What makes the
instances of one spec **siblings** is `RunningProc.Spec` (the base spec id) and
`Instance` (`baseOf`; a process built without them reads as its own base at
instance 0, exactly as before). Admission treats siblings differently from
unrelated specs in exactly these places
([ADR-091](../09-architecture-decisions.md#adr-091--burst-instances-take-only-free-room-surplus-instances-leave-first-and-the-highest-index-leaves-first)):

- **Co-residency by base.** Siblings always co-reside; any other pair is looked
  up as `PairKey(base(a), base(b))` (`pairAllowed`), so an instance inherits its
  spec's verdicts, and `pinnedUnknownOccupantRefusal` reads the pair the same way.
- **A sibling is never a victim** for a candidate of its own spec: evicting a warm
  copy to start a cold one is never useful.
- **Highest index leaves first.** An instance is not evictable while a sibling
  with a higher index stays running (`higherSiblingStays`; a sibling already
  queued to go no longer holds a lower one back, so one decision can evict
  `S#2`, then `S#1`). The owner keeps the same invariant for its own picks
  (`higherSiblingRuns`: idle unload in `scanIdle`, the bootstrap escalation's
  `evictOneIdleForBootstrap`), so instance 0 is always the last instance of a
  spec to go, and "instance 0 down while a sibling runs" only happens
  transiently, after a crash or a restart of instance 0.
- **Surplus first.** A running burst instance carries `RunningProc.Surplus` and is
  drawn **before every other idle victim**, ahead of the role band of
  [§5.4](#54-eviction-queueing-and-drain) (`orderVictims`): its spec keeps serving
  from a lower sibling, so it is the cheapest victim there is and never strands a
  role. Within one spec the order is then highest index first
  (`siblingsHighestFirst`, applied as a permutation after the sort because a
  comparator mixing "higher index first" with "least recently used first" is not a
  strict weak order). It changes only *which* victim goes first, never *whether*
  one may.

**Baseline and burst, by index.** `ProtectedCount` P is the larger of the
spec's `min_instances` (replicable specs only) and the one instance a `pinned` or
`force_running` spec has always kept. Instances 0 … P−1 are **protected**;
instance 0 and the protected instances are the **baseline**, admitted by every
rule above unchanged (they may evict idle neighbours and bootstrap an unknown
demand, like any spec). Every instance with k ≥ max(P, 1) is **burst** capacity
(`IsBurst`):

- **All-or-nothing and immediate.** The owner sets `PolicySnapshot.NoEvict` for a
  burst candidate, and under it `Admit` answers OK or `Decision.NoCapacity` and
  nothing else: no eviction, no queueing, no bootstrap shot spent. `NoCapacity`
  is the first case `admitAndStart` handles — it carries no reason, no wait and an
  empty eviction list, so every later case would read it as OK and start the
  process it refuses. The refusal fails every queued waiter with
  `ErrInstanceNoCapacity` (`409 runtime.instance_no_capacity`), moves no state
  (no `not_permitted`, no `pending_vram_unknown` row), and the deferred
  `retireIfSpent` removes the state the request created. The gateway then tries
  another host.
- **Protected = pinned.** A protected instance of a replicable spec — instance 0 of
  a `force_running` replicable spec included — reports `Pinned = true` to
  admission (`pinnedForAdmission`): the `min_instances` promise is worth nothing if
  an admission may evict it. A spec that never replicates keeps `spec.Pinned`
  exactly as before (a `force_running` one stays evictable as it always was).

**An instance k ≥ 1 is never admitted with an unknown demand.** Siblings run the
same model with the same arguments, so a measured sibling is the best estimate
there is:

- **As a candidate** every instance — instance 0 included, which may restart next
  to a protected, measured sibling — is charged `demandSpec`: the pushed demand
  raised to the largest **ready** measurement of any running sibling (per GPU for
  VRAM, host-wide for RAM; `siblingPeak`). *Ready* means taken after the sibling
  first passed its health probe (`readyVRAM`/`readyRAM`): a sibling still loading
  holds a fraction of the model, and inheriting that would make an unknown demand
  count as known. If the demand is still unknown, a **burst** instance is refused
  at once with `ErrInstanceDemandUnknown` (`409 runtime.instance_demand_unknown`,
  before `Admit` is even asked) and a **protected** one waits, queued, with the
  reason on its row (`waitingOnDemand`), until a sibling's ready measurement lands
  (`wantsDemandWake`). Instance 0 keeps the unknown-demand handling of §5.3 —
  something has to run first to be measured.
- **As an occupant** an instance is charged `chargeSpec`: its **own** ready figure
  when it has one (floored at the declared demand, never raised to a sibling's
  peak — two siblings measured at 3000 and 3500 MB count as 6500, not 7000), and the
  inherited sibling peak only for what it has not measured of itself yet (a
  starting instance, or a just-ready one whose RAM figure has not arrived).

To make a sibling's figure available within seconds, a start measures the new
process at its **first passing health probe** (`measureSoon`; never skipped), not
at the next 15 s beat.

**Protected instances start lowest index first.** `lowerSiblingWaiting` holds a
protected instance k ≥ 1 back — silently, with nothing evicted for it — while a
lower sibling still waits to start (stopped, or in crash backoff), whichever of
them is asked first (a crash-loop timer, a request naming `m#k`, an exit's
re-admission, the Apply start loop). A protected instance admitted ahead of a
lower sibling would keep the room it took — a sibling is never a victim and a
protected instance never idles out — so that sibling, instance 0 above all, would
stay down for as long as it ran. The wait ends the moment the lower sibling gets a
process **or is refused** (`wakeSiblingsWaitingFor`, called from the start and from
`setNotPermitted`/`setPendingVRAMUnknown`), so two instances whose retries fell due
in the wrong order still load side by side. A sibling resting at a refusal holds
nothing back: siblings are admitted against the same demand and verdicts, so the
held instance would be refused the same way, and holding it would only hide its
own verdict. Burst instances are never held for a lower sibling: they take free
room or are refused, and leave again by idle unload, so a lower sibling is kept
down only transiently (the accepted case is in
[Risks & Technical Debt §11.4](../11-risks-and-technical-debt.md#114-deliberate-design-acceptances)).

## 6. Process lifecycle

Nine states are visible per instance (one status row per instance of a spec, §6.1
and §10; a spec that never replicates has exactly one), and they are a **wire contract** — portal
badges, the SSE status stream and the e2e assertions all key on these exact
strings.

| State | What it means to an operator |
|---|---|
| `stopped` | Nothing running. May still carry a `last_error` (see below). |
| `starting` | Process up, health not yet green. The user-facing "loading". |
| `running` | Loaded and serving. The only state counted as loaded. |
| `draining` | No new requests routed; in-flight finishing before SIGTERM. |
| `backoff` | Crash-loop wait. |
| `start_failed` | Never became healthy — or never launched: the exec failed, or a config file could not be written to disk ([§3.5](#35-config-files-the-agent-writes-before-it-launches-the-child)) — or a RAM cold-start bootstrap that died of memory pressure or was never measured (below). |
| `crashed` | Died while running. |
| `pending_vram_unknown` | Cannot start because its VRAM demand is unknown and the GPU is occupied (§5.3). |
| `not_permitted` | Agent-local policy or placeholder expansion refused it — including a config file whose name or content can never be written (§3.5) — or its own demand exceeds a GPU budget — or the host-RAM pool — outright. A configuration error. |

A state transition — and every deletion of an instance's state (§6.1) — rings the manager's buffered(1) `Transitions()` doorbell,
which makes the agent take an immediate coalesced telemetry sample instead of
waiting for its tick — that is what makes a transient state such as `starting`
observable on the portal's SSE stream at all. Because the channel is buffered(1)
and bursts coalesce, the guarantee is "a sample promptly after a change", **not
one sample per transition**: a very fast start can collapse several transitions
into fewer frames, so no consumer may assume it sees every intermediate state.

**Crash backoff.** Both failure classes enter it — a crash while `running` and a
start that never became healthy — so `crashed` and `start_failed` each flip to
`backoff` in the same synchronous transition, and a status snapshot taken after
a failure normally shows `backoff`. An earlier design left `start_failed` outside
backoff so a too-short startup timeout would not force an escalating wait; that
was rejected because it left a failing start path re-`exec`ing the child on
every request with no rate limit, and never retried a pinned spec at all.

Three rules keep the backoff honest:

- **The consecutive-failure counter is reset only by a stable run** (default 60 s
  in `running`), never by a merely successful start. Clearing it on start is the
  intuitive place and quietly disables the entire escalation: every crash then
  computes the same base delay.
- **`StateBackoff` implies no live process.** Entering backoff while the child is
  still alive is both a self-contradictory status — the portal shows `backoff`
  next to a live PID for a process still holding its VRAM — and a defeated rate
  limit, because the retry is dropped whenever the delay is shorter than the
  child's time-to-die. `enterBackoff` therefore refuses while a process is live
  and records a deferred backoff the exit handler consumes, so the delay bounds
  the interval between *attempts*.
- **A spec the operator force-stopped rests at `stopped`, never `backoff`.** The
  guard is narrow on purpose: for a spec *evicted* or *idle-unloaded* while
  carrying a start failure the backoff is truthful and load-bearing, and it must
  stay in that one caller so a force-stopped spec whose child genuinely crashes
  on the way out is still reported as a crash.
- **A backoff timer must never outlive its spec.** Retry timers are in the
  manager's `WaitGroup` and `Close()` ends with `wg.Wait()`, so an orphan blocks
  agent shutdown for the whole remaining delay (up to the backoff cap, 60 s) with
  nothing left to retry. Two guards enforce it: `enterBackoff` returns early
  while closing, and the config-apply removal loop cancels the timer before
  deleting a spec.

**A cold-start bootstrap fails in two bounded ways, and neither can become a
storm
([ADR-086](../09-architecture-decisions.md#adr-086--cold-start-bootstrap-measure-first-safely-with-a-guarded-ram-start-a-one-shot-vram-eviction-and-a-bounded-failure-path)).**
A *bootstrap* is a start of a spec whose declared RAM demand is unknown (§5.3):
until a measurement has been written back and pushed, every start is one.
Everything else here — a known-demand spec, a plain crash, a bad config —
takes the crash-loop backoff above unchanged.

- **A memory-pressure death earns one evict-and-retry.** When a bootstrap's
  process exits **on its own** (not an intentional stop, not a removed spec) and
  something wants the spec up (a queued request, or pinned or `force_running`;
  evicting a neighbour for a retry nobody is waiting for is pure harm), the exit is
  classified from its **signature and its last measurement, never from free
  text**: killed by `SIGKILL` (the Linux OOM killer's signal — the agent's own
  `SIGKILL` escalation is an intentional stop and never reaches the classifier;
  Windows has no such signature and relies on the second), or a last-measured
  resident RAM of at least **90 %** of the host-RAM pool at death (a sample and a
  measurement are both needed for this one; with either missing only the signal
  can classify, the conservative direction). Such a death drain-stops **one** idle
  process (the same eligibility, grace window included, as every victim, picked
  oldest-first), records
  the failure, enters `start_failed` and the ordinary backoff and **keeps the
  queued request** for the retry. The spec's `ramBootstrapRetries` counter is
  capped at **one**: a **second** consecutive memory-pressure death evicts nothing
  further, fails the queued request and backs off. The counter is reset **only by a
  successful RAM measurement** (the bootstrap resolved), never by an exit, so a
  stuck bootstrap evicts at most one process however often it dies, while a later,
  unrelated pressure event can earn the shot again. That is what keeps it from
  becoming the fork-exec and eviction storm the starting-process clause of §5.4
  exists to prevent.
- **A healthy-but-never-measured bootstrap is failed.** Such a process holds the
  RAM-bootstrap interlock (§5.3), and with it every other RAM admission on the
  host, for as long as it stays unmeasured. After **ten** fruitless measurement
  beats (the beat is the 15 s housekeeping tick, so about two and a half minutes at
  the production cadence) the owner records
  `RAM cold-start bootstrap never produced a measurement within the bootstrap
  deadline`, fails the queued requests, terminates the process and enters backoff.
  The beat counter advances only while a RAM measurer is installed — on a host
  with none there is nothing that could resolve it and the interlock is already
  bounded by `starting` — and a real measurement resets it.

**`last_error` is cleared only by the next successful start — never by a state
change.** A spec can therefore be `stopped` and still show "last load attempt
failed, yesterday 14:32, exit code 1". That is this feature's headline case, and
clearing `last_error` on transition to `stopped` looks like tidy state hygiene
while erasing the only diagnosis an operator has for a model that quietly never
loads. It carries message, timestamp, exit code, failure count, and a bounded
stderr tail (~2 KB) — just enough to carry the one `CUDA error: out of memory`
line. Two counters mean different things and are easy to conflate in a UI:
`restarts` counts successful (re)starts after the first, while
`last_error.failures` is the consecutive-failure streak the backoff math uses.

**Idle unload** is a ticker-driven scan on the owner goroutine (15 s cadence)
that drain-stops specs which are `running`, **not pinned, not force-running**,
have a positive `idle_timeout_seconds`, zero in-flight requests, and have been
unused for at least that timeout. The exemption set and the zero-in-flight
precondition are the difference between reclaiming a GPU and killing a live
model. The scan is per instance: a protected instance (inside `min_instances`) is
exempt like a pinned spec, and an instance is skipped while a sibling with a higher
index still has a process, so a spec's instances idle out highest index first and
instance 0 last (§6.1).

**Logs are retained per spec and streamed on demand.** Each child's stdout and
stderr are captured into one in-memory record buffer per **spec** — not per
process — mutex-guarded because `os/exec` writes from two goroutines. Its tail
is what populates `last_error.stderr_tail`, and a portal log view is what makes
the agent stream it upward. Declared log files get rings of their own beside it
([§14.9](#149-log-files)), and a generation's secret values are masked before
anything is retained (§3.2). Every instance of a replicable spec writes into its
spec's one buffer, lines of instance k ≥ 1 prefixed `[#k] ` and every entry
naming its instance (§6.1). Capacity is an operator setting
(`runtime_log_buffer_bytes`, default 1 MiB; `runtime_log_buffer_total_bytes`,
default 16 MiB). Full description in [§14](#14-managed-process-logs-t3).

**Generation identity.** Every asynchronous report about a child — exited,
start-result, drain-grace expired, kill-grace expired, stable-run — is keyed on
the running-process *pointer*, not the spec id, and dropped if it does not match
the spec's current generation. Keying by spec id is the obvious choice and
produces cross-generation corruption that only appears under restart churn: a
kill timer from a dead process killing its replacement. This mirrors the
serve-generation discipline `internal/proxy` already uses. Several guards in the
manager exist for specific interleavings of that kind, and the two whose reasons
are not recoverable from the code are:

- **Whether an exit is a crash or a start failure is decided by whether that
  generation ever passed a health check**, recorded on the process record — not
  by the spec's current state. Reading the current state misclassifies a child
  that exits on its own while `draining`, losing both the exit code's meaning and
  the correct backoff. The flag is recorded *before* the draining-discard early
  return, because a generation that answered a health probe and then died before
  its drain command was dequeued must still be classified as a crash.
- **A draining generation is superseded**: the start-result handler returns
  immediately in `draining`. Its pointer-identity check cannot see a drain,
  because a drain does not swap the process pointer. Without the guard a
  SIGTERM'd process is put back into `LoadedModels()` — which feeds both
  `/running` and the authoritative `loaded_models` telemetry field — and the
  wrong state *outlives the process*, so both keep advertising a model that is
  not loaded, persistently rather than transiently.

Two more that generalise: **a spec's in-flight counter must be reset to zero in
the exit handler**, not only via `release()`, or a crash with requests in flight
leaves it permanently non-zero and the spec behaves as if pinned forever with
nothing in its status explaining why; and **a removed spec is deleted regardless
of how its process died**, because being removed is a property of the spec, not
of how the process ended — otherwise it stays in `Status()`, enters backoff,
gets restarted if pinned, and remains *routable* because the upstream index
still holds it.

`not_permitted` and `pending_vram_unknown` are neither sticky nor re-evaluated
per request: they re-evaluate at most once per spec per retry interval (5 s), and
a request inside that window gets the cached error immediately with no permit
check, no snapshot and no port grab. Both endpoints of that trade-off were tried
and rejected — sticky meant an operator who fixed a missing environment variable
saw no recovery until an unrelated config edit; unbounded re-evaluation cost a
`net.Listen`/`Close` pair per request and, for `pending_vram_unknown`, one
external `nvidia-smi` invocation per request on the serialized owner goroutine
with every other command queued behind it.

### 6.1 One lifecycle per instance

Everything above is per **instance**, not per spec: the manager's state table is
keyed by instance key (§4.8), and each instance has its own `specState` — state,
process, in-flight count, last use, failure streak and backoff, measurements,
bootstrap guards — so the lifecycle, health, drain, backoff and measurement
machinery runs per instance unchanged, and the generation-identity rule holds per
instance. An instance k ≥ 1 runs as `specForInstance(base, k)`: a copy of the
spec that differs only in identity (`ID` = `S#k`, `InstanceOf`, `Instance`), so
it gets its own admission identity and its own `${CONFIG_DIR}` and config-file
directory (`<configFilesDir>/S#k`, since config files may carry `${PORT}`), while
the port is always ephemeral (a replicable spec with a fixed `listen_port` is
demoted to non-replicable with a Warn, `sanitizeInstanceFields`, and the portal
refuses the combination) and the work dir is shared. None of `replicable`,
`min_instances`, `max_instances` is part of the launch shape, so changing them
restarts no running child.

**Where instances come from and where they go**
(`manager.go`, `applyConfig`, `ensureProtectedFloor`, `instanceForRequest`,
`retireIfSpent`):

- **Instance 0** exists for every spec, as before.
- **Protected instances 1 … P−1** are created on Apply and started like a pinned
  spec, in instance order (`sortInstanceOrder`: numerically, `S`, `S#2`, `S#10`),
  and restarted with crash backoff. The floor skips an instance whose address is
  another spec's literal upstream model (`instanceAddressHolder`): every request
  for it would reach the other spec, so it could never be reached.
- **Burst instances** are created **on demand** when an ensure names `m#k` and
  `InstanceAllowed` admits it. They are never retried after a failure: a burst
  instance that crashes or fails to start stays visible at `crashed` /
  `start_failed` (or `not_permitted`) so an operator can read why, until it is
  named again or the next Apply. The gateway's instance scaler treats such an
  index as free, so its next ensure for the spec names it again (routing never
  sends a request to it). Named again by an ensure, a `crashed` /
  `start_failed` row is retired and a fresh instance started in its place, and a
  `not_permitted` row is re-evaluated in place behind the usual rate limit; named
  by a plain request, it is retired and nothing is started (§4.8). A burst
  instance that simply has nothing left — no process, no queued request, no
  failure to show — is **retired** (its state deleted) at once, since burst
  capacity exists only while it serves. Instance 0 and protected instances are
  never retired.
- **Apply transitions.** A launch-shape change drains and relaunches every
  instance (each is reconciled against its re-derived copy, so an unchanged push
  touches none). A removed spec takes all of its instances with it. An instance
  the new push no longer allows — `replicable` turned off, `max_instances`
  lowered — or whose address is now another spec's literal model **drains and is
  removed**, its in-flight requests finishing first (bounded by the drain grace),
  never cut off mid-response. A burst instance that was protected when it crashed
  and is burst under the new push leaves its crash-loop wait. A spec pushed again
  while a removal is still draining it is desired again, so none of its instances
  is deleted on exit. `force_stopped` drains every instance; `force_running` and
  `pinned` fold into P.
- **Idle unload** applies per instance: an instance is unloaded only when it is
  not protected and **no higher-index sibling still has a process**
  (`higherSiblingRuns`), so with no `min_instances` instance 0 unloads too, last.
  A replicable spec's idle timeout is the **effective** one the gateway pushes
  (always > 0, [§9](#9-keeping-the-agent-current-the-notification-rule) and the
  derivation in [§11.11](#1111-instances-in-the-portal-and-the-effective-idle-timeout)).
- **The operator's transient stop** (`POST /stop/{model}`, `Manager.Stop`, §4.1)
  follows the same order: it drains only an instance above the protected floor
  and with no higher-index sibling that has a process, through the same
  `beginDrain`. It answers the requests already queued on the instance
  (a starting instance's ensure among them), so its exit is the ordinary clean
  stop with nothing waiting: a stopped starting instance is not started again.
  A burst instance is **retired** once its process has exited (the same
  `retireIfSpent` as after an idle unload), and instance 0 rests at `stopped`.
  Nothing is recorded that keeps it down: a request that queues on instance 0
  while it drains starts it again when it exits, and so does the next request
  for instance 0 or the next ensure for a burst instance.

**Measured startup.** At an instance's first passing health probe the owner
records `startupMS`, the wall time from that start's exec to that probe (floored
at 1 ms, 0 meaning unknown), before the transition to `running`, so the status the
transition wakes a reader for already carries it. It describes the last
successful start, not the live process, so it survives the exit. It is measured for
**every** spec, replicable or not, and reported as the status row's `startup_ms`
(§10).

**Every deletion of a state rings the transitions doorbell** (`deleteState`, used
by retirement, `removeState` and a removed state's exit): some deletions move no
state on their way — a request retiring a spent burst row, a push removing a state
with no process — and the gateway routes to the instance addresses it read off
the rows, so it must learn of a vanished row as promptly as of a changed one, not
at the next periodic sample while it keeps naming an address that is gone.

**Output goes into the spec's one buffer.** Every instance writes into the log
buffer of its **base** spec (`LogStore.newInstanceProc`); instance 0's lines are
recorded exactly as written, and every line instance k ≥ 1 writes is prefixed
`[#k] `. Every text entry and generation marker also carries the instance index
itself (`instance`, omitted for instance 0), so the portal can show one
instance's output alone without parsing the prefix back out of the text
([§14.2](#142-retention-belongs-to-the-spec-not-the-process)). The spec's log view, the gateway's watch command and `Retain` therefore
cover every instance with nothing per instance to track, a crashed burst
instance's output stays readable after its row is retired, and a spec running many
instances holds one buffer of the per-spec budget ([§14.2](#142-retention-belongs-to-the-spec-not-the-process)).

## 7. Feature negotiation

Gateway and agent negotiate by **named feature flags whose intersection decides
behaviour** — never by comparing version numbers, which are fragile under forks
and backports. A flag both sides declare is active if and only if a string-equal
name appears on both sides' lists. Not every flag is on both lists: a flag that
states a fact about one side alone need only be declared by that side, and the
other side reads it off that side's list without declaring it back (the gateway
declares `runtime_logs` and `runtime_config_ack` anyway, for completeness). Twenty-nine
are on the agent's list only, for the gateway or the portal to read off the
agent's sample (`gpu_selection`, `runtime_api_token`, `runtime_model_probe`,
`runtime_upstream_props`, `runtime_ensure`, `multipart_proxy`,
`runtime_config_files`, `runtime_voices`, `fullduplex_proxy`,
`runtime_model_params`, `runtime_ram_measurement`, `runtime_ram_accounting`,
`runtime_role_eviction`, `runtime_stop`, `runtime_exec_wsl`, `realtime_proxy`,
`runtime_gpu_main_last`, `runtime_process_tree_job`, `gpu_vendor_identity`,
`rpc_cluster_same_host`, `disk_telemetry`, `storage_role`, `storage_target`,
`runtime_installed_binaries`, `install_scripts`, `install_wsl_targets`, `mirror_serve`,
`mirror_client`, `mirror_cache_list` and `mirror_oci_ports`); four, `capability_source_sdcpp`, `capability_source_audiocpp`,
`storage_transfers` and `storage_mirror`, are on the gateway's list only and read by the agent (below); and three, `runtime_instances`,
`rpc_cluster` and `runtime_log_files`, are on **both** lists with a different fact
behind each declaration, each side reading the other's (below).
See [ADR-025](../09-architecture-decisions.md#adr-025--agent-capabilities-negotiate-by-named-feature-flags-not-versions).

| Direction | Channel |
|---|---|
| Agent → gateway | The telemetry sample's existing `capabilities` object: `{"features":["runtime_manager"]}`. Already persisted in `server_telemetry.capabilities`; no wire change; both transports carry it. |
| Gateway → agent | `GET /api/agent/v1/features`, ETag-conditional. Deliberately **not** a hello frame, so it works identically for POST and WS agents, is cacheable, and needs no connection state machine. |

Degradation is built in: an agent sending no or empty features reads as ∅ on the
gateway; a 404 on `/features` reads as ∅ on the agent (an older gateway is not a
failure — and the 404 also resets the tracked ETag, since a 404-returning server
would ignore a stale validator anyway); a transport error, unparseable body or
unexpected status returns the last known set with a nil error; unknown names are
ignored on both sides. One flag per **shipped** capability, not per plan: today
`runtime_manager` (the managed runtime itself), `runtime_logs`
([§14](#14-managed-process-logs-t3)), `runtime_config_ack`
([§7.2](#72-the-applied-document-acknowledgement)), `gpu_selection`
([§3.2](#32-placeholders-and-why-no-secret-enters-the-gateway),
[§3.3](#33-set_visible_devices-turning-the-gpu-list-into-an-enforcement)),
`Since: "0.4.0"`, `runtime_api_token`
([§3.2](#the-runtime-spec-api-token-a-deliberate-one-off-exception-to-no-secret-enters-the-gateway)),
`Since: "0.5.0"`, `runtime_model_probe` ([§3.4](#34-runtime-server-kind-and-per-kind-probe-path-derivation),
[§10](#10-runtime-status-volatile-and-a-full-snapshot-every-time)), `Since: "0.6.0"`, and
`runtime_upstream_props` ([§4.1](#41-control-routes),
[§10](#10-runtime-status-volatile-and-a-full-snapshot-every-time)), `Since: "0.7.0"`,
`runtime_ensure` ([§4.1](#41-control-routes),
[§11.9](#119-manual-runs-on-an-images-only-mapping)), `Since: "0.8.0"`,
`multipart_proxy` ([§4.2](#42-model-routing)), `Since: "0.9.0"`, and
`runtime_config_files` ([§3.5](#35-config-files-the-agent-writes-before-it-launches-the-child)), `Since: "0.10.0"`, and
`runtime_voices` ([§4.1](#41-control-routes)), `Since: "0.11.0"`, and
`fullduplex_proxy` ([§4.1](#41-control-routes)), `Since: "0.12.0"`, and
`runtime_model_params` ([§4.1](#41-control-routes)), `Since: "0.13.0"`, and
`runtime_ram_measurement` ([§5.1](#51-the-per-gpu-data-model),
[§10](#10-runtime-status-volatile-and-a-full-snapshot-every-time)), `Since: "0.14.0"`, and
`runtime_ram_accounting` ([§5.2](#52-the-three-gates)), `Since: "0.14.0"`, and
`runtime_role_eviction` ([§5.4](#54-eviction-queueing-and-drain)), `Since: "0.15.0"`, and
`runtime_instances` ([§4.8](#48-instance-addresses-and-the-in-place-model-rewrite),
[§5.8](#58-instances-of-one-spec-siblings-burst-capacity-and-the-protected-floor)), `Since: "0.16.0"`, and
`runtime_stop` ([§4.1](#41-control-routes)), `Since: "0.17.0"`, and
`rpc_cluster` ([§3.6](#36-rpc-cluster-members-and-heads)), `Since: "0.18.0"`, and
`runtime_exec_wsl` ([§3.8](#38-execution-modes-wsl2)), `Since: "0.19.0"`, and
`realtime_proxy` ([§4.5](#45-one-protocol-upgrade-the-realtime-websocket--and-what-the-rest-costs)), `Since: "0.20.0"`, and
`runtime_gpu_main_last` ([§3.2](#32-placeholders-and-why-no-secret-enters-the-gateway)) and
`runtime_process_tree_job` ([§3.9](#39-the-windows-process-tree-process_tree)), both `Since: "0.21.0"`, and
`runtime_log_files` ([§14.9](#149-log-files)), `Since: "0.26.0"`, and
`disk_telemetry` ([Storage Servers §5](storage-servers.md#5-disk-telemetry)) and
`storage_role` ([Storage Servers §8](storage-servers.md#8-the-transfer-document-and-reports)) and
`storage_target` ([Storage Servers §16](storage-servers.md#16-copy-jobs)) and
`runtime_installed_binaries` ([§3.1.4](#314-runtime_allow_installed_binaries-installed-binaries-under-the-local-opt-in),
[Storage Servers §19](storage-servers.md#19-installed-packages-and-their-deletion)),
all `Since: "0.28.0"`, and `install_scripts` and `install_wsl_targets`
([Storage Servers §20](storage-servers.md#20-install-packages-descriptor-scripts-and-snapshots)),
both `Since: "0.29.0"`, and `mirror_serve` and `mirror_client`
([Storage Mirror](storage-mirror.md#11-documents-reports-and-budgets)), both `Since: "0.30.0"`, and
`mirror_cache_list` ([Storage Mirror §3.8](storage-mirror.md#38-cache-listings)), `Since: "0.31.0"`, and
`mirror_oci_ports` ([Storage Mirror §5](storage-mirror.md#5-the-forwarder)), `Since: "0.32.0"`
— and, on the gateway's list alone, `capability_source_sdcpp` and
`capability_source_audiocpp`
([§10](#10-runtime-status-volatile-and-a-full-snapshot-every-time)), `storage_transfers` and
`storage_mirror`, which have no `Since` because the agent's registry does not carry them. The
gateway's own list is `runtime_manager`, `runtime_logs`, `runtime_config_ack`,
`capability_source_sdcpp`, `capability_source_audiocpp`, `runtime_instances`, `rpc_cluster`,
`runtime_log_files`, `storage_transfers` and `storage_mirror` (`gatewayAgentFeatures`,
`internal/gateway/agent_features.go`).

`storage_role`, `storage_target` and `storage_transfers` are the storage-server trio, and each
states a fact about one side alone. The **agent's** `storage_role` says it can act as a storage
server (serve and receive package files from its storage directories); whether a
directory is configured travels in the telemetry's `storage` block, not in the static
registry. The gateway reads it as positive evidence before it delivers a transfer
document or accepts a transfer report, and declares nothing back. The **agent's**
`storage_target` says it can act as a copy target (pull a package into its install
directories); the install directories configured travel in the sample's `install` block
(`{binaries_dir, models_dir, max_concurrent_transfers}`), the gateway derives the document's
`target` section only for an agent that declared it, and it holds the document (`503
transfers.agent_features_pending`) while an agent's declaration is not yet known. The **gateway's**
`storage_transfers` says it derives and serves the transfer document and ingests
transfer reports; the agent reads it on every `Driver.Sync` and fetches and applies
nothing while it is absent, so an older gateway never has a document applied (or a
cached one acted on) by a new agent. See
[ADR-133](../09-architecture-decisions.md#adr-133--storage-jobs-are-desired-state-entries-of-a-per-agent-transfer-document-results-are-reported-upward-never-commands).

The **agent's** `runtime_installed_binaries` says it keeps an install ledger, reports the
`installed_packages` delta and carries out installed-package deletes; it does **not** say that
installed binaries may run, which is the agent-local opt-in reported as the `install` block's
`allow_installed_binaries` (§3.1.4). The gateway reads it, together with `storage_target`, as
the precondition for the "already present" and "collision" verdicts of a copy and for accepting
an installed-package delete, and treats an agent whose declaration is not known yet as not
supporting either
([Storage Servers §19](storage-servers.md#19-installed-packages-and-their-deletion)).

The **agent's** `install_scripts` says it runs the install script of a binary package whose
`op-package.json` names one (rename onto the final path, script, seal, snapshot, digest and script
log); whether scripts may run on that host is the agent-local `install_allow_scripts`, reported as
the `install` block's `allow_scripts`. The **agent's** `install_wsl_targets` says it installs into
WSL distros through the install helper and lists its copy targets in the `install` block's
`targets`; which targets exist travels in that list. Both are static registry entries, declared
on every platform. The gateway offers a package with a script, and creates such a copy, only for an
agent that declared `install_scripts` (else `copy.scripts_unsupported`: an older agent would
install the archive and never run the script), and counts the WSL rows of the `install` block, and
names a non-native target in a copy entry, only for an agent that declared `install_wsl_targets`.
An agent that withdraws either while such a copy is waiting fails it at derivation
(`copy.scripts_unsupported`, `copy.target_not_configured`)
([Storage Servers §16.1](storage-servers.md#161-creating-copies)).

`mirror_serve`, `mirror_client` and `storage_mirror` are the storage-mirror trio
([Storage Mirror](storage-mirror.md)). Unlike every other agent feature, the agent declares the
first two **conditionally**: `mirror_serve` only while `mirror_dir` is set (it then serves the
mirror on its storage listener) and `mirror_client` only while the local opt-in `mirror_client`
is on (it then runs the forwarder). The gateway reads them as positive evidence: it derives a
storage server's `storage.mirror` section only for an agent that declared `mirror_serve` (and
holds the storage role), an AI server's `mirror` section only for one that declared
`mirror_client`, and pushes the transfer document to an agent that declared `mirror_client` even
without the storage pair. An agent **known to lack** `mirror_serve` is dropped from every
endpoint list, prefill resolver choice and fill, and its pending fills and cache deletes fail at
once; an agent whose declaration is not known yet is not treated as lacking it. A flip of either
feature pushes the agent's document, and a flip of `mirror_serve` also publishes the documents of
the AI servers routing to it. The **gateway's** `storage_mirror` says it derives the mirror
sections and ingests the report's `mirror` part; without it the agent applies no mirror section,
so an older gateway never has keys or work applied.

The **agent's** `mirror_cache_list` says this storage server answers the cache list requests of
its document (`storage.mirror.cache_lists`, answered in the report's `mirror.cache_lists`) and
deletes one exact entry (the document's `storage.mirror.cache_entry_deletes`, answered in the
report's `mirror.cache_deletes` by id). It is declared with `mirror_serve`, only while
`mirror_dir` is set. The gateway reads it as positive evidence: it accepts a cache listing
request or an exact cache delete only for an agent known to declare it
(`409 mirror.cache_list_unsupported` otherwise), sends `cache_entry_deletes` only to such an
agent, fails a queued exact delete once the agent is known to lack it, and pushes the transfer
document when it flips. An exact delete never travels in `cache_deletes`, so an older agent --
also one downgraded after the delete was queued and restarting from its cached document --
ignores it instead of running a prefix delete
([Storage Mirror §3.5](storage-mirror.md#35-cache-deletes),
[§3.8](storage-mirror.md#38-cache-listings)).

The **agent's** `mirror_oci_ports` says this AI server's forwarder gives each `oci` source of its
mirror section that carries a `port_offset` a listener of its own, on
`mirror_client_oci_base_port` plus the offset (loopback, and the docker0 bridge with container
access), reports the port or `mirror.port_unavailable` in the source's status row, and reads the
client config subset of the route sources (an `apt` source's `base_url`, an `oci` source's
`library_prefix`) for its `mirror-setup` status. It is declared with `mirror_client`, only while
the local opt-in is on. The gateway reads it as positive evidence: it puts `port_offset` and the
client config on the route sources only for an agent that declares it, so an older agent's
document is unchanged, and the AI server page's `oci_routes` show port `0` and the setup commands
carry no `--oci` without it; a flip of the feature pushes the document
([Storage Mirror §5](storage-mirror.md#5-the-forwarder), [§11](storage-mirror.md#11-documents-reports-and-budgets)).

`realtime_proxy` ([ADR-104](../09-architecture-decisions.md#adr-104--v1realtime-a-websocket-relayed-through-a-new-agent-realtimemodel-route-that-holds-the-spec-admitted-for-the-session-meters-one-usage-row-and-is-served-only-by-an-agent-that-declared-realtime_proxy)) is, like `fullduplex_proxy`, on the **agent's list
only**: the agent gates nothing on it (the route is there or not), and the gateway reads it as positive
evidence, fail-closed, before it dials `GET /realtime/{model}` (`realtimeTargetServed`). Trying the route
instead cannot work: a router without it hands the bodiless GET to the model-routed proxy, which answers
`404 runtime.model_not_managed`, the answer an unmanaged model gets too. The gateway also needs the
agent's telemetry to have arrived since it started, so right after a gateway restart a session is refused
until the agent has reported (the target is excluded and resolution runs again, ADR-104).

`runtime_instances` (#340, [ADR-090](../09-architecture-decisions.md#adr-090--model-instances-are-gateway-named-addresses-m-for-instance-0-mk-for-instance-k-and-the-agent-rewrites-the-child-model-in-place))
is the one name **both sides declare, each stating a different fact, and each
reading the OTHER side's declaration as a precondition** — so the intersection
rule above is not what decides either behaviour:

- **The agent's declaration** (`FeatureRuntimeInstances`, `Since: "0.16.0"`) says it
  runs several instances of a replicable spec and serves them as `m#k` (§4.8):
  the spec fields `replicable`/`min_instances`/`max_instances`, instance
  addressing and the model rewrite, sibling/burst/surplus admission (§5.8), and the
  `instance`/`startup_ms` status fields (§10). The gateway reads it before it ever
  expands a mapping into instance candidates, starts an instance, ramps an audio
  benchmark by instance, or pushes the instance settings: for an agent **known to
  lack it** the pushed document carries the spec with `replicable` cleared — no
  instance keys, and the stored manual idle timeout rather than the derived one
  ([§11.11](#1111-instances-in-the-portal-and-the-effective-idle-timeout)) —
  byte-for-byte the document it was before instances existed
  (`Service.specAsPushed`). A gateway that has not heard from the agent since it
  started (its features are **unknown**, not absent) holds a document that
  carries an enabled replicable spec: the runtime-config fetch answers
  `503 runtime_config.agent_features_pending` with `Retry-After` and no ETag, and
  the agent keeps the document it applied; the agent's first readable telemetry
  sample makes the declaration known, and the ingest pushes the document then.
  Serving the instance-less document instead would tear down the protected
  instances of an agent that does run them.
- **The gateway's declaration** (`runtimeInstancesFeature` in
  `gatewayAgentFeatures`) says it understands what such an agent reports — one
  status row per instance, several rows under one `spec_id`. The agent reads it
  on every `Driver.Sync` (`gatewayFeatureRuntimeInstances`) and honours a
  document's `replicable` flag **only while the gateway declares it**, in file
  mode as well as gateway mode, fail-closed: otherwise every spec runs as its one
  process (logged once per transition), and a document re-applied under the same
  ETag with only that opt-in changed is applied rather than short-circuited
  (`sameReplicableOptIn`). A gateway build without the name therefore never
  receives two rows for one spec, which it would read as one spec flapping
  between them.

Both spell the identical string, because the agent module imports nothing from the
gateway (`portal.AgentFeatureRuntimeInstances` is the gateway module's one
spelling; `TestAgentFeaturesDeclaresRuntimeInstances` pins the gateway's
declaration). Mixed fleets degrade the safe way: an agent without the feature next
to one with it gets no expansion, no `m#k`, no scale-up and its manual idle timeout;
an old gateway never sends `replicable`, so a new agent runs one instance per spec.

`gpu_selection` is declared for the **portal's** benefit, not gated by the
agent itself: the agent always honors whatever it receives — an explicit GPU
order, `visible_devices_mode`, the three device placeholders — regardless of
whether the connected gateway declares the flag back. What the flag lets the
portal do is warn *before* the fact, rather than let the operator discover it
from a misbehaving model: unlike `${MODEL}`/`${HOST_GPU_IDS}`
([§3.2](#32-placeholders-and-why-no-secret-enters-the-gateway)), which shipped
in the same release as `runtime_manager` itself so no agent that can run a
spec at all can lack them, `gpu_selection` ships two releases later
(`runtime_config_ack` was `0.3.0`), so already-deployed `0.2.0`/`0.3.0` agents
that support `runtime_manager` and genuinely lack it exist in the field. Such
an agent silently re-sorts a custom GPU order back to ascending (its
`ExpandPlaceholders` predates the order fix) and fails to launch an
`args`-mode spec (`${CUDA_DEVICES}` and friends are unknown tokens to it, so
they reach the child as literal, unparseable text — the `PORT`/`AGENT_ENV`
near-miss rule does not apply to them either, [§3.2](#32-placeholders-and-why-no-secret-enters-the-gateway)).
The portal reads `agent_features` and shows a non-blocking "agent too old"
advisory when the operator uses `args` mode or a custom (non-ascending) GPU
order against an agent that has not declared `gpu_selection` — prominent for
`args` mode, since the process will not start at all, informational for a
custom order, since the model still starts, just on the wrong cards. The
advisory never blocks Save, following the same
negotiated-away-is-never-a-silent-no-op principle as every other feature gap
in this section.
`server-agent`'s `Version` moved `0.3.0` → `0.4.0` for this one entry, MINOR
per the versioning rule in [§7.1](#71-agent-versioning) (a new name in
`agent.Features`).

`runtime_api_token` follows the same "declared for the portal's benefit"
shape as `gpu_selection`, for the same reason: an agent that does not
recognize `${API_TOKEN}` does not fail loudly, it silently passes the literal
text through as an unresolved placeholder (§3.2's exact-match rule means it
never even joins the near-miss error path), which reaches the child as a
token string that will never match what the operator intended and leaves the
mapping quietly unauthenticated or broken depending on the backend. `runtime_manager`
predates this feature by three releases (`0.2.0` → `0.5.0`), so an
already-deployed agent that manages models today but lacks `${API_TOKEN}`
support genuinely exists in the field, exactly the condition that makes a
flag worth declaring rather than assuming. **Unlike `gpu_selection`, nothing
on the gateway or portal side currently reads this flag back** — the agent
declares the fact unconditionally, but no "agent too old" advisory is wired
to it yet, so an operator who sets a `set`/`random` mode against a
sub-`0.5.0` agent gets no portal warning before the spec fails to start.
This is recorded as a known gap, not a design decision, in
[§13](#13-known-limitations-and-accepted-risks).
`server-agent`'s `Version` moved `0.4.0` → `0.5.0` for this entry, MINOR per
the same rule.

`runtime_model_probe` differs from every flag above in what it actually
gates. The agent does **not** wait for it to be declared back before
probing: a `StateRunning` child with a live loopback port is probed every
collect cycle ([§10](#10-runtime-status-volatile-and-a-full-snapshot-every-time))
purely as a function of `runtime_manager` being active — the agent gates
none of its own behavior on this flag, exactly like `gpu_selection` and
`runtime_api_token` before it. What the flag gates is entirely on the
**gateway** side: `ingestTelemetrySample` only writes a probed context size
back onto its mapping, and only sums `runtimes[]`'s active/queue into the
per-server telemetry aggregate, when the *reporting sample's own*
`capabilities` names `runtime_model_probe` — a gateway talking to an agent
that predates the flag never trusts numbers that agent never promised to
fill honestly (an old agent's `runtimes[]` entries carry the pre-feature
zero for all three fields, which must not be mistaken for "measured zero").
Unlike `gpu_selection`, nothing in the portal reads this flag back as an
"agent too old" advisory: an older agent's managed models simply show no
context size and no live per-model load on the Models catalog
([§11.7](#117-live-runtime-state-on-the-models-catalog)) rather than a
warning banner, because there is no operator action to prompt — the gap
closes itself the next time that agent is upgraded.
`server-agent`'s `Version` moved `0.5.0` → `0.6.0` for this entry, MINOR per
the same rule.

`runtime_upstream_props` is not the only entry in this registry the
**gateway** gates real behavior on, fail-closed. `runtime_manager` itself
does: each push pass (`pushRuntimeConfigPass`) returns early unless the agent
has declared it ([§9](#9-keeping-the-agent-current-the-notification-rule)). So does
`runtime_config_ack`, which decides which standard of proof a VRAM-isolation
wait may apply ([§11.6](#116-the-vram-benchmark-load-one-model-alone-and-measure-what-it-costs)).
And so does `runtime_model_probe` — not just the ingest write gate above, but
also withholding probe-derived numbers from the portal model catalog and the
runtime-model state checker for an agent that has not declared it.
`gpu_selection` and `runtime_api_token` are the true portal-informational
flags here: declared for operator visibility, with no gateway behavior
riding on either. What actually sets `runtime_upstream_props` apart is
narrower than "the gateway gates on it" — the gateway-side fail-closed gate
is this flag's ENTIRE REASON FOR EXISTING, not a secondary effect layered
onto a flag that would otherwise serve some other purpose.
The agent's router serves `GET /upstream/{model}/props` ([§4.1](#41-control-routes))
— the GET-only, allowlisted passthrough to a running managed child's
`/props` (issue #58;
[ADR-037](../09-architecture-decisions.md#adr-037--the-runtime-router-grows-a-get-only-per-model-props-passthrough-the-gateway-probes-through-it-with-the-specs-token))
— and the gateway's app-health `{model}` probe pass
([§10](#10-runtime-status-volatile-and-a-full-snapshot-every-time)) only
sends a probe down that path at an agent whose *reported* capabilities name
`runtime_upstream_props` (and, per mapping, only for a spec type that may
serve `/props`,
[§3.4](#34-runtime-server-kind-and-per-kind-probe-path-derivation)): an agent that predates the route has no
`/upstream/{model}/props` control route to answer with, so the bodiless GET
falls through to model routing (§4.2), which sees no JSON body naming a
managed model and answers `404 runtime.model_not_managed` (§4.3) — not once,
but for every such probe, forever, since nothing about that response ever
changes. The gate is therefore not an optimization but
the difference between a probe that can eventually succeed and one that
never will, exactly the reasoning `PushRuntimeConfig`'s own feature gate
already established. `server-agent`'s `Version` moved `0.6.0` → `0.7.0` for
this entry, MINOR per the same rule.

`runtime_ensure` exists for the same reason as `runtime_upstream_props`: the
gateway gates real behaviour on it, fail-closed, and that gate is its purpose.
It says the router serves `POST /ensure/{model}` (§4.1), and the gateway reads
it off the agent's sample (`s.AgentFeatures.Has(server.ID,
runtimeEnsureFeature)`) before a Load or a VRAM probe of an images-only
mapping, the only runs that use the route
([§11.9](#119-manual-runs-on-an-images-only-mapping)), and for the Models
catalog row's `load_refusal` ([§11.7](#117-live-runtime-state-on-the-models-catalog)).
Trying the route instead could not tell the two cases apart: an agent without
it answers 404 `runtime.model_not_managed` (§4.2), the same code as a model the
agent does not manage. Without the name the gateway
refuses such a run with 409 `benchmark.agent_ensure_unsupported` and sends the
agent nothing. It has no chat Load to fall back to, because the child has no
chat endpoint. The refusal also covers an agent that has not reported since the
gateway restarted, because the gateway holds the declared set in memory
(`agentFeaturesRegistry`, below), and the refusal's label says so. A newer agent
under an older gateway simply never receives the route. `server-agent`'s
`Version` moved `0.7.4` → `0.8.0` for this entry, MINOR per the same rule.

`rpc_cluster` (the RPC cluster mode, [§3.6](#36-rpc-cluster-members-and-heads)) is
the second name both sides declare, and it is read fail-closed in both directions.
**The agent's declaration** (`FeatureRPCCluster`, `Since: "0.18.0"`) says it runs
`rpc_server` members and cluster heads, serves the `/rpc/*` routes and the
`X-OP-Cluster-Start` head start, and reports `kind`, `rpc`, `cluster`,
`admission_blocked_by` and `last_error.code` (§10); the gateway reads it before it
pushes a head or a member to the agent. **The gateway's declaration** says it may
send those documents at all, and the agent reads it before it honours `kind`,
`cluster` and `rpc`: while it is absent (an older gateway, or a file-mode document)
the agent drops every `rpc_server` spec and every head, with the pairs that name
them, so a member can never start as a model and a literal `${RPC_SERVERS}` can
never reach a child. A change of the declaration in either direction applies the
same document again, and the manager takes it under an unchanged ETag because the
set of spec IDs differs (`sameSpecIDs` in `applyConfig`'s short circuit, next to
`runtime_instances`' `sameReplicableOptIn`): members and heads start once the name
is declared and drain once it is withdrawn, in file mode too, where the ETag is the
document's own `etag` and does not move with the gateway. Before agent 0.26.1 the
short circuit compared no spec IDs, so in file mode a flip took effect only at the
document's next ETag change. The withheld Warn is logged once per transition, and
the drain of `stopAll` starts that streak over (`TestDriverRPCClusterFlipUnderSameETagStartsAndDrainsMembers`,
`TestDriverWarnsRPCWithheldAgainAfterStopAll`). `server-agent`'s `Version` moved
`0.17.0` → `0.18.0` for this entry, MINOR per the same rule
(`FeatureRPCCluster`, pinned with the version by `TestFeaturesDeclareRPCCluster`).

`runtime_gpu_main_last` and `runtime_process_tree_job` (#424,
[ADR-111](../09-architecture-decisions.md#adr-111--strata-one-type-string-for-an-application-and-a-runtime-spec-a-main-last-gpu-placeholder-and-an-opt-in-windows-job-object-process-tree))
are on the agent's list alone. `runtime_gpu_main_last` says the agent resolves
`${HOST_GPU_IDS_MAIN_LAST}`; the gateway gates nothing on it, and the portal reads it to
warn, without blocking, when a spec uses the placeholder in args, env or a config file and
the agent's reported features lack it (an older agent passes the token through literally
and the child fails visibly). `runtime_process_tree_job` says the agent honours
`process_tree: job`; it is declared on **every** OS, like `runtime_exec_wsl` below, so the
gateway reads it together with the reported OS and refuses a `job` save, fail-closed, only
on evidence (§3.9). `TestFeaturesDeclareStrataFlags` pins both names and their `Since`, and
`TestStrataFeatureNames` pins the gateway's copies of the strings.

`runtime_log_files` (#430, [§14.9](#149-log-files),
[ADR-121](../09-architecture-decisions.md#adr-121--the-agent-may-read-files-the-gateway-names-under-these-rules))
says the agent tails a spec's declared `log_files` into streams of their own,
sends their file events and adds `log_file_tails` to a failed generation's
`last_error` (`FeatureRuntimeLogFiles`, `Since: "0.26.0"`). **The gateway's
declaration** of the same string (`runtimeLogFilesFeature`) says it understands the
`stream` a `runtime_log` entry carries, the file events and `log_file_tails`, and
the agent reads it fail-closed, in file mode too, like `rpc_cluster`: while it is
absent `Driver.Sync` clears every spec's `log_files` (`withoutLogFiles`), so the
agent starts no tailer, removes no file before exec and sends no file stream and
no `log_file_tails`, and an older gateway, which would relay a file's text as
process output, never receives one. The declaration is not launch-affecting: a
change of it, like an edit of `log_files`, applies at each spec's next start, and
it bypasses the ETag short-circuit like `runtime_instances`
(`sameLogFileDeclarations`); the Warn is logged once per transition. So a gateway
that stops declaring the name does not stop a running generation's tailers (that
applies at its next start), and the file history the agent already retains stays
replayable. The gateway
keeps `log_files` in the runtime document whatever the agent declares, an agent
without the name ignores the field, and the portal reads the agent's declaration
only to explain itself: the spec editor warns, without blocking the save, that the
connected agent would not tail the files, and a file tab of such an agent says
so instead of staying blank (§14.9). `TestAgentFeaturesDeclaresRuntimeLogFiles`
pins the name, its `Since` and the version;
`TestDriverWithoutRuntimeLogFilesTailsNothing` pins the agent's gate.

`gpu_vendor_identity` and `rpc_cluster_same_host` (#434, [§3.10](#310-mixed-vendor-gpu-hosts),
[ADR-122](../09-architecture-decisions.md#adr-122--mixed-vendor-gpu-hosts-vendor-index-identity-drm-fdinfo-measurement-per-spec-visibility-vulkan-ordinal-mapping-same-host-rpc-members))
are on the agent's list alone (`FeatureGPUVendorIdentity`, `FeatureRPCClusterSameHost`,
both `Since: "0.27.0"`), and the gateway gates real behaviour on both by their
literal names, never on the agent's version. `gpu_vendor_identity` says the agent
reports `vendor` on every GPU (telemetry, hardware report, runtime samples),
reports `vram_measurable` and the Vulkan mapping, accepts `vendor` on spec GPUs and
budgets (empty = the host's legacy vendor), measures per vendor and decides backend
and visibility per spec. The gateway puts a GPU row's `vendor` into the document,
and a foreign vendor's row at all, only for an agent that declares it, refuses a
save it could not deliver (`runtime_spec.gpu_vendor_unsupported`) for one known to
lack it, holds the document of one whose declaration is unknown when the document
would lose a row, and pushes the document again when a sample changes the
declaration. `rpc_cluster_same_host` says the agent tells a loopback member's own
readiness probe apart from a same-host head (the two-poll debounce of §3.6); the
gateway accepts a member on the head's server, or several members of a head on one
server, only for an agent known to declare it, and withholds such a cluster from
one known to lack it. `TestMixedVendorFeaturesAreDeclared` pins both names and
their `Since`.

`runtime_exec_wsl` (#381, [§3.8](#38-execution-modes-wsl2),
[ADR-101](../09-architecture-decisions.md#adr-101--wsl2-execution-mode-a-rootless-systemd-user-scope-cgroup-ram-and-vram-attributed-from-the-vm-worker-by-start-delta-with-the-remainder-charged))
is on the agent's list alone, and **the gateway gates real behaviour on it,
fail-closed**: it says the agent runs a spec whose `execution` block says `wsl`
inside a WSL2 distro. The agent declares it unconditionally, whatever host it runs
on (a non-Windows agent refuses such a spec through its own policy, since its
default `runtime_wsl_exe` is empty). An agent that predates it decodes the
document without error and ignores the unknown `execution` block, so it would run
the Linux binary path as a native binary; the gateway therefore builds a `wsl` spec
into an agent's document only while that agent declares the name
(`Service.agentRunsWSL`), leaves it out otherwise (with every co-residency pair that
names it), and **holds** the document with `503
runtime_config.agent_features_pending` while the declaration is not yet known since
a gateway start, as for a replicable spec. A sample that changes the declaration
pushes the document (`agent_ingest.go`). The portal reads it to offer the execution
selector and to warn that a `wsl` spec saved for an agent without it is not pushed.
It is spelled identically on both sides because the agent module imports nothing
from the gateway (`portal.AgentFeatureRuntimeExecWSL`, which
`gateway.RuntimeExecWSLFeature` aliases, is deliberately **not** in
`gatewayAgentFeatures`; `TestRuntimeExecWSLFeatureName` pins the gateway side and
`TestFeaturesDeclareRuntimeExecWSL` the agent's registry entry and its `Since`).
`server-agent`'s `Version` moved `0.18.2` → `0.19.0` for this entry, MINOR per the
same rule.

`runtime_stop` is the same shape as `runtime_ensure`: the gateway gates real
behaviour on it, fail-closed. It says the router serves `POST /stop/{model}`
(§4.1), and the gateway reads it off the agent's sample before it forwards the
portal's Stop action for an instance
([§11.11](#1111-instances-in-the-portal-and-the-effective-idle-timeout)); without
the name the action is refused and the agent is sent nothing. Trying the route
instead could not tell the two cases apart: an agent without it answers 404
`runtime.model_not_managed` (§4.2), the same code as an address the agent does not
manage. A newer agent under an older gateway simply never receives the route.
`server-agent`'s `Version` moved `0.16.0` → `0.17.0` for this entry, MINOR per the
same rule (`FeatureRuntimeStop`, pinned with the version by
`TestFeaturesDeclareRuntimeStop`).

`multipart_proxy` is the same shape as `runtime_ensure`, and it exists for the
same reason: the gateway gates real behaviour on it, fail-closed. It says the
router finds a managed child from the `model` **part** of a `multipart/form-data`
body (§4.2), and the gateway reads it off the agent's sample
(`s.AgentFeatures.Has(target.ServerID, multipartProxyFeature)`) before relaying an
**image edit** to an agent-launched model ([API Compatibility & Inference
§3.5](compatibility-and-inference.md#35-openai-images-edits)), and before relaying an
**audio transcription** to one (§3.7, where the refusal is **404
`transcription.unavailable`**, [ADR-062](../09-architecture-decisions.md#adr-062--transcription-is-multipart-in-and-json-out-on-the-shared-openai_audio-flavor-a-distinct-transcription-capability-billing-read-from-the-response-body-and-every-divergence-from-speech-keyed-on-the-endpoint)). Trying the route
instead could not tell the two cases apart: a router that predates the branch
peeks the model out of a JSON body, cannot read one out of a form, and answers
`404 runtime.model_not_managed` — the code it gives an unmanaged model. Without
the name the gateway refuses the edit with **404 `images.edit_unavailable`** and
sends the agent nothing. The gate sits after the resolve and the served-flavor
check, applies to the two **multipart** endpoints only (a generation and a speech request
are JSON, which every router serves; an external `openai_images` or `openai_audio`
target has no agent in front of it), and is
not retried against another application that could have served the model. It
shipped **before** the agent change, so no window exists in which an agent target
silently breaks. The refusal also covers an agent that has **not reported since
the gateway restarted**, and one just upgraded until its first sample under the
new version, because the gateway holds the declared set in memory
(`agentFeaturesRegistry`, below); the response says so rather than telling an
operator whose agent is already 0.9.0 to update it: an agent-launched
`stable_diffusion_cpp` child serves edits only after the agent's next telemetry
sample has declared the name, which is the restart warm-up. A newer agent under an
older gateway simply never receives a multipart request. The name is on the
agent's list alone and spelled identically on both sides, because the agent
module imports nothing from the gateway. `server-agent`'s `Version` moved
`0.8.2` → `0.9.0` for this entry, MINOR per the same rule.

`runtime_config_files` (issue #257) has the `gpu_selection` shape: declared for the
**portal's** benefit, not gated by the agent. The agent always honors the
`config_files` it receives and resolves `${CONFIG_DIR}`, whatever the gateway
declares back ([§3.5](#35-config-files-the-agent-writes-before-it-launches-the-child)). What the flag lets the portal do is warn *before* the
fact. An agent that predates it ignores the unknown `config_files` field,
launches the child with the file missing and passes `${CONFIG_DIR}` through as
literal text, and no probe can tell that apart from a spec that never asked for
a file, so the name is the only signal there is. The portal reads
`agent_features` and, **only once the operator has at least one config file in
the form** and the agent's features have been read, shows a non-blocking
"agent too old" warning naming the reported version
([§11.5](#115-what-each-remaining-tab-shows)); it never blocks Save and does not
fire for a `${CONFIG_DIR}` placed in `args` with no files. **Nothing on the
gateway reads this flag**, and it gates nothing there: unlike `runtime_ensure`
and `multipart_proxy` there is no route the gateway would otherwise send to an
agent that cannot serve it, because the document carrying `config_files` is the
one every agent already polls. `server-agent`'s `Version` moved `0.9.2` →
`0.10.0` for this entry, MINOR per the same rule.

`runtime_voices` (issue #251, [ADR-067](../09-architecture-decisions.md#adr-067--a-persistent-per-mapping-cache-first-used-for-tts-voices-fetched-while-the-model-is-loaded-change-detected-and-read-by-a-picker-and-a-fail-open-routing-filter))
has the `runtime_upstream_props` shape, not the `runtime_config_files` one: **the gateway
gates real behavior on it, fail-closed, and that gate is the flag's purpose.** It says the
router serves `GET /upstream/{model}/v1/audio/voices` (§4.1), and the gateway's agent-child
voices pass reads it off the agent's sample (`hasAgentFeature(…,
gateway.RuntimeVoicesFeature)`, `AgentFeatures.Has`) before it asks anything. An older
router never serves the voices route and answers a 404 — `runtime.upstream_endpoint_not_allowed`
from 0.7.0 on (it already has the `/upstream/` route and refuses a suffix other than `/props`),
`runtime.model_not_managed` before 0.7.0 (no `/upstream` route at all, so the GET falls
through to model routing). Either way the read cannot succeed, so the gateway sends it only
to an agent that declared `runtime_voices`; a read sent to an older one would only add a
silent no-op request each tick for as long as the model stayed loaded. A server on an
agent without the flag (or one that has not reported since a gateway restart) simply has
no cached voices, which the portal's picker handles fail-open (plain free text). The
name is on the agent's list alone, spelled identically on both sides because the agent module imports nothing from
the gateway (`gateway.RuntimeVoicesFeature` is exported for the health loop in
`cmd/gateway`, the way `RuntimeUpstreamPropsFeature` is). `server-agent`'s `Version` moved
`0.10.2` → `0.11.0` for this entry, MINOR per the same rule.

`fullduplex_proxy` (issue #266, [ADR-072](../09-architecture-decisions.md#adr-072--live-transcription-a-ticket-gated-websocket-carries-the-browsers-pcm-to-the-gateway-which-relays-it-full-duplex-through-a-new-agent-livemodel-route-and-bills-the-input-audio-it-counted-on-a-clean-end-of-input)) has the same shape as `runtime_voices` and
`multipart_proxy`: **the gateway gates real behavior on it, fail-closed, and that gate is the
flag's purpose.** It says the router serves `POST /live/{model}` (§4.1), a full-duplex relay of a
chunked request body to the child's streaming transcription endpoint. The gateway's
live-transcription gate admits an **agent-launched** target only on positive
evidence of it (`AgentFeatures.Has`, which is false for a server that has never reported, for one whose
last sample lacked the name, and for a nil registry) and refuses the rest with
`409 transcription.live_agent_unsupported`, both at the portal's ticket endpoint and at the bearer
`/v1/audio/transcriptions/live` (they share the one gate, [ADR-073](../09-architecture-decisions.md#adr-073--portal-live-transcription-loops-back-through-the-public-v1audiotranscriptionslive-one-canonical-relay-that-resolves-admits-guards-and-bills-once)); a direct `audio_cpp` target has no router in front of
it and is exempt. Trying the route instead is not an option, because a router without it answers `404`
for `/live/{model}`, the same status it answers an unmanaged model with. The flag gates nothing on the
agent, which needs no permission to serve a route it carries. The name is on the agent's list
alone and spelled identically on both sides (`fullduplexProxyFeature` in
`internal/gateway/agent_features.go`, pinned by `TestFullduplexProxyFeatureName`, and the agent's own
registry entry by `TestFeaturesDeclareFullduplexProxy`), since the agent module imports nothing from the
gateway. `server-agent`'s `Version` moved `0.11.1` → `0.12.0` for this entry, MINOR per the same rule.

`runtime_model_params` (issue #282, [ADR-074](../09-architecture-decisions.md#adr-074--portal-speech-language-a-per-thread-composer-control-injected-as-a-top-level-language-gated-by-a-cached-include_params-fact-with-a-fail-closed-agent-v1models-passthrough)) has
the `runtime_voices` shape: **the gateway gates real behavior on it, fail-closed, and that gate is
the flag's purpose.** It says the router serves `GET /upstream/{model}/v1/models` (§4.1), the
read-only, never-start read of a running audio.cpp child's model listing that relays the inbound
query, so `?include_params=true` reaches the child and the listing carries each model's declared
request params. The gateway's agent-child speech-language pull, which `probeAgentVoices` folds into
its voices loop (`fetchAndCacheSpeechParams`), reads the flag off the agent's sample
(`hasAgentFeature(…, gateway.RuntimeModelParamsFeature)`, `AgentFeatures.Has`) before it asks
anything, and it checks this flag **on its own, not under `runtime_voices`**: an older router can
serve the voices route and still answer `404 runtime.upstream_endpoint_not_allowed` for `/v1/models`
(a router from 0.7.0 on; `runtime.model_not_managed` before it), so the read cannot succeed there and
would only add a silent no-op request per eligible mapping each tick. (The registry is append-only,
so `runtime_model_params` implies `runtime_voices`, and the pull never applies where the voices pass
is not already running.) A server on an agent without the flag (or one that has not reported since a
gateway restart) simply has no cached speech-language fact, which the portal reads as unknown and
offers no language control for. The flag gates nothing on the agent. The name is on the agent's list
alone, spelled identically on both sides because the agent module imports nothing from the gateway
(`gateway.RuntimeModelParamsFeature` is exported for the health loop in `cmd/gateway`, as
`RuntimeVoicesFeature` is, and is deliberately **not** in `gatewayAgentFeatures`;
`TestRuntimeModelParamsFeatureName` pins this side, the agent's registry entry
`TestFeaturesDeclareRuntimeModelParams`).
`server-agent`'s `Version` moved `0.12.0` → `0.13.0` for this entry, MINOR per the same rule.

`runtime_ram_measurement` and `runtime_ram_accounting`
([ADR-085](../09-architecture-decisions.md#adr-085--ram-is-a-co-equal-host-scoped-admission-axis-one-host-wide-pool-on-live-available-memory))
are the two halves of one change and both have the `gpu_selection`/`runtime_api_token`
shape, **declared for the gateway's and the portal's benefit and gating nothing on
the agent**: the agent always measures what it can read and always accounts for the
`ram_mb` it receives, whether or not anything has declared the names back.
`runtime_ram_measurement` says the agent reports each managed child's resident RAM
as the sample's spec-level `ram_measured_mb` (§10). An older agent sends no such key,
which no probe can tell apart from a spec with no process, so the name is the only
evidence that an absent figure means "this agent does not report it" rather than
"not running"; and because an *unmeasured* spec also omits it (`omitempty`, `0` is
unknown), the flag says the agent **can** report it, not that every spec carries one.
`runtime_ram_accounting` says the agent receives each spec's host-RAM demand as the
runtime-config document's spec-level `ram_mb` and honours it in admission. An older
agent decodes the document without error and **silently ignores** the unknown key,
which no probe of the agent can tell apart from one that accounts for it, so the
name is the only evidence that a pushed RAM demand is enforced rather than dropped.
Both are on the agent's list alone and spelled identically on both sides because the
agent module imports nothing from the gateway (`gateway.RuntimeRAMMeasurementFeature`
and `gateway.RuntimeRAMAccountingFeature` are exported for the portal service, as
`RuntimeModelParamsFeature` is, and are deliberately **not** in
`gatewayAgentFeatures`; `TestRuntimeRAMMeasurementFeatureName` and
`TestRuntimeRAMAccountingFeatureName` pin the gateway side, and the agent's registry
entries `TestFeaturesDeclareRuntimeRAMMeasurement` and
`TestFeaturesDeclareRuntimeRAMAccounting`). **Nothing on the gateway or portal reads
either name yet**, the same recorded gap as `runtime_api_token` (§13): no "agent too
old" advisory is wired to them. Both carry `Since: "0.14.0"` and there was **one**
bump for the change, `server-agent`'s `Version` `0.13.0` → `0.14.0`, MINOR per the
same rule — the second flag does not move it again, because a bump is per shipped
change.

`runtime_role_eviction`
([ADR-089](../09-architecture-decisions.md#adr-089--eviction-is-role-aware-and-grace-protected-and-co-residency-rides-the-unchanged-wire-list-so-an-older-agent-stays-correct))
is the third agent-only name of this
shape and, like the RAM pair, **gates nothing on either side**: it is declared for
the portal's visibility, to say that a connected agent captures each spec's pushed
`role` and keeps a recently used model off the eviction victim list
([§5.4](#54-eviction-queueing-and-drain)). It could gate nothing without costing
something real, because everything it concerns degrades safely without it: the
`role` is an additive field an older agent ignores (it keeps least-recently-used
eviction, never an OOM), the grace window is the agent's own local setting and
not wire at all, and co-residency rides the existing `coresident` list in its
unchanged shape, so **the runtime-config document stays one shared,
non-feature-aware document per server**. That is the point of declaring it for
visibility and not for negotiation: a feature-gated document would need a second
shape per agent. It is on the agent's list alone, spelled identically on both sides
because the agent module imports nothing from the gateway
(`gateway.RuntimeRoleEvictionFeature` is exported for the portal service, as the
RAM names are, and is deliberately **not** in `gatewayAgentFeatures`;
`TestRuntimeRoleEvictionFeatureName` pins the gateway side and the agent's registry
entry `TestFeaturesDeclareRuntimeRoleEviction`). **Nothing on the gateway or portal
reads it yet**, the same recorded gap as the RAM names (§13).

`runtime_logs` is negotiated in the opposite direction from `runtime_manager`,
and the asymmetry is worth stating because it looks like an oversight otherwise.
`runtime_manager` is checked by the AGENT: it manages nothing unless the gateway
declares the flag. `runtime_logs` is checked by the GATEWAY, against what the
agent declared, and it gates nothing the agent does — an agent needs no
permission to answer a command it was sent, and an agent that does not
understand the command discards it harmlessly. What it gates is the PORTAL's
honesty: a log view on a server whose agent lacks the flag says "update the
agent" instead of showing a window that will never fill. The frame itself is
sent unconditionally, because feature-gating the send would silently skip the
first connection of a freshly started agent, whose declared features are not yet
known.

`capability_source_sdcpp` is a third shape: a flag on the **gateway's** list
only, checked by the agent, which does not declare it back. It states a fact
about the gateway alone — its capability ingest accepts the `sdcpp_capabilities`
source, for the `image` row only (`rowSource`; [Telemetry, Usage Analytics &
Observability
§8.4.3](telemetry-usage-observability.md#843-running-connections-active-requests)).
The agent reads it through the same `/features` client the runtime driver uses,
before it probes a `stable_diffusion_cpp` child's `/sdcpp/v1/capabilities` and
before it sends a verdict cached from one (`gatewayDeclares`, bounded by the
collect timeout like every per-child call). It keeps the answer for 30 s,
shared by every such child, so it asks at most twice a minute. While the name
is missing it probes and caches nothing for that child and withholds what it
had cached ([§10](#10-runtime-status-volatile-and-a-full-snapshot-every-time)),
because a gateway that predates the source would void the capability pass of
every such sample. The gateway is the side that must accept the source, so the
gateway is the side that declares it. Nothing on the gateway waits on the agent
for it: an agent that predates the probe never sends the source, a mapping it
serves keeps whatever `image` verdict it had, and no gateway path has a
fallback to choose — so an agent-side name would gate nothing, and
`agent.Features` gained no entry for it.

`capability_source_audiocpp` (issue #255) is the second flag of that shape, and the two
are independent facts, not one: it states that the gateway's capability ingest accepts the
`audiocpp_models` source, for the `speech`, `transcription`, `transcription_streaming`,
`speech_clone` and `speech_streaming`
rows only (the last three added on this same source with no new flag — transcription streaming by agent 0.9.2, issue #262,
[ADR-065](../09-architecture-decisions.md#adr-065--streaming-transcription-the-gateway-relays-the-sse-for-a-streaming-model-gated-by-a-transcription_streaming-verdict-with-a-retry-buffered-on-500-safety-net-bills-the-streamed-call-from-the-wav-header-and-the-portal-chat-run-streams-the-transcript), `speech_clone` by agent 0.10.1, issue #252,
[ADR-063](../09-architecture-decisions.md#adr-063--speech-in-the-portal-chat-is-a-third-run-kind-the-model-is-the-affordance-the-run-reuses-the-speech-endpoint-over-loopback-and-the-wav-lives-in-chat_blobs),
and `speech_streaming` by agent 0.11.1, issue #263,
[ADR-068](../09-architecture-decisions.md#adr-068--streaming-speech-synthesis-the-gateway-relays-the-pcm-stream-of-a-streaming-model-meters-it-from-the-bytes-it-relayed-audio_bytes-or-audio_second-over-a-benchmark-learned-byte-rate-and-the-portal-composer-plays-it-as-it-arrives)). The agent reads
it before it probes an `audio_cpp` child's `/v1/models` and before it sends a verdict
cached from one, with the same 30 s memo and the same rule that while the name is missing
nothing is probed or cached for that child. Declaring one name opens nothing for the
other: a gateway build can accept one source and not the other, and the agent must not
send a source its gateway would drop.

**Negotiation is continuous, not decided at boot.** The manager, config source
and driver are constructed unconditionally with no startup-blocking probe, and
every driver `Sync` re-decides whether the gateway currently declares the flag.
A boot-time-only probe produces a silently feature-less agent after any gateway
restart that overlaps an agent restart, with no error anywhere.

Because of that, **every consumer must gate on *active*, not on the driver
existing.** Two distinct failures follow from getting this wrong: the telemetry
sample's `loaded_models` override would let a constructed-but-never-negotiated
driver wipe the real model-status scraper's list with an empty one; and the
periodic report resend, which runs from the system-report ticker outside any
sync cycle, would POST a file-mode agent's runtime-config report to a gateway
that never asked for it — the exact data exposure the gate exists to prevent.

A `nil` `Deps.RuntimeDriver` is a **complete no-op**: no ticker, no wake, and no
`runtimes` key in the sample at all — the same invariant `Deps.ProxyDriver`
carries, pinned by a test asserting the marshalled sample JSON never contains
the substring `"runtimes"`.

Two implementation notes that are easy to reverse:

- The intersection lives in `server-agent/internal/runtime`;
  `internal/agent` only *declares* features. `internal/runtime` cannot import
  `internal/agent` without an import cycle, so a helper on the declaring side has
  no possible production caller.
- **Do not put `agent_version` inside the `capabilities` object.** It was
  specified in the design and removed during implementation: the version already
  rides on every sample as the top-level `agent_version`, which is what the
  gateway persists and the portal renders, and the gateway's parser reads nothing
  but `features`. Reintroducing it creates a second, silently-ignored version
  channel — and it is what keeps a version bump a one-place edit (§7.1).

**Visibility is mandatory when negotiation goes the other way.** When a runtime
configuration exists in the gateway but the agent has not declared
`runtime_manager`, the server's agent panel and the runtime admin must say so
explicitly — reported version, declared features, active features, and what the
gateway wanted that the agent cannot do. A negotiated-away feature is never a
silent no-op. The same principle covers gateway-side specs on a file-mode
server, which the portal marks explicitly as ineffective (§8.2).

What actually happens when an agent reports an empty capabilities blob is
narrower than it looks, and the naive reading ("the models stop") is wrong:
push immediacy is lost, because `PushRuntimeConfig` is feature-gated while the
agent's config *poll* is not; and the portal DTO carries `agent_features: []`,
which makes the feature-mismatch banner misattribute an unrelated silent runtime
to "the agent is too old". Managed processes keep running, because the agent's
own active flag is computed against the **gateway's** declared list. Those two
consequences are why the capabilities payload is marshalled once at package init
by a function that **panics** on failure rather than falling back to `{}` per
sample: the panic runs on every process start and in every test binary touching
the package, so a payload made unmarshalable by a later edit fails immediately
and identically everywhere.

The gateway derives **two independent** per-agent feature lists from the same
wire field, and "the derived set" is ambiguous: `agentFeaturesRegistry` (fed by
`internal/gateway/agent_ingest.go`, and read through `Has` by every gateway-side
feature gate — `PushRuntimeConfig`, the VRAM benchmark, the Load run, the model
catalog's probe fields and load refusal, the resolver's runtime-model state
checker, the log view and the app-health `{model}` probe pass), and
`internal/portal/service_runtime.go`'s own parse, which feeds the portal
DTO's `agent_features` and hence the mismatch banner. Same field, separate
state, separate consumers. The duplication is not a DRY violation:
`internal/portal` may not import `internal/gateway` (see
[Architecture Tests](architecture-tests.md)).

### 7.1 Agent versioning

`agent.Version` (`server-agent/internal/agent/agent.go`) is bumped **per shipped
change**: MINOR for a new feature flag, PATCH otherwise. A registry in
`internal/agent/features.go` holds `{Name, Since}` per flag, and a guard test
asserts valid SemVer, `Since ≤ Version`, uniqueness and snake_case names — so
forgetting the bump when adding a flag fails a test.

Its honest limit, stated rather than faked: a forgotten PATCH bump after a plain
bugfix is **not** machine-detectable, because the guard has no external signal
for what changed. That half stays a process rule in
[`AGENTS.md`](../../../AGENTS.md).

**A PATCH precedent worth naming, because the change was large and the bump
was still PATCH: `0.7.0` → `0.7.1` for the Ollama probes (issue #54).** That
change gave the agent a second capability probe (`POST /api/show`), fixed the
`ollama` context probe's verb, put the model into both per-child cache keys
and added a `source` field to the capability sample — and added **no**
`Features` entry, so the rule makes it PATCH. The test asserts `Since ≤
Version`, which cannot object; what decides it is what a flag is FOR. A
feature name exists so a gateway can tell "this binary will never answer"
from "the answer is still coming", and nothing waits on any of the above: the
`source` field is additive and its absence keeps the gateway's historical
default, while an older agent asked to probe an Ollama child GETs `/props`,
receives a `404`, reports no verdicts and therefore writes no rows at all.
There is nothing to gate and nothing to wait for. Note also that
`runtime_upstream_props`' own `Since` stayed `"0.7.0"`: a `Since` records the
version a feature SHIPPED in, and it does not follow `Version`.

**`0.7.3` → `0.7.4` (issue #154) is PATCH too, although a flag exists this
time.** That change gave the agent a third capability probe
(`/sdcpp/v1/capabilities` for a `stable_diffusion_cpp` child) and a third
`source` value, and it is gated on a feature name, `capability_source_sdcpp`
(§7) — but the name is on the **gateway's** list, not in `agent.Features`,
which gained nothing. The rule counts entries in the agent's own registry, so
it makes the bump PATCH, and what a flag is FOR agrees: the gateway is the side
that must accept the new source, so the agent waits on the gateway's name, and
nothing on the gateway waits on the agent.

**`0.7.4` → `0.8.0` (issue #161) is MINOR, the plain case the rule names.**
`agent.Features` gained `runtime_ensure` for the router's `POST /ensure/{model}`
(§4.1), and the gateway waits on that name before it sends the route (§7). The
version assertion lives in `TestFeaturesDeclareRuntimeEnsure`, beside the
newest feature, and `runtime_upstream_props`' `Since` stays `"0.7.0"`.

**`0.8.2` → `0.9.0` (issue #69, image edit) is MINOR for the same plain reason,
and the reason matters more than the request shape.** `agent.Features` gained
`multipart_proxy` for the router's multipart model peek (§4.2), and the gateway
waits on that name before it relays an edit (§7). The changed request shape
alone — a body the router now reads differently — would have been PATCH; it is
the **flag** the rule counts. The bump is one for the whole branch, made when the
agent change landed, however many commits it spans, and the version assertion
moved to `TestFeaturesDeclareMultipartProxy` beside the newest feature
(`runtime_ensure`'s test keeps its own presence and `Since` check).

**`0.9.0` → `0.9.1` (issue #255) is PATCH, on the `0.7.3` → `0.7.4` precedent.** The agent
gained a fourth capability probe (`/v1/models` for an `audio_cpp` child) and a fourth
`source` value, `audiocpp_models`, gated on a name on the **gateway's** list,
`capability_source_audiocpp` (§7). `agent.Features` gained nothing, so the rule makes it
PATCH, and what a flag is FOR agrees: the gateway is the side that must accept the source,
so the agent waits on the gateway's name and nothing on the gateway waits on the agent.
The bump is one for the whole branch, made when the agent change landed.

**`0.9.1` → `0.9.2` (issue #262, streaming transcription) is PATCH, on the same
precedent.** The agent's `audio_cpp` collector now decodes the per-model `mode` field of
`/v1/models` (beside the `task` it already read) and emits **one more verdict name on the
existing `audiocpp_models` source**, `transcription_streaming` (`yes` for `mode=streaming`,
and only for an ASR model), under the already-declared `capability_source_audiocpp`.
`agent.Features` gained nothing — an absent verdict already means the gateway buffers, so a
flag would gate nothing (§7, [ADR-025](../09-architecture-decisions.md#adr-025--agent-capabilities-negotiate-by-named-feature-flags-not-versions)) — so the rule makes it PATCH, and
the `Version` pin test moved to `0.9.2` (and has since moved on, below). An older agent that omits the verdict degrades
cleanly to the gateway's buffered path, which is why there is no hard version dependency
([ADR-065](../09-architecture-decisions.md#adr-065--streaming-transcription-the-gateway-relays-the-sse-for-a-streaming-model-gated-by-a-transcription_streaming-verdict-with-a-retry-buffered-on-500-safety-net-bills-the-streamed-call-from-the-wav-header-and-the-portal-chat-run-streams-the-transcript)).

**`0.9.2` → `0.10.0` (issue #257, agent config files) is MINOR, the plain case
again.** `agent.Features` gained `runtime_config_files` for the `config_files`
facet and the `${CONFIG_DIR}` placeholder ([§3.5](#35-config-files-the-agent-writes-before-it-launches-the-child)), and the portal waits on
that name before it stops warning (§7). The bump is **one for the whole branch**
— the agent's write step, the placeholder, the `config_files_dir` setting and the
file-mode content redaction all ship in it, however many commits that spans —
and the `Version` assertion moved to `TestFeaturesDeclareRuntimeConfigFiles`,
beside the newest feature (`multipart_proxy`'s test keeps its own presence and
`Since` check, and its `Since` stays `"0.9.0"`)
([ADR-066](../09-architecture-decisions.md#adr-066--agent-provisioned-config-files-one-child-per-spec-a-0n-config-files-facet-written-to-an-agent-owned-directory-a-config_dir-placeholder-and-non-secret-content-only)).

**`0.10.0` → `0.10.1` (issue #252, clone-model chat exclusion) is PATCH, on the same
precedent.** The agent's `audio_cpp` collector emits **one more verdict name on the existing
`audiocpp_models` source**, `speech_clone`, derived from the per-model `task` it already reads
(`yes` for `clon`, `no` for `tts`, and only for a speech model), under the already-declared
`capability_source_audiocpp`. `agent.Features` gained nothing — the verdict refines the chat
picker, gates no route, and an absent one is fail-open (the model stays offered), so a flag
would gate nothing — so the rule makes it PATCH, and the `Version` pin moves to `0.10.1`.
Like the audio bumps before it, there is **no feature flag gating the verdict**, so an
0.10.1 agent talking to a gateway that predates this change has its `speech_clone` rows dropped
with a Warn on each sample (it is not on that older gateway's `audioCppProbeCapabilities`):
the same mixed-fleet fact as the earlier audio verdicts, so the operator rule is "upgrade the gateway first"
([ADR-063](../09-architecture-decisions.md#adr-063--speech-in-the-portal-chat-is-a-third-run-kind-the-model-is-the-affordance-the-run-reuses-the-speech-endpoint-over-loopback-and-the-wav-lives-in-chat_blobs)).

**`0.10.1` → `0.10.2` (issue #272 prerequisite, the clon-task spelling fix) is PATCH.**
The collector matched the task string `clone`, but audio.cpp spells it `clon` (its load API
rejects `clone` and `/v1/models` reports `clon`, verified against v0.9.1), so a clon child
fell to the "any other task" branch and was reported `(speech, no)` — refused everywhere —
and its `speech_clone` verdict never fired. Correcting the string to `clon` changes what the
agent reports for a clon child, which the gateway observes, so the rule makes it a PATCH:
`agent.Features` gains nothing and the wire shape is unchanged (the same open-vocabulary
verdict on the same source, only the task string it keys on is corrected). The `Version`
pin moves to `0.10.2` ([ADR-061](../09-architecture-decisions.md#adr-061--speech-is-the-second-endpoint-on-the-capability-gate-a-distinct-speech-capability-a-coarse-openai_audio-flavor-the-audio_cpp-kind-and-a-binary-relay-that-serves-wav-only) (d) correction note).

**`0.10.2` → `0.11.0` (issue #251, the audio.cpp voices route) is MINOR, the plain case
once more.** `agent.Features` gained `runtime_voices` for the router's
`GET /upstream/{model}/v1/audio/voices` ([§4.1](#41-control-routes)), a new observable
router behavior that the gateway's agent-child voices pass gates on, fail-closed
([§7](#7-feature-negotiation)). The bump is **one for the whole branch** — the route, the
per-endpoint `forwardQuery` allowlist refactor of `/upstream`, and the flag all ship in it —
and the `Version` assertion moved to the newest feature's test beside
`TestFeaturesDeclareRuntimeConfigFiles` (that test keeps its own presence and `Since` check,
and its `Since` stays `"0.10.0"`). Like the audio bumps before it, an older gateway that does
not know the name simply never asks, and an agent older than 0.11.0 is never asked by a newer
gateway, so there is no mixed-fleet hazard
([ADR-067](../09-architecture-decisions.md#adr-067--a-persistent-per-mapping-cache-first-used-for-tts-voices-fetched-while-the-model-is-loaded-change-detected-and-read-by-a-picker-and-a-fail-open-routing-filter)).

**`0.11.0` → `0.11.1` (issue #263, streaming speech synthesis) is PATCH, on the same
precedent.** The agent's `audio_cpp` collector decodes the per-model `mode` field of
`/v1/models` for a **speech** model (`tts` or `clon`, where 0.9.2 read it for an ASR one) and emits
**one more verdict name on the existing `audiocpp_models` source**, `speech_streaming` (`yes` for
`mode=streaming`, `no` for `offline`, nothing for any other mode, and only beside a `speech` yes),
under the already-declared `capability_source_audiocpp`, cached with the other verdicts of the same
document. `agent.Features` gained nothing — an absent verdict already means the gateway answers the
buffered one-shot WAV, so a flag would gate nothing (§7,
[ADR-025](../09-architecture-decisions.md#adr-025--agent-capabilities-negotiate-by-named-feature-flags-not-versions))
— and no wire shape changed, so the rule makes it PATCH and the `Version` pin moves to `0.11.1`.
Like the audio bumps before it there is no flag gating the verdict, so a 0.11.1 agent talking to a
gateway that predates it has its `speech_streaming` rows dropped with a Warn on each sample (the
name is not on that older gateway's `audioCppProbeCapabilities`): the operator rule is "upgrade the
gateway first", and an older agent that omits the verdict degrades to the buffered path, so there
is no hard version dependency
([ADR-068](../09-architecture-decisions.md#adr-068--streaming-speech-synthesis-the-gateway-relays-the-pcm-stream-of-a-streaming-model-meters-it-from-the-bytes-it-relayed-audio_bytes-or-audio_second-over-a-benchmark-learned-byte-rate-and-the-portal-composer-plays-it-as-it-arrives)).

**`0.11.1` → `0.12.0` (issue #266, live transcription) is MINOR, the plain case once more.**
`agent.Features` gained `fullduplex_proxy` for the router's `POST /live/{model}`
([§4.1](#41-control-routes)), a new observable router behavior that the gateway's live-transcription
gate (the portal's ticket endpoint and the bearer `/v1/audio/transcriptions/live`) checks, fail-closed ([§7](#7-feature-negotiation)). The bump is **one for the
whole branch**: the route, the flag and the version pin ship together, and the `Version` assertion
moved to the newest feature's test, `TestFeaturesDeclareFullduplexProxy`, beside
`TestFeaturesDeclareRuntimeVoices` (which keeps its own presence and `Since` check, `"0.11.0"`).
There is no mixed-fleet hazard: a gateway that predates the name never asks, and an agent older
than 0.12.0 is never sent a live session by a newer gateway, only refused at the gate
([ADR-072](../09-architecture-decisions.md#adr-072--live-transcription-a-ticket-gated-websocket-carries-the-browsers-pcm-to-the-gateway-which-relays-it-full-duplex-through-a-new-agent-livemodel-route-and-bills-the-input-audio-it-counted-on-a-clean-end-of-input)).

**`0.12.0` → `0.13.0` (issue #282, the portal speech language) is MINOR, the plain case once
more.** `agent.Features` gained `runtime_model_params` for the router's
`GET /upstream/{model}/v1/models` ([§4.1](#41-control-routes)), a new observable router behavior
that the gateway's agent-child speech-language pull gates on, fail-closed
([§7](#7-feature-negotiation)). The bump is **one for the whole branch**: the allowlist entry (with
`forwardQuery`, so the `include_params` query reaches the child), the flag and the version pin ship
together, and the `Version` assertion moved to the newest feature's test,
`TestFeaturesDeclareRuntimeModelParams`, beside `TestFeaturesDeclareFullduplexProxy` (which keeps
its own presence and `Since` check, `"0.12.0"`).
The agent's collector, telemetry sample and ingest are unchanged: the agent only gained a route.
There is no mixed-fleet hazard: a gateway that predates the name never asks, and an agent older than
0.13.0 is never asked by a newer gateway, so its servers simply carry no language fact
([ADR-074](../09-architecture-decisions.md#adr-074--portal-speech-language-a-per-thread-composer-control-injected-as-a-top-level-language-gated-by-a-cached-include_params-fact-with-a-fail-closed-agent-v1models-passthrough)).

**`0.13.0` → `0.14.0` (host-RAM accounting) is MINOR, and it is one bump for two
flags.** `agent.Features` gained `runtime_ram_measurement` and
`runtime_ram_accounting` ([§7](#7-feature-negotiation)), and the same change altered
what the agent does in ways an operator observes: it samples the host's available RAM
(`mem_available_bytes` on the sample's host block, read by the agent itself and not
ingested by the gateway), derives each GPU's VRAM budget from the device total
([ADR-083](../09-architecture-decisions.md#adr-083--resource-accounting-is-on-by-default-vram-budgets-auto-detect-from-device-totals-and-an-operator-budget-overrides)),
measures each child's resident RAM, accounts for the pushed `ram_mb`, and runs the
cold-start bootstrap and its failure handling
([ADR-086](../09-architecture-decisions.md#adr-086--cold-start-bootstrap-measure-first-safely-with-a-guarded-ram-start-a-one-shot-vram-eviction-and-a-bounded-failure-path)).
It also gained three env-only settings (`OP_AGENT_VRAM_HEADROOM_MB`,
`OP_AGENT_HOST_RAM_RESERVE_MB`, `OP_AGENT_RAM_BOOTSTRAP_GUESS_MB`). The bump is **one
for the whole change**: the second flag declares `Since: "0.14.0"` rather than a newer
version, and the `Version` assertion lives in the newest feature's test,
`TestFeaturesDeclareRuntimeRAMAccounting`, beside
`TestFeaturesDeclareRuntimeRAMMeasurement` (which keeps its own presence and `Since`
check). Mixed fleets degrade the safe way in both directions: a gateway that predates
the names never asks, an agent older than 0.14.0 reports no RAM and ignores `ram_mb`,
and an upgraded agent behind an older gateway treats every spec as unknown RAM (each
start charged the bootstrap guess until its own first measurement), so the operator
rule is "upgrade the gateway first".

**`0.14.0` → `0.15.0` (the co-residency rework) is MINOR, and one bump for the whole
branch.** `agent.Features` gained `runtime_role_eviction`, and the same change altered
what the agent does in ways an operator observes: it reads each spec's pushed `role`,
keeps a model used within the eviction grace window out of the victim set, prefers a
same-role victim over the least-recently-used one, and wakes a start the grace window
alone blocked
([ADR-089](../09-architecture-decisions.md#adr-089--eviction-is-role-aware-and-grace-protected-and-co-residency-rides-the-unchanged-wire-list-so-an-older-agent-stays-correct)).
It also gained one env-only setting,
`OP_AGENT_EVICTION_GRACE_SECONDS`, and logs its resolved value at startup
(`eviction_grace_seconds`). The `Version` assertion lives in the newest feature's test,
`TestFeaturesDeclareRuntimeRoleEviction`, beside the presence and `Since` checks of the
earlier names. Mixed fleets degrade the safe way in both directions and **need no
upgrade order**: an agent older than 0.15.0 behind this gateway receives the effective
`coresident` list in the shape it always read (so `opt_out` co-locates correctly),
ignores `role` and evicts least-recently-used with no grace; an upgraded agent behind an
older gateway receives the older default-deny list, which is correct for that gateway,
no roles (every spec reads as `other`, so the order is plain least-recently-used), and
still applies the grace window. The gateway side of the rework changed no wire shape
that an older agent reads.

**`0.15.0` → `0.16.0` (model-instance autoscaling, #340) is MINOR, and one bump
for the whole branch.** `agent.Features` gained `runtime_instances` (§7), and the
same change altered what the agent does in ways an operator observes: it reads the
spec fields `replicable`, `min_instances` and `max_instances`, runs several
instances of a replicable spec under the addresses `m#k` and rewrites the child's
model to the base name (§4.8), admits further instances only into free room and
evicts surplus instances first (§5.8), creates and retires instances
(§6.1), and reports one status row per instance with `instance` and `startup_ms`
(§10). The `Version` assertion lives in the newest feature's test. Compatibility
needs **no upgrade order**: an older gateway never sends `replicable` (and does not
declare `runtime_instances`, so a 0.16.0 agent would ignore it anyway), and an agent
older than 0.16.0 behind this gateway is never expanded, scaled or sent an
instance address, and gets its stored manual idle timeout.

**`0.16.0` → `0.17.0` (live-status row actions) is MINOR, and one bump for the
whole branch.** `agent.Features` gained `runtime_stop` (§7), and the router gained
the route it names, `POST /stop/{model}` (§4.1), which drains one instance on the
operator's request without persisting anything. The `Version` assertion lives in
the newest feature's test, `TestFeaturesDeclareRuntimeStop`. Compatibility needs
**no upgrade order**: an older gateway never calls the route, and the gateway
sends it only to an agent that declares the name, so the portal's Stop action is
unavailable against an older agent rather than misread.

**`0.17.0` → `0.18.0` (RPC cluster mode) is MINOR, and one bump for the whole
branch.** `agent.Features` gained `rpc_cluster` (§7), the spec gained `kind`,
`device_backend`, `cluster` and `rpc`, `last_error` gained `code`, and the router
gained the member routes, the head start header and the conditional stop (§3.6,
§4.1). Compatibility needs **no upgrade order**: the gateway sends cluster
documents only to an agent that declares the name, and the agent honours them only
under a gateway that declares it.

**`0.18.0` → `0.18.1` (RPC cluster follow-ups) is PATCH.** No feature flag
changes (`rpc_cluster` keeps `Since: "0.18.0"`), but what an operator and the
gateway observe does: the exit classification takes an unreachable member
before the device error it causes (§3.6), and a member's reported command
carries the arguments and environment the agent adds (§14.7).

**`0.18.1` → `0.18.2` (the vLLM Semantic Router worker, #373 Phase 3) is PATCH.** No
feature flag changes: the `vllm_sr` spec type adds a context extractor
(`data[].limits.max_input_tokens`), a waiting-gauge name (`vllm_srun_queue_depth`), the
additive `runtime_api_version` sample field and a skipped `/props` probe (§3.4), none of
which the gateway needs to negotiate. An older agent keeps working against a newer
gateway and the reverse; there is **no upgrade order**
([ADR-099](../09-architecture-decisions.md#adr-099--vllm-semantic-router-an-engine-mode-application-type-and-an-agent-launched-vllm-srun-runtime-spec-type-the-gateway-warns-on-an-unsupported-api_version-and-never-refuses-phase-3-of-373)).

**`0.18.2` → `0.19.0` (the WSL2 execution mode, #381) is MINOR, and one bump for the
whole branch.** `agent.Features` gained `runtime_exec_wsl` (§7), the spec gained the
`execution` block, and the agent gained the `runtime_wsl_*` settings and the env-only
`OP_AGENT_WSL_RAM_RESERVE_MB`, which it logs at startup (`wsl_ram_reserve_mb`)
([§3.8](#38-execution-modes-wsl2)). `TestFeaturesDeclareRuntimeExecWSL` pins the
name and its `Since`; the `0.19.0` `Version` assertion sits in the two previous
features' tests (`TestFeaturesDeclareRuntimeStop`, `TestFeaturesDeclareRPCCluster`),
which were updated for the bump. Compatibility needs **no
upgrade order**: the gateway sends a `wsl` spec only to an agent that declares the
name, and an older gateway never sends the block, so a 0.19.0 agent behind it runs
every spec natively, as before.

**`0.19.0` → `0.19.1` (one runtime allowlist with `wsl://` entries) is
PATCH.** No feature flag changes (`runtime_exec_wsl` keeps `Since: "0.19.0"`; no new
name is added). The three `runtime_wsl_allowed_*` settings are removed and replaced
by `wsl://` entries in `runtime_allowed_binaries` / `runtime_allowed_dirs`
([§3.8](#38-execution-modes-wsl2),
[ADR-102](../09-architecture-decisions.md#adr-102--one-runtime-allowlist-with-wsl-entries-the-binary-inventory-and-picker-see-wsl-binaries)),
and the inventory gains the `vllm` kind and `wsl://` rows. The wire is unchanged: a
`wsl://` row travels as an ordinary inventory path. There is **no upgrade order
for running things**, because the agent's policy decides. It matters for display
only: an older gateway stores and lists a `wsl://` row verbatim, without
`execution`, `distro` or `exec_path` (its Binaries tab shows the raw path and its
picker would offer it as a native binary) and stores a `vllm` as `other`. Upgrade
the gateway, with its portal, together with or before agents that list `wsl://`
entries. An agent **before 0.19.1** has no `wsl://` concept: such a string in
`runtime_allowed_binaries` is a useless native entry, and in
`runtime_allowed_dirs` it is a native dir entry that turns native `work_dir`
containment on (a native spec with an explicit `work_dir` outside it is
refused). It still needs the old `runtime_wsl_allowed_*` settings, so upgrade the
agent before switching its config to `wsl://` entries.

**`0.19.1` → `0.19.2` (the SGLang and sglang-omni spec types, #395) is PATCH.** No feature flag
changes: the `sglang` type adds a context extractor (`data[].max_model_len`, shared with `vllm`), the two queue and running
gauge names (the largest series of each `dp_rank` group, summed over the groups), and both types skip the `/props` probe (§3.4). An older agent keeps
working against a newer gateway and the reverse; there is **no upgrade order**
([ADR-103](../09-architecture-decisions.md#adr-103--sglang-and-sglang-omni-runtime-spec-types-duration-fallbacks-for-non-audiocpp-audio-and-inline-only-media-for-sglang-omni)).

**`0.19.2` → `0.20.0` (the realtime WebSocket relay, #395 Phase 3) is MINOR, and one bump for
the whole branch.** `agent.Features` gained `realtime_proxy` (§7) and the router gained
`GET /realtime/{model}` (§4.5). `TestFeaturesDeclareRealtimeProxy` pins the name and its
`Since`. The upgrade order matters for one thing only: the gateway dials the route only on
an agent that declared the name, so a new gateway with an older agent answers a realtime
request as if the model had no route (`404 routing.no_model_route`), never with a
connection to an agent that cannot serve it, and an older gateway has no `/v1/realtime`
at all. Upgrade the agent before relying on a realtime model ([ADR-104](../09-architecture-decisions.md#adr-104--v1realtime-a-websocket-relayed-through-a-new-agent-realtimemodel-route-that-holds-the-spec-admitted-for-the-session-meters-one-usage-row-and-is-served-only-by-an-agent-that-declared-realtime_proxy)).

**`0.20.0` → `0.20.1` (Linux runtime workers in VRAM measurements, #404) is PATCH.** No
feature flag changes: on native Linux, compute-app rows are attributed to the managed
runtime's process group (§5.3), which only changes the figures an operator sees.

**`0.20.1` → `0.21.0` (Strata support, #424) is MINOR, and one bump for the whole
branch.** `agent.Features` gained `runtime_gpu_main_last` and `runtime_process_tree_job`
(§7), the spec gained `process_tree` and `api_token_header`, and the agent gained the
`${HOST_GPU_IDS_MAIN_LAST}` placeholder (§3.2), the Windows job-object process tree with
tree-wide RAM and VRAM attribution (§3.9), the Strata context extractor (§3.4) and
authenticated child probes (§3.2). `TestFeaturesDeclareStrataFlags` pins the names, their
`Since` and the version. The upgrade order matters for two things only: a `job` spec can be
saved only once the agent has declared `runtime_process_tree_job`, and an older agent passes
`${HOST_GPU_IDS_MAIN_LAST}` through literally (the portal warns). An older gateway never
sends either field, and the new probe credential is additive
([ADR-111](../09-architecture-decisions.md#adr-111--strata-one-type-string-for-an-application-and-a-runtime-spec-a-main-last-gpu-placeholder-and-an-opt-in-windows-job-object-process-tree)).

**`0.25.2` → `0.26.0` (runtime log files, #430) is MINOR, and one bump for the whole
branch.** `agent.Features` gained `runtime_log_files` (§7), the spec gained
`log_files`, the agent gained the agent-local `runtime_allowed_log_dirs` setting
(§3.1.3), the log-file tailer, per-stream retention and `last_error.log_file_tails`
(§14.9), masking of the generation's own resolved secrets in every stream, process
output included (§3.2), the forward-slash `${CONFIG_DIR}` in config-file content on
Windows (§3.5), and the file-mode parse-error code `invalid_log_files` (§8.3).
`TestAgentFeaturesDeclaresRuntimeLogFiles` pins the name, its `Since` and the
version. In gateway mode there is **no upgrade order** for the field itself: an older agent
ignores `log_files` and sends no `stream`, no file event and no `log_file_tails`, so it
behaves as before (the portal explains its empty file tabs), and an older gateway never
sends `log_files`. **The one exception is the Strata run-config import** (§3.5): it
points the config file's `log` at `${CONFIG_DIR}/engine.log`, and an agent older than
0.26.0 expands `${CONFIG_DIR}` in config-file content in its native form, which on
Windows puts `C:\…` into a JSON string and makes `strata.json` invalid. The portal
therefore rewrites `log` and declares the engine log only while the server's agent
declares `runtime_log_files` (an unsettled report counts as not declared); for an
older agent it keeps `log` as written and warns, and the Strata template declares no
log file either. A 0.26.0 agent in file mode whose local document declares `log_files`,
behind a gateway older than the feature, does not mix the streams either: that
gateway does not declare `runtime_log_files`, so the agent treats the declaration
as absent and tails nothing (§7). A current gateway behind an older agent receives exactly what it did;
behind a 0.26.0 agent it receives masked process output where it received the
value before.

**`0.26.1` → `0.27.0` (mixed NVIDIA + AMD hosts, #434) is MINOR, and one bump for the
whole branch.** `agent.Features` gained `gpu_vendor_identity` and
`rpc_cluster_same_host` (§7); the wire gained `vendor` on every GPU the agent
describes and on spec GPUs and budgets, and the hardware report's
`vram_measurable`, `vulkan_ordinal`, `vulkan_device_count` and `gpu_legacy_vendor`; the agent gained the
GPU key, the composite measurer with DRM fdinfo, the KFD/PCI join for AMD indices,
the Vulkan ordinal mapping, the per-spec device plan with `GGML_VK_VISIBLE_DEVICES`
and three stable codes, vendor-aware RPC members and the loopback member debounce
([§3.10](#310-mixed-vendor-gpu-hosts)). **No upgrade order is needed for existing
configurations**: an empty vendor keeps its meaning on the agent (the legacy
vendor), so an older gateway's document keeps working, and the gateway's
backfill makes that same vendor explicit, so the upgraded document is equal to
the resolved one and nothing relaunches. An older agent behind a new gateway gets
its old document (no vendors, only the rows it reads correctly). Two behaviour
changes are deliberate on every host: `auto` is decided per spec (identical on a
single-vendor host), and a `vulkan` spec with `set_visible_devices` in `env` mode
gets `GGML_VK_VISIBLE_DEVICES` (§3.3), so a literal `--device VulkanN` in its args
must be adapted. A host that already reports both vendors has further
consequences at the upgrade (refused Vulkan specs, `auto` switching to the
native backend, see [§3.10](#310-mixed-vendor-gpu-hosts)).

**`0.27.1` → `0.28.0` (storage servers) is MINOR, and one bump for the whole branch.**
`agent.Features` gained `disk_telemetry`, `storage_role`, `storage_target` and
`runtime_installed_binaries` (§7); the sample gained `disks[]`, `storage` and `install` blocks
and the `installed_packages` delta, the binary inventory may list installed binaries, and the
configuration gained the four `storage_*` / `install_*` directory settings, the storage-role
keys and `runtime_allow_installed_binaries`
([Storage Servers §4](storage-servers.md#4-agent-directories)). With the opt-in off (the
default) nothing an upgraded agent permits changes. The features are on the
agent's list only; the gateway reads them as positive evidence, and an older agent simply
declares none and is delivered nothing, so no upgrade order is needed.

**`0.28.0` → `0.29.0` (install packages) is MINOR, and one bump for the whole branch.**
`agent.Features` gained `install_scripts` and `install_wsl_targets` (§7); the `install` block
gained `platform`, `allow_scripts` and `targets`, each `installed_packages` entry `target`,
`snapshot_digest` and `verification`, a job report the `scripting` phase, `script_log` and the
result's `path` and `snapshot_digest`, and the binary inventory may list installed `wsl://` entry
points; the configuration gained `install_allow_scripts`, `install_script_timeout`,
`install_wsl_roots` and `install_wsl_helpers`, and the binary gained the `install-helper` mode
([Storage Servers §20](storage-servers.md#20-install-packages-descriptor-scripts-and-snapshots)).
With `install_allow_scripts` off and no WSL root (the defaults) no script runs and nothing is
installed into a distro; what changes for every agent is that a package with a descriptor may
start only its declared entry points. The gateway reads the two features as positive evidence: an
older agent is offered no script package and no WSL target, so no upgrade order is needed.

**`0.29.0` → `0.30.0` (storage mirror) is MINOR, and one bump for the whole branch.**
`agent.Features` gained `mirror_serve` and `mirror_client` (§7, declared conditionally); the
sample gained the `mirror` and `mirror_client` blocks and the disk kind `storage_mirror`; the
transfer document gained the `storage.mirror` and `mirror` sections and the report its `mirror`
part; the configuration gained `mirror_dir`, `mirror_allow_internet`, `mirror_max_bytes`,
`mirror_tool_uv`, `mirror_client` and `mirror_client_port`; the binary gained the `mirror-setup`
subcommand and the install helper the `mirror-config` command and the `mirror_env` and
`mirror_config` features ([Storage Mirror](storage-mirror.md)). With `mirror_dir` unset and
`mirror_client` off (the defaults) nothing is served, forwarded or written; install scripts get
the same empty mirror variables as before. The gateway reads the features as positive evidence
and the agent waits for `storage_mirror`, so no upgrade order is needed.

**`0.30.0` → `0.31.0` (storage mirror phase 2) is MINOR, and one bump for the whole branch.**
`agent.Features` gained `mirror_cache_list` (§7, declared with `mirror_serve`); the storage mirror
gained the `huggingface` and `files` adapters, the `primary` and `unverified` descriptor flags
(pypi's adapter version is now 2), unverified store entries and git-blob checks; the transfer
document gained `storage.mirror.cache_lists`, `storage.mirror.cache_entry_deletes` and a prefill route
source's `config`, and the report the `mirror.cache_lists` part; the mirror environment gained
`OP_MIRROR_HUGGINGFACE_URL`, `OP_MIRROR_FILES_URL`, `HF_ENDPOINT` and `HF_HUB_DISABLE_XET`; the
`mirror_client` block's setup rows gained `flags`; `mirror-setup` gained `--hf` and `--no-pypi`;
the install helper gained the `mirror_env_hf` feature ([Storage Mirror](storage-mirror.md)). No
setting was added. The gateway reads a version-1 pypi descriptor as primary, asks only an agent
that declares `mirror_cache_list` for a listing, and emits only the setup flags a target reports,
so no upgrade order is needed; a Windows agent sends the new variables only to distros whose
helper lists `mirror_env_hf`.

**`0.31.0` → `0.32.0` (storage mirror phase 3) is MINOR, and one bump for the whole branch.**
`agent.Features` gained `mirror_oci_ports` (§7, declared with `mirror_client`, constant
`sinceMirrorPhase3`); the storage mirror gained the `apt` and `oci` adapters (with the `xz`
decoder dependency), the `own_port` descriptor flag, apt and oci prefill and the internal
endpoint's fetch records; the forwarder gained one listener per `oci` source; the transfer
document's client route sources gained `port_offset` and a client `config` subset; the
`mirror_client` block gained `oci_base_port` and per source `port` and `code`
(`mirror.port_unavailable`), and its setup rows the flags `apt`, `oci` and `docker`;
`mirror-setup` gained `--apt`, `--exclusive`, `--apt-ignore-valid-until`, `--oci` and `--docker`
and writes a version 3 state when it records any of them; the install helper gained the
`mirror_setup_apt_oci` feature; the configuration gained `mirror_tool_apt_get` and
`mirror_client_oci_base_port`, both file and environment only ([Storage Mirror](storage-mirror.md)).
With no `apt` or `oci` source in a profile nothing new is served, bound or written. The gateway
sends port offsets and client config only to an agent declaring `mirror_oci_ports` and emits only
the setup flags a target reports, so no upgrade order is needed; an older agent's `mirror-setup`
refuses a version 3 state ("not a setup state of this agent") instead of restoring part of it.

**`0.32.0` → `0.32.1` (the `mirror-setup` setup status) is PATCH, and one bump for the whole
branch.** No feature flag and no wire change: `mirror-setup` refuses a `daemon.json` that is no
longer a plain JSON object before its restore changes any file; every state written while a run
is under way, and the state of a run that failed, is marked `incomplete`, which the setup status
reports as `outdated` instead of `current`; a `daemon.json` left unchanged (also when it changed
during the edit) records neither the Docker Hub source nor the container access its entries were
for; and a missing `/etc/docker` is created when `docker0` shows Docker is installed (not for the
Docker snap package), recorded in `created_dirs`. An older agent refuses a state naming
`/etc/docker` there ("names a directory mirror-setup does not manage") instead of restoring part
of it ([Storage Mirror §8](storage-mirror.md#8-system-setup-mirror-setup)).

**Not every gateway-side feature touching a runtime spec needs a bump.** The
per-spec endpoint-mode trio — `RuntimeSpec.APIFlavors`/`ResponsesMode`/
`MessagesMode` (§11.5; [Compatibility & Inference
§6](compatibility-and-inference.md#6-endpoint-modes-and-native-passthrough))
— governs whether the gateway proxies a Codex/Claude Code request natively or
translates it, a decision the gateway makes entirely on its own side **before**
dispatching to this router (§4.2). The router has no use for the three fields,
so they were deliberately **never added** to `AgentRuntimeSpecDTO` or the
agent's own `runtime.Spec` wire type — `TestAgentRuntimeConfigOmitsFlavorsAndModes`
(`internal/portal/service_runtime_test.go`) marshals a runtime-config document
built from a spec carrying non-default values for all three and asserts none
of `api_flavors`/`responses_mode`/`messages_mode` appear in the JSON. No wire
shape changed, so `agent.Version` was **not** bumped and `server-agent/` was
not touched for this feature — the guard test is what makes "the agent doesn't
need to know" a checked fact rather than an assumption a later change could
quietly invalidate.

### 7.2 The applied-document acknowledgement

Every telemetry sample carries the ETag of the runtime-config document the agent
has **applied**, as the top-level `runtime_config_applied_etag`
([telemetry §8.3.2](telemetry-usage-observability.md#832-shared-ingest-core)).
Without it, a gateway that writes a desired-state override has no way to learn it
arrived: nothing on the wire says "applied", and the absence of a process is not
evidence — a self-exit (idle unload, a crash) looks identical to an obeyed
override. The flag `runtime_config_ack` declares that the acknowledgement will
come, so a gateway can *wait for a fact* against an agent that has it and fall
back against one that does not. Without the flag the two are indistinguishable
and there is no timeout that separates "still draining" from "will never answer".

**What it means, exactly.** *This document is my desired state, and every
reconciliation decision it implies is committed.* It does **not** mean every
process the document stops has exited: a drain's grace/kill sequence is
asynchronous, and the per-spec `runtimes[].state` in the same sample is what
reports how far it got. What the acknowledgement *does* add, and the reason it is
worth having, is that no `force_stopped` spec can be started again afterwards —
both admission entry points refuse that `admin_state` outright — so an **absence
observed after** this ETag names the document is durable, whereas the same
absence observed before it means nothing.

**Where the value comes from is a correctness decision, not an implementation
detail.** Three values in the agent could each be called "the ETag", and only one
is true:

| Candidate | Why it is wrong / right |
|---|---|
| `GatewaySource`'s tracked etag | **Wrong.** Advances when a document is *fetched and parsed*, strictly before it reaches the manager — acknowledging it claims application for a document that has reconciled nothing. |
| A copy the driver keeps around its `Apply` call | **Wrong.** Correct on ordering, but duplicates state the reconciler owns and drifts the moment anything else applies a config (the feature-revoked drain does). |
| The manager's own applied config | **Right.** Written by the reconciler itself, on the goroutine that owns all state in the package, inside the single event-loop turn that performs the reconciliation. Served *from* that loop, so it cannot be read midway through an apply: there is no observable state in which it names a document the reconciler has not processed. |

Three cases acknowledge **nothing**, and the field is then absent rather than
empty (so an agent with nothing to say produces the pre-feature sample shape):
nothing applied yet; `runtime_manager` not currently negotiated active, since an
agent enforcing nothing must not claim otherwise; and **file mode**. The
file-mode case is why the gate is a positive check for the gateway source and not
"is the ETag non-empty": a file-mode agent discards the gateway's document
outright (§8.2), while its own `Config.ETag` is whatever the operator's file
contains — and because the gateway derives the ETag as a deterministic digest
over the document's content, an operator who copies a served document verbatim
into their local file would hold a value that *matches* one the gateway really
served. Acknowledging that is the worst available failure, because it is
indistinguishable from the truth. The gateway's own refusal to treat a file-mode
server's gateway-side specs as effective (§8.2) stands instead.

## 8. The two configuration sources

The agent's configuration source is per-agent: `OP_AGENT_RUNTIME_SOURCE` is
`gateway` (default) or `file`. **In file mode the file uses exactly the
runtime-config JSON schema** — one parser, one validation, one reconciler. The
mode is a source switch, not a second code path, and the binary allowlist
applies in both. Letting file mode grow its own schema or its own reconciler
would double the surface where admission and policy bugs can differ between
modes.

### 8.1 Gateway mode: push, poll, and a disk cache

The document is one JSON object with `router_listen`, `max_processes`,
`gpu_budgets[]`, `specs[]`, `coresident[]` and `etag`; the full field list is in
[HTTP API Surface](../reference/api-surface.md). **The ETag is the version
counter**, and the same document is the WS frame payload, the conditional-GET
body and the file-mode file schema — one representation, three uses.

Delivery is layered, and the layering is the whole reliability story:

| Layer | Role |
|---|---|
| WS `runtime_config` frame | Latency optimisation. Carries the **complete document plus its ETag** as payload — never a delta, never a command. Every frame is self-contained, idempotent and last-wins; the agent applies it only if the ETag differs. The gateway pushes through **one worker per server** (`runtimeConfigPusher`, `internal/gateway/runtime_config_push.go`): a document is derived only after the previous one for the server was enqueued, so every connection gets the server's documents **in derive order**, and after every portal write a document derived after it follows, so the **last one reflects the latest write**. Writes during a pass or its spacing wait coalesce into one more document. After a pass that enqueued a frame the worker waits 250 ms (`pushRuntimeConfigSpacing`) before its next pass, so two documents for one server leave at least 250 ms apart; the first after a quiet period leaves at once. An agent before 0.8.1 can still end on an older document: its runtime sync is single-flight, so a document that arrives while a sync runs is dropped, and the agent rests on the older one until the next push or its poll. From 0.8.1 the agent owes a trailing sync instead (below). The spacing covers a sync shorter than 250 ms on an agent before 0.8.1 and applies to every agent, because the gateway cannot tell them apart without a feature flag ([ADR-048](../09-architecture-decisions.md#adr-048--the-runtime-config-push-is-one-worker-per-server-a-document-is-derived-only-after-the-previous-one-was-enqueued-the-last-reflects-the-latest-write-and-frames-are-spaced); [Risks §11.1](../11-risks-and-technical-debt.md#111-operational-risks)). A full per-connection queue drops the frame (logged at Debug) with no error. |
| `GET /api/agent/v1/runtime-config` | The authoritative path: startup, every reconnect, POST-transport agents, and the 60 s poll backstop. A missed frame is harmless by construction. |
| On-disk cache | The last known-good document, loaded at construction **strictly before any gateway contact**, so managed processes start after a host reboot while the gateway is unreachable. The document carries each spec's decrypted upstream `api_token`, because a managed child with `${API_TOKEN}` must start after an agent restart during a gateway outage. With an `agent_key` configured the token is **AES-256-GCM sealed** in the cache (`sealed:v1:` prefix, key = the `op-ai-gateway/runtime-cache/v1` subkey, AAD = spec ID); a sealed token that cannot be opened (other key, no key, a corrupt payload, a token moved to another spec) is dropped to empty with a Warn that never carries the value, the spec stays, and the cached document's ETag is cleared, so the first gateway fetch is unconditional (a conditional one would get `304` for the unchanged document), counts as changed and refills the token on the first gateway contact. Without an `agent_key` the token is stored **plaintext** in the 0600 cache file. An old plaintext cache is read as-is and resealed on the next write. |

Switching to deltas to save bandwidth would make frame delivery order and
completeness load-bearing, which the reconnect path cannot guarantee. Old agents
discard unknown frame types — a verified contract of `ws.go`.

`runtime_config` is the first gateway→agent frame that carries an *instruction*
rather than being a doorbell like `cert_update`/`ca_update`, which carry a
fingerprint at most and tell the agent only to go and look. It reaches the agent
loop on a latest-wins buffered(1) channel: **drain any stale pending document,
then send non-blocking.** A plain buffered(1) channel without
the drain is wrong in the opposite direction from the intuition — the *second*
send is dropped, so the consumer observes the **stale** document. Both halves of
drain-then-send are non-blocking selects (a blocked WS read loop stops answering
pings and the connection is eventually torn down), and the pair is guarded by
its **own** mutex, separate from the connection-state mutex: there are two
producers (the read loop and the reconnect hook, which wakes with `nil`), and
drain and send are two independent channel operations, so unguarded interleaving
makes "which document survives" undefined. That concurrency bug is invisible to
any test — the buggy version passed 1000 race-detector runs — so only the
written reasoning protects the mutex.

A `nil` payload on that channel means **"resync over HTTP"**, and consumers must
treat every `nil` that way regardless of origin: the reconnect hook sends one
deliberately, and a syntactically valid but contract-malformed frame
(`{"type":"runtime_config"}` with no `data`) also decodes to `nil`. Nil is
therefore not proof that a reconnect happened.

**The agent loop syncs one document at a time, and a wake that arrives during
a sync is owed one trailing sync** (`triggerRuntimeSync`,
`server-agent/internal/agent/agent.go`). However many wakes arrive during one
sync, they coalesce into that one trailing sync, and it carries the payload of
the last of them: a later `nil` wins over an earlier pushed document, as a
resync over HTTP, because a reconnect may have missed pushes, and a pushed
document after a `nil` wins too, as it does on the channel. Before 0.8.1 the
agent dropped such a wake and rested on the older document until the next
push, a reconnect or the 60 s poll, so of two documents closer together than
one sync — at least one features round trip — the second was lost. The
gateway's 250 ms push spacing exists for those agents. The 60 s poll stays the
backstop for a frame that never reaches the agent: one a full send queue
drops, or one on a connection that goes away.

Four rules on the config-source side, each with a total failure behind it:

- **No bad answer may tear down running models.** Every non-200 outcome returns
  the last known-good config with `changed=false` and a **nil** error: 304, 404,
  a transport error, an unexpected status, an unreadable or unparseable body. A
  malformed WS-pushed document returns a non-nil error *together with* the
  unchanged last-known-good config, so even a caller that applies the returned
  config regardless of the error cannot tear anything down over one corrupt
  frame. Returning a zero-value config plus an error — the idiomatic Go shape —
  would stop every managed model on a single bad frame or a brief gateway outage.

  **The rule binds the gateway too, and stating only the agent's half is not
  enough** — every clause above keys on the outcome *not* being a 200, so the
  whole discipline is defeated by an answer that **is** one. The gateway must
  therefore **never synthesise a well-formed document it did not derive.** The
  empty runtime-config document means exactly one thing — "this server runs
  nothing managed" (no such server row, or no `server_agent` application) — and
  a *derivation failure* is a **500** on the HTTP path and **no push at all**
  on the WS path, because on both transports the last known-good config is the
  safe answer and only a non-200 (or silence) reaches it. This was a real
  defect, not a hypothetical: a transient store read failure used to collapse
  into the empty document with a nil error, which parses happily, carries a
  valid but different ETag, overwrites the agent's disk cache, drops the router
  listener and drains every spec — and, having a nil error, also walked
  straight through the WS push path's own never-push-on-error guard.

  The same obligation binds **`/proxy-routes`**, for the same reason and with a
  different blast radius: its empty route list closes every TLS listener the
  agent is running, leaving each already-proxy-switched application pointed at
  a dead port, and the https-auto-switch reconcile cannot undo it (a torn-down
  route reads as *missing* from the status snapshot, which is deliberately
  never a revert). A store failure there is a 500 as well.
- **"Config unchanged since the last fetch" and "config already applied to the
  manager" are different facts**, and the driver tracks applied-state separately
  from the ETag. They diverge across a process restart: the agent restarts,
  seeds its ETag from its own disk cache, gets an identical ETag, concludes
  nothing changed, and never applies anything. Conflating them meant the runtime
  worked only on a fresh agent's very first start. The driver therefore applies
  when `changed || !applied`.
- **The agent tracks the document's own unquoted `etag` body field** as
  `If-None-Match`, deliberately not the HTTP `ETag` response header (the
  convention the routes client and installer use), because the same document
  arrives over a conditional GET *and* a WS push with no HTTP headers at all;
  two representations would silently disagree and a WS-applied document would
  report a spurious change on the next fetch. The gateway accepts quoted,
  unquoted and weak forms, comma-separated lists and `*`.
- **The cache write is atomic**: a dot-prefixed temp file created inside the
  *target* directory — never the system temp dir, which can resolve across a
  filesystem boundary and break the rename — written, chmod 0600, renamed. Any
  failure returns before the rename, and a cache-write failure must not reject
  an otherwise-good live fetch.

The "gateway has no runtime-config endpoint" line is logged at Debug **exactly
once per consecutive streak of 404s**, and both a 200 and a 304 clear the latch.
Both halves matter: at a fast poll cadence against a merely older gateway,
logging per poll is thousands of lines a day, while a latch that never cleared
would silence the line for the process's whole remaining lifetime.

Parsing rules are deliberately asymmetric, and a later "be consistent" refactor
would flatten them in one direction or the other: **unknown top-level fields are
tolerated** (forward compatibility with a newer gateway); **a duplicate spec id
is a hard error**, because silently keeping one of the two would launch the wrong
process for whichever mapping lost; **a `config_files` name that is not one plain
file name, or repeats another in the same spec, is a hard error too**
(`invalid_config_file_name`, [§3.5](#35-config-files-the-agent-writes-before-it-launches-the-child) — reachable only from a hand-written
file-mode document, since the gateway refuses the same lists at submit time, and
deliberately the gateway's rule and no stricter, so a name the gateway stored can
never take the whole document down); **a `coresident` pair naming an absent spec
id is dropped silently** with the rest of the document left usable, because that
is reachable from an ordinary stale or racy read on the gateway side rather than
a defect worth failing the whole configuration over. Every collection-shaped
field is normalised to non-nil so callers never nil-check.

The storage-server **transfer document** reuses this delivery unchanged: a complete
document with its ETag as a WebSocket `transfer_config` frame, the authoritative
`GET /api/agent/v1/transfers` at start, on reconnect and as a 60 s poll, and an
on-disk last-known-good cache read before any gateway contact. It differs in what it
carries (uploads, Hugging Face requests and imports, deletes, copy grants and a copy target's
pulls), in having no file mode,
and in an upward `transfer_report` the agent posts every second while it has state to
report ([Storage Servers §8](storage-servers.md#8-the-transfer-document-and-reports)).

**On-disk cache of the transfer document.** The same sealing pattern covers the one secret
the transfer-document cache holds, a copy target's `target.copies[].secret`: with an
`agent_key` it is **AES-256-GCM sealed** in `server-agent-transfers.cache.json` (`sealed:v1:`
prefix, key = the `op-ai-gateway/transfer-cache/v1` subkey, AAD = job ID) by the shared leaf
package `internal/cacheseal`, which the runtime cache uses too; a sealed secret that cannot be
opened (other key, no key, a corrupt payload, a secret moved to another job) is dropped to
empty with a Warn that never carries the value, the copy stays in the document but is not
runnable (it waits, it neither dials nor fails), and the cached document's ETag is cleared so
the first gateway fetch is unconditional, counts as changed and refills the secret. Without an
`agent_key` the secret is stored **plaintext** in the 0600 cache file; an old plaintext cache is
read as-is and resealed on the next write.

### 8.2 File mode

`OP_AGENT_RUNTIME_CONFIG` names a local file the agent polls by **mtime** on the
existing cadence; an unchanged mtime returns without re-reading. A parse error
keeps the last good config, records a last-parse-error code and timestamp
(cleared by the next successful parse, the same convention `last_error` uses),
and **still advances the tracked mtime** — so an untouched broken file is not
re-parsed every cycle, while a further edit is still noticed.

A file that is **missing or unreadable** is treated the same way — last good
config kept, failure recorded — but with the mtime memory **discarded** rather
than advanced, since there is no mtime to trust and the next successful read
must not be skipped as unchanged. Its code (`file_missing` or `read_failed`)
travels upward in the report exactly as a parse error's does; see
[§8.3](#83-the-upward-report-and-what-it-redacts). Only the unchanged-mtime
path records nothing at all.

**In file mode the portal is read-only by design, and the treatment is total:**
no create button, no spec row actions, no co-residency editor (the tab shows one
sentence saying the agent keeps its co-residency in its own local file, not a
disabled copy of it), no GPU-budget or process-limit form, no Save, and no
override actions. Specs and limits render from the agent's upward report instead
of the gateway's own rows, and the mode banner sits above the tab strip so it is
true on every tab. The report still carries the file's `coresident` list upward
and the gateway still stores it, but the portal no longer reads it: the
gateway-side mode and verdicts the live editor writes are not what is in force
for a file-mode agent, and a read-only grid drawn from the file's list invited
the opposite reading. Live status, badges and `last_error` still work
unchanged, because they ride the telemetry sample rather than the config
document.

Start/stop buttons are **hidden rather than disabled**: the admin override lives
in the gateway document that file mode does not consume, and a dead button is
worse than none. Whoever owns the configuration owns the operations. The agent
discards incoming `runtime_config` frames in file mode, and the gateway stops
sending them once the report reveals the mode — doubly harmless. Re-enabling
start/stop here would produce buttons that appear to work and change nothing;
"file mode offers no remote operations" is an accepted limitation, not an
oversight.

Gateway-side specs that still exist are shown with an **"ineffective
configuration" warning** that names where they live, states they are not
deleted, and states they take effect again as soon as the source is switched
back to `gateway`. Without that wording, gateway-side configuration looks
deleted rather than dormant.

**The VRAM benchmark
([§11.6](#116-the-vram-benchmark-load-one-model-alone-and-measure-what-it-costs))
refuses outright in file mode**, with `benchmark.vram_isolation_unavailable`,
and this is the same rule one step further: its isolation is
`admin_state: force_stopped` written into the gateway document, so in file mode
every one of those writes returns 200 and stops **nothing**. Degrading was not
an option — the run would then report `Isolated: true` for a fleet it never
touched, most starkly on a server whose gateway-side specs are all *already* in
a no-process state, where the run confirms every one of them without waiting
for anything. File mode is out of scope for that run **by refusal rather than
by omission**: it is not unreachable-until-someone-gets-to-it, it is
unreachable from the gateway side by design, and an agent-side "measure now,
isolated" capability is the only thing that would ever serve it.

### 8.3 The upward report, and what it redacts

A file-mode agent reports its **effective** configuration upward — WS frame
`runtime_report`, or `POST /api/agent/v1/runtime-report` — carrying the config
with **env values and config-file content masked, keys and file names visible**,
plus `runtime_source`, the load
timestamp and any parse error. It is sent on four triggers: at driver start, on
a detected file change, on every WS reconnect (the transport re-sends its cached
report, mirroring the system report), and — for the POST transport, which has no
reconnect event — on the existing system-report ticker via an explicit resend
that re-reads the current config regardless of its changed flag. Piggybacking
the existing ticker was chosen over teaching the driver which transport it runs
on. It is sent **only** when the gateway declared `runtime_manager`.

Redaction happens **agent-side, where the plaintext is**, because a local file
may legitimately contain real secrets that must never reach the gateway. It is
**structural, not a string scan**: the report is re-parsed into a fully-typed
mirror of the runtime-config schema, masked, and re-marshalled, so an unmodelled
field is dropped for free and the redaction fails closed for fields nobody
thought of. Every value of every spec's `env` map is replaced with `•••`
unconditionally — **including a value that is already an `${AGENT_ENV:NAME}`
placeholder**, because the report is an audit of what the managed process
actually sees, not a config echo. The gateway re-masks on ingest as defence in
depth, not as a substitute; correspondingly, the redaction *test* lives
agent-side, because a gateway-side test would assert on values that arrive
already masked.

The same re-parse-and-mask pass covers the wire `Spec.api_token` field: a
hand-written file-mode `runtime.json` can carry a literal `api_token`
(gateway-mode documents never do — the gateway writes it separately as a
decrypted push value, never into the stored spec), and a non-empty one is
replaced with the identical `•••` mask, keys-and-shape untouched, an empty
one staying empty so absence is still distinguishable on the wire. It is
masked rather than dropped for the same reason `env` values are masked
rather than omitted: the report is an audit of what the agent is running
with, and silently removing the field would look like "no token configured"
for a spec that has one. This is defence in depth twice over — the
gateway's own ingest type for a file-mode report (`agentRuntimeReportSpec`)
carries no `api_token` field at all, so even an unmasked value arriving on
the wire would be dropped by the unmarshal before it reached storage — but
the agent-side mask is what keeps that from being the *only* protection.

`api_token` and `config_files` are the **only** `AgentRuntimeSpecDTO` fields the
mirror omits;
every other non-secret field must be present on `agentRuntimeReportSpec`, or
the same unmarshal-then-remarshal that drops the token silently drops it too.
That is not hypothetical: `visible_devices_mode`, `type`, and the probe paths
were each lost this way, so a spec genuinely running in args mode was shown as
`env` in the report view (issue #64). A round-trip test
(`TestIngestRuntimeReportPreservesMirrorFields`) pins the non-secret fields
through the sanitizer and asserts the token still does not survive.

The same pass covers a spec's **config files** (issue #257, [§3.5](#35-config-files-the-agent-writes-before-it-launches-the-child)). Every
file keeps its `name` and has its `content` replaced with the identical `•••`
mask, in a fresh slice per spec and as `[]` rather than `null` when there are
none. A hand-written file-mode config file can hold a literal secret — an inline
key in the YAML or JSON the model server reads — and `config_files` rides this
same upward report, so its content is treated exactly like an `env` value;
*which* files a spec provisions is a useful diagnostic, what is in them never
crosses the wire. The masking is scoped to the **report**: the write step itself
is unchanged in file mode, and the files are written for the child, unmasked,
exactly as in gateway mode. The gateway's side of this is defence in depth, as
for `api_token`: its ingest mirror (`agentRuntimeReportSpec`) carries **no
`config_files` field**, so the unmarshal-then-remarshal drops the whole facet,
names included, before anything is stored — which also means the portal's
read-only file-mode view does not show a spec's config files. The agent-side
mask is what keeps that from being the only protection.

> **Limitation — `args` are not masked *in this report*.** The report's wire
> contract scopes redaction to `env` values, and `args` are deliberately outside
> it, so **a literal secret typed into an argument of a local `runtime.json`
> reaches the gateway unmasked.** This was reviewed and upheld as spec-correct.
> **Operator guidance is unchanged: put secrets in `env`, never in `args` — and
> reference them as `${AGENT_ENV:NAME}` rather than writing the value.**
>
> **Narrowed, not closed.** The half of this limitation about *resolved
> placeholder* values is now closed on the channel that would otherwise have
> widened it. The reported launch command
> ([§14.7](#147-the-resolved-command-what-actually-ran)) masks every
> `${AGENT_ENV:NAME}`-derived value **in `args` as well as in `env`**, precisely,
> by recorded provenance — so the one new upward channel this branch adds is born
> masked in both fields rather than inheriting the asymmetry. What remains
> genuinely open is narrower and worth stating exactly:
>
> - a **literal** secret typed into an `args` entry (either mode) or into an
>   `env` value of a **gateway-authored** spec is shown, because the gateway
>   already holds that text — in its own database, and the portal's spec editor
>   renders it back to the same admins. The exposure is the plaintext spec, not
>   this view of it;
> - the **child's own output**, below.
>
> **The report is not the only upward channel, either.** `last_error.stderr_tail`
> carries the tail of the child's own combined output (§6), and the child was
> launched with every `${AGENT_ENV:NAME}` already resolved — in `env` as well as
> in `args`. A model server that echoes its command line or its environment at
> startup and then dies, which is what a bad flag or a missing model file looks
> like, puts that plaintext into the tail. From there it rides telemetry to the
> gateway and is rendered to portal admins on the runtime screen. Everything
> mechanical around it is deliberate and correct — volatile registry, never
> persisted, clamped on ingest (see
> [Telemetry & Observability](telemetry-usage-observability.md)) — but the scope
> of the redaction claim is `env` values **in the report** plus every
> placeholder-derived value **in the reported command**, not "no secret ever
> reaches the wire". Since agent 0.26.0 the tail is narrowed, not closed: the
> agent replaces literal occurrences of the values it resolved for this
> generation (at least 8 bytes) by their placeholder before the output is
> retained, so a plain startup echo arrives masked
> ([§3.2](#resolved-secrets-are-masked-in-the-output-too-agent-0260)). An
> encoded or line-split echo, a shorter value, a literal secret typed into the
> spec, and whatever an older agent sends still arrive as the child printed
> them.

`parse_error` is a first-class case, not an edge case: the agent may
legitimately report an empty `config` alongside a non-empty `parse_error` — a
broken file keeps the last-good runtime running while still reporting why the
on-disk state could not be adopted. The portal raises it as its own banner and
stops rendering `config` while it is set. Treating an empty config as "nothing
configured" produces a confidently empty screen for the one case where the
operator most needs the truth.

**The field carries a code from a closed set, and no free text at all.** That
is the whole contract, and it is what makes the field simultaneously safe and
useful — a config-loader error routinely quotes the offending source line, and
in this schema that line may legitimately hold a plaintext secret, so
agent-chosen prose can never be allowed through (see
[Security](security-auth-rbac.md)):

| Code | Meaning |
|---|---|
| `json_syntax` | The file is not valid JSON, in any of the ways `encoding/json` reports. |
| `duplicate_spec_id` | Two entries in the file share a spec id — a structural failure, not a syntax error. |
| `invalid_config_file_name` | A spec's `config_files` carries a name that is not one plain file name (path separator, `.`/`..`, drive or stream marker, control character, blank), or repeats another name in the same spec, compared case-insensitively ([§3.5](#35-config-files-the-agent-writes-before-it-launches-the-child)). Structural and fatal to the whole document, like a duplicate spec id. |
| `invalid_log_files` | A spec's `log_files` breaks the declaration rules: more than four entries, a name that does not match `^[A-Za-z0-9._-]{1,32}$` or is `process` or repeats another case-insensitively, an empty path or one over 1024 bytes, or a path naming `${API_TOKEN}` or `${AGENT_ENV:…}` (`checkLogFiles`, [§14.9](#149-log-files)). Structural and fatal to the whole document, like an invalid config file name; the gateway refuses every such list at submit time, so only a hand-written file-mode `runtime.json` reaches it (agent 0.26.0). |
| `file_missing` | Nothing exists at the configured path. |
| `read_failed` | Something is there, but the agent could not stat or read it — permissions, a non-directory path component, an I/O error. |
| *(empty)* | **No failure.** The field is `omitempty`, so a healthy agent sends nothing here. |

**The last two are not parse failures**, and the field's name is a wire name,
not a description of its contents: it carries *why the local file was not
adopted*, whatever stage that happened at. They exist because the field used to
be silent about them. `FileSource.Load` returned the last known-good config with
no recorded failure from both its `os.Stat` and its `os.ReadFile` error paths —
so a file-mode agent whose `runtime.json` was missing, moved or unreadable ran
indefinitely and reported nothing, and the portal showed "nothing configured":
the *absent* state rendered exactly like the *empty* one, which is the specific
outcome this whole mechanism exists to prevent. They are kept apart from each
other because they send an operator to different places — a missing file is a
path typo, a failed deploy, or a legitimately fresh install; a file that is
there but unreadable is an ownership or permission fault that is never
legitimate.

Two properties of the reporting are load-bearing and easy to break on a
re-implementation. An **unchanged** file must stay silent — that is the steady
state every poll lands in, and recording there would have a healthy agent
reporting a failure several times a minute. And a file restored with an mtime
the agent has **already seen** (a timestamp-preserving restore, an atomic
replace by a copy of the same bytes) must still clear the failure: an access
failure therefore discards the agent's mtime memory, so the next successful
stat cannot take the unchanged shortcut past the re-parse that clears the code.

The agent additionally owns an `unclassified` floor which nothing currently
produces; it is a defensive value, not a seventh meaning, and the gateway
degrades it like any other unknown code.

It is a **three-sided contract with no compiler on any seam**, so adding a code
is three coordinated changes:

1. the **agent's** closed `ParseErrorCode` set — typed end to end (`ParseConfig`
   → `FileSource` → `BuildReport`), so "this field carries no free text" is a
   compile-time property of the agent rather than a promise its loader is
   trusted to keep;
2. the **gateway's** allow-list on ingest, which keeps a listed code verbatim,
   rewrites everything else — the agent's own floor included — to a fixed
   generic constant, and leaves an **empty** value empty (an empty
   `parse_error` is not a redaction case, it is the healthy case);
3. the **portal's** code→sentence map plus its i18n keys, which never renders
   the raw identifier: an unrecognised code degrades to "the reason was not
   reported" and still suppresses the config view, because the gate is
   truthiness rather than membership of the map.

Steps 2 and 3 each degrade independently, so an agent that ships a new code
ahead of the gateway or the portal produces a vaguer banner, never a wrong one.

The report's `config` is an opaque document from a file a human edits on another
machine, so the portal narrows it defensively at every level rather than casting
it. A cast crashes the whole screen on a structurally malformed report —
including the file-mode banner itself — so the operator loses even the
explanation of what mode the server is in. Subtrees that do not parse render as
far as they can and raise a "configuration not fully recognised" warning rather
than being dropped silently.

## 9. Keeping the agent current: the notification rule

**The rule, stated once** (it lives as the doc comment on `notifyRuntimeChanged`
in `internal/portal/service_runtime.go`, the single funnel every notification
passes through):

> Any successful write that **can** change a server's runtime-config document
> notifies that server's agent — and what decides it is the **write path's own
> scope** (which row it writes, and for an application-owned row whether that
> application is the server's `server_agent` one), **never** which field the
> request happened to change.

See [ADR-028](../09-architecture-decisions.md#adr-028--runtime-config-notifications-are-gated-by-write-scope-not-by-changed-field).

Checking a new write path against it is mechanical: does the path write one of
one of the seven document-input rows, and does its own signature confine it to
columns outside the document? Row yes and confinement no → it notifies.

**The seven document-input rows.** `AgentRuntimeConfig` derives the entire
document from exactly these:

1. the **AI server row** → `max_processes`;
2. that server's single **`server_agent` application row** → `router_listen`
   (its `Port`); its id is also the key for rows 3–5;
3. that application's **mappings** → each spec's `model` / `upstream_model` (the
   mapping's `gateway_model_name` / `app_model_name`, for which the agent has no
   other source);
4. those mappings' **runtime specs** and per-spec GPU rows → `specs[]`;
5. that application's **co-residency mode and explicit pair rows** → the
   effective `coresident[]` list ([§5.7](#57-co-residency-mode-verdicts-and-the-derived-role));
6. the server's **per-GPU VRAM budgets** → `gpu_budgets[]`;
7. those mappings' **capability verdicts** (one batched read) → each spec's
   `role`. The role is a document field like any other, so a verdict write moves
   the document and its ETag.

This closed list is what makes the rule checkable, and it shows why an
application row or a mapping *rename* is a runtime-config change at all —
non-obvious, since neither looks like a runtime object.

**Fifteen call sites**, by row: `UpdateServer` (1);
`CreateApplication` / `UpdateApplication` / `DeleteApplication` (2, via
`notifyRuntimeChangedForApplication`); `CreateMapping` / `UpdateMapping` /
`DeleteMapping` / `reconcileApplicationModels` (3, via
`notifyRuntimeChangedForMapping`); `PutRuntimeSpec` / `DeleteRuntimeSpec` and
the benchmark run's own three launch-spec writers (4); `SetCoResidency` (5);
`SetServerGPUBudgets` (6). Row 7 adds no call site of its own: the operator
writes verdicts through `CreateMapping` / `UpdateMapping`, which are already row 3's
call sites and notify after the capability write has landed. Of the benchmark writers,
`SetBenchmarkRuntimeSpecAdminState` notifies once per stored write, through
`putRuntimeSpec`, the shared write `PutRuntimeSpec` uses too, and the batched
`SetBenchmarkRuntimeSpecsPinned` and `SetBenchmarkRuntimeSpecsAdminState`
notify from `setBenchmarkRuntimeSpecs` after the batch's last write, once for
each server a write stored to. All are **best-effort**: they
return no error and must never turn a successful write into a failed request
(the hook is nil in tests that do not care).

**Why not a "relevant fields" filter.** It would be a second, uncompiled copy of
`AgentRuntimeConfig`'s derivation in a different file, with no compiler or test
forcing the two to agree — it rots the first time that derivation grows a field.
(Today only `Type` and `Port` of the application row matter; that is a fact
about today, not a rule.) Over-notifying is provably cheap; under-notifying is
the actual bug. `UpdateServer` therefore notifies unconditionally — neither
gated on the field nor on the server having a `server_agent` application — and
both non-gates are asserted by tests so a later narrowing fails rather than
passes quietly.

**What licenses all that over-notification** is a single fail-closed guard at
the delivery point: each push pass (`pushRuntimeConfigPass`) returns early
unless the agent has declared `runtime_manager` and is not in file mode — a
**map lookup**, taken before any store read. It asks the accurate question ("is
there an agent that could act on this?") more cheaply than any caller-side gate
could ask the approximate one. Remove or weaken it and the deliberate
over-notification upstream stops being harmless. Beyond it, the push runs on
**one worker per server**, never inline, so a portal write never blocks on
delivery: the hook only starts the server's worker or marks it as owing one
more pass. Notifications that arrive during a pass or its spacing wait coalesce
into the one pass they owe, so a sustained burst of writes costs at most one
pass per cycle of a pass and its 250 ms spacing wait, not one pass per write,
and never one goroutine per write ([ADR-048](../09-architecture-decisions.md#adr-048--the-runtime-config-push-is-one-worker-per-server-a-document-is-derived-only-after-the-previous-one-was-enqueued-the-last-reflects-the-latest-write-and-frames-are-spaced)).
Each pass reads the document under a 5 s bound (never `context.Background()`,
because the worker runs one pass at a time, and a store read that never
returned would hold the server's worker for good, with every later push for the
server waiting behind it). 5 s matches the `persistCapture` precedent rather than
`model_warmer.go`'s 60 s, because the document is a bounded local assembly over
a handful of store reads, not a network round trip that may wait for a model to
load.

**Placement.** Every notification sits **after** the successful store write, so
a rejected write never announces a change that did not happen, and **before** the
slower follow-on work of the same request — the mesh peer rename, the owner
write — because a slow round trip must not delay a push whose entire purpose is
promptness, and a failing owner write must not swallow an announcement that is
already true. `DeleteMapping` needed restructuring for this: it captures the
owning application and server from `authorizeMapping` (which already walks
mapping → application → server, so no extra read) *before* the row is deleted.

**Two gate helpers, deliberately not symmetric.**
`notifyRuntimeChangedForApplication` takes the previous *and* current type and
fires when **either** is `server_agent`, because gating on the current type alone
misses retyping an application *away* from `server_agent` — precisely the write
after which the agent must tear its router down and stop managing specs it no
longer owns. (`UpdateApplication` therefore captures the previous type
immediately after authorization, because the mutation block below reassigns it
in place. This gate is deliberately *not* shared with the `server_agent`
uniqueness gate, which looks only at the incoming type: correct for that
invariant, wrong for this one.) `notifyRuntimeChangedForMapping` takes **one**
type, because the mirror "moved between applications" case is not expressible —
a mapping has no type of its own and no write path reassigns its
`application_id`. If such a move is ever added it becomes exactly the
retype-away case and needs both sides here, for the same reason.

`reconcileApplicationModels` — reached from both the manual "Sync models" action
and the background `model_sync` probe loop — creates and disables mappings and
does not special-case `server_agent`, so it is a runtime-config write path like
any other. It notifies once per reconcile, gated on having written anything at
all, and the call is registered as a `defer` **before** the reconcile mutex is
taken: LIFO defer order then runs it after the mutex is released, and a reconcile
that fails halfway still announces the writes it did make. A tail-placed call
would silently under-notify on exactly the partial-write case. A background sync
loop is the least likely place a reader looks for a runtime-config write.

**The exclusion list** — writes that touch a document-input row and deliberately
do **not** notify. All are exemptions of a whole write *path*, never of a field,
which is what keeps them from being the rejected allow-list:

| Path | Why |
|---|---|
| `persistApplicationSchemeSwitch` | Signature confines it to `Scheme`. |
| `AgentProxyRoutes`' proxy-listen-port assignment | Confined to `ProxyListenPort` — and it is itself an agent poll **read** path, so notifying from it would push in response to the agent's own fetch. |
| `SetServerEnergyConfig` | Confined to the five energy columns. |
| Telemetry ingest's `UpdateServerLastSeen` | A targeted write of `last_seen_at`/`updated_at` only, so a sample read before a portal save cannot write the old row back. |
| The **automated capability writers**: the agent's telemetry ingest (`agent_ingest.go`), the benchmark runner, the health probe and the relay's observation row | They write row 7, so they can move a spec's `role` and the document's ETag, but they are background probes and observations and not an operator action, and nothing safety-relevant waits on them: the role only *orders* eviction victims that are already evictable and never decides whether one is, so the agent's 60 s poll reconciles it. |
| `UpdateRuntimeSpecGPUMeasured` (the agent's own VRAM write-back) | Together with the capability writers above, one of the two deliberate exclusions of a **real** document change. A measured value does win over the operator's estimate — but it arrives *from* the agent, so a push would echo the agent its own measurement once per telemetry sample for a value that keeps moving. |
| `DeleteServer` | It also deletes the agent's token and tears the WS connection down, so there is no agent left to tell, and the derive would race the row deletion. This is the one path that looks like a gap in the rule and has no code comment, because the argument is about a notification that does not exist. |

An auditor applying the rule without this list finds six apparent violations
and either "fixes" them — the VRAM one would create a push storm at telemetry
cadence — or concludes the rule is not real.

Because of these exclusions, and the member usage rise of a running cluster
(§3.7), an agent's applied document can lag the derived one by up to the 60 s
poll without anything being wrong. A gate that waits for an agent to
acknowledge the *current* document must therefore send it rather than only
wait: the cluster start's configuration step pushes the document to an agent
that applied another one ([Runtime View
§6.9](../06-runtime-view.md#69-llamacpp-rpc-cluster-members-first-start)).

**The diagnostic signature of a missing notification** is that a runtime change
takes effect *after about a minute*, because the agent's 60 s poll is the
backstop behind every push. Three concrete symptoms were found this way and
fixed on this branch, and they are what identifies a re-introduced gap rather
than an agent fault:

- Creating (or retyping) a `server_agent` application appeared to do nothing:
  the agent stayed unaware for up to a minute, its router did not bind, and —
  because the app-health probe otherwise does not special-case `server_agent`
  for this liveness question (its one exception, added later, is the implicit
  `{model}` `/props` probe path and its per-mapping credential — §4.1, §10
  below; issue #58 — gated on the agent-declared `runtime_upstream_props` and
  unrelated to whether the router has bound at all) — the fresh application
  read *unhealthy* for that whole minute.
- Renaming a mapping's `gateway_model_name` left inference under the **new** name
  404-ing at the agent's router while the old name still routed.
- `runtime_max_processes` reached the agent only on the poll.

On an agent before 0.8.1 the same signature can also follow two quick writes,
and then it is an agent fault, not a missing notification: when the agent's
sync outlasts the push spacing, such an agent drops a document that arrives
during a sync ([§8.1](#81-gateway-mode-push-poll-and-a-disk-cache)). From
0.8.1 that cause is gone.

Finally: **the runtime-config document is derived for the server that owns the
agent token the agent authenticates with.** The development seed
`dev-agent-secret` belongs to the seeded mock AI server `mock-server`, so an
agent started with that token manages *mock-server's* runtime — not that of any
server created afterwards, however the agent is otherwise configured. Any dev or
test setup that wants a specific server managed must mint a fresh agent token
for it. An agent that connects, negotiates and reports healthy while managing a
different server's (empty) document is a silent no-op that is very hard to
attribute to the token.

## 10. Runtime status: volatile, and a full snapshot every time

Runtime status on the gateway side is held in a **volatile in-RAM registry and
never written to the database.** This is a policy decision, not an optimisation:
a model server's stderr can carry prompt fragments, and the payload-capture
policy forbids such content at rest outside opt-in capture (see
[Security](security-auth-rbac.md)). Accepted consequences: a gateway restart
forgets all runtime status and the next sample (~1 s) repopulates it; the agent
itself retains `last_error` until *it* restarts, so an agent restart loses the
last failure permanently. Persisting this to make it survive a restart is an
obvious-looking improvement that would put prompt text in the database.

**Every sample's `runtimes` value replaces the per-server snapshot — including
an absent or empty one.** There is no "leave it as it was" option, which is why
the SSE `snapshot` and `update` frames carry the identical shape and a consumer
must **replace** its rows, never append. Omitting `runtimes` is additive at the
*schema* level but replaces the snapshot with empty at the *behaviour* level, so
an agent that emits it on only a subset of its ~1 s samples makes the portal's
live table visibly flicker empty between them. **An agent that supports the
feature must include the key on every sample it emits**; only a fully absent
runtime driver may omit it.

The agent fills the sample's flat `loaded_models` list **authoritatively** from
the runtime manager, overriding the generic model-status lister: only specs in
state `running` count, and `starting` explicitly does not. Counting `starting` as
loaded — to make the portal look responsive — sends real traffic to a model that
cannot answer yet, turning a warm-up into user-visible timeouts.

**Cluster rows add five optional keys** on the same sample row, all absent for a
model that is none of these: `kind` (`"rpc_server"` for a member), `rpc` (a
member's holder, reservation, protocol, device count, `bind_mismatch`, breaches,
`cache_mb` and `stalled`), `cluster` (a head's launched endpoints and build
version), `admission_blocked_by` (on any waiting spec, the held member that
blocks it) and, inside `last_error`, `code`. Their sources, the merge rules and
the cache-size measurement are in
[§3.6](#36-rpc-cluster-members-and-heads); a member row is never HTTP-probed, so
its `context_size`, `active_requests` and `queue_depth` stay at their zero values.
The agent knows a member only by its spec id; the readable name the portal shows
(`display_name` with its parts `head_model` and `head_server`, [HTTP API
Surface](../reference/api-surface.md)) is added by the gateway's status stream
for each reader, from the stored membership, and is never pushed to the agent.

**One status row per instance** (#340). `Status()` and the sample's `runtimes`
carry a row per instance, identified by the pair (`spec_id`, `instance`), never by
`spec_id` alone: `spec_id` is the **base** spec id on every row of a spec,
`model` is the row's instance address (§4.8), `instance` is the index (always on
the wire, `0` included) and `startup_ms` the instance's measured startup (§6.1,
`omitempty`, `0` = unknown). A spec that never replicates has exactly its one
instance-0 row, so an older gateway — which never makes the agent run instances,
§7 — sees exactly the rows it always did. The gateway keeps **every** row in the
volatile registry (`runtime_registry.go`) and folds them per spec where one figure
is wanted (`foldInstanceRows`, `internal/gateway/agent_ingest.go`): the measured
VRAM per GPU, the measured RAM and the measured startup are each the **maximum**
over the spec's rows in a sample — the demand a new instance is admitted with must
cover the hungriest instance, and a start is only as quick as the slowest — and are
written back only when changed, so two instances taking turns cause no write churn.
`startup_measured_ms` is written only when it moved by more than **10 %** of the
stored value (or nothing is stored yet), because every start measures a little
differently and the figure feeds a replicable spec's pushed idle timeout: a write
for a replicable spec pushes that server's runtime config
(`writeBackRuntimeStartup`), a non-replicable one pushes nothing. The context size
and the capability verdicts are not figures to take a maximum of; they come from
the spec's representative row (the running instance-0 row, else the running row
with the lowest index, else the instance-0 row, else the lowest index). The
portal's Models overview counts a server once in its loading count however many of
its instances start, and not at all while an instance of the spec already runs there,
so routine scale-up does not light the loading indicator (`startingCandidates`,
`internal/gateway/portal_model_endpoints.go`); the model-servers row carries the
number of running instances ([§11.11](#1111-instances-in-the-portal-and-the-effective-idle-timeout)).

**Per-child probing feeds three more fields onto this same channel** —
`ContextSize`/`ActiveRequests`/`QueueDepth` — one of the two reasons
[§3.4](#34-runtime-server-kind-and-per-kind-probe-path-derivation) resolves a
concrete `Type`/`MetricsPath`/`ContextProbePath` per spec. For every
`StateRunning` child with a live loopback port, the agent's own collect loop
(`probeRuntimeChild`, alongside the sibling host/GPU/power/temp collectors
already running there) fills them from that child's **own** endpoints —
never the store, never a separate poll loop — using the resolved probe
configuration `snapshotStatus` copies from the spec onto `runtime.Status`
(agent-internal fields, not part of the `Status`↔`RuntimeSample` wire
mirror). Three different cadences share the one collect cycle:

- **Live request metrics are scraped every cycle.** A non-empty
  `MetricsPath` points the existing Prometheus scraper (§8.2.6 of
  [Telemetry, Usage Analytics &
  Observability](telemetry-usage-observability.md#826-optional-inference-server-scraping) —
  now also recognizing TGI's `tgi_batch_current_size`/`tgi_queue_size` gauge
  names alongside vLLM's and llama.cpp's counters) at this child's own
  loopback port instead of a single external target.
- **Context size is probed at most once per child lifetime.** A cache keyed
  by `(SpecID, PID)` — the PID, not the spec id alone, so a restart (a new
  PID) forces a re-probe, since a new process generation may serve a
  different model or config — short-circuits every cycle after the first
  success. The entry also carries the `Type`, `ContextProbePath` and (since
  #54) `Model` it was probed with, and a cache hit compares all three: a
  **metadata** edit to a RUNNING spec (model, type, probe path — none of them
  launch-affecting) is applied in place, same PID (a launch-affecting edit
  relaunches instead — a new PID, already caught by the key above; see §5.6),
  so a spec repointed at a different model must not keep serving the previous
  model's size. Nothing about a stale size looks invalid, which is why the
  comparison is the only thing that catches it. A *failed* probe is never
  cached, so a child whose HTTP server is still warming up is retried next
  cycle rather than sticking at `0` forever.
- **A fourth field, `LiveProgressSupport`, and a fifth, `Capabilities`, ride
  one fixed path per runtime kind and the same caching rule, from one single
  fetch**
  (`probeRuntimeChildProps` — renamed from the narrower
  `probeRuntimeChildLiveProgress` when capability auto-detection (#49
  sub-project 2) widened it; the decisions these feed are [Telemetry, Usage
  Analytics &
  Observability §8.4.3](telemetry-usage-observability.md#843-running-connections-active-requests)).
  **`st.Type` decides WHICH document this probe reads, and nothing else
  about it** (since issue #255 there are exactly four):

  - `ollama` — `collector.ProbeOllamaVerdicts` **POSTs** `/api/show` with
    `{"model": st.Model}` and reads the `capabilities` array out of the
    reply. An Ollama child serves no `/props` at all, so asking for one
    would spend a round trip to learn nothing; its declared capability
    array is the only surface there is. That verdict set carries
    capabilities **only** — its `LiveProgressSupport` is always `""`,
    because Ollama exposes no `timings_per_token`-style surface to have an
    opinion about and an unknown must never become a denial.
  - `stable_diffusion_cpp` — `collector.ProbeSdcppVerdicts` GETs
    `collector.SdcppCapabilitiesPath` (`/sdcpp/v1/capabilities`, issue #154).
    `sd-server` serves no `/props` either, so this is the same recovery the
    ollama branch above makes, for the same reason. Its `supported_modes`
    list is exhaustive, so a list without `img_gen` is a real `"no"` for the
    `image` capability rather than an absence, and a list holding it is a
    `"yes"`; a document with no list, a body of the wrong shape, or a
    conclusive refusal (`404`/`401`/`403`/`405`) yields no verdict at all.
    Its `LiveProgressSupport` is always `""` too, because `sd-server` has no
    timings surface of its own ([Agent-Managed Model Runtime
    §3.4](#a-worked-sd-server-launch-under-stable_diffusion_cpp)). **This
    branch alone is gated**, below. The same read also yields the child's
    image options (samplers, schedulers, size limits, defaults), decoded
    leniently and separately from the verdict, cached in the same entry and
    carried on the sample as `image_options` behind the same gate; the gateway
    holds them only in memory for the portal composer
    ([API Compatibility & Inference
    §3.4](compatibility-and-inference.md#34-openai-images-generations)).
  - `audio_cpp` — `collector.ProbeAudioCppVerdicts` GETs
    `collector.AudioCppModelsPath` (`/v1/models`, issue #255), **the child's own
    loopback listing and never the router's**. audio.cpp is not known to serve a
    `/props` document either, and its listing is the only place it states what a model does: the entry whose
    `id` is `st.Model` carries a `task`, and one parser decides both verdicts from it
    (`tts` or `clon` is `(speech, yes)` with `(transcription, no)`, `asr` the
    reverse, any other non-empty task `no` for both, an unlisted model or a taskless
    entry no verdict). The verdict is per **model**, so, like Ollama's and unlike
    `/props` and sd-server's, this probe takes the model. Its `LiveProgressSupport` is always `""` as well,
    because audio.cpp has no timings surface, and it yields no image options.
    **This branch is gated too**, below, on its own feature name.
  - `vllm_sr` — **no probe at all** (agent 0.18.2, [ADR-099](../09-architecture-decisions.md#adr-099--vllm-semantic-router-an-engine-mode-application-type-and-an-agent-launched-vllm-srun-runtime-spec-type-the-gateway-warns-on-an-unsupported-api_version-and-never-refuses-phase-3-of-373)): the router
    worker serves no `/props` and no capability document, so nothing is requested and
    nothing is sent. The skip sits in the caller, `probeRuntimeChild`, so a `vllm_sr`
    child never reaches `probeRuntimeChildProps` at all.
  - `sglang`, `sglang_omni` — **no probe at all** (agent 0.19.2, ADR-103): neither server serves `/props`, so the skip
    sits in the same caller, `probeRuntimeChild`, beside `vllm_sr`'s.
  - `strata` — no branch of its own: it falls into the last one, because `strata serve`
    serves a llama.cpp-shaped `/props`. That document needs the key, which the probe
    sends since agent 0.21.0 (§3.2); before, a keyed Strata child answered 401.
  - **every other type, `custom` INCLUDED** — `collector.ProbePropsVerdicts`
    GETs the fixed path `/props` (`collector.LiveProgressProbePath`),
    regardless of whether `st.ContextProbePath` is even set.

  That last branch stays deliberately unconditional, and no named branch above
  weakens the reason: `DeriveProbePaths` gives a `custom`-typed spec no
  context path at all
  ([§3.4](#34-runtime-server-kind-and-per-kind-probe-path-derivation)), so a
  *type-based* rule would never probe a `custom`-typed llama.cpp child for
  either capability, which is exactly the case this probe exists to recover.
  A type may be claimed by name only when its binary serves no `/props` at
  all, so that claiming it loses nothing a `/props` probe could have found —
  true of `ollama`, of `stable_diffusion_cpp`, of `audio_cpp`, of `vllm_sr`, of `sglang` and of `sglang_omni`, and of nothing else; `custom`
  can never be claimed, whatever binary it turns out to run, or that fallback
  loses its probe. Either way it is one extra loopback request per child
  lifetime once a verdict set is cached, on a path that is a package
  constant rather than operator/config-supplied, so there is no SSRF surface
  to guard here the way `MetricsPath`/`ContextProbePath` need one. **One
  fetch answers every verdict its document can yield** — for `/props`,
  `collector.ProbePropsVerdicts` parses the identical bytes for both
  `LiveProgressSupport` and `Capabilities`, so a `llama_cpp` child that used
  to cost one GET per verdict kind now costs one GET, period, per pid
  generation, however many verdicts the document yields.

  **The gate: `stable_diffusion_cpp` is probed only while the gateway can
  accept what it would report.** A gateway can know the `stable_diffusion_cpp`
  spec type and still not accept the `sdcpp_capabilities` source, and it
  drops the capability rows of every sample naming a source it does not
  accept. So before taking this branch, `probeRuntimeChildProps` asks whether
  the gateway declares the agent feature `gatewayFeatureCapabilitySourceSdcpp`
  (`"capability_source_sdcpp"`, `a.gatewayDeclares`). A nil feature source,
  or an error the source returns, reads as "not declared"; the production
  `runtime.FeaturesClient` returns no such error — it answers a failed
  fetch, and a question cut short by `collectTimeout`, with the last
  known-good set (§7). While the gateway does not declare the name,
  **nothing is probed and nothing is cached** for that child, so a gateway
  upgrade takes effect without restarting the child; the `/props` fallback
  is no substitute, since `sd-server` serves none. **`audio_cpp` is gated the same way
  on its own name**, `gatewayFeatureCapabilitySourceAudioCpp`
  (`"capability_source_audiocpp"`), for the `audiocpp_models` source: the two names are
  independent, and the gateway declaring one opens nothing for the other.

  **The answer is memoized, once per agent.** `gatewayDeclares` keeps the
  feature set it last fetched, with the time it fetched it, and asks the
  gateway again only once `gatewayFeatureRecheckInterval` (**30 s**) has
  passed; every `stable_diffusion_cpp` and `audio_cpp` child of every collect cycle
  reads the same answer. Without the memo, a gateway that knows the
  `stable_diffusion_cpp` type but not the source cost one authenticated
  `GET /api/agent/v1/features` per sd child per collect cycle (1 s default),
  for as long as that pairing lasted. 30 s is half the runtime driver's own
  60 s backstop on the same endpoint (`runtimePollInterval`), so the gate adds
  at most two requests a minute per agent however many sd children run. The
  price is latency: a gateway upgrade, or a rollback, reaches the capability
  probe on the first collect cycle once 30 s have passed since the agent last
  asked — within about 30 s of the gateway serving it, not on the next
  cycle. The round trip that does happen runs on the collect loop, so
  `gatewayDeclares` bounds it by `collectTimeout`, the same bound as the
  child probe that may follow it — the same reasoning that bounds every
  other per-child call on this loop.

  **The gate is re-checked on a cache hit, for an `sdcpp_capabilities` or
  `audiocpp_models` entry.** A verdict cached while the gateway declared the name is not sent
  while it no longer does — a gateway rolled back to a build without the
  source would otherwise drop every such sample's capability rows with a
  `Warn`, once per collect cycle, until the child restarted. The entry is
  kept, and sent again once the gateway declares the name again, without
  asking the child. Inside the memo's interval the re-check costs nothing; no
  other source, and no other type, consults the gateway at all.

  **The branch also NAMES the probe it took, and the name rides the wire**
  as `capabilities.source` (`sample.Capabilities.Source`:
  `llama_cpp_props`, `ollama_api_show`, `sdcpp_capabilities` or `audiocpp_models`). The gateway
  stamps its capability rows with what was reported rather than re-deriving
  the provenance from the spec type it pushed itself — the wire carries a
  `spec_id` but no runtime type, and an inferred provenance is the exact
  defect the row's `source` column exists to prevent ([Telemetry, Usage
  Analytics &
  Observability
  §8.4.3](telemetry-usage-observability.md#843-running-connections-active-requests)).
  The assignment sits INSIDE each branch, so the condition that picks the
  endpoint is the same condition that knows its name and there is no second
  copy to drift.

  The caching rule distinguishes **why** no verdict came back, not merely
  whether one did. A cache keyed by `(SpecID, PID, Type, Model)`, like the
  context cache, stores the whole verdict set
  (`collector.PropsVerdicts{LiveProgress, Caps}`
  — `LiveProgress` one of `"supported"`/`"unsupported"`/a deliberate `""`;
  `Caps` the seven capability verdicts (issue #154 added `Image`, issue #255
  `Speech` and `Transcription`) plus
  `Extra`) **and the source that produced it** only once the probe's
  answer is *stable*: a real `/props`, `/api/show`,
  `/sdcpp/v1/capabilities` or `/v1/models` document, any other well-formed body
  that simply is not that document, or one of exactly four conclusive
  refusals — **404** (no such route on this build), **401** or **403** (the
  route is behind an api key this probe cannot supply), **405** (the route
  exists, but not for this verb). None of those can change while this pid's
  process keeps running: the binary behind it, and the credential it was
  launched with, are both fixed at exec time. A *transient* failure —
  connection refused, a timeout, any OTHER non-2xx status (a `5xx` above
  all), or unparseable/truncated JSON — is never cached, exactly like a
  failed context probe, because it might describe a child still warming up
  rather than a conclusive answer. Classifying the three refusals above as
  transient is not a theoretical mistake: it re-GETs `/props` on every collect
  cycle (1 s default, 250 ms floor) for the child's whole lifetime, plus a
  `Debug` line per attempt. Collapsing this into "cache every
  non-empty verdict, retry every empty one" would re-probe `/props` on every
  single collect cycle, forever, for any non-llama.cpp child — a permanent
  per-cycle cost for a question whose answer cannot change; collapsing it the
  other way ("cache every verdict, empty included") would permanently
  misdiagnose a slow-starting child as incapable. This cache is kept
  deliberately **separate** from the context cache — a cached context size is
  proof only that the context probe succeeded on this pid generation, never
  that either capability verdict was ever established — so a lookup in one
  never consults the other. The evidence rule this probe applies to the
  fetched body for each verdict kind — and why both are byte-for-byte
  duplicates of the gateway's own copies — is [Telemetry, Usage Analytics &
  Observability
  §8.4.3](telemetry-usage-observability.md#843-running-connections-active-requests).

  **`Model` joined this key for the same reason it joined the context
  cache's, and it bites harder here.** One `ollama serve` process serves many
  models, so the reconciliation repointing a running spec at a different
  model — same PID, same `Type`, same everything about the process — changes
  which model's declared capabilities `/api/show` reports. A
  `(SpecID, PID)`-only key served the previous model's verdicts for that
  PID's whole life, and nothing about them looked stale: a vision model's
  verdict set read against a text-only model is a perfectly ordinary answer,
  so the mistake surfaced as a wrong capability row rather than as an error.
  The `/props` half does not depend on the model at all and the extra
  comparison costs it nothing — a llama.cpp child's model cannot change
  without a restart, which already re-arms the question through the PID.

  **`Type` joined this key in issue #154, as it already sits in the context
  cache's.** `Type` decides which document is read, and a `Type` edit is
  launch **metadata**: the reconciliation applies it to a RUNNING child in
  place, same PID (`sameLaunchShape` ignores it, §5.6). The case that forced
  it: a spec with no explicit type and an `sd-server` binary is `custom`
  under a gateway that predates the `stable_diffusion_cpp` type — detection
  fell back to `custom` there — and `stable_diffusion_cpp` under one that
  knows it, so upgrading the gateway retypes the running child. With `Type`
  outside the key, the `/props` `404` cached while the child was `custom`
  kept answering, and `/sdcpp/v1/capabilities` was not read until the child
  restarted. A retyped child is now probed for the document its new type
  names.

  **Do not take `Type` back out on the argument that a re-probe after a type
  correction reads the still-running OLD binary and caches an empty verdict
  set over correct data; it does not hold.** An edit that changes the binary
  is launch-affecting: the child drains
  (`StateDraining`, which this probe skips, since it runs only for
  `StateRunning`) and comes back with a new PID, which re-arms the question
  anyway. An edit that changes only `Type` leaves the binary as it was, so
  the re-probe reads exactly what a restart would read. What a wrongly set
  type costs is this PID's cached verdicts, replaced by whatever the new
  type's document says — typically a conclusive `404` and an empty set. The
  gateway keeps the rows it already stored, because an empty set writes no
  row (`writeBackOneRuntimeCapabilities` returns before any store call). The
  source still travels WITH the verdicts, so a hit reads the name of the
  probe that actually answered rather than restating that branch's
  condition.

  **An api-key-protected child's verdict is recovered at the gateway edge,
  not by teaching this probe a credential (issue #58, closed).**
  `${API_TOKEN}` substitution in a spec's args is a first-class feature
  ([§3.2](#32-placeholders-and-why-no-secret-enters-the-gateway)), so
  `llama-server --api-key ${API_TOKEN}` is an expected, supported launch — and
  llama.cpp marks only `/health` and `/v1/health` as public endpoints, so
  `/props` sits behind that key. This loopback probe still cannot
  authenticate — it is handed a loopback base URL and a `runtime.Status`, and
  `Status` carries no token at all — and that stays true by design, not as an
  oversight left open: `runtime.Status` is copied into every reported and
  logged place this feature touches, so keeping it token-free is what keeps a
  spec's credential out of all of them. Threading the sealed token into this
  probe instead was the originally sketched remedy, and it was rejected on
  exactly that basis. Such a child therefore still answers `401`/`403` here,
  still cached as a conclusive non-verdict (above), and this probe's own
  `live_progress_support` stays `""` forever — so the gateway writes that
  mapping no `live_progress` capability row at all, which is precisely how the
  row model spells "never determined" — but its
  `Capabilities` write is *not* `nil`: `401`/`403` sits in
  `ProbePropsVerdicts`' CONCLUSIVE set, so `stable` comes back `true` and
  `probeRuntimeChildProps` still reaches `capabilitiesSample`, which always
  returns a non-nil pointer even over an all-empty `collector.Capabilities`.
  Such a child therefore reports the non-nil, all-empty `Capabilities` —
  "detection ran, determined nothing" — described below; `nil` is reserved
  for a still-transient probe or an agent that predates the field. Otherwise
  unchanged, and it remains the fast path for every *unprotected* child, and
  the only source of truth at all for an agent that predates the passthrough
  below.

  The gap instead closes on the **gateway** side, at the edge that already
  attaches a credential for ordinary inference: the gateway's app-health pass
  probes the same child through the router's `GET /upstream/{model}/props`
  passthrough ([§4.1](#41-control-routes); issue #58), resolving and attaching
  that mapping's own `routing.SpecUpstreamAuth` credential per mapping — the
  same per-mapping resolution [§3.2](#32-placeholders-and-why-no-secret-enters-the-gateway)
  describes for inference. The premise this rests on is that the **router**
  injects no credential of its own and forwards `Authorization` verbatim, not
  that the agent holds no token at all — it does, from the runtime-config push
  that carries `${API_TOKEN}`'s resolved value. A mismatch between how the
  agent comments on that value and how it actually persists it was tracked
  separately as issue #61 (closed by
  [ADR-119](../09-architecture-decisions.md#adr-119--a-host-local-agent-key-keyed-interface-ids-and-a-sealed-token-cache-a-lan-servers-address-follows-its-reported-interfaces):
  the cached token is sealed with the agent key) — narrower, and not a reason this design needed to
  route a credential through `Status`. Once the gateway's probe
  establishes a real verdict this way, the persisted layers (1–2 of
  [Telemetry, Usage Analytics & Observability
  §8.4.3](telemetry-usage-observability.md#843-running-connections-active-requests))
  take over for that mapping and the shape-clause fallback described above
  never has to answer for it again. Both writers — this loopback probe's
  telemetry write-back and the gateway's own probe — apply the identical
  evidence rule and converge through the same compare-to-stored discipline, so
  which one's write lands first for a given mapping is never a contract. An
  operator can still work around a `custom`-typed spec's shape-clause opt-out
  the same way as before, by setting `Type` to `llama_cpp` explicitly. The
  same `{model}`-template pass resolves an api-key-protected child's
  `Capabilities` the identical way, through the identical credential, on the
  identical response — `applyCapabilityWrite` is this pass's other tail
  ([Telemetry, Usage Analytics & Observability
  §8.4.3](telemetry-usage-observability.md#843-running-connections-active-requests)),
  called right beside the live-progress write from one probe result, not a
  second request.

Every probe shares the agent's existing ~2 s collect timeout and is
best-effort throughout: a failure is logged at `Debug` and leaves the
corresponding field(s) at their zero value — it never fails the collect
cycle, exactly like every other collector in this loop. This is a
**separate** code path from `OP_AGENT_METRICS_URL`'s agent-wide scraper: that
setting targets **one** external `/metrics` endpoint and feeds the sample's
**top-level** `ActiveRequests`/`QueueDepth` — the way a *classic*,
non-managed application still reports load. The per-child probe targets each
managed spec's own resolved endpoint and feeds the corresponding entry in
`runtimes[]` instead; the two write disjoint fields and coexist on one agent
process without conflict. What the gateway does with `runtimes[]`'s numbers
once ingested — the context write-back and the per-server aggregate, both
gated on the `runtime_model_probe` capability — is [Telemetry, Usage
Analytics & Observability
§8.3.2](telemetry-usage-observability.md#832-shared-ingest-core); what the
Models catalog and routing do with the live active/queue is
[§11.7](#117-live-runtime-state-on-the-models-catalog) and [Routing & Model
Selection §3](routing-and-model-selection.md#3-candidate-scoring).

**Each probe also reports its own reachability, closing a blind spot the
numeric fields alone cannot.** A forgotten `--metrics` flag (or any other
misconfigured endpoint) used to fail silently — the scrape errored, the field
stayed at its zero value, and nothing told the operator the number was fake
rather than genuinely idle. `probeRuntimeChild` sets `MetricsProbe` and
`ContextProbe` on the same `RuntimeSample` entry alongside the numeric
fields, each one of the following (the last, `router`, on the context probe
only):

- **`na`** — no path is configured for this child at all (`MetricsPath`/
  `ContextProbePath` resolved empty, e.g. Ollama has no Prometheus-style
  `/metrics`). Not an error: the runtime type simply has no such endpoint.
- **`unreachable`** — a path IS configured but the attempt produced no value:
  connection refused (the forgotten-flag case), a non-2xx response, a parse
  failure, an unsafe path the SSRF guard refused to dial, or — context only —
  a probe that succeeded but returned a non-positive size.
- **`ok`** — the probe succeeded. For context, a cache hit also counts as
  `ok`: a cached size means a prior probe on this exact process generation
  already succeeded, so it is still an honest "reachable", never a fabricated
  one.
- **`router`** (context only) — the endpoint answered with a llama.cpp
  multi-model **router** dummy (`"role": "router"`, `n_ctx` 0), which has no
  measurable context for the server as a whole. Reported distinctly so a router
  server is not read as broken (issue #55); its per-model context lives behind
  `/v1/models`. The metrics probe has no such value — a router server's
  `/metrics` needs `?model=` and answers `400` to the bare GET, which the scrape
  now rejects as `unreachable` (previously a false idle `ok`).

Both fields are set only when the numeric fields are — a `StateRunning`
child with a live port — so a non-running child, or an agent that predates
this feature, leaves them at `""` and no reachability indicator appears
anywhere downstream. Computing them changes nothing about the probes' own
non-fatal behaviour: a failure is still logged at `Debug` and never fails the
collect cycle. `LiveProgressSupport` gets **no** third `MetricsProbe`/
`ContextProbe`-style reachability field of its own: its tri-state value
already carries that information, since `""` covers both "not yet
determined" and "never probed" identically, and no consumer needs to
distinguish them the way a fabricated `0` needed distinguishing from a real
one. `Capabilities` needs no reachability field either, for the identical
reason: `nil` already means "not yet determined/never probed," distinct from
the non-nil, all-empty struct a stable probe that determined nothing leaves
behind ([Telemetry, Usage Analytics & Observability
§8.4.3](telemetry-usage-observability.md#843-running-connections-active-requests)).
What consumes the two states: the runtime admin's "Probes"
column ([§11.5](#115-what-each-remaining-tab-shows)) and the Models-detail
gate that stops showing a fabricated `0` for the two probe-derived numbers
([§11.7](#117-live-runtime-state-on-the-models-catalog) — which also
explains why the context SIZE is not gated this way, being a persisted
mapping value rather than a probe result).

**What a benchmark records as a model's context size.** A speed or both run
and the standalone context probe (`startContextProbe`) read the size right
after they stream to the model, so the child is running
(`benchmarkContextSize`). Two sources answer, in order:

1. **The synchronous probe.** The gateway asks the application's effective
   context probe path (`routing.EffectiveContextProbePath`) with the mapping's
   own credential (`routing.SpecUpstreamAuth`). For a `server_agent`
   application whose stored `context_probe_path` is empty, which is what the
   portal stores, that is the router's `/upstream/{model}/props`
   ([§4.1](#41-control-routes)) on an agent that declares
   `runtime_upstream_props`. The router forwards to the running child's
   `/props` with the credential intact, so a key-protected llama.cpp child
   answers too. A `401`/`403` is logged at `Warn` as a wrong spec token. A
   speed run writes this answer to the mapping (`UpdateMappingContextProbe`);
   the standalone context probe only reports it.
2. **The agent's telemetry**, when the probe gave nothing, for a
   `server_agent` mapping with a launch spec on an agent that declares
   `runtime_model_probe`. The spec's status row is matched by `spec_id`,
   never by model name. A running row with a size answers at once, and a
   `na` or `router` probe ends the lookup at 0. Otherwise the benchmark waits
   up to `benchmarkTelemetryContextWait` (5 s) for the first fresh frame whose
   row is running with a probe result, and that frame is final: its size, or
   0. The agent re-probes a failure on every collect, so one fresh
   `unreachable` is final. This value goes into the result and the history
   row only; the mapping's column belongs to the ingest's write-back
   (`writeBackRuntimeContext`).

Nothing found is recorded as 0, which the history shows as "—". Per spec type:

| Spec type | Synchronous probe (`/upstream/{model}/props`) | Agent telemetry | Field | Stays unknown |
|---|---|---|---|---|
| `llama_cpp` | yes, with or without `--api-key`; needs `runtime_upstream_props` (0.7.0) | the fallback; needs `runtime_model_probe` (0.6.0) and a child without a key | `default_generation_settings.n_ctx` (per slot) | router mode (`context_probe: router`); a key-protected child behind a 0.6.x agent; agents before 0.6.0 |
| `vllm` | the child answers 404, so telemetry decides | `/v1/models` | `data[].max_model_len` | any child started with `--api-key` ([§13](#13-known-limitations-and-accepted-risks)) |
| `tgi` | 404, so telemetry decides | `/info`, public even with a key | `max_total_tokens` | agents before 0.6.0 |
| `ollama` | 404, so telemetry decides | `POST /api/show`; Ollama has no auth | `model_info.<arch>.context_length`: the model maximum, the column's documented meaning | agents before 0.6.0 |
| `stable_diffusion_cpp` | not applicable | not applicable | none | always: an images-only mapping gets no speed row, and the standalone context probe is refused and disabled for it |
| `audio_cpp` | not applicable | not applicable | none | always: an audio-only mapping gets no speed row, and the standalone context probe is refused (`benchmark.audio_only`) and disabled for it |
| `vllm_sr` | not applicable | not applicable | none from a benchmark | always: a `vllm_sr` mapping is decisions-only, so it gets no speed row and the standalone context probe is refused (`benchmark.decisions_only`). The context the agent reads (`data[].limits.max_input_tokens` of `/v1/models`, best effort) reaches the mapping through the ingest write-back, not through a benchmark |
| `sglang` | none (the `/props` probe is skipped), so telemetry decides | `/v1/models` | `data[].max_model_len` | a child started with `--api-key`, which protects `/v1/models` (`/health` and `/metrics` stay open) |
| `sglang_omni` | not applicable | not applicable | none | always: its `/v1/models` carries no context length, and the standalone context probe has no path to read |
| `strata` | yes, through the router, which forwards the gateway's credential | `/props`, with the spec token since agent 0.21.0 | `default_generation_settings.n_ctx` | none in practice: the synchronous probe answers, and the template needs agent 0.21.0 anyway (`${HOST_GPU_IDS_MAIN_LAST}`) |
| `custom` | yes, if the child serves a llama.cpp-shaped `/props` | only when the spec sets `context_probe_path`, and only for a child without a key | a best-effort scan for `n_ctx`, `max_model_len` or `context_length` | otherwise |
| Auto (`""`) | follows the type `EffectiveRuntimeSpecType` resolves | | | |

The registry's `subscribe` copies the current snapshot **and** registers the
subscriber channel under a single lock acquisition, so no publish between the two
can be lost (the `serverPerfRegistry` discipline). Delivery is non-blocking: a
full subscriber buffer drops that update and the subscriber catches up on the
next one. The subscribe snapshot can legitimately be a bare nil, so
non-nil-ness is enforced one layer up at serialization — and must be applied to
**both** the initial snapshot and every subsequent update.

**A status row carries the measurement AND its age; the stored row can only
carry the measurement.** Each row republishes the sample's own
`gpus[].vram_measured_mb` alongside `measured_at`, the **gateway's** arrival
time for the frame that carried it — never the agent's self-reported
`reported_at`, which is a claim rather than an observation. The stored value is
unchanged and remains the durable path (the write-back onto
`agent_runtime_spec_gpus`, which is what admission reads), but it cannot answer
"how old is this number?": `RuntimeSpecGPU` is `{SpecID, GPUIndex,
VRAMEstimateMB, VRAMMeasuredMB}` with **no timestamp**, and the write-back
deliberately skips an unchanged value (see [Telemetry, Usage Analytics &
Observability](telemetry-usage-observability.md) for that skip). So a reader
polling the store reads an arbitrarily old number as a fresh one, while
demanding that the number *change* fails in the normal case where a measurement
lands on exactly the value already stored. A caller that must attribute a
measurement to something it just did — the VRAM benchmark's strategy (a) — takes
only a value carried by a frame that arrived **after** the event it cares about,
which is the same watermark discipline a `stopped` transition needs
([§11.2](#112-restart-is-a-sequence-not-an-endpoint)).

Two honesty rules on those two fields, and both are contracts:

- **They are omitted together.** A frame that measured nothing — no measurer
  installed on the host, or a spec with no live process — carries neither, so a
  consumer never sees a timestamp with nothing to be fresh about. (`measured_at`
  is tagged `omitzero`, not `omitempty`: `omitempty` has no effect on a struct
  type, so a zero `time.Time` under it would reach every client as
  `0001-01-01T00:00:00Z` — a timestamp that reads as a very stale measurement
  rather than as no measurement.)
- **A measured `0` is dropped**, exactly as the store write-back drops it: `0`
  means *unknown* throughout this feature, and publishing it would make an
  absent measurement look fresh.

**Host RAM rides the sample as one spec-level scalar, `ram_measured_mb`, and the
live status frame forwards it.** RAM has no GPU axis and one process
backs one instance, so the figure sits **beside** `gpus[]` on the instance's
runtime entry, not inside it (a replicable spec reports one entry per instance,
and the gateway writes back the largest, `foldInstanceRows`): the managed child's resident RAM in MB (RSS, the private working set on
Windows, summed over the whole job tree for a `process_tree: job` spec, §3.9), declared by the agent feature `runtime_ram_measurement` (§7), `omitempty`,
and `0` is *unknown* — never measured, no measurer on this host, or the process has
exited — so an unmeasured spec and every agent that predates the field send no key at
all. The agent copies it from `Status.MeasuredRAMMB`, which is cleared when the
process exits for the reason the VRAM figures are (a number that describes a process
stops being true when the process does). The gateway's ingest writes it back onto
`agent_runtime_specs.ram_measured_mb` with the VRAM write-back's discipline: a
strictly positive value only, ownership checked once per distinct `spec_id`, an
unchanged value not rewritten.

**The gateway's live-status DTO (`RuntimeStatusDTO`, the SSE frame) forwards it** as
`ram_measured_mb`, set in `runtimeStatusDTOsFromSamples` from the sample's own
figure under the same honesty rules as `gpus[]`: a strictly positive value only (`0`,
an absent key and a negative number all leave the field zero), and `omitempty`, so an
unknown figure is absent from the wire rather than a `0` that reads as a measurement.
The `snapshot` and `update` frames share the DTO, so both carry it, and every frame is
a full snapshot: a frame that measured nothing (the process exited, or an agent that
predates the field) carries no key and clears the live figure rather than leaving the
last number standing. The durable write-back is unchanged and is still what survives a
restart; the live figure is volatile like the rest of the row. **It does not stamp
`measured_at`.** That field is the watermark of a *per-GPU* measurement — the VRAM
benchmark reads a non-zero `measured_at` as "this frame carries VRAM evidence" — so a
frame that measured only RAM (a CPU-only spec, or a host with no VRAM measurer) leaves
it zero, and there is deliberately no RAM counterpart of the watermark.

The portal's RAM column therefore prefers the **live** figure for a spec whose live
status row carries measured RAM: the cell is `max(RuntimeStatus.ram_measured_mb,
RuntimeSpec.ram_measured_mb, RuntimeSpec.ram_estimate_mb)`, with the status row joined
through the spec's own `id` (the stream's `spec_id`), so a fresh measurement reaches
the table on the next frame instead of when the specs are next fetched. The rule is
gated on the row *carrying* the figure, not on the row's `state`: the agent clears the
figure when the process exits, so the two coincide today, but it is the figure that
decides. The live figure joins the same `max()` as the durable measurement and the
estimate, so a live value below a larger durable one does not shrink the cell. A spec
with no live row (before the first frame, or after a gateway restart) or whose row
carries no RAM (a stopped or never-measured one) falls back to the **durable**
persisted value, which is why the write-back stays. The per-GPU VRAM cells and the
VRAM total follow the same rule per card: each declared GPU row shows
`max(live gpus[].vram_measured_mb for that index, vram_measured_mb, vram_estimate_mb)`,
so a measurement shows on the next frame instead of after a reload. A `wsl` spec needs
this most, since its VRAM is known only once its start window settles (§3.8), usually
after the list was loaded. A live figure for a card the spec does not declare is
ignored, and a cluster head keeps the durable figures its cluster total is built from.

For the wire shape of the stream and its unusual envelope key, see
[HTTP API Surface](../reference/api-surface.md); for the sample's two additive
keys, [Telemetry, Usage Analytics &
Observability](telemetry-usage-observability.md).

## 11. The portal admin surface

There is **no new top-level portal view and no new RBAC surface**. The runtime
admin lives in the existing drill-down: for an application whose type is
`server_agent`, the application row's existing "manage model mappings" action
opens `RuntimeAdminSection` instead of the ordinary mapping form. The row
action's label is deliberately unchanged; only the destination differs — so an
operator or maintainer looking for the runtime admin will not find it under a
runtime-shaped menu, and a UI contributor must not "fix" the shared entry point.
Because that section replaces `MappingSection`, it also owns the plain mapping
CRUD an agent-managed server needs — on a **dedicated tab**, and split from the
launch-spec form by ownership rather than by convenience (§11.4).

Five tabs: **model mapping**, **launch specs**, **co-residency** (a role-grouped
editor, [§11.5](#115-what-each-remaining-tab-shows)), **server limits**, and
**live status**. The mapping tab is leftmost because a
mapping is the parent row: a spec's id IS its mapping's id, `mapping_id` is
`unique` and `on delete cascade`, and a mapping can exist with no spec while a
spec can never exist without a mapping. Authorization is exactly the model-mapping write rule and is
enforced inside `portal.Service`, never in the gateway handler — see
[Security, Authentication & Authorization](security-auth-rbac.md).

**The type picker refuses a second `server_agent` before the form is filled in,
not after.** At most one `server_agent` application may exist per AI server —
only one agent runs there, and `AgentRuntimeConfig`'s "first match wins" lookup
is deterministic only because of that. The rule is enforced three levels down
(migration 68's partial unique index, the service's pre-read, and the 409
`application.server_agent_exists`), but until it also reached the create/edit
mask an operator could pick the type, fill in every field, submit, and only then
be refused. `ApplicationSection` now **disables** the `server_agent` option, and
states the reason on the field itself as `helperText`, whenever the server
already holds an agent application other than the row being edited.

Three details there are load-bearing and must not be "simplified":

- **Disabled, never filtered out of the list.** Opening an edit seeds the form's
  type from the row; a value with no matching menu item renders a *blank*
  combobox, so the operator cannot see what the application is while editing it.
  That is a usability defect, **not** a data-integrity one: an earlier version of
  this paragraph claimed a filtered option would make the edit form "a silent
  retype", and that is false — probed against a filtering variant, the save path
  still sends `type: server_agent`, because the form holds the seeded value
  whether or not a menu item matches it. The blank field is reason enough; the
  overstatement is what invites the "fix" that brings it back. The
  predicate excludes the edited row's id, mirroring the service's `excludeAppID`
  exactly (create passes `""`, update passes `app.ID`): that application keeps
  its type selected, selectable and re-saveable, and can switch away and back
  before saving, while retyping *any other* application to `server_agent` is
  blocked — the second write path the backend guards with the same sentinel.
- **The reason rides on the field, not on the option.** MUI leaves
  `disabledItemsFocusable` false, so arrow-key navigation skips a disabled
  option entirely and a tooltip or `title` anchored there would be unreachable
  by keyboard and screen reader. `helperText` is wired to the combobox through
  `aria-describedby`, so it is announced on focus, before the menu is opened.
  Its wording carries the rule, the reason for it, and the remedy (edit or
  delete the existing application); the 409's own string stays terse because
  `formatPortalError` prefixes it with the raw error code.
- **It is an affordance, not the enforcement.** The applications list is fetched
  once and never polled, and it reads as empty both while the first fetch is in
  flight and after one failed — and the create button is not loading-gated. In
  each of those windows the gate silently opens, the operator submits, and the
  409 is what refuses them, with the form left open and every typed value
  intact. Neither the error-code mapping nor either store-level backstop may be
  dropped on the grounds that "the portal prevents this now".

On a server flagged `managed_runtime_only` the applications view steers the
operator rather than letting them fail: a standing informational banner; the
create button hidden once the server has its one `server_agent` application; the
create form seeded to type `server_agent`; every other type **disabled on
that create form**, with the reason on the field; and an auto-drill into the
single `server_agent` application the first time the list resolves. That drill
**latches once per mount** on purpose — the 0→1 transition caused by the
operator's own create does *not* bounce them out of the form they just
submitted, and the latch also stops the drill re-firing on the parent list's
poll.

**That type gate is CREATE-ONLY, and the `&& !editing` in its predicate is
load-bearing.** `Server.ManagedRuntimeOnly` is read in exactly one place in the
service — inside `CreateApplication`, against the raw requested type — and
`UpdateApplication` never looks at it. A portal gate written as plain
`managedRuntimeOnly` would therefore refuse, on an *edit*, writes the backend
accepts, and refuse them **silently**: a disabled option produces no error code
to look up, so the operator has nothing to search for. That is a worse failure
than the one the affordance closes. The gate follows the backend's own scope or
it is a defect. Unlike the `server_agent` gate above this one reads the *server*
DTO rather than the applications list, so no fetch window opens it — but that
DTO is fetched by the parent list and never refreshed here, so a `PATCH` that
sets the flag afterwards still leaves the form offering every type, and the
409 remains the enforcement.

**Two reasons share one `helperText` slot, and they are co-reachable — through
exactly one window.** In the settled state they cannot co-occur: on a managed
server that already holds an agent application the create button is not rendered
at all, so the create form — the only place the managed reason applies — cannot
be opened. While the *first fetch* is in flight `applications` reads `[]` and the
create button is not loading-gated, so it can, and both reasons then bite at
once. Composed narrowest-first ("only `server_agent` is creatable here", then
"and that one is taken"), which together say the intersection is empty — exactly
what the then-fully-disabled option list shows. With one agent application that
composed state is transient (the auto-drill fires on the same settle and
replaces the form); with two — the pre-migration-68 duplicate case — it
persists, which is the state the suite pins. The same slot also carries the
`stable_diffusion_cpp` note while that type is selected, after any reason, so
the note is announced with the field as well.

**The vanished create button says why, and stays hidden rather than becoming a
disabled one.** Once the server holds its agent application the two backend
gates intersect to the empty set — `managed_runtime_only` permits only
`server_agent`, and the one-agent rule refuses a second of it — so no create of
any type can succeed and the button is not offered. A second sentence in the
existing info banner, rendered on the *same* condition as the button rather than
restated, gives the reason. This is deliberately the opposite call to the one
made for the type option, because the alternatives are not the same: removing an
option from a select blanks the combobox (the form's `type` is seeded from the
row whether or not a menu item matches it), whereas removing a button costs
nothing structurally — and the reason must be readable without a hover.
`helperText` gave the field such a carrier via `aria-describedby`; a disabled MUI
`Button` is out of the tab order and sets `pointer-events: none`, so its only
reason-carrier would be a `Tooltip` on a wrapper span, unreachable by keyboard
and screen reader — issue #26 again. Plain text in the reading order, where the
button was, beats both. The banner keeps its own text node so it stays matchable
exactly.

**The flag is written from the server form, not from this screen.** Everything
above is driven by `managed_runtime_only` as it arrives on the server DTO; the
control that sets it is a checkbox in `ServerList`'s create/edit mask, beside
name, domain, status and owners, and it is on **both** paths because
`portal.CreateServerRequest` carries the field too — a managed-only server can
be provisioned in one `POST` rather than created and then `PATCH`ed. It is
deliberately **not** on the server-limits tab beside `runtime_max_processes`,
where it would look at home: that tab is reachable only through an existing
`server_agent` application's manage-models action, so a control there could
first be set only *after* creating the very application the flag governs, which
is not when an operator wants it.

**Its authorization is the plain server-update rule, and the control must not
invent a stricter one.** `UpdateServer` runs `authorizeServer` (system scope, or
a server owner, or a manager of one of the server's admin groups) and then adds
exactly one field-level check — `req.OwnerIDs != nil && !isAdmin(principal)` →
`ErrServerForbidden`. `ManagedRuntimeOnly` has no such check, and the HTTP layer
asks only for `scopeGatewayUse`, so a **server owner** may flip it. The owners
field sitting directly below it in the same form *is* gated on `isAdmin`,
mirroring that one backend check; copying that gate onto this checkbox would
hide a control the backend accepts, and is the obvious wrong move for anyone
reading the two fields side by side.

**The `*bool` is load-bearing on the edit path.** `UpdateServer` applies the
field under `if req.ManagedRuntimeOnly != nil`, so the wire has three states,
not two: absent = leave unchanged, `true` = restrict, `false` = lift the
restriction. `submitEdit` therefore sends the key **only when the checkbox
differs from the value the form was seeded with**, and then in whichever
direction it moved. Sending the checkbox state unconditionally compiles, passes
a "the switch works" test, and is still a defect: every save made for an
unrelated reason — a rename, a status change — would restate the policy from
whatever this form last read, and on a server another operator flipped in the
meantime it would restate it wrong, clear the flag, and return an ordinary 200
with nothing to notice. The seed is captured once per form open and is not
re-synced by `applyServerUpdate`, so a panel save that brings back a fresher DTO
cannot turn an untouched checkbox into a policy write. Create has no such case —
a row that does not exist has no value to leave unchanged — so the create body
states the value outright.

**The checkbox's caption carries two consequences the label cannot.** Both are
invisible from the control and neither is guessable: the flag is **not
retroactive** (the service reads `Server.ManagedRuntimeOnly` inside
`CreateApplication` only, so applications that already exist keep running and
stay editable to any type), and once the server holds its one `server_agent`
application the applications view stops offering a create button **at all**. The
caption is a real element wired to the checkbox through `aria-describedby`, not
a `title` or a `Tooltip` — announced on focus, reachable by keyboard, the same
call `helperText` makes on the type field above and what issue #26 asks for.

### 11.1 Writes are full-document replaces, gated on their own GET

Every runtime-domain write is a **full replacement**: the spec PUT applies the
whole spec verbatim, the co-residency PUT replaces the application's complete
set of explicit pairs (and carries its mode), the GPU-budget PUT replaces the
server's complete budget list.
See [ADR-029](../09-architecture-decisions.md#adr-029--runtime-domain-writes-are-full-document-replaces-gated-on-their-own-get).

The hard rule that follows: **a control that triggers such a write must not
exist until its own GET has resolved.** `null` (not loaded yet) and `[]` (loaded
and genuinely empty) are different facts, and the idiomatic `data ?? []`
collapses them — a single click in the old co-residency matrix landing before the
pair list settled once PUT a one-pair list as the *entire* pair set, erasing every
saved pair (the editor that replaced it keeps the gate and sends the whole
document); a Save
click before the budgets settled PUT an empty list and erased every configured
budget. Both produce a successful 200 with no error anywhere. While not ready
the tab renders a loading line **instead of** the form, not a disabled form, so
there is nothing to click.

Three refinements of that gate, each with its own silent data loss:

- **`ready` must exclude a failed reload over an existing payload.** A reload
  failure leaves the previous payload in place, so a "data is present" test
  reports ready; a co-residency edit then computes the whole new document from
  pairs it just failed to refresh, and the budget form is worse because its rows
  are only re-seeded when the payload changes — on a failed reload it is still
  fully populated with pre-failure values and looks perfectly normal while Save
  PUTs them as the complete replacement set. The shared states are therefore
  `loading | error | stale-error | ready` (`resourceState` / `ResourceFallback`,
  extracted here as the canonical rendering for `useResource` call sites), and
  `error` must be tested **before** `data !== null`. On this screen the reachable
  trigger for a re-fetch — and hence for `stale-error` — is the **language
  switch**, not a server switch: a server switch remounts the component, while a
  locale change re-runs every loader without remounting anything.
- **A full-replace write also needs an in-flight guard, not only a load guard.**
  Two quick matrix toggles each computed a correct list, but reconciling from a
  late first response overwrote state that already reflected the second, and the
  next toggle PUT a list missing a pair (the editor keeps the same fix for the
  same reason, and shows why it is disabled). The fix is disable-while-in-flight, not
  a queued click: every other full-replace write on the screen already disables
  its trigger, and a silently queued click is easy to mistake for a dropped one.
- **Writes are additionally gated on the runtime report having settled**
  (`reportStatus === 'ready' && !fileMode`). Until the report resolves the portal
  does not know whether the screen is about to become read-only, so it must not
  offer any edit affordance. Dropping the report half leaves only `!fileMode`,
  which a test asserting file-mode read-only alone does not catch.

A failing report GET is a **third state that must be named on screen**, not
silently equivalent to "not loaded": the screen renders a banner saying the
server's operating mode could not be determined, keeps writes off, and offers a
retry.

Three more rules on this screen generalise:

- **An `admin_state` write builds its PUT body by rest-spreading the spec it
  has just read** and replacing the one field, never by assembling an explicit
  field list — so a field added to the spec later carries through instead of
  being silently defaulted. "Pin as running", "Pin as stopped", "Clear
  override" and both writes of a restart (§11.2) read the spec with their own GET inside the
  action, once the override actions are locked and within the same bound as
  the write, and a failed GET writes nothing — and so does a spec that read as
  deleted, or still being deleted, since the write is an upsert that would
  otherwise create it again. When one of this screen's own writes to the spec
  commits while that GET is in flight, the cache refuses the read, and the body
  comes from the newer document that write left in the cache instead. The
  per-mapping cache alone would not do: it is loaded once per mapping and
  refreshed only by this screen's own spec reads and writes, so a cache loaded
  while a benchmark run had lifted the server's pins still carries
  `pinned: false` after the run, and the next override click would undo the
  run's re-pin
  ([§11.10](#1110-load-time-of-an-agent-model-the-stop-all-the-temporary-unpin-and-the-override-lease)).
  A status row whose spec is not loaded still offers **no** override actions
  rather than synthesising a body. A test that
  asserts only that `admin_state` came out right passes against a body that has
  quietly reset the operator's binary path, args, timeouts and GPU rows.
- **When a control's meaning depends on state that may be unknown, the unknown
  case resolves to the *smaller* operation, and one function decides for both
  the label and the endpoint.** The specs list offers a single Delete that means
  either "delete the runtime spec" or "delete the mapping" — the latter
  destroying the model route. Deriving that from "no cache entry" read *unknown*
  as *no spec*, so during the per-row fan-out and permanently on any row whose
  spec GET failed, the destructive branch was the **default**. One
  `deleteMeaning()` now answers `spec | mapping | unknown`, read by both the row
  action and the confirm handler — their disagreement having been the actual
  defect — with `unknown` falling through to the smaller operation.
- **Only the latest form open fills the launch-spec form.** Edit re-reads the
  spec with its own GET, and the list stays clickable while that GET is in
  flight, so the operator can open Edit on another row, or Create, before it
  lands. A GET answering for a superseded click still reaches the per-mapping
  cache, but fills no form field, switches no view and reports no error, and
  it leaves the loading lock to the latest click. Without that, a late answer
  for an earlier click would switch the form to that mapping's spec while the
  names stay the later mapping's, and the save would write the later
  mapping's upstream model name onto the earlier mapping.

### 11.2 Restart is a sequence, not an endpoint

`admin_state` has exactly three valid wire values: `""`, `"force_running"`,
`"force_stopped"`. **There is no restart value and no restart endpoint** — the
runtime API is deliberately state-shaped (see
[ADR-026](../09-architecture-decisions.md#adr-026--gatewayagent-control-is-desired-state-not-commands)),
so a "restart" is a three-step UI sequence: write `force_stopped`, wait for the
stream to report the spec `stopped`, then clear the override. (The live view's
transient Start and Stop are the stated exception to the state-shaped rule:
they persist nothing, travel as request-scoped calls that are answered or fail
rather than as frames a reconnect can lose, and leave the desired state in
`admin_state`;
[ADR-095](../09-architecture-decisions.md#adr-095--manual-start-and-stop-are-transient-pin-is-the-persistent-override-and-a-stop-goes-highest-index-first-never-below-the-protected-floor).)
Because there is no endpoint, the sequence carries all the correctness burden:

- One flow at a time; while it runs, **all** override actions on **every** row
  are disabled, because any `admin_state` write would fight it.
- Restart is offered only on a row whose `admin_state` is `""` — the sequence
  ends with *no* override, so offering it on a `force_running` row would silently
  discard that override, and on a `force_stopped` row it is meaningless.
- Restart is offered only on states from which a `stopped` frame can actually
  follow: `running`, `starting`, `draining`, `backoff`, `start_failed`,
  `crashed`. On `stopped`, `pending_vram_unknown` and `not_permitted` a
  `force_stopped` write with no live process does nothing at all — no state
  change, no frame — and the manager's changed-spec reset covers only
  `start_failed`/`crashed`/`backoff`. Offering it there means the UI waits out
  the full timeout, reports a failure, and leaves `force_stopped` in force: a UI
  action that made a model unavailable and reported it as a timeout. An unknown
  state from a newer agent is treated as non-restartable for the same reason. The
  gate is re-asserted **at click time against the latest stream frame**, because
  a row can go non-restartable between the render that enabled the button and the
  click.
- **The sequence completes on a state *transition*, not a state.** Watching the
  current rows for `stopped` confirms whatever is already true, so a `stopped`
  frame predating the sequence's own write completed it immediately and fired the
  clear PUT back-to-back with the stop PUT — releasing a process the in-flight
  write was about to stop. A monotonic frame watermark captured when the
  `force_stopped` write *resolves* is what fixes it.
- The mapping id (the write key) is captured at flow start, and the clearing
  step reads the spec by that id with its own GET (§11.1), so the final write
  depends neither on a stream join still resolving, nor on a synthesized body,
  nor on a cached document older than the wait. The
  deadline is **absolute**, so re-arming on each phase change cannot extend the
  overall bound.
- A row vanishing from the stream gets an 8 s grace period before the sequence
  treats it as deleted, because gateway-side status is volatile RAM: a gateway
  restart empties the list entirely and the next sample refills it, so treating
  one empty frame as a deletion would abort legitimate restarts on every gateway
  bounce. When the row is gone for good, **no clear PUT is sent at all** —
  PUTting a spec whose mapping may have been deleted would either 404 or
  resurrect a spec the operator just removed.
- **A spec delete during the wait decides the clear, not the stream alone.**
  Delete stays available while a restart waits, and the spec PUT is an upsert,
  so a clear PUT the backend handles after the DELETE creates the deleted spec
  again, with no override. While a spec DELETE for the flow's mapping is in
  flight, a `stopped` frame therefore does not complete the sequence; a later
  frame does, once the DELETE has settled. The clearing step sends no PUT, and
  shows the same notice as a vanished row, when the document it reads is no
  longer configured (the delete committed) or carries another spec id (the spec
  was deleted and created again, and its `admin_state` is the operator's new
  choice). A failed DELETE leaves the spec in place, and the clear goes ahead.
  A DELETE confirmed while this read was itself in flight holds the clear
  instead: the flow returns to `waiting`, and the next frame once the DELETE
  has settled decides between the two outcomes above.
- **On timeout the override is deliberately not cleared.** The portal cannot
  distinguish a wedged child from a merely slow one, and clearing would hand
  control back to normal policy at an unknown moment. The notice states plainly
  that force-stop is still in effect and must be cleared by hand.

**The wait is bounded at 120 s (`RESTART_STOP_TIMEOUT_MS`), and the number is
derived, not guessed:** an agent on the POST transport picks a changed desired
state up only on its own runtime poll (60 s), and a row in `backoff` has its own
timer capped (60 s) before that poll applies — 60 + 60 lands exactly on 120 s,
with the drain grace, kill grace and the ~1 s status sample all fitting inside. A
WebSocket-connected agent gets the push immediately and normally finishes in
seconds, so for that transport the bound is far longer than needed; a shorter
bound would mean introducing transport state as a second source of truth into
this screen.

> **Insurance.** That bound is derived from four **agent-side** constants —
> `runtimePollInterval` (`internal/agent/agent.go`), and `backoffCap`,
> `drainGrace` and `killGrace` (`internal/runtime/manager.go`) — across a
> process boundary and across two Go modules, with **nothing in either codebase
> enforcing the link**. The derivation is written out in the comment above
> `RESTART_STOP_TIMEOUT_MS`, and that comment is the only connection that
> exists. A change to any of those four must be checked against the portal's
> bound, and vice versa.

The `admin_state` writes of Pin and Clear override, and a restart's clear, are additionally bounded client-side by a 30 s watchdog,
because the portal's HTTP transport has no `AbortController`: nothing else ever
gives up on a request, so a PUT that never settles would leave the busy flag set
for the life of the page, disabling every action on every row with no escape but
a reload. It also covers the action's own read of the spec (§11.1). A restart's
stop write and its read are bounded by the restart's 120 s instead. It is
deliberately far shorter than the restart bound — this one bounds two gateway
round trips, a read and the write of one document, that one bounds an agent-side
process lifecycle. Each flow also carries a run token, so a response landing
after its bound cannot toast success, re-lock the table, or resurrect a sequence
the operator has been told is over — **but the token must gate only the
user-visible half.** An abandoned write that later *succeeds* still changed the
server, so the locally cached spec is updated regardless; otherwise the cache
holds `force_stopped` while the server holds `""` and the row offers an action
that is already done — in the worst case hiding "Clear override" immediately
after the timeout notice told the operator to clear one by hand.

Restart notices render at **screen level, last in the banner stack**, not inside
the status tab: the sequence is bounded at two minutes so switching tabs during
it is ordinary behaviour, every notice instructs the operator to act on *another
tab*, and what they report — a model left admission-blocked behind a
`force_stopped` override — is the one message on this screen that must not be
missable. They are cleared by any successful spec write that lands an empty
`admin_state`, deliberately not correlated to the notice's own mapping, because
the operator who reaches the specs tab has just performed the remediation.

### 11.3 What each tab shows

**Model mapping.** The same table and the same create/edit mask an ordinary
application's model screen shows — one definition of each
(`shared/mappingColumns.tsx`, `MappingForm.tsx`), rendered by both screens, so
"the same table" is enforced rather than intended. A missing column is visible
on screen; a metric field added to one *copy* of the mask and not the other
would not be, which is why the form is shared and not merely imitated.

Four things the ordinary screen offers are **absent here**, each because it
would break something specific to an agent-managed server:

- **Delete** — `agent_runtime_specs.mapping_id` cascades, so deleting a row
  here would silently destroy a launch spec the operator never saw. The specs
  tab already decides between "delete the spec" and "delete the mapping" and
  refuses to guess while the spec state is unknown.
- **Create** — creating a model here is two sequenced writes (mapping, then its
  spec); a plain mapping create would mint a route the agent can never start.
  The panel says where creation lives instead.
- **Modelle synchronisieren** — a sync disables every mapping whose
  `app_model_name` the agent's `/v1/models` does not list, and the agent lists
  only *enabled* specs, so one click would take every cold-configured model out
  of service. (The background `model_sync` health mode can still do this; the
  button is what is removed, not the coupling — §13.)
- **Benchmark** — it is navigation, not a table action: it replaces the whole
  render with the benchmark area and its own breadcrumb bar inside a screen
  that already has one. Per-model runs stay reachable from the server's
  benchmark area, whose scope selector offers each mapping.

The tab is deliberately **not** gated on `writesAllowed`. §11.1's rule exists
for full-document replaces; the mapping PATCH merges per field. Substantively, a
mapping is a gateway route and stays real on a file-mode server — the specs are
ineffective there, but taking a model out of service still matters.

The rows are the screen's single copy of the mapping list, shared with the specs
table, the co-residency editor's model list and the live-status `spec_id` → mapping join, so a
rename or a status flip here is immediately true on every other tab with no
refetch.

### 11.4 Which screen owns which field

The two model names are **not interchangeable**, and after the split each screen
shows both but edits only its own:

| field | model-mapping tab | launch-spec form (edit) | launch-spec form (create) |
|---|---|---|---|
| `gateway_model_name` | editable | read-only | editable, required |
| `app_model_name` | read-only | editable, required | editable, required |
| `status` | editable (form + row toggle) | not shown | not shown |
| metrics, the `metrics_locked` checkbox, and the `is_mtp`/`vision_capable` capability selects | editable | not shown | not shown |

The **mapping** owns the gateway-facing name and the active/disabled status:
`status` gates whether the gateway routes the model at all, and the
runtime-config document never reads it (§8.1). The **runtime spec** owns the
application model name, because that name *is* the spec's `upstream_model` — the
only thing `${MODEL}` expands to when the agent builds the process argv (§3.2),
and the gateway-facing name has no placeholder at all. Changing it under a live
process re-keys the agent's upstream index to a name that process does not
serve, which is a decision that belongs behind the form showing the args, not on
a tab an operator visits casually. It stays *visible* (read-only) on the mapping
tab because the portal never warns about `${MODEL}` with an empty upstream name.

Read-only is that boundary, not a convenience, and **a form does not send a
field it does not let you edit**: the spec form's mapping call is
`{ app_model_name }` alone, and the mapping tab's omits `app_model_name`. Every
field of the mapping PATCH is a pointer, so an omitted key carries no value for
that field; re-stating a value the form captured when it opened is how a second
writer silently reverts the first *on every save*. The `status` case is the
sharp one: the spec form's state defaulted to `active`, so leaving the key in
the body while removing the control would make every launch-config save
re-enable a model an operator deliberately took out of service — no error, no
diff, and no column on the specs tab that contradicts it.

**The two capability controls are SELECTS with three states, and the one place
this form has to prove the operator said something before it writes.** `is_mtp`
and `vision_capable` are no longer mapping columns — each is a capability row
whose `manual` source outranks every probe and the vision benchmark
permanently ([ADR-039](../09-architecture-decisions.md#adr-039--per-model-capabilities-are-child-rows-with-ranked-provenance-and-the-eleven-columns-are-dropped)).
A checkbox could not represent that table: unknown is the ABSENCE of a row, and
a verdict of `no` is a real decision, so `unknown`/`yes`/`no` needs the shared
three-option `SelectField` (the same control three other screens use for a
"follow global" empty option — there is no tri-state checkbox in this portal).
Each control seeds from the DTO's capability ROW, never from the folded
`is_mtp`/`vision_capable` boolean, which reads a determined `no` and a missing
row as the same `false`.

**The seed is what the write is proved against, and it is captured when the
form opens.** `MappingForm` seeds once and never re-syncs from props, so submit
compares each control against that captured value and emits: nothing at all
when it is unchanged, and otherwise ONE `capability_verdicts` entry holding the
value it was moved to — `yes`/`no` for a verdict, `''` for *unknown*, which
DELETES the row. The legacy `is_mtp`/`vision_capable` booleans are never sent
for these two capabilities (naming a capability in the map and sending its
boolean is a `400`), and they could not carry the same meaning anyway:
`Service.UpdateMapping` compares a BOOLEAN against the two-state fold of the
stored rows, where a verdict of `no` and a missing row are both `false`, but a
map ENTRY against the stored row itself. That split is what lets an operator
move a control from *Unbekannt* to *Nein* and have it stick, while an old
cached bundle that submits `vision_capable: false` on every save still writes
nothing. Without the seed diff, a save that changed nothing but a throughput
figure would launder an untouched control into a permanent operator verdict,
freezing out every probe and the benchmark for a capability no one ever
actually stated. A create needs no comparison — nothing is on file yet, which
is also why `''` is unreachable there — but it takes the same map, so a stated
`no` works there too, and it wins over both the legacy boolean and the
backend's MTP name heuristic; the legacy booleans on the create request are
plain bools, so only their `true` direction writes, an unset `false` being
indistinguishable from a control the operator never looked at.

**The reset rides on the mapping PATCH, and that is structural.** A delete
fired from a button inside the open form would be self-undoing: the form does
not re-seed, so the operator's next unrelated edit would re-establish the
verdict they had just relinquished — with an ordinary 200 and nothing on
screen. Carrying the intent in the same request removes that window, and the
response is the post-write DTO so the next render seeds from truth. **The
unknown option's caption is per-capability**, because the honest answer
differs: `vision` (and video/audio/tools/live_progress) come back on their own
within about a second of the next telemetry write-back or one app-health tick
— *but only when the upstream really is a llama.cpp `/props` document*; for a
router-shaped body, or vLLM/Ollama, nothing re-detects them. Nothing re-probes
`mtp` at all on an existing mapping (the legacy name heuristic writes its row
only for a brand-new one, and a re-sync skips an existing mapping), so
returning it to unknown discards the verdict until a human sets it again —
which costs this column's own `yes` and the operator's record of the guess,
and nothing else: the scorer's flat MTP bonus that once read this verdict is
deleted, and the caption says so
([ADR-040](../09-architecture-decisions.md#adr-040--the-flat-mtp-bonus-is-deleted-mtp-splits-into-a-declared-trait-and-an-observed-one)). Do not replace those two captions with one shared
"let detection decide again"; an i18n test asserts they stay different in both
languages. `metrics_locked` stays a **checkbox** — a policy flag over the
numeric metrics, which ADR-039 is explicit does not guard the capability table
any more.

**Omission removes the clobber, not the race, and this split is the first thing
that makes two simultaneous mapping writers a designed workflow.** Since issue
#65 `Service.UpdateMapping` no longer writes the whole struct: `UpdateMappingEditable`
writes the operator columns plus only the metric columns the request actually
supplied, so a writer can no longer revert a field it never sent — the
machine-owned metric class (a background probe reverted by an unrelated operator
save) is closed on both channels, the backend write and the form's always-submit
body. What is NOT closed is two PATCHes naming the **same** column: with no
compare-and-set the later writer still wins. The split shrinks the fields both
screens send from three to zero, which is what stops the overwrite happening on
*every* submit; it does not close that same-column window. That remaining window
is a **backend contract gap** (the endpoint has no `If-Match` and the row has no
version column), recorded as its own entry in [§11.1 Operational
risks](../11-risks-and-technical-debt.md#111-operational-risks) rather than
worked around here. Nothing below should be read as saying the two screens
cannot race.

**Nothing server-side enforces this.** No mapping endpoint special-cases
`server_agent` (the type is read only to decide whether to push a runtime-config
notification), and `PutRuntimeSpecRequest` has no name and no status member at
all — the spec endpoint is *physically incapable* of writing any of the three.
Those fields ever appeared on the spec form only because submit makes a second
call to the mapping endpoint. The split is therefore a portal-side convention
held up by the comments at both call sites and by the regression test named
after its failure ("a spec edit on a disabled mapping does not re-enable it").

**Create is the deliberate exception** and keeps `gateway_model_name` editable
and required: that call creates the mapping whose returned id keys the spec PUT,
the backend refuses an empty gateway name, and the spec form is the only
mapping-create path a `server_agent` application has — the mapping tab has no
create button. `status` is dropped from create too, with no behaviour change
(`CreateMapping` normalises an absent status to active), so the form carries one
rule rather than a create/edit special case.

### 11.5 What each remaining tab shows

**Launch specs.** One form maintains the mapping and its spec together, so
creating an agent-managed model is **two sequenced writes** with the partial
failure handled explicitly: if the mapping create fails nothing else runs; if the
mapping is created but the spec PUT fails, the mapping stays in the list visibly
unconfigured and the toast says so, followed by the underlying error. Deletion is
contextual for the same reason — a configured row's delete removes the spec only
(keeping the mapping for re-sync), an unconfigured row's delete removes the
mapping, which is safe because the spec's `mapping_id` foreign key is
`on delete cascade`.

The specs table's live-state column is labelled **`runtimeLiveStatus`
("Live-Status"), not `tableStatus` ("Status")**, and that is a rule rather than a
preference: the mapping tab immediately to its left carries a "Status" column
meaning the mapping's *active/disabled*, while this one means the process's
*running/stopped/unknown*. **Two adjacent tabs must not label two different facts
with one word.** The column `id` is deliberately unchanged (`live_status`), so
stored column preferences survive the relabel. It is pinned by
`RuntimeAdminSection.test.tsx`'s *"labels the two tabs' status columns with two
different words"* — which asserts the **column headers on both tabs**, in both
directions. The tab-strip assertions that scope `getByRole('tab', …)` because the
label now matches twice are **not** coverage for it: they read the tab's label,
which the relabel did not touch, and they pass either way.

**Immediately beside `live_status` sits a second, independent signal:
"Probes".** One column answers "is the process running"; the next answers
"can we actually see its numbers" — a `server_agent` process can be
`running` and still have its metrics or context endpoint silently
misconfigured, which is exactly the blind spot
[§10](#10-runtime-status-volatile-and-a-full-snapshot-every-time) closes.
The column renders two independent chips, **M** (metrics) and **C**
(context), joined to the row by the same `spec_id` the live-status column
uses; a probe reported `""` (no running child, or a pre-feature agent)
renders no chip at all rather than a placeholder, and a row with neither
chip renders nothing in this column. Colour follows the portal's three-class
status model exactly — `ok` → the success/green chip, `unreachable` → the
`watch` chip (the portal's only non-green, non-neutral colour), and both `na`
and `router` → the neutral `standby` chip — and neither `na` nor `router` is
ever rendered as a warning: an `na` metrics probe means this runtime type
genuinely has no `/metrics` endpoint (Ollama), and a `router` context probe
means a valid llama.cpp multi-model router server (issue #55); colouring
either like `unreachable` would make a perfectly healthy server look broken. See [Status
colours](theming-and-i18n.md#9-status-colours-there-are-exactly-three) for
why `watch`, not a fourth colour, is the only shade available for
"configured but failing".

Each chip carries a tooltip spelling out what its state means, and that
tooltip is wrapped as `Tooltip > <span> > StatusChip`, never
`Tooltip > StatusChip`. MUI's `Tooltip` works by cloning its event handlers
(and a ref) onto its child, and the shared `StatusChip` takes only
`{ status, label }` — it spreads nothing onto the inner `Chip` and is not
`forwardRef` — so a tooltip attached directly to it has every prop silently
dropped and never opens. The wrapper element is the same
`Tooltip > span > item` shape `RowActionsMenu` uses to explain a disabled
menu item, and it keeps the shared chip's contract unchanged.

Four field semantics the form encodes rather than leaving to guesswork:
`vram_measured_mb` is agent-owned and always ignored on write, so it renders as
read-only text and never as an input; the **RAM estimate** is one spec-level
field, not a column of the per-GPU rows (RAM is host-scoped, §5.1), whose hint
says what `0` means (*unknown*, not "needs none") and that the agent also
measures the process and the table shows the larger of the two — it has to stay
bound to the form's state and to the request body even where the layout moves it,
because the PUT is a full-document upsert and a save that omitted it would clear
an estimate set through the API (the measurement has no request field at all, so
the body drops it rather than echoing it back); there is **no VRAM-lock control**
any more (§5.1, migration 97), so a measurement above the GPU budget is answered
by the budget, not by a per-spec switch; and `listen_port: 0` means "the agent
picks a free ephemeral port", stated as helper text rather than left to look
like an error.

**The specs table shows the effective values admission uses**, never the bare
estimate: the per-GPU cell is `max(live, measured, estimate)` of that row, a **VRAM
total** column sums those across the spec's GPUs (a card whose demand is still
unknown adds nothing, so a partly unknown total is a floor), and a **RAM** column
shows `max(live ram_measured_mb, ram_measured_mb, ram_estimate_mb)`. The live figure
is the spec's row on the status stream when it has one carrying the measurement
(per card for VRAM, `gpus[].vram_measured_mb`; spec-wide for RAM, §10) and drops out
of the `max()` otherwise; an unknown value is an em dash, never a `0 MB`. Both summary
columns sort by magnitude and the cell text carries the unit while the column `value`
stays the bare number. So a fresh measurement updates with the stream rather than
waiting until the specs are next fetched; a cluster head's VRAM cells are the
exception and keep the durable figures its cluster total is built from.

**Every launch spec also carries its own API-Varianten block** — the identical
`openai`/`anthropic`/`openai_images`/`openai_audio` flavor checkboxes and Codex/Claude-Code
endpoint-mode dropdowns the application form shows, extracted into one shared
component,
`ApiVariantControls` (`gateway/frontend/src/components/shared/ApiVariantControls.tsx`),
so the two forms cannot drift apart; both also refuse a save with every
flavor unticked ([Compatibility & Inference
§6](compatibility-and-inference.md#6-endpoint-modes-and-native-passthrough)).
`RuntimeAdminSection` renders it against
`spec.api_flavors`/`responses_mode`/`messages_mode` (`PutRuntimeSpecRequest`
carries the same trio), which — once saved — is the **sole** authority for
that model's Codex/Claude Code endpoints; the parent `server_agent`
application's own values no longer apply to a mapping that has a spec (full
semantics, including the effective-served rule and the disabled-endpoint 404:
[Compatibility & Inference
§6](compatibility-and-inference.md#6-endpoint-modes-and-native-passthrough)).
`responses_live_timings_enabled` joins that per-spec set (migration 80), and
for a `server_agent` model it is the resolved spec's copy — not the parent
application's — that the request path *will* read: the flag qualifies
`responses_mode`, which for a managed model comes from the spec, so reading the
application's copy would attach the flag to a decision the application never
made. **And the request path reads it now:** on a **streaming** `/v1/responses`
request this spec serves in `passthrough` mode to a `llama_cpp` upstream, the
gateway adds `"timings_per_token": true` to the body it forwards, which is what
makes llama.cpp attach a `timings` object to the partial frames and fills the
running-connections row's live tokens/sec and live output-token count — the
count on a column that ships **hidden**, which an operator who has never changed
that panel's columns reveals from its column menu. Five conditions gate it, plus a sixth ANDed at the call site (no rejection already observed in this process) — the
opt-in itself, the effective kind, the Responses flavor, the stream flag, and a
recorded live-progress rejection as a veto — and **nothing retries without it**,
so an upstream that rejects the key answers the client's request with its own
4xx ([Telemetry, Usage & Observability
§8.4.3](telemetry-usage-observability.md#843-running-connections-active-requests)).
Its write rule is enforced on the spec's own kind rather than the operator's
optimism — a PUT that sets it `true` on a spec whose **effective** type (the
explicit `type`, else detected from `binary`) is not `llama_cpp` is refused with
**400** (`vllm` left that set on 2026-09-12, measured inert on `/v1/responses`),
never 409, because the document always carries the type it is judged against; a
PUT that omits it on such a type clears any stored `true`. **The checkbox ships
on this form too**, on the same shared `ApiVariantControls` block the flavor and
mode dropdowns live on, so the value is no longer reachable through the API
alone. It is deliberately **permissive here in a way it is not on the
application form**: that form always knows its own `type`, while this one gates
on its own **writable Type select** — exact whenever a type is chosen, since an
explicit `type` is the first branch of the effective-type rule, but `Auto` leaves
the kind undecidable in the browser, because detecting it from a binary basename
is Go-only. Under `Auto` the checkbox is therefore offered, with a note saying
the gateway decides, and a `true` on a spec whose binary turns out not to be
llama.cpp is answered by the documented 400 rather than prevented in the form.
**That `true` need not be a tick the operator made**: the edit form pre-fills
the box from the stored row, and the first write of a spec whose binary the
detector read as llama.cpp stored a `true` by the backend's own default. Editing
`binary` to a wrapper the detector does not recognise (`run-llama.sh`, a
versioned `llama-srv-…`) therefore refuses the whole save, about a checkbox
nobody touched and a save that was about the binary path. Recoverable by
unticking and saving again, and accepted as the price of staying permissive
under `Auto`. The read-only `effective_type` echo beside it is deliberately
**not** that signal: it is undefined on create and stale the moment `binary` is
edited.
**Snapshot, not inheritance:** a spec's **first write** pre-fills the three
fields from the parent application's *current* values
(`runtimeSpecTemplate`, used by `openCreate` and, for a mapping without a spec
row, by `openEdit` in `RuntimeAdminSection.tsx`) purely so a new spec starts
out agreeing with what the application already exposes rather than a blank
passthrough-only guess. Edit of a spec-less mapping takes the same template
because until that first write the mapping routes on its application's
flavors and modes (the no-spec fallback), and because it is where the
operator retries a create whose spec write failed. The GET's synthesized
document holds zero values for the three fields there (`[]` and `""`), not
choices: a form opened on them would refuse to save the `[]`, and the
backend would store the `""` as `passthrough` rather than the modes the
mapping routed on. Its `enabled: false` is a zero value too, so that Edit
opens with Enabled ticked, as the create form does. `openai_images` and
`openai_audio` are left out of the template **only when a text flavor survives the
exclusion**: both are opt-in on the spec too, and a parent that declares one for its
image, speech or transcription children would otherwise hand it to every new text model's spec. Under
a parent whose flavors are *exactly* `[openai_images]` (or `[openai_audio]`) the
exclusion is skipped and the flavor is inherited as is, because dropping it there
would leave every flavor unticked, a form the launch-spec form refuses to save. This is a
**frontend, form-open-time** convenience, not a backend default: the
backend's default for an absent or empty field, on every spec write, is
unconditionally `passthrough` for both modes and both text flavors (`openai`,
`anthropic`) enabled (`PutRuntimeSpecRequest`,
`internal/portal/service_runtime.go`), and it never reads the parent
application to fill in a gap (pinned by
`TestPutRuntimeSpecDoesNotInheritAppModes`, and for a rewrite of a stored
spec by `TestPutRuntimeSpecModeAndFlavorDefaultsOnARewrite`). A later edit
to the application's own values therefore never propagates to an existing
spec — only a spec's first write picks up the application's current
template — matching the "full-document replace, no inheritance" posture the
rest of this feature holds to (§11.1). The override actions and the VRAM
benchmark replay a stored document as is, so a spec stored as `[]` (no
supported writer produces one) would come back from them as both text
flavors. The backend keeps that default rather than refusing an explicit
`[]`: those replays send the stored list back unchanged, so a refusal would
make them fail on such a row. The application API does not refuse one
either; the two forms refuse it instead ([Compatibility & Inference
§6](compatibility-and-inference.md#6-endpoint-modes-and-native-passthrough)).

**Two inline hints mirror the flavor warnings while the form is open**,
because the warnings banner of the specs tab (below) is not shown then. Both
are non-blocking alerts under the flavor controls, the pattern the Metal-device
hint (`showMetalNonMacos`) uses. One names a ticked flavor the parent
application does not declare, which has no effect
(`api_flavors_not_on_application`); the other names ticked flavors that are
not images-only on a spec that is sd (`api_flavors_text_on_stable_diffusion`).
The spec is sd when its Type is `stable_diffusion_cpp`, or when its Type is
Auto, its `binary` is unchanged since the form loaded, and the loaded spec was
Auto and resolved to `stable_diffusion_cpp`. The form does not mirror the
backend's binary-name detection, so under Auto a changed binary, or a spec
loaded with an explicit Type, shows no hint; once the spec is saved, the
warning judges its binary. The advisory `api_flavors_no_audio_on_sglang_omni`
has no inline hint: it appears only in the warnings banner of the specs tab.

**A type switch moves untouched flavors and modes, as it moves an untouched
health path** ([§3.4](#34-runtime-server-kind-and-per-kind-probe-path-derivation)).
Switching Type to `stable_diffusion_cpp` while the flavors equal the parent
template's (`runtimeSpecTemplate`, compared order-insensitively) remembers the
current flavors and both modes, and sets `["openai_images"]` with both endpoint
modes `disabled`, the application form's own default for that type; the mode
dropdowns are already locked while their flavor is unticked. Switching from
`stable_diffusion_cpp` to an explicit non-sd type — never to Auto — while the
values are still exactly that sd default restores the remembered values, or
the parent template when nothing is remembered because the spec was loaded as
sd. Switching to Auto moves nothing, for the health path's reason: an Auto spec
with an `sd-server` binary is still sd. In every other case the values are the
operator's and stay as they are. Switching Type to `audio_cpp` does the same with
`["openai_audio"]` and both modes `disabled`, the application form's default for that
type (`specTypeFlavorDefaults`, one entry per defaulting kind: `stable_diffusion_cpp`,
`audio_cpp`, `vllm_sr` and `sglang_omni`; `sglang_omni`'s is `["openai", "openai_audio"]` with both modes
`disabled`), and a switch between two defaulting kinds moves from one default to the other. "Untouched" is judged
against the template, not by the form's flavor-touched flag, which resets on every
open. The hint
and switch rules live in `runtimeSpecTypeFlavors.ts`
(`specFlavorsAfterTypeSwitch` for the switch). This is a form convenience: the
backend stays type-agnostic about flavors, and its default for an absent or
empty list stays both text flavors whatever the type
([ADR-045](../09-architecture-decisions.md#adr-045--a-model-listing-advertises-what-dispatch-serves-one-flavor-rule-read-from-the-spec)
(g)).

**Strata: a launch template, a run-config import and the process-tree control
([ADR-111](../09-architecture-decisions.md#adr-111--strata-one-type-string-for-an-application-and-a-runtime-spec-a-main-last-gpu-placeholder-and-an-opt-in-windows-job-object-process-tree)).** Choosing the
Strata type on a spec's **first** write (a create, or a mapping without a spec row yet)
applies `strataSpecTemplate()` (§3.4): args and env only when they are empty, the startup
timeout only while it is still the stock 180 s, `set_visible_devices` off, flavors and
both endpoint modes from the template, `process_tree` `job`; the health path follows the
untouched-default rule. An edit of a stored spec is never prefilled. The binary field shows
the template's `%LOCALAPPDATA%` path as a placeholder, never as a value, because the agent
needs the absolute path. The API-token reference table gains a Strata row
(`STRATA_API_KEY=${API_TOKEN}`, `--api-key ${API_TOKEN}`, `Authorization: Bearer` or
`x-api-key`).

- **"Import run config"** (Strata type only, in the config-files section) takes the pasted
  JSON `strata launch` wrote and runs `importStrataRunConfig`, a pure frontend transform:
  it writes or replaces `strata.json` (§3.5; it keeps every key but the launcher's
  bookkeeping and `api_key`, keeps `engine_ready_s`, sets `model_name` to `${MODEL}` and
  `gpu_order` to `as_given`), sets the GPU rows main first (from `gpu_roles`, else the
  legacy `gpu` list rotated so its last entry comes first; a surviving index keeps its
  budget; a file without GPU information leaves the rows alone), proposes the startup
  timeout `max(engine_ready_s, 900) + 60` (the gateway only refuses a negative timeout, so
  the clamp is a floor of 1) and fills an empty upstream model name from the old
  `model_name`. Invalid JSON, a missing `exe` or a missing `args` list is an inline error
  and writes nothing; a dropped non-empty `api_key` and a `layer_split` other than `auto`
  (positional upstream, so reordering GPUs changes its meaning) are inline warnings. The
  16-file and 64 KiB limits apply.
- **Process tree** is a select (`direct`, or the Windows job tree) shown for every native
  spec and hidden for `wsl`, labelled Windows-only (§3.9). The form loads the stored value
  and sends `process_tree` on **every** create and update, because the PUT replaces the
  whole spec and an omitted field would reset a job spec to `direct`; a `wsl` spec always
  sends `direct`. The override-action body spreads the stored spec, so it carries the
  field. Both refusals, `runtime_spec.process_tree_invalid` and
  `runtime_spec.process_tree_unsupported`, map to localized messages; the latter names the
  three causes (the agent is not on Windows, is older than 0.21.0, or lacks the capability)
  and says that a spec already stored as job can still be saved — only the switch into
  job is refused.
- **`${HOST_GPU_IDS_MAIN_LAST}` against an older agent** draws a non-blocking warning, with
  the agent's reported version, once the agent's features have loaded and args, env or a
  config file use the token while `runtime_gpu_main_last` is missing — the same shape as the
  `runtime_config_files` advisory.

**A GPU row can show a THIRD number, and it is an offer rather than a field.**
When the mapping's benchmark history carries an applicable VRAM measurement
([§11.6](#116-the-vram-benchmark-load-one-model-alone-and-measure-what-it-costs)),
each row whose index that run measured gains the benchmark's number — rendered
read-only through `Field`'s own `readOnly` prop, so it cannot be mistaken for
the editable estimate beside it — plus an **Apply** that fills the estimate and
nothing else. Three numbers, three meanings, one owner each: the operator's
estimate (editable), the agent's measurement (read-only text), the benchmark's
(read-only, applied on request). Apply is a **form-state** change: no request is
made until the operator saves, which is the whole of D4's ownership rule
expressed as an affordance. It is matched **by GPU key** (vendor and index, an empty vendor read as the
host's legacy vendor), never by row position, and it is absent — rather than showing a `0` — for the create form, an
inconclusive run, a run whose isolation was never proven, and a declared card
the run watched but measured nothing on. Which of the two reported quantities
the number is (the delta, or the agent's per-process measurement) is named on
screen beside it, because they are different quantities and are never averaged.

Each spec GPU row carries a **picker of the server's reported cards** that
writes the chosen card's index into the numeric field beside it. It exists
because **4×/8× of the same card is the normal AI-server build**, and the
picker is designed around that rather than tolerating it: an option is
`GPU <index> · <name> · <handle>` — the index first because it is the value
being set and the only part always present, the name for recognition, and the
strongest identifier telemetry actually reported as the tie-breaker
(`pci_bus_id`, else a shortened `uuid`, else nothing). A list that reads as
eight copies of one string has failed even though the values behind it differ.
`memory_total_bytes` is deliberately not in the label: on the host this exists
for it is identical across every card, so it lengthens the row and breaks no
tie.

Three rules keep it an aid rather than a gate:

- **It augments the numeric index, never replaces it.** Telemetry can be
  stale, absent, or behind the hardware in the machine, and a server being
  configured before it has ever reported must still be fully configurable by
  typing.
- **No telemetry means no picker**, plus one sentence saying why — not an empty
  dropdown, which reads as broken, and never a disabled row. The sentence is
  withheld until the hardware fetch has actually settled, so it is never a
  claim about hardware the portal has simply not heard about yet.
- **An index a sibling row already holds is not offered.** `duplicateGpuIndex`
  refuses that collision at submit and the backend refuses it again, so
  offering it only to fail validation afterwards is worse than omitting it. The
  row's *own* index stays offered, or the picker would read as unset. This does
  not tighten typing: an operator swapping two rows' indices must pass through
  a colliding intermediate state, so the keystroke is still accepted and the
  collision still caught at submit.

**Selecting a card prefills nothing else, and specifically not the VRAM
estimate.** `memory_total_bytes` sits right next to a VRAM field, but a card's
total memory is not a model's demand — it is off by whatever fraction of the
card the model actually uses — and that field feeds the admission arithmetic.
A confidently wrong number there is worse than an empty one. (The *limits*
form does prefill `budget_mb` from total memory, and that is not the same
thing: a budget is a ceiling on the card, which is exactly what total memory
is.) The limits form deliberately did **not** get this picker: `addBudgetRow`
already prefills index and VRAM from telemetry, so it never had the gap, and
its rows carry `expected_uuid`/`expected_name` drift state that
`updateBudgetRow` clears on an index change — a second index-setting path
would be a second place that has to remember to clear it.

`args` are **one per line and never split on spaces** — `--system-prompt "You are
helpful"` would be destroyed. The parser preserves every line verbatim, strips
only a trailing `\r` from a CRLF paste, and drops **at most one** trailing blank
line (the textarea's cursor artifact) rather than filtering blank lines
generally: filtering silently dropped a deliberately empty argument and corrupted
any argument with meaningful leading or trailing whitespace on an untouched save.
`env` follows the same discipline — `KEY=value` split on the **first** `=` only,
with only the key trimmed. The accepted cost of the one-trailing-blank rule is
that **a trailing empty argument is unrepresentable**: `['--foo','','--bar','']`
re-saved without editing becomes `['--foo','','--bar']`. An internal blank
survives; a trailing one does not.

That rule is correct and is **not** softened with quoting rules, but it used to
be stated **nowhere**: the field's label read `Arguments` and nothing else, so
the first thing an operator learned about it was the model server's own
rejection of the whole pasted command line as one invalid argument — a foreign
program's error that cannot explain our rule. The field therefore carries the
rule *and an example that shows it* (a flag and its value on two lines, `${PORT}`
rather than a number, a Windows path whose internal spaces do not split it), plus
three live signals rendered under it as the operator types:

| Signal | Fires when | Deliberately does **not** fire on |
|---|---|---|
| Pasted command line | one argument holds **two or more flag-shaped tokens** (`-`/`--` then a *letter*) separated by whitespace | a value that merely contains a space (Windows path, chat template, prompt), or dash-prefixed tokens without a letter (Jinja `-%}`, `-1`, `---`) |
| Hard-coded port | `listen_port` is 0 **and** a `--port`/`-port` flag carries a literal 1–65535 | a bare number after any other flag (`--ctx-size 32768`, `-ngl 99`), `${PORT}`, `--rpc-port`, or any literal once `listen_port` is pinned |
| Edge whitespace | an argument starts or ends with whitespace (reported separately from a whitespace-**only** line), rendered with `·`/`→` and the line number | an argument the operator left genuinely empty |

All three **warn and never block the save**, and that is the load-bearing
difference from the placeholder mirror above it. The mirror restates a rule the
agent itself enforces, so a spec that trips it provably cannot start and
refusing costs nothing. These three are guesses about *intent* over a field
whose legitimate contents are arbitrary strings from a foreign CLI: a heuristic
that refuses is a wall with no way around it for the one operator whose
legitimate value trips it, and this form has no "save anyway". For the same
reason the whitespace signal **names** the invisible character rather than
trimming it — silently rewriting what the operator typed would turn a visible
bug into an invisible one, and `parseArgsText` keeps its verbatim contract.

The form mirrors the agent's placeholder policy client-side at save time, and the
mirror is **additive safety, not a backend contract** — the gateway's spec PUT
validates env *keys* only, so a reserved base name and `${AGENT_ENV:OP_AGENT_*}`
references are accepted and persisted, and the real rejection fires only when the
agent tries to start the process, surfacing as a `last_error`. The mirror knows
all six reserved base names and folds case exactly as the agent does, so `Path`
and `SystemRoot` — the only spellings a Windows operator types — are refused in
the form rather than at process start. The authority remains
`ExpandPlaceholders`; the mirror is early feedback on the same rule, never a
second contract. Two properties of
the mirror are load-bearing: it covers `args` as well as `env`, and it classifies
by **prefix**, not substring, in both directions (a substring test on `PORT`
wrongly rejects `${TRANSPORT}`; an `includes('${AGENT_ENV:OP_AGENT_')` test
wrongly accepts the near-misses the agent refuses).

**Config files** ([§3.5](#35-config-files-the-agent-writes-before-it-launches-the-child)) are a repeatable editor of `{file name, content}`
rows beside `args` and `env`: a monospace multi-line field per file, an Add button
that stops at the 16-file cap, and inline feedback on the offending field while the
operator types — a name that is not a single plain file name or repeated
(case-insensitively), content over 64 KiB, or content naming `${API_TOKEN}` or
`${AGENT_ENV:`. A **blank** name is the one exception: it is refused at submit, not
painted as an error while a freshly added row is still empty. Like the placeholder
mirror above, those checks restate what the
gateway's spec PUT enforces (`validateRuntimeSpecConfigFiles`, 400
`runtime_spec.config_files_invalid`) rule for rule and are early feedback, not a
second contract. The reason to have them is the **create** path: the mapping is
written before its spec, so a bad list caught only by the gateway would leave a
spec-less mapping behind. The form therefore refuses at submit, on the first
problem, and names the file — never its content, which can hold the very secret
that tripped the check. The stricter agent-side name rules (a trailing dot or
space, Windows device names, invisible Unicode format characters) are
deliberately not mirrored, for the reason the gateway does not mirror them either.
The list is part of the **full-document** PUT, so the form binds it from the loaded
spec and always sends it, `[]` included: an absent `config_files` clears the stored
set, and that is also why the Pin/Clear override body spreads it through
unchanged. Once at least one file is configured and the agent's features have
been read, an agent that has not declared `runtime_config_files` draws a
non-blocking warning with its reported version ([§7](#7-feature-negotiation)).

A per-application warnings endpoint returns opaque string codes and today emits
eight. All are pure derivations with no store write, reloaded after every spec
save or delete. An unmapped future code renders its raw wire string rather than
a wrong label — the forward-compatibility convention applied to **every** opaque
wire enum on this screen, runtime states included.

**`timeout_ms_below_startup_timeout`** — the application's request `timeout_ms`
is below the largest `startup_timeout_seconds` among its **enabled** specs, so
the gateway can give up on a cold start the agent would still let finish, in
two places. A non-streaming request hits its total deadline. A text
Load and the other benchmark streams end with `provider.timeout` at their
first-data budget at the latest, the larger of `timeout_ms` and the idle budget
([§12](#12-the-timeout-budget)), and a Load does not retry that timeout. The
budget, too, stays below the startup timeout unless the idle budget reaches
it, which the 120 s idle default does not against the 180 s startup default.
An images-only Load or VRAM probe through the ensure route streams nothing: it
waits up to the load loop's bound, the larger of 5 minutes and that budget
([§11.9](#119-manual-runs-on-an-images-only-mapping), §12), so for it the
warning matters only when the startup timeout exceeds that bound.

**`binary_path_os_mismatch`** — a spec's `binary` is absolute for the *other*
platform than the GOOS this server's agent reports in its telemetry (a `C:\…`
path on a linux-reporting server, or a `/…` path on a windows-reporting one), so
the agent's `filepath.IsAbs` (§3.1) will refuse it at launch with a terminal
`not_permitted`. Three properties are deliberate. It **warns and never
rejects**: the reported OS is telemetry, a freshly enrolled server has none, and
a spec must be configurable before — or independently of — an agent ever
checking in, which is why the spec PUT accepts either platform's absolute form
unconditionally and only this advisory carries the OS knowledge. It does **not**
skip disabled specs, unlike the timeout warning above: that one describes a
consequence of *running*, this one describes a value the operator just typed,
and a spec is routinely created disabled and enabled afterwards. A path
absolute under **both** rules (a UNC share spelled with forward slashes,
`//host/share/x`) contradicts nothing and stays silent. And a **`wsl` spec is
never checked**: its `binary` is a Linux path inside the distro, not a path on
the windows host the agent reports, and the spec PUT already refuses a wsl spec
whose binary is not an absolute Linux path.

**`api_flavors_not_on_application`** — a spec of a `server_agent` application
lists a flavor the application does not declare. Candidacy reads the
application's flavors, so that flavor has no effect: a spec `["openai_images"]`
(or `["openai_audio"]`) under a parent without that flavor is served, and listed, under
no API at all
([ADR-045](../09-architecture-decisions.md#adr-045--a-model-listing-advertises-what-dispatch-serves-one-flavor-rule-read-from-the-spec)).
It also fires for a harmless extra — a parent from which `anthropic` was
removed on purpose — so its label says the flavor has no effect, not that the
spec is broken.

**`api_flavors_text_on_stable_diffusion`** — a spec of a `server_agent`
application whose effective type (`EffectiveRuntimeSpecType`: the explicit
`type`, else the one detected from `binary`) is `stable_diffusion_cpp` has
flavors that are not images-only, an empty list included. The listings'
`openai` rule would offer such a spec as a text model, and `sd-server` has no
chat endpoint (measured: `POST /v1/chat/completions` answers 404). There is **no
audio.cpp twin** of this warning or of the form's matching inline hint: a spec of kind
`audio_cpp` that keeps a text flavor is not flagged, because the agent-managed audio
path is deferred ([§3.4](#34-runtime-server-kind-and-per-kind-probe-path-derivation)).

**`api_flavors_text_on_vllm_sr`** — a spec of a `server_agent` application whose effective
type is `vllm_sr` lists the `openai` or `anthropic` flavor. The gateway routes only the
decision endpoints to `vllm-srun` (ADR-099), so text requests of those flavors dispatched to
it fail. Advisory (`runtimeTextOnVllmSRWarning`).

**`api_flavors_no_audio_on_sglang_omni`** — a spec of a `server_agent` application whose
effective type is `sglang_omni` lists no `openai_audio` flavor. sglang-omni's speech and
transcription endpoints are routed only under that flavor, so the model would never be
offered for audio requests. It is advisory, like the `vllm_sr` warning, and counts disabled
specs. Its helper is `anySGLangOmniSpecLacksAudioFlavor`
([ADR-103](../09-architecture-decisions.md#adr-103--sglang-and-sglang-omni-runtime-spec-types-duration-fallbacks-for-non-audiocpp-audio-and-inline-only-media-for-sglang-omni)).

The `api_flavors_not_on_application` and `api_flavors_text_on_stable_diffusion`
warnings count disabled specs, like `binary_path_os_mismatch` and unlike the
timeout warning, because dispatch reads a spec's flavors whether it is enabled
or not (`targetFrom` ignores `Enabled`). Each check is a pure helper beside
`anySpecBinaryContradictsReportedOS` (`anySpecListsFlavorNotOnApplication`,
`anyStableDiffusionSpecNotImagesOnly`), over the application and the specs
`RuntimeWarnings` already loads, so neither adds a store read. The launch-spec
form mirrors both as inline hints while it is open (above).

**`process_tree_agent_unknown`** — a spec of the application has `process_tree: job`, and
the server's agent has not yet reported enough to tell whether it honours job mode: its OS
(no telemetry row, or an empty OS) or its declared features since this gateway started. The
save was allowed, because the refusal (`runtime_spec.process_tree_unsupported`, §3.9) needs
evidence; an agent that turns out not to honour it would run the spec `direct`. It counts
disabled specs, like the OS-mismatch advisory, and reads nothing when no spec uses `job`
(`jobSpecAgentSupport`).

**`process_tree_agent_unsupported`** — a spec of the application is stored with
`process_tree: job`, and the server's agent is known not to honour it: its reported OS is
not Windows, or it declared its features without `runtime_process_tree_job`. The spec
reached the store before the agent reported, or before the agent was downgraded or
replaced; a re-save that keeps it `job` is not refused (§3.9), so the override buttons keep
working, and this warning says that the agent runs the spec `direct`, leaving the engine's
descendants alive on stop. It counts disabled specs and shares `jobSpecAgentSupport` with
`process_tree_agent_unknown`; the two never appear together.

**Co-residency editor.** The tab shows the application's co-residency document,
`{mode, pairs:[{a, b, verdict}]}` ([§5.7](#57-co-residency-mode-verdicts-and-the-derived-role)),
in a role-grouped master-detail editor (`CoResidencyEditor`). It replaced a
triangular matrix, one toggle per unordered pair of models, which was a workable
control at a handful of models and an unusable one at twenty (190 cells), and
which could say only "allowed" or "not"; the component, its tests and its
translation keys were deleted with it
([ADR-087](../09-architecture-decisions.md#adr-087--co-residency-is-a-per-server-mode-plus-a-tri-state-pair-verdict-opt-out-by-default-existing-servers-stay-opt-in)).

- **The mode is the first control and says what it means.** A two-way switch,
  *Allowed (opt-out)* or *Not allowed (opt-in)*, labelled "Default for unset pairs",
  with a hint under it that states the consequence for the current mode ("Default =
  allowed: two models may run together unless you explicitly forbid the pair"), and
  that explicit settings survive a switch. The tab's subtitle repeats the property
  that surprised an operator of the matrix, that the rule applies **whichever GPUs
  the two models occupy** (§5.2, rule 1).
- **Left, a searchable model list; right, the selected model's relationships grouped
  by role.** The list shows each model with the count of its **explicit** settings (a
  pair counts only when both ends are listed, so the badge never shows an exception
  nobody can find). The detail pane has one collapsible group per role present, in a
  fixed order (asr, tts, image, embedding, reranker, chat, other: the specialised
  kinds an operator carves exceptions for first, the general chat models and the
  catch-all last), and every group has a bulk control and per-member rows beneath it.
- **Every control is a three-way verdict: Allowed, Default, Forbidden.** The middle
  segment is labelled with what it currently *means* ("Default (allowed)" under
  `opt_out`, "Default (not allowed)" under `opt_in`), so the mode is never something
  to remember. A group's control sets every member at once; a member can deviate; a
  group whose members disagree shows a **mixed** marker and selects nothing, and while
  they agree each member row says "from group". Choosing Default *removes* the
  explicit entry (absence is the default; no default verdict is ever stored). Editing
  A↔B from either model is the same single entry, written canonical (the smaller id
  first; the backend sorts and rejects a collision regardless).
- **The grouping reads the derived per-spec role and nothing else**
  ([§5.7](#57-co-residency-mode-verdicts-and-the-derived-role)): never a capability
  flag, which is an AND across every mapping of a name and can disagree with the
  best-ranked role. The per-mapping spec cache cannot be trusted for it, because it
  is filled once per mount and a role moves for reasons it never sees (a verdict set
  on the mapping tab, a spec deleted, a probe writing a verdict in the background), so
  **every time the tab is shown every spec is read again** and the editor waits for
  those reads, through the cache's ordered-read primitives so one that overlaps a
  write of this section's own is refused. A spec that cannot be read is filed under
  `other`; a role the build does not know lands in `other` too, so a model is never
  unreachable.
- **Every edit is a full document.** The editor is controlled and reports the
  **complete** next document (the mode and every explicit pair, shown or not) on every
  change, and the section saves exactly that with a PUT: a pair the editor did not touch
  rides along, and a mode switch re-sends the pairs it read, because a mode-only
  document would erase every explicit verdict
  ([§11.1](#111-writes-are-full-document-replaces-gated-on-their-own-get),
  [§11.4](../11-risks-and-technical-debt.md#114-deliberate-design-acceptances) of the
  risks chapter). The editor does not exist until its own GET has settled **and** the
  roles have been read, is not shown after a failed refresh over an existing payload,
  and is disabled while a PUT is in flight with the reason under the mode switch
  ("still saving") rather than silently dead.
- **Long names and many models.** Names are ordered with an `Intl.Collator` at the
  runtime locale with `numeric: true` (model names are size and quantisation ladders,
  and bare collation orders them `405B, 70B, 8B`), then by raw code units and finally
  by id, so the order is total and stable for two mappings that legally share a
  display name; `numeric: true` equates `8` with `08`, which is why the code-unit
  step comes before the id. In the list and in the member rows a name is truncated
  with an ellipsis and carries its full text as the hover title, the selected model is
  shown in full above its groups (it wraps), and the three-way control **never
  shrinks**, so the control an operator is there to use is always visible. Truncation
  can still draw two builds of one model alike in a narrow list; the full name is one
  hover or one selection away, and the divider widens the list.
- **The divider between the list and the detail pane is draggable** (pointer, or
  keyboard on the focused separator: arrow keys, `Home`, `End`, with `Shift` for a
  larger step; an ARIA separator with value bounds). Its width is remembered per viewer
  in `localStorage` under `op.coresidency.listWidth`, as a convenience only: every
  access is guarded, the editor looks and works the same without storage, and a stored
  value outside the bounds is ignored rather than clamped, since it is not a width this
  editor wrote. The list may be 160 to 560 px but only what leaves the detail pane its
  620 px minimum (measured: the pinned control is 333 px wide under `opt_out` and 378
  px in German under `opt_in`); a narrower viewport scrolls the split view sideways
  instead of stacking it, which would move the control and the divider. A width chosen
  on a wide window survives a visit from a narrow one without being rewritten.
- **What is gone.** The matrix's per-cell VRAM tooltip, an advisory sum of the two
  models' estimates against the saved budget with a red text marker when over, was
  dropped with it: the editor is per model and not per GPU pair, the arithmetic is the
  agent's own veto (§5.2) and budgets are edited on the limits tab, so a prediction of
  it here would only be a second copy that can drift. The rotated column headers, and
  the WebKit defect that their `writing-mode` handling caused, went with the grid; that
  history stays in
  [Risks §11.3](../11-risks-and-technical-debt.md#113-testing-blind-spots-to-remember)
  as the record of why a layout defect in one engine is invisible to every gate.
- **File mode shows one sentence** ("Read-only: the agent manages its processes from its
  own local file. Co-residency is maintained there, not here"), no editor and no grid
  ([§8.2](#82-file-mode)).

**Server limits.** Per-GPU budgets and the process limit. Budget rows prefill
from the **existing** hardware telemetry path the hardware panel already uses —
reading each GPU's index, name, optional UUID and total memory, seeding the
budget from total memory — falling back to "lowest unused index, 0 MB" only when
telemetry offers no further unconfigured GPU. Reusing that fetch is what prevents
a second, divergent source of GPU inventory. That `0 MB` fallback is safe
precisely because `0` is not read as a literal ceiling (§5.2): a row the operator
saves without filling in is not a refusal of every model on that card — the agent
treats it as "no budget set" and uses the detected device total in its place where
it can read one (§5.1), and `Admit` itself reads it as unconstrained otherwise. The
form still shows only the **saved** rows, never the detected budget the agent is
actually enforcing, and a positive value is the operator overriding it.

**Drift detection is descriptive and must never block.** A budget row's
`expected_uuid` / `expected_name` are snapshotted server-side from live telemetry
when the row is first created, are never client-writable, and are copied forward
verbatim on every later write — because drift is only meaningful against the
*original* snapshot. The portal warns only when the stored and live UUIDs are
**both non-empty and differ**: an absent UUID (AMD and Apple GPUs report none)
means "no drift detection available", not "drift detected", and that guard is one
`&&` away from firing a false alarm on every Apple and AMD server. The warning
never disables the row, its fields, or Save — a driver update that renumbers
cards must not take a server out of service, and a warning that blocked Save
would lock operators out of the screen they need to fix it. Editing a row's index
clears the locally held expected values, because they described the old GPU
identity; the backend re-snapshots on save.

A **duplicate GPU (vendor, index) is refused by the backend as a whole-write
failure, not deduped** (an empty vendor and the legacy vendor at one index are one
card; NVIDIA 0 and AMD 0 are two), before any store call — so no filled-in row is silently discarded, but
the entire write is rejected after a round trip with a code naming neither the row
nor the reason. The portal therefore validates client-side at submit in both
forms, naming the colliding index, and deliberately **allows** a collision *while
typing*: swapping two rows' indices must pass through a colliding intermediate
state.

The budget row set is re-seeded from the server only while the operator's draft
is untouched, and the dirty flag is cleared by a successful save **before** the
new payload is stored — that ordering lets the authoritative post-save list land,
which matters because it carries the `expected_*` snapshots the form does not
render and a kept draft would send back empty. Three triggers would otherwise
clobber a draft with no indication at all: the initial load, the language switch
(which needs no failure), and the failed-resource Retry.

One known lost update is accepted here: `runtime_max_processes` is initialised
once and never re-seeded from props, so a value another admin changed
meanwhile is overwritten on Save. That is the ordinary controlled-form-draft
tension the whole portal shares — see [§11.1
Operational risks](../11-risks-and-technical-debt.md).

**Live status.** Rows are labelled with the **gateway-facing** model name
(resolved back through `spec_id → spec.mapping_id → mapping`, needing no extra
fetch), with the agent-reported upstream name as a subordinate line. The
name-disagreement marker compares the agent-reported name against the mapping's
`app_model_name` — the **upstream** name, because that is what the agent reports;
comparing against the gateway name flags every correctly configured row. A row
that cannot be resolved keeps the agent-reported name, carries an "Unmatched"
chip explaining that the stream is server-scoped while mappings are
application-scoped, and offers no override actions — and because specs are
fetched one GET per mapping, that chip renders only once every spec GET has
**settled**, failures included, or every ordinary row would flash "Unmatched"
during the fan-out. (The fan-out is once-only by design; the retry path for a
failed spec read is the row's own Edit action, which issues exactly the needed
GET.)

`last_error` is rendered off **its own presence, never off the state** —
including on a `stopped` row, this feature's headline case. It gets an
always-visible column: message inline, with timestamp, exit code, failure count
and the bounded stderr tail in the tooltip. Gating it on `crashed`/`start_failed`
is the intuitive implementation and loses the diagnostic on the most common
failure shape.

**"The agent reports no managed process" and "the live stream is interrupted, so
what is running right now is unknown" are different facts and must never share
one rendering.** The panel surfaces stream health twice on purpose — a state chip
in the header, and a *different* empty-table sentence per state. One shared "no
data" string makes a dead stream look like an idle server.

Two "the agent cannot do this" banners are keyed on three signals rather than on
the version alone. **Agent never reported** (runtime silent, no version, no
features, agent not active) → "install/connect the agent", deliberately printing
no version or feature list, because printing "Agent version: —" is what made a
single combined banner misdiagnose this case. **Feature mismatch** (report
settled, at least one gateway-side spec configured, stream reports nothing,
`agent_features` lacks `runtime_manager`) → name the reported version and the
declared features, i.e. what to upgrade. Keying on features rather than the
version is essential: version alone over-triggers, and agent status alone
misclassifies an *active* agent that reports no features.

For the state → colour mapping and why colour can only carry coarse facts here,
see [Theming & Internationalization](theming-and-i18n.md).

### 11.6 The VRAM benchmark: load one model alone, and measure what it costs

`POST /api/portal/mappings/{id}/probe-vram` is the deliberate answer to
"[how do I resolve an unknown VRAM demand on purpose?](#53-unknown-vram-resolves-itself-by-measurement)".
It reserves the target's server through the benchmark registry (so it is
mutually exclusive with every other run and excluded from new routing),
force-stops **every** managed spec on that server, loads exactly **one** model,
and reports two independent numbers per GPU. It is **operator-triggered and
single-target**, like the context probe and the load run before it.

**Why its own endpoint, and not a fifth `?mode=`.** Every `mode` value is a
*per-target* measurement inside a fan-out loop over an application's or a
server's mappings. This run is not per-target: it drains the whole server once
and then loads one model. As a mode it would either silently measure only the
first target, or drain-and-reload the server N times inside one reservation —
and on the *server* scope a run an operator reads as "measure my models" would
stop every model on the box. It is also not an extension of the **load** run,
whose button would then stop every other model on the server with no affordance
warning about it. What the two share is the **load core**
(`ensureResidentForRun`), which matters because that core loads **by
generating**: one `max_tokens: 1` stream, so a backend that allocates its KV
cache lazily on first use has necessarily already done so before the post-load
window opens. That is why there is deliberately **no** second "send one tiny
generation" step — two windows for one observation doubles the exposure to a
drifting neighbour and to the reservation being held open, for a number that
cannot differ. The one exception is an images-only agent child, which has no
chat endpoint to generate through: for it the core starts the child through the
router's `POST /ensure/{model}` instead (§4.1), and the report carries the
warning `first_generation_not_measured` (below;
[§11.9](#119-manual-runs-on-an-images-only-mapping)).

**Isolation is `admin_state: force_stopped` on every enabled spec, the target
included.** `force_stopped` is the only lever that *refuses a start*
([§5.6](#56-what-a-pushed-config-applies-and-what-it-does-not)); a lowered
`runtime_max_processes` would be cheaper and unsafe in the opposite direction,
because a router request for a sibling then licenses the agent to evict the one
process being measured. **The target is drained too**, and that is not
thoroughness: the load core short-circuits on an already-resident model, so
leaving the target up would make the baseline window already contain it and
yield a *definitive* delta of ~0 — for the commonest case an operator would
probe.

**Six refusals before anything is written**, each a state in which the promised
isolation or the load cannot be achieved by any gateway-side write. All six are
HTTP 409 with a stable code, and all six are checked **before** the server is
reserved, after the check that no run already holds it (409
`benchmark.already_running`) — so a refused run writes nothing and reserves
nothing:

| Condition | Code |
|---|---|
| The target is not an agent-managed process (its application is not `server_agent`, or it has no enabled launch spec) | `benchmark.vram_not_agent_managed` |
| [File mode](#82-file-mode), or an agent that has not declared `runtime_manager` | `benchmark.vram_isolation_unavailable` |
| The server's latest telemetry carries no GPU sample | `benchmark.vram_no_gpu_samples` |
| A spec already carries an operator override, or a spec *other than the target* is pinned (the message names it) | `benchmark.vram_isolation_blocked` |
| The target is images-only ([§11.9](#119-manual-runs-on-an-images-only-mapping)) and its agent has not declared `runtime_ensure`, so the run could load it only by generating, which its upstream cannot serve | `benchmark.agent_ensure_unsupported` |
| The target's launch spec declares a GPU (vendor and index) this host does not report (the message names it) | `benchmark.vram_declared_gpu_missing` |

The override refusal is what makes the restore unambiguous: the run only ever
restores to exactly `""`, so it never has to reconstruct what an operator's
override was — which, after a gateway restart, it could not know. The **pinned**
refusal is not because a pinned spec cannot be drained (`force_stopped`
outranks `pinned`) but because pinned is a standing instruction that a model
stays up, and silently breaking it for a benchmark is a worse surprise than
refusing. A pinned **target** proceeds: stopping the target is the point.

The **declared-GPU** refusal exists because the alternative is a run that
cannot succeed and drains the fleet first. The stability gate requires every
watched card to be present in every sample — the run cannot difference what it
cannot see — so a spec declaring index 3 on a two-GPU host burns each window's
full bound and reports `baseline_unstable`, whose stated next action ("something
on the card was moving; retry once the server is quiet") is wrong and can never
work. The host's whole card list is already in hand at trigger time, so naming
the missing index costs nothing.

The **ensure** refusal is the only one whose code is not a `benchmark.vram_*`
one: it is the Load's own `benchmark.agent_ensure_unsupported`, because the
cause is the same — an images-only child can be loaded only through the
router's ensure route, and this agent does not declare it. It comes after the
second not-agent-managed check and before the declared-GPU one, and it decides
from the target's spec in the fleet read the plan already makes, so the
decision adds no read of its own. The probe still reads the target's spec twice: the
starter's fail-closed read of the mapping's spec builds the target, which gives
the load its credential and its start-timeout hint, and the plan's read of the
application's specs gives the fleet and this decision. With the name declared,
the plan instead marks the run to load through the route
(`vramRunPlanned.ensure`) and adds the warning
`first_generation_not_measured` to its warnings. The runner checks the name
again before it drains, for such a run only, and ends with an error naming
`benchmark.agent_ensure_unsupported` if the agent has stopped declaring it. The
run's other re-check, for file mode and `runtime_manager`, does not read the
name, because reading it there would refuse every VRAM probe on an older agent,
text targets included.

**A launch-spec write is refused while a run holds the server.** The
launch-spec endpoint is a full-document replace with `admin_state` among its
fields, so it is an override action as much as an edit: one "Pin as running" on
a spec the run has drained puts a sibling's allocation inside the measurement
window. The live-status Start and Stop are refused under the same reservation
with the same code, since a start or a stop on that server moves the same
measurement. `PUT /api/portal/mappings/{id}/runtime-spec` therefore answers **409
`runtime_spec.server_benchmarking`** whenever the benchmark reservation is held
for that mapping's server — the same reservation that already excludes the
server from gateway routing, checked *after* authorization so it leaks nothing,
and only on the principal-carrying path: the run's own drain and restore go
through the benchmark writers and must not refuse themselves. A write to another
server, and a DELETE (which drains a spec rather than starting one, and which
the restore already treats as restored), are not gated.

**That is the ONLY write it gates, and the rest of the document is genuinely
mutable under a run** — which is a fact the isolation wait below has to be built
around rather than a gap to be closed here. Per-GPU budgets, the co-residency
list, `runtime_max_processes`, a mapping rename, the agent application's router
port and **the agent's own measured-VRAM write-back** all still land, the last of
them at telemetry cadence and by design
([§9's notification-rule exemption](#9-keeping-the-agent-current-the-notification-rule)).
None of them can start a model — which is why none is gated, and why the
reservation is narrow on purpose rather than by omission — but every one of them
changes the runtime-config document, and therefore its `etag`.

Two conditions **warn** instead of refusing, and ride the result as
`warnings[]`: a server that also hosts active applications the agent does not
manage (`non_managed_applications` — refusing would not improve isolation,
since those processes are outside the agent's control either way, and would
make the feature unusable on exactly the
[migration-path deployments §13 blesses](#13-known-limitations-and-accepted-risks)),
and an agent with no open WebSocket (`post_transport_agent` — nothing the run
writes reaches it before its next runtime poll, so the drain does not even
begin until then and the server is held for correspondingly longer; the run
says so rather than refusing). Two more warn on a **result** rather than before
it: `undeclared_gpu_allocation` — see *Which cards are watched* below — and
`residency_unknown`, which is the honesty half of the `already_resident`
signal. That signal is the loaded-models probe: the agent router's
`GET /running`, which the gateway derives when the application's
`loaded_models_path` is empty
([§3.4](#34-runtime-server-kind-and-per-kind-probe-path-derivation)), or a
`loaded_models_path` set on the application through the API. When the probe
fails, the run gets "not resident" for a model that may well be resident
again, and it loads and measures the target without knowing whether the
target's own child was already up: the baseline was taken with the target
stopped, so such a child is still in the number; what the run cannot rule out
is someone else's request on it. So the run reports the check as
**unavailable** rather than letting "not resident" stand in for an answer it
never got. A fifth rides an ensure plan from the start:
`first_generation_not_measured`. Such a run measures the child once it is up
and its health check passes, and what `sd-server` allocates on top when it
first generates has not been measured
([§11.1 of the risk register](../11-risks-and-technical-debt.md#111-operational-risks)).
It is a warning and not an inconclusive reason because warnings do not gate the
apply affordance: the number is real, and it is offered with its caveat.

**`isolated` is evidence, never a 200.** In file mode every `admin_state` write
succeeds and stops nothing, so a write's success proves nothing anywhere. The
run holds per-spec evidence it produced itself, reported alongside the boolean
as `isolation_evidence` so the claim can be audited:

- `stopped_after_write` — a spec that the last runtime status before the write
  showed with a live process (`running`, `starting` or `draining`) is in a
  no-process state on an admissible frame.
- `no_process_at_write` — that status showed the spec in **no** such state, so
  the run expects no process for the `force_stopped` write to drain and no
  transition to wait for. The agent applies the write as a changed spec. Without
  a child, it resets `backoff`, `start_failed` and `crashed` to `stopped` (a
  backoff timer is cancelled), a state change that sends a frame, and leaves
  `stopped`, `not_permitted` and `pending_vram_unknown` as they are
  ([§11.2](#112-restart-is-a-sequence-not-an-endpoint)), so the spec stays in a
  no-process state. The one exception is a `start_failed` spec whose child a
  start timeout is still terminating: the write drains that child, with no
  reset, and the spec reads `draining` until the child is gone. It still earns
  this label, which follows the state the status showed, not the child. Either
  way the spec is *confirmed* by the first admissible frame that shows it in a
  no-process state, never awaited as a transition — waiting for a transition
  that may never arrive is what turns an already-quiet server into an isolation
  timeout.

**Neither value is recorded from a frame the wait has not ADMITTED, and there
are two standards of admissibility.** The report says which one it used, as
`isolation_proof`, because they are different strengths of evidence and an
operator weighing a number must not have to assume the stronger:

| `isolation_proof` | Admissible once… | What it is |
|---|---|---|
| `config_acknowledged` | the agent has reported applying a runtime-config document this run derived and verified still force-stops **every** enumerated spec | a fact about a document the agent is demonstrably holding |
| `bind_delay` | `vramIsolationBindDelay` (the agent's own guaranteed runtime-poll interval, 60 s) has elapsed since the write | an inference from a clock plus the absence of a process |

**The value the report carries and the standard the wait applies are ONE
derivation**, and that is a correctness requirement rather than tidiness. They
began as two independent reads of the same planned boolean — one filling the
report's `isolation_proof`, one building the wait's policy — and nothing tied
them together, so a single edit to either could have made a report claim *"the
agent confirmed it applied this document"* over a wait that had actually applied
the timed fallback. For a feature that exists so a confirmed isolation is
**provable**, that is the one divergence which must be impossible, so the policy
is derived once and the report's string is read off that policy. Pinned both
structurally and end to end: the run is driven under each standard with the
binding delay set far from the test's patience, so a report whose claim does not
match what its wait did fails on the clock.

The first is available for an agent that declares
[`runtime_config_ack`](#72-the-applied-document-acknowledgement), and it normally
lands within one telemetry interval instead of a minute. The second is what
remains for an agent that does not — negotiation is by **name**, never by version
([ADR-025](../09-architecture-decisions.md#adr-025--agent-capabilities-negotiate-by-named-feature-flags-not-versions)),
so an older binary in the field keeps exactly the pre-acknowledgement behaviour
rather than hanging on a message it will never send. The **total bound** is
`bindDelay + vramIsolationDrainBound` under both: the acknowledgement removes the
blind delay from what counts as *evidence*, not from the budget a slow drain is
allowed.

**Equality against the acknowledged ETag is a proof only because the ETag is a
content digest.** `agentRuntimeConfigETag` is `sha256` over the document with its
own `etag` field blanked, so equal content always yields an equal digest and the
gateway can derive the exact value an agent holding a given document must report.
Two consequences the design rests on. A **stale** acknowledgement — an agent still
holding the pre-drain document — can never be mistaken for a fresh one, and
structurally rather than by luck: the run *refuses to start* against any
pre-existing override, so a pre-drain document always differs from a post-drain
one in at least one spec's `admin_state`. And nothing an agent **invents** can
confirm anything, because the comparison is against a digest the gateway computed
itself; the reported value is clamped on ingest purely as a memory bound, never
validated by shape.

**The digest covers the WHOLE document, which is the one trap this design has to
answer.** Any write that reaches the derivation changes it, and the benchmark's
reservation covers only the launch-spec `PUT` — deliberately not the per-GPU
budgets, the co-residency mode and pairs, `runtime_max_processes`, a mapping rename, the
agent application's router port, or **the agent's own measured-VRAM write-back**,
which [§9's notification rule](#9-keeping-the-agent-current-the-notification-rule)
exempts and which arrives at telemetry cadence. So the document really does move
under a run. A wait pinned to the single value captured after the drain would
then never match: the agent applies the *new* document, reports *its* digest, and
the run burns its whole bound and reports a timeout for a fleet that was drained
correctly the entire time.

The wait therefore keeps a **set** of accepted digests. It seeds the set by
deriving the document once, immediately after the drain; whenever the reported
value is one it has not answered yet, it re-derives and admits the new digest —
**but only after checking that the fresh document still force-stops every
enumerated spec.** That check is what makes re-derivation a proof rather than a
convenience, and its false branch is a real case: a mid-wait write that clears
or replaces a drained spec's override produces a document that lets a sibling
start. This gateway refuses the launch-spec write while the run holds the
server, so that write comes from another gateway process on the same store, or,
narrowly, from an operator's write that passed the reservation check just
before the run took the server. The agent applies and reports the document
dutifully, and accepting it would claim
`isolated: true` for a run whose isolation had already been revoked. A spec
**missing** from the document fails the check too, which is the fail-closed
direction rather than an oversight: a spec deleted or disabled mid-wait is no
longer in the document, so the document says nothing about it, and *"not
mentioned"* is not *"refused a start"*. Such a spec is in fact quiet — an agent
is not told about it, so it does not run it — and inferring that is exactly what
this check may not do, because its job is to decide what an acknowledgement
**proves**. The run
reports `isolation_lost` instead — the same reason, and the same operator action,
as a sibling seen running again at the end of the measurement. Earlier digests
stay in the set rather than being replaced, because the gateway does not control
the order in which an agent reports them: a document that was current a moment
ago is a perfectly good proof of what it *is* a proof of — it force-stopped the
whole enumerated fleet when this run derived it, and the agent says it is the one
it holds. It is **not** a statement about the document the store holds now, and
the difference is worth stating because the obvious reading overclaims: while the
agent keeps reporting a digest already in the set, nothing is re-derived, so a
mid-wait revocation stays invisible to the gate until the agent reports the new
document. That is not a hole — an agent holding a document that stops the fleet
has not started the released sibling yet — and the revocation is owned
**downstream** either way, by the end-of-run re-verification (`isolation_lost`)
and by the restore's compare-and-set. What the window costs is the earliest
possible detection, never the detection. Re-derivation costs one store read per
*change* of the reported value, not one per frame.

**An agent that promises an acknowledgement and never sends one is its own
reason.** `isolation_unacknowledged`, not `isolation_timeout`, because the next
action differs and that difference is the whole diagnostic value of the
acknowledgement: `isolation_timeout` says the document landed and a *model* would
not go quiet, so look at that model; `isolation_unacknowledged` says the document
never landed at all, so look at the **agent**. It also covers the honest remainder
of a mid-run downgrade — the declared feature set is read **once**, before
anything is written, so an agent that stops declaring the name before the wait
ends costs one bounded wait and is *named*, rather than silently dropping to the
weaker standard halfway through a proof.

**What the acknowledgement does not say**, because trusting it further would be a
new lie in place of the old one: it means *this document is my desired state and
every reconciliation decision it implies is committed* — **not** that every
process the document stops has exited. The drain's grace/kill sequence is
asynchronous, and the per-spec `runtimes[].state` is still what reports how far it
got, which is why the per-spec evidence above survives unchanged. What it adds is
that no `force_stopped` spec can be started again afterwards, so an absence
observed *after* it is durable ([§7.2](#72-the-applied-document-acknowledgement)).

Two things this used to get wrong, both of which let a run confirm an isolation it
had not earned, and both worth keeping because each looked reasonable:

- *The delay gated one half only.* A stop **transition** was treated as
  self-evident proof the override arrived. It is not: a spec's own exit looks
  identical on the wire — an idle timeout, which the run's own reservation makes
  likely because it leaves every sibling idle, or a crash landing in `crashed`
  or `backoff`, both no-process states and both states the agent **restarts
  from**. Confirming on that frame read a self-exit as an applied override, and
  the spec was then one backoff timer or one router request away from running
  straight through the measurement. (It also made the live-at-write
  classification's one-sample staleness matter, because a spec that had already
  exited before the write was mislabelled *live* and so bought the delay-free
  branch — the stronger label for exactly the case the delay exists for.)
- *The delay was picked from the transport.* Two seconds for a WS-connected
  agent, the poll interval otherwise. That gave the WS push the standing of a
  delivery, and it has none: a push pass (`pushRuntimeConfigPass`) returns
  silently when the derive or the marshal fails, and its worker carries on with
  a pass a later write owes, if any, never with a retry; and
  `NotifyRuntimeConfig` sends to **zero** connections when the socket closed
  after the probe or drops the frame with a `slog.Debug` when a send queue is
  full — in each case the override binds on the next poll anyway. The probe was
  also taken **before** the drain wrote anything, so even a truthful answer said
  nothing about the transport at write time. The acknowledgement is the opposite
  of that probe in every respect: it is sent *after* the agent reconciled, it
  *names* the document, and it cannot be true of a document the agent is not
  holding. What an open WebSocket still decides is only the operator-facing
  `post_transport_agent` warning.

`isolated` is true only when **every** enumerated spec carries one of those two
values. An **empty** enumeration is `false`, not vacuously true: "nothing
enumerated, nothing awaited, isolated claimed" is precisely the shape of the
file-mode defect the rule exists to prevent. A state this gateway does not
recognize (a future agent build) counts as neither, so the run reports an
isolation timeout rather than claiming an isolation it cannot justify.

**And it is proved twice, because one proof covers the wrong half of the run.**
The drain proof happens *before* the baseline; everything after it — the
settle, the baseline window, the whole load (bounded only by the spec's startup
timeout, by far the longest part of a run), the post-load settle — was
unmonitored, and the stability gate only ever constrains movement *inside* one
window. A sibling started anywhere in between therefore left both windows
individually stable and had its whole allocation added to `delta_mb`, reported
as definitive with `isolated: true`. So the run re-reads the runtime-status
snapshot after the post-load window and requires every **non-target** spec to
still be in a no-process state — the target's own process is the point of the
run, and no spec *outside* the trigger-time enumeration may hold one either,
since a spec created after that enumeration was never drained and carries no
evidence. A spec that fails this is recorded with the third evidence value,
`restarted_during_run`, which is the one value that is *not* evidence of
isolation: it sits outside the closed set, so it flips `isolated` through the
same function that computes that field, and it NAMES the spec in the stored
payload rather than only saying that something broke. The result is
`isolation_lost` and no number. The snapshot is up to one telemetry interval
old, so this is a contamination *detector*, not a proof about the final
instant — which is why the cross-check below stands beside it rather than
behind it.

**The watermark is channel ordering, not a clock.** A `stopped` frame that
predates the run's write proves nothing, and no status frame carries an arrival
time of its own. So the run subscribes to the live status stream *after* its
write and discards the subscription's snapshot entirely: `subscribe` registers
under the registry's lock before returning and `publish` collects its targets
under that same lock, so any frame delivered was published after the
registration — which was after the write. The same discipline governs the
per-GPU sample windows and the per-process measurement below, and it needs no
comparison between the gateway's clock and the agent's.

**Two measurement strategies, reported side by side and never averaged.**

- `delta_mb` — the per-GPU total, `used_after − used_before`, from the
  gateway's own per-GPU sample ring. It is the model's **marginal cost** on
  that card: a constant neighbour, the driver reserve and ECC overhead all
  cancel out of it. **It is the only figure that will ever exist on AMD, Apple
  and GPU-less-of-NVIDIA hosts**, which is why it is the structurally valuable
  half.
- `measured_mb` — the agent's **own per-process measurement**, read off the
  live status stream and accepted only from a frame that arrived after the
  load. It is that process's *attributed usage*. It cannot come from the store:
  `RuntimeSpecGPU` has no timestamp and the write-back deliberately skips an
  unchanged value, so polling for "a positive value appears" reads an
  arbitrarily old number as this run's result, while demanding that the value
  *change* fails in the normal case where a run measures exactly what the last
  one did. Strategy (a) reports **nothing** rather than something stale.

The two are different quantities and may legitimately differ; the portal shows
both and never a mean. `0` keeps its house meaning throughout: **unknown, never
a real zero.**

**They are also CROSS-CHECKED, which is half the reason to run both.** Where a
card carries both figures they must agree within an allowance, and a gap past
it means one of them measured something the other did not — which for the delta
means something else allocated inside the window. That is the only gate that
can catch the one contaminant nothing else sees: a **non-managed** neighbour
allocating during the load leaves both windows individually stable *and* the
managed fleet provably isolated, so no other check has any reason to doubt the
delta, while the agent's own figure counts only the target's own pages. A
disagreement is `strategy_disagreement`, and the two numbers **stay on the
report** — unlike `below_floor`, where there is nothing to show, here they are
the evidence for the reason. The allowance is
`max(the card's stability tolerance, 512 MB, 10 % of the agent's figure)`,
because the delta legitimately carries the process's CUDA context and the
driver reserve that a per-process measurer attributes to neither — a difference
that is absolute rather than proportional, hence both halves. A card with only
one figure is not checked: demanding a second opinion on AMD or Apple, where no
measurer exists, would refuse every run on exactly the hosts the delta strategy
exists for.

**Honesty gates, and what each catches.** Each phase requires `K` consecutive
samples (default 3, ~3 s at the 1 s cadence) in which every watched card varies
by no more than `max(1 % of the card, 64 MiB)`. A result that reached no number
says **why**, because the operator's next action differs per reason:
`isolation_timeout`, `isolation_unacknowledged`, `baseline_unstable`,
`post_load_unstable`, `already_resident`, `below_floor`, `no_samples`,
`isolation_lost`, `strategy_disagreement`, `run_failed` — **ten**, and the
count is worth stating because this list has twice gone stale behind the code
it describes. Six of them are worth naming here:

- **`already_resident`** — after a *confirmed* drain, the loaded-models probe
  still reports the target resident when the run asks, right after it cleared
  the target's override and before it loaded anything. The resident
  short-circuit is a contamination **signal**, not a shortcut. The probe asks
  the agent's router, at `GET /running` unless the application carries a
  `loaded_models_path` set through the API
  ([§3.4](#34-runtime-server-kind-and-per-kind-probe-path-derivation)), and
  `/running` lists only the agent's own children in state `running`
  ([§4.1](#41-control-routes)): the signal means that child is up again
  before the run loaded it. When the probe fails, the run says so with
  `residency_unknown` rather than reporting a negative it did not establish.
- **`below_floor`** — no model costs ~0 MB, so a headline delta under the noise
  floor can only mean the window missed the allocation or something else
  absorbed it.
- **`isolation_lost`** — a spec the run had drained held a live process again
  by the end of the measurement, so the isolation did not cover the whole run.
- **`isolation_unacknowledged`** — the agent declared that it reports which
  runtime-config document it has applied and then never acknowledged one
  carrying this run's overrides. The document never landed at all, so the place
  to look is the **agent** (wedged, mid-restart, holding a document it cannot
  apply), not the fleet — which is the whole diagnostic value of the
  acknowledgement, and why it is not folded into `isolation_timeout`. See
  [§7.2](#72-the-applied-document-acknowledgement) for the standard it belongs
  to.
- **`strategy_disagreement`** — the delta and the agent's own per-process
  figure are further apart than the difference in the quantities can explain.
- **`run_failed`** — the odd one out, and the only value whose next action is
  not the reason itself: the run stopped on a hard error *after* it had already
  written something, so `error` says what happened and the operator reads that.
  It exists because such a report must still be reported **at all**. By then
  the run had force-stopped part or all of the fleet, and `drained_spec_ids` /
  `restore_failed` are the only place an operator ever learns which specs it
  touched — while a report carrying an **empty** `inconclusive` with zero GPUs
  is exactly what this contract reads as *a definitive result that measured
  nothing*. A hard error **before** the first write keeps the nil-report
  contract instead: nothing was touched, so there is nothing to report but
  `error`. **A CANCELLED run is one of these too**, with the cancellation as
  its `error`, and that is not a detail: every bounded wait in this run answers
  `ctx.Done()` and its own timer *identically* — `vramStableWindow` returns the
  same "no sample, not stable" for both, and its leading settle returns `false`
  on cancellation so even *"samples arrived"* reads false — so a cancellation
  used to surface as `no_samples`, i.e. **"GPU readings stopped arriving, check
  the agent on this server"**, with an empty `error`. An operator who pressed
  stop on their own run was sent to inspect a telemetry pipeline that was fine.
  The context is the only thing that can tell the two apart, so the run asks
  it before it attributes anything to a timer.

`K`, the tolerance, the per-phase settles and the strategy-(a) wait are
**reasoned, not measured**; they are package-level `var`s so tests shorten
them, and they need validating on a real multi-GPU host before they are
treated as settled. What a delta cannot see is also stated rather than implied:
a client hitting the agent's own router port directly bypasses the benchmark
reservation entirely (it excludes only *gateway* routing) and can at best trip
the stability gate, and shared/host-spillover memory is out of scope — the
Windows `Shared Usage` and `Non Local Usage` counters were measured reading
*identically* on all three GPUs of a 3-GPU host, so they are not per-adapter
figures and this feature claims nothing about spillover.

**Cards are read by GPU key.** A run watches and reports cards by (vendor, index)
(§5.1): a mixed host's NVIDIA 0 and AMD 0 are two items, each item carries its
`vendor`, and the portal labels and keys the rows by both. A vendor-less sample or
spec row (an agent without `gpu_vendor_identity`, a row saved before vendors) is
read as the server's stored legacy vendor's card ([§3.10](#310-mixed-vendor-gpu-hosts)).

**The card fingerprint degrades, and says how far.** A stored VRAM number
attributed to index 1 after the cards were renumbered is worse than no number,
so each per-GPU item carries what identified the card *and* which field did it:
`uuid` where the sample has one (NVIDIA, and AMD with rocm-smi 4.x; any
renumbering is detectable) or `name_total` elsewhere, read from the **post-load
window's own sample** rather than the trigger-time one, because that is the
sample the numbers came from: recording the trigger-time identity beside a
window-time figure pairs the OLD card's uuid with the NEW card's number if the
cards were renumbered in between, which is the exact event a fingerprint exists
to detect and is worse than recording no identity at all — which catches a swap
between *unlike* cards only, since two identical cards trading indices are
indistinguishable. `GPUSample.UUID` is populated only by the NVIDIA parse and
the AMD parse of rocm-smi 4.x, so a UUID-only detector would silently verify
nothing on Apple and pre-4.0 rocm-smi hosts, which the delta strategy exists to
serve. On Apple silicon the figures are unified **system** memory read from
ioreg rather than dedicated VRAM, so the item carries `unified_memory` and must
be labelled wherever it is shown.

**And the fingerprint is COMPARED, not merely displayed** — the launch-spec
form checks it against the live hardware report's card at that index before it
offers the number, because an index is not an identity and the whole reason to
record the field is that the numbering can change between the measurement and
the moment an operator adopts it. Three outcomes, three different sentences:

- **compared and equal** — the offer stands, labelled with *which* field
  matched, since `name_total` cannot tell two identical cards apart and has to
  say so;
- **nothing to compare** — no fingerprint was recorded (a collector reporting
  neither a UUID nor a name), the recorded kind is one this portal build does
  not know, the live card cannot supply that field, or no hardware has been
  reported for the index yet. The offer still stands — withholding it would
  kill the feature on the AMD and Apple hosts the delta strategy exists for —
  but it reads as **cannot verify**, never as verified: a check that could not
  be made is not a check that passed;
- **compared and different** — the number is real and belongs to other
  hardware, so it is **named and withheld**: no apply affordance, no figure on
  screen to be read as this card's cost, and both fingerprints shown so the
  operator can see what changed.

Fails toward *cannot verify* in every ambiguous direction, never toward
verified — the same rule the per-GPU budget rows'
`expected_uuid` drift detector ([§11.5](#115-what-each-remaining-tab-shows))
applies, and for the same reason: an absent identifier on either side means no
drift detection is available here, not that drift was detected.

**Which cards are watched.** The spec's declared `RuntimeSpecGPUs` when it has
any — that is the index set admission actually uses, so a number measured there
has a row the operator can apply it to (`attributable: true`). A spec that
declares none has no such row anywhere: the run watches every card and reports
the indexes that contributed, marked **unattributable**.

**A card the spec does NOT declare is still reported when it allocated.**
`set_visible_devices` defaults to false, so the child process sees every card
on the host whatever its spec declares, and a model that splits onto an
undeclared card used to produce a per-card delta that was individually correct
and, as the model's total cost, silently half the answer — with the agent's own
measurement on that card, the one figure that proved it, filtered out of
strategy (a) before anything could compare them. So the agent's per-card map is
now kept whole, and any card outside the watched set that either moved by more
than its own tolerance or carries a positive per-process figure is reported as
an item of its own (unattributable — there is no row to apply it to yet),
counts toward the headline, and raises `undeclared_gpu_allocation`.

It **warns rather than refusing** because every per-card number on the report
is still correct; what is wrong is the *spec*, and the operator's action is to
add the missing GPU row — which refusing would withhold the very numbers for.
The undeclared figures are deliberately not stability-gated: the two windows
only ever held the *declared* cards still, and widening the gate to every card
in the host would make the feature unusable on exactly the deployments that
coexist with a non-managed neighbour, which
[§13 blesses](#13-known-limitations-and-accepted-risks).

**The floor gate is applied to the SUM, before anything is trimmed.** The
per-card threshold for hiding a quiet unattributable card is that card's own
tolerance rather than the headline floor — the headline floor is deliberately
the *largest* tolerance among the watched cards, and reusing it per card
discards a genuine allocation on a small card whenever a big one is watched
beside it — and the trim runs *after* the headline gate, not before it.
Filtering first is what made one identical measurement definitive with declared
GPU rows and `below_floor` without them, contradicting the very rationale the
headline exists for: a model split over two cards costs the sum of both deltas.
The trim's own test is "contributed nothing", not "below this card's
tolerance", because a card under its own tolerance can still be part of a
headline that cleared the floor — two cards at 300 MB each on 48 GiB cards —
and dropping it would leave a *definitive* report with zero GPU items, which
the result contract reads as a measurement of nothing. What remains fail-closed
and is not fixed here: a lone allocation on a small card, with a much larger
card also watched, is still below the headline floor and still reports
`below_floor`. That floor is one of the knobs the section below marks as
reasoned rather than measured.

**The result is REPORTED. The run writes neither VRAM field.** Not
`vram_measured_mb`: it is agent-owned, it feeds admission arithmetic as the
spec's own declared demand, and a breach by a *measured* value is terminal — so
a gateway-computed delta that overshot (a neighbour allocating inside the
window) would refuse every future start of a model that had been working, with
no operator action having occurred. Under `max(measured, estimate)` that
stored measurement is a **floor no operator control can lower** (§5.1; there is no
lock to opt out with any more), so a second, differently-sourced writer of the
same field would put a number the agent never observed under every future
admission; the write-back's unchanged-value suppression would also start lying, and
the agent's next differing measurement would overwrite the benchmark's number
anyway. Not `vram_estimate_mb` either: it is operator-owned,
and putting a machine number in a field whose whole meaning is "what the
operator declares" takes the decision away from them. Exactly like the context
probe, the run status carries the result and the launch-spec form offers an
**apply** affordance beside the editable estimate; the operator saves. A
`kind = "vram"` history row records what was measured, when, and under what
isolation — **evidence, not authority** (see
[Routing & model selection §7](routing-and-model-selection.md#7-model-selection-metrics)
for the row, and [the data model](../reference/data-model.md) for its
`vram_json` column).

**Where an operator meets it, and what the surface must not round off.** The
run starts where every other run kind starts — the server's benchmark area
(`BenchmarkSection`) — but it is **not** a fourth entry in that form's `?mode=`
list: the type selector offers it **only while the scope is "model"**, and its
hint is rendered unconditionally, in every scope, because that hint is the only
place the scope restriction and the drain are stated. Leaving the model scope
with it selected **drops back to `speed`** rather than leaving the form holding
a run type the scope cannot start. While it runs, the live panel says in words
that every agent-managed model on the server is `force_stopped` for the
duration; an operator must not learn that from a routing failure.

**The outcome stays on screen after the run, and that is the named risk's only
mitigation in the UI.** The live panel disappears the moment `running` flips
false, which is exactly when a VRAM run produces its single result (the runner
publishes it in its terminal defer), so the finished result is rendered in the
panel's place: the two numbers side by side, the isolation claim, and — always
— the **drained set** plus any `restore_failed`. If the gateway dies between the
drain and the restore, it clears those overrides when it starts again (below);
until then those spec ids are what an operator needs, and no other screen shows
them.

**A restore that did not happen has two meanings, and they are two fields.**
`restore_failed` is a **write failure** — those specs may still be
`force_stopped` (a write can fail after it stored the cleared row), and an
operator has to clear the ones that still are by hand, which is what the
portal's message says. They stay in the server's benchmark override lease, so
the gateway also retries them at its next start, and at the next manual speed
or both run on the server once that run has passed its own start gates; the
message names only the start.
`restore_taken_over` is the disjoint other case: the
restore re-reads each spec inside its compare-and-set, and when the
`admin_state` it finds is no longer this run's `force_stopped` it writes
**nothing**. Either the run's own writes never stored the override or already
cleared it — the drain's write failed before it stored it, or the clear of the
target's override failed after it stored the cleared row, which leaves the
target owed to the restore — or a writer the run's reservation does not hold
off changed it while the run held the field: this gateway refuses the
launch-spec write during the run, so that writer is another gateway process on
the same store, or, narrowly, an
operator's write that passed the reservation check just before the run took
the server. Collapsing the second into the first rendered "these specs are
still `force_stopped` and have to be cleared by hand" for a spec that is not
force-stopped at all, and that instruction **names an override that is not
there, or one that is not the run's**. So
they get separate fields, separate sentences and separate severities — the
takeover is `info`: nothing needs undoing, only confirming.

**"No result" is a first-class outcome with two distinct shapes.** An
inconclusive report renders its **reason as the next action** (`info`, not an
error) and renders **no per-GPU table at all**, so there is no cell that could
read `0 MB` — `0` means unknown here as everywhere. An **absent** report is the
other shape and reads differently: the run never reached the measurement phase,
nothing was stopped and nothing measured, so the operator is sent to the
trigger's refusal instead of to a neighbouring process. `BenchmarkResult.vram`
being nullable is the whole of that distinction.

**Every wire value the portal renders is declared once, and the mapping is
pinned in both directions.** The inconclusive reasons, the confidence warnings,
the fingerprint kinds and the isolation proofs are closed vocabularies that
travel as free-form strings inside a persisted `vram_json`, so the portal has to
hold a localized sentence for each and an honest fallback for a value it does not
know. `isolation_proof` carries one extra rule, because an ABSENT value there is
not an unknown one: a row written before the acknowledgement shipped recorded no
proof at all, and naming either standard for it would invent behaviour that is
not in the payload — so the lookup returns *null* and the line is simply not
rendered, while a non-empty value this build does not know still gets the honest
fallback. It
declares each vocabulary **once**, in `components/shared/vram.ts`, and keys
each label map by that declaration's own type — a declared value with no
sentence and a mapped key for a value nobody declares are both compile errors.
The tests then **derive** from the declaration instead of restating it:
`vram.test.ts` requires every declared value to reach a distinct, non-fallback
sentence in German *and* English, and `i18n.test.ts` requires every message key
under those prefixes to be claimed by a declared value or named as structural
(the panel heading, the unknown fallback), so a reason whose sentence lands in
`i18n.ts` while the mapping is forgotten fails as an **orphan**. That
discipline exists because the alternative failed inside one branch: two reasons
(`isolation_lost`, `strategy_disagreement`) and two warnings
(`undeclared_gpu_allocation`, `residency_unknown`) shipped while the tests
still asserted "the seven reasons" against a hand-written list of seven, and a
test that names a property it does not enforce is worse than no test.
**Deriving from `vram.ts` was not enough, and the proof is that the same defect
recurred immediately.** A derivation is only as good as what it derives *from*,
and `vram.ts` is a mirror, not the source: the Go side then grew
`isolation_unacknowledged`, the array kept nine values, the whole portal suite
stayed green, and the panel rendered *"this build does not know the reason it
reported"* for a reason the matching backend build reports. So `vram.test.ts`
now reads the four Go constant blocks **off disk**
(`internal/gateway/benchmark_vram.go`, `benchmark_vram_isolation.go`,
`benchmark_vram_confidence.go`) and requires each array to be exactly the closed
set declared there, in both directions — the same monorepo reach
`AgentTokenSection.test.tsx` already uses for the shared agent-config golden,
with a floor on the number of constants found so a renamed prefix or a moved
file fails loudly instead of comparing two empty sets. Adding a value therefore
still means editing four places (the Go constant, the `vram.ts` array, its label
key, both locales' sentences), but **all four are now enforced**, and the Go
side additionally pins its own literals in its guard tests. The runtime fallback
stays load-bearing for the case it was always for: a persisted row written by a
**newer** gateway than the portal reading it. The trigger's **refusal codes** are the same
contract by a different route: they are keyed into `errorLabelByCode`, an
unmapped one degrades to the backend's raw English in an otherwise localized
portal, so `format.test.ts` pins those six wire strings as literals — and
`benchmark.agent_ensure_unsupported`, which the trigger shares with the Load, in
its list of the other `benchmark.*` codes.

**The history section decodes the payload for `kind == "vram"` only**, and the
plain speed table **excludes** that kind explicitly — a VRAM row falling into it
renders as four dashes and a green tick, which reads as a successful speed run
that measured nothing. The rule is one list (`isNonSpeedKind`), so a fifth kind
cannot be added without deciding where it belongs.

**Where the apply affordance gets its number.** Not from the run status — the
operator applies the number *later*, on another screen, and a launch spec is
exactly what they open minutes or days after the measurement. The launch-spec
form therefore reads the **mapping's own benchmark history** and takes the
newest row that clears four gates, all of which fail CLOSED
(`components/shared/vram.ts`): `kind == "vram"`, no `inconclusive` reason,
`isolated` true, and at least one strictly positive per-GPU number. The
isolation gate is the load-bearing one: a number measured while something the
gateway could not stop may have been serving the model is not a number to offer
for the operator's own field. A fifth gate is applied **per card** rather than
per run — the fingerprint comparison above — because a run can be perfectly
valid and still be describing hardware that has since moved.

**The writers, and the principal they do not have.** A benchmark run holds no
`auth.Token`: the trigger's principal is consumed by
`AuthorizeBenchmarkScope` and dropped, and `benchmarkTarget`/`benchmarkRun`
have no field for one. `admin_state` and `pinned` are fields of a runtime
spec, row 4 of the runtime-config document's inputs
([§9](#9-keeping-the-agent-current-the-notification-rule)), so every write of
either owes a `notifyRuntimeChanged` — the sole trigger for the agent push —
and a write that skipped it would reach a WS-connected agent no sooner than its
60 s poll. The benchmark runs therefore use three **principal-free**
`portal.API` methods, each documented with who authorized it:

| Writer | Callers | Their gate |
|---|---|---|
| `SetBenchmarkRuntimeSpecAdminState`, one spec | this run's clear of its target's override, before the load | `startVRAMProbe`: `AuthorizeBenchmarkScope` and the six refusals above |
| `SetBenchmarkRuntimeSpecsAdminState`, a batch with one notification | this run's drain and restore; a manual speed or both run's stop-all and its clear ([§11.10](#1110-load-time-of-an-agent-model-the-stop-all-the-temporary-unpin-and-the-override-lease)); the override-lease reconciler | `startVRAMProbe`'s for the first; `AuthorizeBenchmarkScope` in `startBenchmark` for the second; none of its own for the reconciler, which only undoes, by compare-and-set, what such a run wrote |
| `SetBenchmarkRuntimeSpecsPinned`, a batch with one notification | a manual speed or both run's unpin and re-pin; the override-lease reconciler | `AuthorizeBenchmarkScope` in `startBenchmark`; the reconciler's, as above |

Capturing the trigger's token instead would compile, but every authorization
there re-derives from store rows, so the **deferred restore** — minutes later,
with the whole server force-stopped — could be refused because the user was
removed from the server's owners or the mapping was deleted mid-run. A
safety-critical restore must not have an authorization failure mode.
Synthesizing a system principal was the other option and is worse: no
production code in this tree fabricates one.

**The drain and the restore are one batched write each.** Written one spec at a
time, each write would notify, and the agent would get one document per spec,
most of them partial. The push serializer keeps such a burst in order
([§9](#9-keeping-the-agent-current-the-notification-rule)), but an agent before
0.8.1 syncs single-flight, so a burst that arrives back to back can leave it on
the first, partial document until its next poll. A batch notifies once, after its
last write, and so reaches the agent as one whole document. The drain is a
compare-and-set against `""` over every enabled spec. It goes on past a spec
whose write fails, and the drained set it reports is every spec it wrote or may
have written — a failed write may have stored the override before its GPU
write failed — so the restore covers that spec too. When not every spec was
written, the run reports the error of the first one in plan order and measures
nothing.

**The restore, and the three traps it avoids.** It runs in a `defer` on a
context **derived from but not cancelled with** the run's, because the run's
context is cancelled exactly when the restore matters most. It **re-reads each
spec immediately before writing it** and replaces one field of that fresh
document — never a replay of a document captured before the run, which would
revert every field an operator edited *during* it, and a launch spec is exactly
what an operator opens while a model is stopped. And the write is
**compare-and-set**: if the freshly-read `admin_state` is no longer this run's
`force_stopped`, nothing is written and the spec is reported in
`restore_taken_over`: somebody else owns the field now, or the run's own writes
never stored the override (a failed drain write) or already cleared it (a clear
of the target's override that failed after it stored the cleared row). A spec
**deleted** mid-run is not a restore failure — its override went with it — and
neither is one whose application was retyped away from `server_agent`, whose
specs leave the runtime-config document; a Warn names such a spec, because its
stored override would act again if the application were retyped back. On an
isolation **timeout** the run abandons the measurement, still attempts the
restore, and reports both facts; that is a deliberate divergence from §11.2,
which chose not to clear an override on timeout because the portal cannot tell
a wedged child from a slow one — a benchmark can, because it created them.

**If the gateway process dies between the drain and the restore, every model on
that server stays `force_stopped` until the gateway starts again**
([§11.1 of the risk register](../11-risks-and-technical-debt.md#111-operational-risks)).
Graceful restarts are included, because runs are not awaited on shutdown. So
the run records its overrides in the server's benchmark override lease
([§11.10](#1110-load-time-of-an-agent-model-the-stop-all-the-temporary-unpin-and-the-override-lease))
before it drains: the planned set first, the drained set right after the
drain, what the restore still owes once the target's own override is cleared,
and after the restore only `restore_failed`. Anything an earlier run left in
the row is carried over unchanged, and the row is released once nothing is
left. The gateway clears exactly the recorded overrides by compare-and-set
when it starts again, before it listens, and so does the next manual speed or
both run on the server, once it has passed its own start gates, before its own
writes. The VRAM run never settles a leftover itself: its plan already refuses
every spec that still carries an override. A store error on the lease read or on the first lease write ends
the run with that error before anything is drained. What remains is the window
while the gateway is down, and for good if it never starts against the same
store again. The deferred agent-side "measure now, isolated" capability is
still the only design with no window at all, because the agent would both own
and restore its own transient state.

### 11.7 Live runtime state on the Models catalog

The Models catalog's server list — `GET /api/portal/model-servers` and its
`/events` SSE sibling, the ordinary "which servers offer this model" screen
every application type uses, **not** the `server_agent`-only runtime admin
screen of §11.1–§11.6 — shows a `server_agent` mapping's live per-instance
state, context size and active/queue counts too. These are
**gateway-injected** onto the same `ModelServerDTO` rows the portal
`Service` builds, mirroring how `Priority` is already left zero by the
service layer and filled in by the gateway's own live-ranking pass
(`rankModelServers`). `injectRuntimeModelState`
(`internal/gateway/portal_model_endpoints.go`) resolves each row's mapping
to its runtime spec (`RuntimeSpecByMapping`) and joins that spec id against
the same volatile per-server `RuntimeStatus` snapshot [§10](#10-runtime-status-volatile-and-a-full-snapshot-every-time)
describes, filling `state`/`active_requests`/`queue_depth`/`metrics_probe`/
`context_probe`; best-effort and nil-safe throughout — a mapping with no
spec, or a spec with no published status yet, just leaves the row's zero
value, never an error. It runs at **both** the plain `GET` and the SSE
compute closure, so a live subscriber sees the same fields a fresh poll
would. `state` is injected **unconditionally** — it is valid for any
`runtime_manager` agent — while `active_requests`/`queue_depth`/
`metrics_probe`/`context_probe` are injected only when the reporting agent
declared `runtime_model_probe`; for a non-probing agent they stay at their
zero value rather than the fabricated `0` a probe-only field would
otherwise imply. The frontend renders `state` through the identical
`runtimeStateBadge`/`runtimeStateLabel` pair the runtime admin screen uses —
extracted to a shared `runtimeState.ts` so the two screens cannot render the
same state in two different colors — with a loading indicator on
`starting`, alongside the context size and live active/queue.

**A real `0` and "never measured" used to render identically, and for the
two probe-derived numbers the reachability signal is what tells them
apart.** `active_requests`/`queue_depth` are probe-derived: the portal
service leaves them at `0` and only the capability-gated injection above
ever fills them, so the number alone cannot say whether it was measured.
`metrics_probe` rides that same gate, which is exactly what makes it the
right test, and the frontend (`ModelServersSection.tsx`) uses it as one:
**Aktiv** and **Warteschlange** render `—` unless `metrics_probe == "ok"`,
and only then is the underlying number shown — including a genuine `0`
(truly idle), distinguished from "unmeasured" by the reachability gate and
never by the number itself. No new nullable numeric field was needed: the
existing reachability signal already answers "is this value real", so a
non-probing agent (the field empty) also correctly renders `—` rather than
a fabricated `0`.

**The context size follows the opposite rule, because it is not
probe-derived.** `context_size` reaches the row from the PERSISTED mapping
field (`ContextSize: view.mapping.ContextSize` in
`portal/service_model_servers.go`), which a benchmark run or a manual
operator entry sets just as well as the agent's context probe writing it
back. So **Kontext** is gated on the VALUE — the number whenever it is
known (`> 0`), `—` otherwise — and a real context size of `0` cannot
happen, which is what makes `> 0` exactly the "nothing is known" test and
keeps the same "never render a meaningless `0`" intent. Gating it on
`context_probe` instead (the branch's first attempt) hid a real, stored
context size on every non-probing row: any non-`server_agent` model
server, and any agent without `runtime_model_probe`. `context_probe`
reports only the **reachability of the probe that can refresh** that
value, which is what the runtime admin screen's "Probes" column shows; it
says nothing about whether the stored value is real.

**The live-progress-support column follows the SAME persisted-value rule as
context size, for the same reason, and it is deliberately NOT gated on a
probe field either.** `live_progress_support` also reaches the row from a
persisted value rather than from the runtime-status registry — since the
capability-table migration it is **folded from the mapping's `live_progress`
capability row** (`routing.LiveProgressSupportFromVerdict` in
`portal/service_model_servers.go`, out of the same batched capability read
that fills the row's other capability fields; the `model_mappings` column it
used to read was dropped once nothing wrote it) — written by a background
detector (§8.4.3 of [Telemetry, Usage Analytics &
Observability](telemetry-usage-observability.md#843-running-connections-active-requests)),
not gateway-injected the way `state`/`active_requests`/`queue_depth`/
`metrics_probe`/`context_probe` are — so there is no gateway-injection seam
to gate this cell on, and gating it on a probe field would repeat the exact
bug the context-size fix above already closed: hiding a real, persisted
verdict on every row a probe fixture doesn't happen to reach.

The frontend (`ModelServersSection.tsx`) renders the mapping's three possible
values as three distinct states, keyed by badge KEY rather than colour:
`"supported"` gets the `success` badge; `"unsupported"` gets the **neutral**
`standby` badge, deliberately **not** the attention-drawing `watch` badge
`modelStatusBadge` uses for a loading/starting state above — an older
llama.cpp build that lacks this one request parameter is not broken, it
simply lacks a nicety, and flagging it as attention-worthy would put a
warning on every such server; and `""` (never determined) renders the shared
`—` placeholder the active/queue/context columns on this same row already
use, rather than an empty cell. That last choice is a deliberate departure
from the original design spec, which called for rendering nothing: an empty
cell is indistinguishable from a column that does not exist, and that exact
ambiguity already cost a real support report once, on a sibling
table (issue #57, where the Probes column's `null` for both states read as
"the feature is missing" rather than "nothing determined yet"). `—` says
"present, nothing determined yet" instead, matching the convention this same
row already applies to a metric that was simply never measured.
`live_progress_checked_at` feeds only the cell's tooltip — never the badge or
label choice, which depend solely on `live_progress_support`.

**The capability column is one chip per established `yes`, and an unknown name
is a chip too.** Each row also carries its mapping's whole capability row set
(`capabilities`, one entry per determined `(mapping, capability)` — [API
Surface](../reference/api-surface.md#models-servers-applications-mappings)),
and `ModelServersSection.tsx` renders a chip for every `yes`: the five names
this codebase gives a translated label to first, in a fixed order — the four
the detector itself reads (`vision`, `video`, `audio`, `tools`), then
`speculation_observed` **last**, because unlike those four it is not a trait a
build or a manifest declares but an observation of what this deployment has
been seen doing ([ADR-040](../09-architecture-decisions.md#adr-040--the-flat-mtp-bonus-is-deleted-mtp-splits-into-a-declared-trait-and-an-observed-one)) — then any
name this codebase does not know, **verbatim** and with the NEUTRAL `standby`
badge — an upstream capability nobody here has heard of is information, not a
warning, and
dropping it would defeat the open vocabulary the rows exist to carry. `mtp`
and `live_progress` are excluded from this column: both already have a column
of their own (`is_mtp`'s is default-hidden, and so is the `vision` one that
predates the chips — `vision` appears as a chip as well, since it is an
ordinary row like any other). A `no` row and a missing row both render
nothing, and a row set with no `yes` at all renders the same `—` placeholder
the columns above use, for the identical reason. The tooltip is per
capability: the two caveats that travel with these verdicts (§8.4.3 of
[Telemetry, Usage Analytics & Observability](telemetry-usage-observability.md#843-running-connections-active-requests)),
followed by that capability's own extra caveat where it has one, and then by
**that chip's own** `source` and `checked_at` — which is what
makes an operator's own verdict visibly distinguishable from a probe's on the
screen where they look at it, and the reason the row carries provenance per
capability rather than per mapping. `speculation_observed` is the one
capability with an extra caveat today, and it needs one because the chip
invites the wrong reading twice over: it means *observed*, never *supported*,
and its absence is unknown rather than a negative — including for a model
nobody has sent a request to yet. Neither value affects the chip's badge or
label; a `checked_at` a row never carried is omitted rather than rendered as a
year-0001 date.

**The former "Geladen" and "Live-Status" columns are now one "Status"
column.** Two facts that used to sit in adjacent columns — the
benchmark-derived `loaded` boolean and the raw runtime `state` — collapse
into a single tri-state: **Geladen** (`state == "running"`), **Lädt**
(`state == "starting"` **or** `"pending_vram_unknown"`), **Nicht Geladen**
(otherwise). The two loading states are one bucket here because they are
one bucket in the shared vocabulary this column reuses: `runtimeStateBadge`
maps both onto `watch` ("waiting to be loaded"), so treating only
`starting` as loading would have let the same spec, at the same instant,
read yellow "Lädt" on the runtime admin screen and grey "Nicht Geladen"
here. Only the chip's *colour* reuses that vocabulary —
`modelStatusBadge` calls the same `runtimeStateBadge` the loading indicator
above uses, so "Lädt" gets the identical `watch` treatment. The *label* is
deliberately its own: a local
`modelStatusLabel` keyed on `tableModelLoaded`/`modelServerLoading`/
`modelServerNotLoaded` ("Geladen"/"Lädt"/"Nicht geladen") — the
model-loading wording, not `runtimeStateLabel`'s lifecycle wording
("Startet…" for the same `starting` state); `runtimeStateLabel` is not
imported in this file. A row with no runtime state at all — a model server that is not
a `server_agent` mapping, where `state` is always `""` — falls back to the
pre-existing `loaded` boolean instead: **Geladen** if loaded, else **Nicht
Geladen**, so the merge changes nothing for the majority of model servers
that never had a runtime state to show.

**The row also says whether a Load would be refused, and why.** `load_refusal`
is gateway-injected in the same pass: `images_only`, `agent_ensure_unsupported`
or `spec_force_stopped`, from the helper the Load starter itself calls
(`loadRefusal`), so the button and the endpoint cannot drift apart. The pass
reads each distinct application at most once per listing and computes the
reason before the published-status lookup, so a row with no status yet still
gets one; an agent row's reason reuses the spec read above, and any other row's
reason needs no spec. The portal
disables the row's Load button and shows the reason's label as its tooltip. The
reason is empty on a row the caller cannot Load (`can_load` false), where the
portal shows Load disabled with its permission reason and the starter answers
404. `can_load` is the Load starter's own authorization, computed per server
with `authorizeServer`: system scope, a server owner, or a `can_manage_servers`
manager of one of the server's linked admin groups. The admin scope alone does
not grant it, so a plain admin sees neither an enabled Load nor a spec's admin
override. A store error in that check reads as `can_load` false for the
server's rows; a failed owner or admin-group read is logged once per server in a
listing, while a failed server read reads like a server the caller may not see
and is not logged. The reason also
stays empty while a run holds the row's server, because the starter then answers
`benchmark.already_running` and a VRAM run's drain has set `force_stopped` on
every enabled spec, and it stays empty when a read it needs fails, so the starter's own
fail-closed check answers instead
([§11.9](#119-manual-runs-on-an-images-only-mapping)).

### 11.8 The Models overview's loading count

One more figure is gateway-injected the same way, onto a different screen
and a different DTO: the Models **overview** (`GET /api/portal/models`, the
all-models list — distinct from the per-model server list §11.7 covers)
shows `loading_on_count`, the number of servers currently offering a model
whose managed spec is `starting`. `ModelDTO.LoadingOnCount`
(`internal/portal/service.go`) is left at zero by `portal.Service` for the
identical structural reason `Priority` and every field in §11.7 are — the
portal service has no reference to the volatile runtime-status registry —
and is filled in afterwards by `handlePortalModels`
(`internal/gateway/portal_model_endpoints.go`), on both the plain listing
and the `?manage=1` admin branch.

**This is the one runtime-derived field in this whole feature that is
deliberately *not* gated on `runtime_model_probe`.** The count is driven by
lifecycle `State`, which — like `state` in §11.7 — any `runtime_manager`
agent reports, probing or not, and predates the probe feature entirely;
gating it on `runtime_model_probe` would wrongly hide "Lädt" for every older
agent that is legitimately mid-launch. The only gate is registry
availability itself: a nil `RuntimeStatus`/`Routes`/`Portal` leaves every
row at its zero count.

**The computation is one registry-driven pass, not one query per model.**
An earlier version called the per-model server list once per model row,
and that list re-walks the entire server/application/mapping join from
scratch on every call — an N+1 that multiplied the base listing's query
count by the number of models shown. `startingServersByModel` instead walks
`RuntimeStatus.serverIDs()` once, collects every `starting` candidate
`(server, spec)` pair, and only when that set is non-empty resolves it
further: one `AllowedServerIDs` call for every distinct candidate server in
the whole request (never once per model), then a fixed handful of
primary-key point lookups per starting spec — `RuntimeSpecByID` and
`MappingByID` to find the owning model, `ApplicationByID` and
`AIServerByID` for the offering check below. The cost therefore scales with
the number of specs currently starting — normally zero or a handful,
fleet-wide — never with the number of models in the response.

**Only servers that actually OFFER the model are counted, or the yellow
count contradicts the column beside it.** A `starting` spec is not by
itself a reason to count its server: `offered_on_count` counts a server
only when its mapping survives `activeMappingViews`' conditions (server
active and not unhealthy, application active and reachable, mapping
active), and a running child does **not** stop when an operator disables
its mapping or takes its application down. Attributing every `starting`
spec regardless therefore let "Lädt 2" appear beside "Angeboten 1".
`offeringServerName` re-applies exactly those conditions per starting spec
— via the two point reads above rather than a second full join — and keys
the result sets by server **name**, the unit `offeredOn` counts, so the
loading set is a literal subset of the offered set and
`loading_on_count <= offered_on_count` holds by construction rather than by
coincidence. Its reachability answer comes from the **same** shared
`AppHealthRegistry` the portal service reads through its `AppHealthReader`
(`cmd/gateway/main.go` hands one registry to both), so the two columns
cannot disagree about an application's health.

**Principal visibility is preserved explicitly, because this pass bypasses
the path that used to provide it for free — and it is applied per branch,
matching the sibling counts on the same row.** The old per-row call
inherited its resource-group filtering by going through
`Portal.ModelServers`, which itself calls `AllowedServerIDs`; the inverted
pass re-applies the identical mechanism directly, once for the whole
request, and — like `filterAllowedModelServerRows`'s own choice — fails
**closed** on an `AllowedServerIDs` error (counts nothing, never falls back
to counting every server): an under-count is a display glitch, an
over-count would leak a restricted server's existence to a principal who
cannot otherwise see it. But *which* branch is asking matters, because the
portal service computes this row's other counts differently per branch:
the principal-facing `Service.Models` is `modelsResponse(suppress=true)`
and builds `offered_on_count`/`loaded_on` from `visibleMappingViews` (the
same resource-group filter), while the admin `?manage=1`
`Service.ManageModels` is `modelsResponse(suppress=false)`, reading the
token-less `activeMappingViews` and therefore **deliberately unfiltered**.
So the loading count filters on the first branch and skips the filter
entirely on the second — otherwise the admin view carried one filtered
column beside neighbours that count everything, which is an
under-reporting inconsistency rather than a leak (that branch is
admin-scoped and its siblings are unfiltered by design).

**Two row kinds and one of them is a known gap.** A per-token override
**alias** row takes its target's loading count, matching the rest of the
alias row's payload (`loaded`/`loaded_on`, `offered_on_count`, context
size, vision, `is_group`), which `modelsResponse`'s alias overlay already
copies from the target — an alias row is meant to look exactly like its
target's row under a different name. Aliases exist only on the
principal-facing listing, so the `?manage=1` branch never consults the
rules: a row id there is always a real model name. A model **GROUP** row,
by contrast, shows aggregated offered/loaded counts but always a loading
count of `0`: `ModelDTO` carries only `IsGroup` and no member list, and
re-deriving the offerable member set in the gateway layer would mean a
second copy of `modelGroupOverlay`'s whole rule set (member order,
`loaded_only`, per-member suppression). A group whose member is mid-launch
therefore shows "Lädt" on that member's own row only; the limitation is
recorded in `injectLoadingOnCounts`' doc comment.

The frontend (`ModelList.tsx`) renders the count as a yellow
(`status="watch"`) `StatusChip` in a new "Lädt" column between "Angeboten"
and "Geladen", shown only when the count is greater than zero — the same
convention its neighbouring count columns already use.

### 11.9 Manual runs on an images-only mapping

**Everything in this section holds, unchanged, for an audio-only mapping** (effective
flavors listing `openai_audio` and neither text flavor,
`mappingSpecIsAudioOnly`/`routing.FlavorsAreAudioOnly`, [ADR-061](../09-architecture-decisions.md#adr-061--speech-is-the-second-endpoint-on-the-capability-gate-a-distinct-speech-capability-a-coarse-openai_audio-flavor-the-audio_cpp-kind-and-a-binary-relay-that-serves-wav-only)): a
speech or transcription server answers no chat prompt either. Each refusal and skip below has a twin
that is the same mechanism under an audio-worded name: 409 `benchmark.audio_only`
for `benchmark.images_only`, `skipped: "audio_only"` for `skipped: "images_only"`,
`load_refusal: "audio_only"` on the model-server row, and the portal's `audio_only`
mapping marker beside `images_only`. A scope that holds both kinds answers
`benchmark.images_only`, and a mapping listing both non-text flavors is both. An
audio-only agent child loads through the router's ensure route like an images-only
one, and is refused with the shared `benchmark.agent_ensure_unsupported` while its
agent has not declared `runtime_ensure`; that code's message is still worded for
images, a known imprecision recorded rather than fixed because the agent-managed audio
path is itself deferred. The scheduler, the warmer, the context probe and the
VRAM probe treat it the same way. The text below is written for images, the case
with a worked upstream.

An images-only mapping is one whose effective flavors — the spec's for an
agent-launched child with a spec, the application's otherwise — list
`openai_images` and neither text flavor: the rule of
[ADR-045](../09-architecture-decisions.md#adr-045--a-model-listing-advertises-what-dispatch-serves-one-flavor-rule-read-from-the-spec),
which the starters apply through `mappingSpecIsImagesOnly`. Its upstream has no chat endpoint
(`sd-server` answers `POST /v1/chat/completions` with 404, measured), and every
run below would otherwise send it a chat prompt. The benchmark scheduler and the
model warmer skip such a mapping silently, and no cold pass swaps to it. The
runs an operator starts refuse it, skip it, or load it without generating
([ADR-046](../09-architecture-decisions.md#adr-046--a-request-scoped-router-ensure-route-start-a-managed-child-without-forwarding-a-request)).

**Every mapping-scope starter decides in one order, before it reserves the
server:**

1. authorization (`AuthorizeBenchmarkScope`);
2. a run already holding the server: 409 `benchmark.already_running`. This
   comes first because a VRAM run's drain stores `force_stopped` on every
   enabled spec, and a Load during it must not be told to clear that;
3. for a `server_agent` application, **one read of the mapping's spec, which
   fails closed**: a store error answers 500 `benchmark.request_failed`, logged
   with the mapping id, and reserves nothing. The same spec supplies the
   images-only decision and `admin_state`, and the run's target is built from
   it (`benchmarkTargetFor` takes it rather than reading the row again), so the
   run and its failure hints see what the check saw. Any other application
   needs no read. The VRAM probe takes its images-only decision instead from
   the target's spec in the fleet read its plan makes (§11.6), and adds
   no read for it;
4. the refusals:

   | Run | Images-only mapping |
   |---|---|
   | Context probe | 409 `benchmark.images_only` |
   | Speed, capacity, both or vision, mapping scope | 409 `benchmark.images_only` |
   | Load | the ensure route when the agent declares `runtime_ensure`; 409 `benchmark.agent_ensure_unsupported` when it does not; 409 `benchmark.images_only` for an application that is not `server_agent` |
   | VRAM probe | the ensure route, with the warning `first_generation_not_measured`, when the agent declares `runtime_ensure`; 409 `benchmark.agent_ensure_unsupported` when it does not (§11.6); an application that is not `server_agent` is already refused as `benchmark.vram_not_agent_managed` |

   Then, for a Load only, a spec whose `admin_state` is `force_stopped` gets
   409 `benchmark.spec_force_stopped`, text and images-only alike. Without the
   refusal such a Load would retry the router's immediate 503 until its bound,
   and a Load must not override desired state
   ([ADR-026](../09-architecture-decisions.md#adr-026--gatewayagent-control-is-desired-state-not-commands));
5. the reservation (`TryStart`).

A text `server_agent` mapping therefore answers 500 when its spec read fails,
for every mapping-scope run: a Load, a context probe, a VRAM probe or a
mapping-scope benchmark. Guessing "text" on a failed read would send the very
prompt the check exists to stop.

**Application and server scope skip rather than refuse.** Before it reserves the
server, the starter sorts each mapping into runnable, skipped (images-only) or
unreadable (its spec read failed). With nothing runnable it
reserves nothing: 409 `benchmark.images_only` when every mapping is
images-only, 500 `benchmark.request_failed` otherwise. Otherwise the run starts,
and before its goroutine does, it records one result per skipped mapping, with
`skipped: "images_only"`, and one per unreadable mapping, with
`error: "runtime spec unreadable; not benchmarked (no chat prompt sent): <err>"`.
Neither gets a history row, `total` counts every mapping, `done` counts these
results, and the provider never sees their models. A whole-run 500 when one
read failed would block readable siblings, and recording the skip inside the run
loop would write history rows.

**No cold pass swaps to one.** A speed or both run measures a text mapping's
load time from a cold start. For a `server_agent` application the cold pass
never unloads and never swaps: the router has no unload route, and a swap would
load an unrelated model and evict the target only under a closed co-residency
pair (one that is not effectively allowed, §5.2). A manual speed or both run
stops the server's running models instead, before each agent target's cold
pass, and measures the target's own load on the emptied server
([§11.10](#1110-load-time-of-an-agent-model-the-stop-all-the-temporary-unpin-and-the-override-lease)).
A run that does not stop — a scheduled run, or a manual one whose stops are
off — asks whether the target is resident, through the router's `/running` (or
a `loaded_models_path` set on the application through the API) and the agent's
runtime status. A target that is cold at the start gets a load time only on an
otherwise empty server: `/running` does not list it, the agent reports its spec
`stopped`, has not reported it yet, or it has no spec, and every other row of a
non-empty runtime status for the server reads `stopped` with no process id. A
model that runs next to the target could be evicted inside the cold pass, and a
pinned or `force_running` one in `backoff`, `not_permitted` or
`pending_vram_unknown` can start by itself when its backoff timer fires or at
the next admission wake; either would put a second meaning into the load time.
No runtime status at all is no evidence that nothing runs, for example right
after a gateway start. A resident target gets none: one
`/running` lists, or one whose spec the agent reports `running`, `starting` or
`draining`, or with a process id. Neither does a target whose spec is in any
other state, such as `backoff`: a request for it waits for the backoff timer,
and that wait would land in the load time. Nor does a target whose loaded state
cannot be read. For any other application, a resident model the
application cannot unload is evicted by streaming a one-token chat prompt to a
sibling on the same application (`benchmarkSiblingModel`), the eviction a
single-slot swapper performs. `benchmarkSiblingModel` would pass over a sibling
that serves only images or whose spec cannot be read, but only a `server_agent`
mapping has a spec of its own: on any other application every sibling serves
the application's flavors, as the text target does, so none is passed over.
Without a sibling the pass cannot confirm a cold start, and the run records no
load time. The scheduler's speed runs take the same path but never stop, so a
scheduled run records a `server_agent` model's load time only on an otherwise
empty server.

**The images-only Load.** The load core keeps its already-resident
short-circuit, then calls the provider's `RuntimeEnsurer` inside the same
503-retry loop, under the loop's own deadline, instead of sending a one-token
stream ([API Compatibility & Inference
§7.2](compatibility-and-inference.md#72-the-benchmark-stream-watchdog)). A 503
from the router — the window before a just-cleared `force_stopped` reaches the
agent, or a real admission refusal — is retried within that bound. On success
the run records `loaded: true`: the child's health path answered 2xx
(`/v1/models` by default for `sd-server`, §3.4), and the Models catalog shows
it loaded within about one telemetry sample. On failure it records a
`loadEnsureError` in `results[].error` and `status.error`; the error keeps the
provider error's chain, so a 503 is still retried. Its text is
`<router code>: <hint> (<provider text>)`, one hint per code the route answers (§4.1):

| Router code | Hint |
|---|---|
| `runtime.start_timeout` | `not healthy within startup_timeout_seconds (<n> s)` |
| `runtime.start_failed` | `the process exited or failed to start; see the agent log` |
| `runtime.not_permitted` | `the agent refused the binary or its arguments` |
| `runtime.admission_blocked` | `the agent did not admit the start (a force-stopped spec, a pinned sibling or no free VRAM)` |
| `runtime.model_not_managed` | `the agent does not manage this model` |
| `runtime.upstream_gone` | `the agent stopped while starting the child` |

An error without a router code is written in full, with no suffix:

| Case | Text |
|---|---|
| The load loop's own deadline | `provider.timeout: not running within <loop bound> (the larger of 5 min and the stream budget); a start already under way may still come up` |
| A 2xx without `"status":"running"`, or one whose body was cut short | `provider.invalid_response: the agent's ensure route answered without "running"` |
| Anything else: a 401 or 403, a transport error, a cancellation, or a deadline that is not the loop's own | the provider error's own text, such as `provider.timeout: ensure route: context deadline exceeded` |

Only the provider's own timeout at the loop's deadline gives the first row: a
router answer that lands at that deadline, such as a last 503, keeps its router
code and hint.

**The portal marks such a mapping before the click.** The mapping DTO carries
`images_only`, computed by the same rule: one `RuntimeSpecsByApplication` read
in `ListMappings` for a `server_agent` application, and one spec read on the
create and update returns; a failed read gives `false` and a Warn log.
`BenchmarkSection` disables speed, capacity, both and vision for such a mapping
and says why, and `MappingForm` disables its context-probe button and adds a
hint with the reason. `RuntimeAdminSection` reloads its mappings after every
committed spec write (create, edit or delete), while a change to the
application's flavors reaches the marker only on the next mapping load. The
Models catalog's Load button reads the row's
`load_refusal` (§11.7). A result with `skipped` renders as a skip, not as
`0 tok/s`, and after a finished speed, capacity, both or vision run a notice
names every mapping the run did not measure — skipped, unreadable or failed —
because nothing else on screen shows them once the run has
ended. The markers are advisory: the starters' own check fails closed.

**The check and the reservation are not atomic, and both directions are
benign.** A mapping that turns images-only after the check gets the chat
prompt, and the run records its failure. One that turns text is skipped for
that run at application or server scope, and a Load or VRAM probe of it takes
the ensure route, which starts any managed child. A `force_stopped` stored
after the check leaves a Load retrying the router's 503 until the loop's bound.

### 11.10 Load time of an agent model: the stop-all, the temporary unpin and the override lease

A speed or both run records a mapping's load time as the cold pass's time to
first token minus the warm pass's ([Routing & Model Selection
§7](routing-and-model-selection.md#7-model-selection-metrics)). For a
`server_agent` model that number is **the model's own load on an otherwise
empty server**. The router has no unload route ([§4.1](#41-control-routes)),
and a cold target's first request evicts every neighbour the co-residency
rule or the resource arithmetic does not let it share the host with, so the neighbours' exits land in its
time to first token: with a neighbour that took 2 s to exit, the cold pass
measured 3.5 s for a model whose own load is 1.5 s. A pinned neighbour blocks
the target outright, because the agent never evicts a pinned child. So a manual
speed or both run gets to an empty server through desired state: it lifts the
server's pins for the run, and before each agent target's cold pass it
force-stops every running model of the application in one write and clears
that write again before the cold request. The decision and what it costs are
[ADR-047](../09-architecture-decisions.md#adr-047--a-manual-speed-run-measures-every-agent-model-on-an-emptied-server-it-stops-the-servers-running-models-before-each-cold-pass-and-lifts-the-servers-pins-for-the-run).

**Replicable specs are held as one process for the run** (#340). A replicable
spec's protected instances start by themselves, like a pinned spec's one, so they
would come up at a stop's clear inside a target's cold pass, and a target's own
further instances would load beside the process being measured. A manual speed or
both run that may stop the server's models therefore writes `replicable = false`
for **every** enabled replicable spec of the server's agent application, measured or
not, in one batch (`beginBenchmarkSingleProcess`,
`internal/gateway/benchmark_pins.go`), after recording them in the override lease's
`restore_replicable` list; the agent drains each one's further instances, the
instance counts stay stored, and the run's end — or the lease reconcile after a
crash — writes `replicable = true` again, by compare-and-set against `false`. A
spec an operator gave a fixed listen port meanwhile is a conflict like one they
turned back on (`replicableRestorable`): a replicable spec cannot have that port,
so the write would fail validation on every attempt and pin the spec in the lease,
whose leftover stops every later run's unpin and stop; the operator's port wins
and the lease lets go of the spec. A lease write that fails writes nothing
and turns the run's stops off, as does a batch that failed, since a spec that may
still be replicable would restart its protected instances at a stop's clear. The
VRAM run does the same for its replicable **target** alone (`vramRunAsOneProcess`),
so the load it measures is one instance's. In a both run the audio concurrency
ramp makes its own target replicable again before it measures instances and holds
it as one process again afterwards while a later target may still stop the
server's models ([Telemetry §8.6](telemetry-usage-observability.md#86-audio-performance-benchmarks));
when that restore is a conflict that leaves the spec one process — the operator's
fixed listen port — the ramp ends at once with an error naming the port and stores
no result, since the agent would refuse every instance address of the spec.

**One meaning for the column, whether a run stops or not.** A cold start is
confirmed only when no other model of the server's agent application has a
process or can start one by itself when the cold pass starts. On the target's
own row: without a stop it reads `stopped` or it has no row; with one it is
quiet, and it has to read `stopped` only when it had read `backoff`,
`start_failed` or `crashed` at selection — `not_permitted` and
`pending_vram_unknown` wait behind no timer either way. A run that does not
stop — a scheduled run, or a manual run whose stops are off (below) —
therefore needs more than a cold target
([§11.9](#119-manual-runs-on-an-images-only-mapping)):
every other row of a non-empty runtime-status snapshot has to read `stopped`
with process id 0 (`benchmarkOthersStopped`). `backoff`, `not_permitted` and
`pending_vram_unknown` do not count: a pinned or `force_running` neighbour in
one of them has no process now but starts one by itself, when its backoff timer
fires or at the next admission wake, possibly inside the target's passes. An
empty snapshot is no evidence either: the agent reports every spec of its
document in every frame, so no row at all means that the gateway holds no
runtime status for the server yet, as right after a gateway start, or that the
agent manages no spec at all. Otherwise the result carries no load time, and
the mapping keeps its last one. Without this rule, keep-last would let a
scheduled run write a value that includes an eviction over a manual run's
own-load value, and one column would carry two meanings. The cost: each
measured model stays resident for the next target, so a scheduled run over
several agent models records at most one load time.

**Who stops, and who never does.** Only a manual speed or both run, behind
`AuthorizeBenchmarkScope`: `startBenchmark` sets `mayPreStop` on every runnable
target of such a run. A scheduled run, the Load, the standalone context probe
and the model warmer never stop or unpin anything. The VRAM benchmark keeps
its own drain ([§11.6](#116-the-vram-benchmark-load-one-model-alone-and-measure-what-it-costs))
and never unpins: it refuses a pinned sibling instead.

**The temporary unpin, once per run.** `beginBenchmarkUnpin` runs after the
run's finish defer is registered and before its first target. The server's
pins are every enabled spec with `pinned = true` of the server's one
`server_agent` application, measured or not: a pinned neighbour holds its
VRAM, the agent never evicts it, and a stop of a pinned spec cannot hold,
because the clear restarts it at once. The unpin never touches
`force_running`, which is the `admin_state` override and not `pinned`. Each of
these ends it, in this order, and then nothing is unpinned or stopped for the
whole run:

1. the run has no agent target with `mayPreStop`;
2. the agent is in file mode or does not declare `runtime_manager`, where a
   write changes nothing;
3. the application's specs cannot be read;
4. an enabled spec carries `admin_state = force_running`. Such a spec restarts
   at once after any stop, so it would thrash with a stopped target. Under a
   closed matrix, behind an agent before 0.8.1, the target's warm request can
   also hang behind it, because such an agent wakes no queued admission when
   that spec finishes starting
   ([Risks §11.1](../11-risks-and-technical-debt.md#111-operational-risks));
   from 0.8.1 the warm request waits for that spec's restart and the target's
   own reload instead ([§5.4](#54-eviction-queueing-and-drain)), unless that
   spec is pinned as well: a pinned process is never evicted, so while it runs
   no agent version admits the target's request;
5. the override lease cannot be read, or a leftover lease for the server cannot
   be settled (below);
6. the lease cannot be written before the unpin.

With no pinned spec there is nothing to unpin, and stops are on. Otherwise a
Warn log names the set (`benchmark: unpinning the server's pinned launch specs
for the run; they are pinned again when it ends`), and one batched write,
`SetBenchmarkRuntimeSpecsPinned` with the compare-and-set `true` → `false`,
unpins them all with one notification. When that write fails for any spec, the
run pins the written and the failed specs again at once — a failed write may
have stored `pinned = false` before its GPU write failed — and turns stops off
for the run. When the write wrote fewer specs than the lease names, because it
found one changed or gone, the run rewrites the lease to the specs it wrote,
which releases it when that is none: a reconcile would otherwise pin again a
spec an operator had unpinned. The benchmark panel names the unpinned specs
(`unpinned_spec_ids`).

**The re-pin, once per run.** `endBenchmarkUnpin` is registered right after the
unpin, so it runs before the finish defer releases the reservation, and
operator writes to the server's launch specs stay refused (409
`runtime_spec.server_benchmarking`) until the re-pin is written. One batched
write pins exactly the unpinned specs again, by compare-and-set `false` →
`true`, on a context that is not cancelled with the run. A spec deleted
meanwhile took its pin with it (short of a DELETE that lands inside the write
itself, see
[ADR-047 (c)](../09-architecture-decisions.md#adr-047--a-manual-speed-run-measures-every-agent-model-on-an-emptied-server-it-stops-the-servers-running-models-before-each-cold-pass-and-lifts-the-servers-pins-for-the-run)),
and one that is already pinned again is left alone. A spec that cannot be
pinned again (a store error) stays in the lease, is named in `repin_failed`,
and adds
`launch specs may still be unpinned after the benchmark: <ids>; pin them in the runtime section`
to the run's error. A formerly pinned spec that was stopped, idle-unloaded or
evicted during the run starts at the re-pin. Under a closed matrix it evicts
the idle last target, and when two formerly pinned specs cannot co-reside,
which of them runs afterwards can change. The reservation is released once the
writes are done, not when the reloads finish.

**The stop-all, before each agent target's cold pass.** Each measured model
stays resident after its warm pass, so one stop at run start would let target
2's cold start evict target 1 and count that exit as load time again.
`preStopServer` therefore runs for every agent target while stops are on:

1. **A fresh selection frame.** It waits up to `benchmarkTelemetryContextWait`
   (5 s) for the first runtime-status frame in which no row has a request in
   flight. A release emits no frame of its own, so the snapshot right after the
   previous target's passes can still show one. A spec that keeps traffic in
   flight through the whole window is never stopped, because a stop would end a
   direct client's stream as a silent, clean EOF; the target then gets no
   load time.
2. **The stop set**: every row that is not quiet — `running`, `starting` or
   `draining`, any row with a process id, and any state this gateway does not
   recognize — plus the target whenever its own row reads anything other than
   `stopped`. A target in `backoff` would otherwise wait out its backoff timer
   inside the cold pass, and the agent resets it to `stopped` when it applies
   the stop's document. Any other quiet row (`benchmarkRowQuiet`: a no-process
   state *and* process id 0, because `start_failed` can still carry a live
   child) is not written: a spec without a process has nothing to stop, and
   writing it would only widen what a crash leaves behind. An empty stop set
   writes nothing and waits for nothing.
3. **Eligibility**, from one fresh read of the application's specs, before
   anything is written. A failed check skips the stop for this target only,
   with an Info log that names the reason: the target gets no load time, and
   stops stay on for the next one:

   | Check, for the target and for every spec in the stop set | Reason |
   |---|---|
   | the read succeeds | `spec_unreadable` |
   | the store knows the spec | `unknown_spec` |
   | the spec is enabled | `disabled` |
   | it is not pinned in this read, because a pinned spec restarts at the clear | `pinned` |
   | it carries no `admin_state` override | `admin_override` |
   | the agent is still in gateway mode and declares `runtime_manager`, which telemetry can change | `isolation_unavailable` |

   A target without a spec (`no_spec`), a frame without the target's row
   (`no_status`), a window with traffic throughout (`in_flight`), no frame at
   all (`no_frame`) and a cancelled run (`canceled`) skip the stop the same
   way.
4. **The lease entry** names the stop set before the write. When the lease
   cannot be written, nothing is stopped for this target.
5. **One batched stop**: `SetBenchmarkRuntimeSpecsAdminState` with the
   compare-and-set `""` → `force_stopped`, and one notification. The panel names
   every spec a stop wrote or may have written (`stopped_spec_ids`).
6. **The wait** (`benchmarkAwaitQuiet`) subscribes after the write and returns
   on the first frame that has a row for every spec of the stop set and in
   which every row is quiet: `backoff` with process id 0 counts, `start_failed`
   only with process id 0. The target's own row is the exception: when it read
   `backoff`, `start_failed` or `crashed` in the selection frame, the wait also
   needs it to read `stopped`. The agent resets those states to `stopped` when
   it applies the stop, and a backoff timer that fires without a start leaves
   the spec `stopped`; until then, a request for the target would queue behind
   its backoff timer, and that wait would land in the load time. A row outside
   the stop set that starts ends the wait at once (`late_start`); only a direct
   router client, a waiter queued before the run, or a formerly pinned spec
   that the agent still holds pinned can start one. The bound is
   `benchmarkStopWaitBound`, 120 s: the 60 s poll that delivers the write to
   an agent without a WebSocket, plus the drain. When it expires, stops are off
   for the rest of the run, so a child that never exits costs the bound once.
   When not every spec of the stop set was written, the run does not wait for
   the set. After such a partial write, or after a late start ended the wait,
   the stop may not have reached the agent yet, so when the target's own stop
   was written the run waits, within the same bound, only for the target's own
   row to read quiet (`benchmarkAwaitSpecQuiet`): a target that still ran would
   otherwise serve the cold pass itself, and its stop would land before the
   warm pass. An expiry of that wait turns stops off as well.
7. **The clear**, at once and on every exit: one batched write,
   `restoreBenchmarkOverrides` with the compare-and-set `force_stopped` → `""`,
   on a context that is not cancelled with the run, before the cold pass. It
   covers every spec the stop wrote or may have written, a failed write
   included. A spec deleted or retyped meanwhile is gone, and one that no
   longer reads `force_stopped` — somebody else changed the override, or the
   stop's failed write never stored it — is left alone and logged, and the
   target then gets no load time. A clear that fails on a store error makes the
   target's result the error
   `launch specs may still be force_stopped after the benchmark: <ids>; clear the overrides in the runtime section`,
   runs no speed pass, keeps the failed specs in the lease, and turns stops
   off for the rest of the run. In mode both the capacity ramp still runs.
8. **The cold pass.** When the target's own override was or may have been
   written, the router answers 503 `runtime.admission_blocked` until the clear
   reaches the agent, so the cold pass rides it through the load loop
   (`coldPassAfterStop`, [API Compatibility & Inference
   §7.2](compatibility-and-inference.md#72-the-benchmark-stream-watchdog)). The
   loop keeps the time to first token of the attempt that was served, which
   includes the whole start. So does the cold pass of a target whose
   override an earlier target's stop-all wrote and cleared
   (`benchmarkOverrides.cleared`): the clear is stored before that stop-all
   returns, but the agent applies it only when the document reaches it, and
   nothing waits for that when this target's own stop-all stops nothing, does
   not run, or no longer may, as after a failed clear. Any other target is
   served at once, with one plain stream. The load-time gate is unchanged: a
   confirmed cold start, and a cold pass slower than the warm one.

**Why a quiet frame is enough.** The portal's restart completes on a
transition ([ADR-026](../09-architecture-decisions.md#adr-026--gatewayagent-control-is-desired-state-not-commands));
the stop-all completes on a state, whatever caused it. That is sound only
because a spec without a process, without `pinned` and without `force_running`
starts only on a request, and during the reservation routing sends none and
the model warmer skips the server. The run has unpinned every pinned spec and
does not stop at all next to `force_running`, so a quiet neighbour stays down.
The order of the documents comes from the push serializer
([§9](#9-keeping-the-agent-current-the-notification-rule),
[ADR-048](../09-architecture-decisions.md#adr-048--the-runtime-config-push-is-one-worker-per-server-a-document-is-derived-only-after-the-previous-one-was-enqueued-the-last-reflects-the-latest-write-and-frames-are-spaced)):
the clear's document is derived only after the stop's was enqueued, on the same
queue, and goes out at least `pushRuntimeConfigSpacing` (250 ms) after it, so a
stop can never land after its clear, and the run needs no delay of its own
between its writes. What the serializer does not cover is a document skipped
on the way: one that an agent before 0.8.1 drops because it arrives during a
sync, or a frame a full send queue drops
([§8.1](#81-gateway-mode-push-poll-and-a-disk-cache)). A dropped stop makes
the wait last until the next push or the agent's poll, and a dropped clear
makes the cold pass ride the 503 until then: slow, never wrong. Every document
after the unpin carries `pinned = false`, but the run does not wait for the
unpin to reach the agent, so when the agent has not applied the unpin's
document yet, or the document was skipped, a formerly pinned neighbour
without a process is still pinned at the agent and can restart by itself, as
when its backoff timer fires. The
run takes a row of the stop set that was not quiet — a process, or a state
this gateway does not recognize — and turns quiet in the wait as the sign that
the agent has applied the stop's document, which carries the lifted pins; a
stop set without such a row gives no such sign. So when a target's stop set
has no such row, its start is confirmed only when every formerly pinned
neighbour, the target aside, reads `stopped` with process id 0 in the
selection frame; otherwise the target gets no load time (reason
`formerly_pinned`), keeps its stored value, and an Info
log names those neighbours. The rule has two known limits. A process that
exits by itself inside the stop document's delivery window, as an idle unload
or a crash does, is taken for the stop, and a formerly pinned neighbour still
pinned at the agent can then restart inside the cold pass; that needs both at
once. And the rule judges only the specs the run unpinned, so a spec someone
else unpinned just before or during the run, whose document the agent has not
applied yet, is not judged.

**When stops are off**, every agent target is measured under the rule for runs
without a stop (above). They are off for the whole run after a failed unpin,
in file mode, without `runtime_manager`, when the launch specs could not be
read, next to a `force_running` spec, and when the lease could not be read,
settled or written at run start; and for every later target after a stop wait
expired or a clear failed. A skip for one
target — traffic in flight throughout the selection window, no frame, no spec
or no status row for the target, a failed eligibility check, or a lease entry
that could not be written — gives that target no load time, and the next
target is stopped again.

**Waits and bounds of one agent target:**

| Wait | Bound | On expiry |
|---|---|---|
| the selection frame | `benchmarkTelemetryContextWait`, 5 s; usually one agent interval, about 1 s | no stop and no load time for this target; stops stay on |
| the stop wait | `benchmarkStopWaitBound`, 120 s. Over WebSocket its real length is the slowest exit: a few milliseconds for an idle child, 5 s for one that ignores SIGTERM, 10 s for one that drains a request that started after the selection frame; up to about 60 s more over the POST transport | no load time; the overrides are cleared, and stops are off for the rest of the run |
| the push spacing | `pushRuntimeConfigSpacing`, 250 ms between two documents for the server. Not a wait of the run: the cold pass rides the 503 meanwhile | none |
| the clear | `vramRestoreTimeout`, 30 s, on a context that is not cancelled with the run | the failed-clear error; stops are off for the rest of the run |
| the cold pass | the load loop's bound, the larger of 5 minutes and the first-data budget: 10 minutes at the default `timeout_ms` of 600000 | `cold pass after the benchmark's stop: <provider error text>` |

A target with nothing to stop costs only the selection frame. One with
something to stop costs the selection frame, plus the longer of the stop wait
and the spacing, plus its own full load when it was resident; a cold target
pays that load either way. Over the POST transport the stop and the clear each
wait for a 60 s poll.

**After the run.** A formerly pinned spec that still runs is untouched, and
the others start at the re-pin. Every other model the run stopped stays
stopped until its next request, which pays one full load, or, when its clear
failed, until its override is cleared. The run does not restart them: that
would need the ensure route, would race user traffic once the reservation is
released, and under a closed matrix could not reproduce the set that ran
before the run. So after a run only the last target and the formerly pinned
specs are up.

**The override lease.** A process that dies mid-run skips every deferred clear
and re-pin, and a graceful restart is no exception, because runs are not
awaited on shutdown. So before it writes an override, the run records what it
will owe in one `system_settings` row per server, under the key
`benchmark_override_lease:<server_id>`, with the value
`{"repin":[…],"clear_force_stopped":[…]}` (`portal.BenchmarkOverrideLease`,
written through `SetBenchmarkOverrideLease` and read through
`BenchmarkOverrideLeases`). The empty string means no lease. No HTTP route and
no settings view exposes the key, and the row is not an input of the
runtime-config document, so writing it owes no notification
([ADR-028](../09-architecture-decisions.md#adr-028--runtime-config-notifications-are-gated-by-write-scope-not-by-changed-field)).
The run rewrites the whole row each time:

| When | `repin` | `clear_force_stopped` |
|---|---|---|
| before the unpin | every pinned spec | nothing |
| after an unpin that wrote fewer specs than it named | what it wrote | nothing |
| after a failed unpin's immediate re-pin | what is still unpinned | nothing |
| before each stop | the unpinned set | what is still owed, plus the stop set |
| after each clear | the unpinned set | only the specs whose clear failed |
| after the re-pin | only the specs whose re-pin failed | only the failed clears |

A row with both lists empty is released. The run rewrites the row at its end
whenever it wrote it at all, so an entry that a failed write left behind is not
left for the next reconcile. The VRAM benchmark records its drain in the same
row ([§11.6](#116-the-vram-benchmark-load-one-model-alone-and-measure-what-it-costs)).

**The reconciler** (`reconcileBenchmarkOverrideLease`) settles a leftover row
in two batched writes, under a 30 s bound. First it clears the
`clear_force_stopped` entries by compare-and-set `force_stopped` → `""`, then it
pins the `repin` entries again by compare-and-set `false` → `true`: a spec that
stays `force_stopped` refuses every request, while one that stays unpinned
still serves on demand. Each write that lands is logged at Warn with its spec
ids. A spec deleted or retyped is gone (short of a DELETE that lands inside
the write itself, see ADR-047 (c)), and one whose value is no longer what the
run wrote is left alone. The row is then rewritten to what failed, which
releases it when nothing did. It runs in two places:

- at gateway start (`ReconcileBenchmarkOverrideLeases`), from
  `buildGatewayServer`, before the benchmark scheduler starts and before any
  listener does, so no operator write and no run can interleave, and no agent
  sees the order of the two writes;
- at the start of a manual speed or both run, for its own server, inside the
  reservation, once the run's first gates have passed. When that leaves
  anything behind, the run unpins and stops nothing.

The compare-and-set is what makes this safe: while a run holds the server,
operator writes to its launch specs are refused, so a `force_stopped` or
`pinned = false` on a leased spec is a benchmark's own, unless the row names a
spec whose override was already cleared or whose pin was already restored
(below). A spec that was never written, or that has changed since, is a no-op
conflict.

What the lease does not cover: the window stays open while the gateway is
down, and for good if it never starts against the same store again. One
gateway process per store is assumed, as the reservation already assumes:
another gateway process on the same store sees neither the run's reservation
nor its lease as live, so one that starts during a run clears that run's stops
and re-pins its specs mid-run, as does a manual speed or both run it holds on
the server once that run passes its start gates, and it routes requests to the
server and accepts writes to its launch specs meanwhile. In memory mode the
lease is lost with every other piece of state. And a row that failed to
release, or one that keeps a clear or a re-pin which failed (it stays in the
row whether or not the write stored its row, and also once the operator has
fixed the spec by hand, as the benchmark panel asks), still names specs whose
override is already cleared or whose pin is already restored, so an
operator's later, deliberate `force_stopped` or unpin of one of them is undone
at the next reconcile
([Risks §11.1](../11-risks-and-technical-debt.md#111-operational-risks)).

### 11.11 Instances in the portal, and the effective idle timeout

**The spec's instance settings** (#340) are four operator-owned columns on
`agent_runtime_specs` (migration 100, [Data Model](../reference/data-model.md))
carried by the full-document spec `PUT` and its `GET` like every other field
([HTTP API Surface](../reference/api-surface.md#agent-managed-model-runtime)):
`replicable` (may the agent run several instances), `min_instances` (instances
kept warm, 0 = none), `max_instances` (cap; `max_instances` 0 = no explicit limit —
the agent still runs at most 64 instances of a spec, `MaxInstanceIndex` 63, the
instance scaler and the audio concurrency ramp stop at the same bound, and below
it the agent's free room and the server's `max_processes` are the bound) and
`instance_parallelism` (requests one instance serves at once, 0 = 1). The last is **gateway-only** and
never pushed: the routing capacity filter compares an instance's in-flight count
with it. `min_instances` and `max_instances` are pushed only for a replicable spec
on an agent that runs instances (§7), so every other document stays byte-for-byte
the pre-instances one, ETag included. The portal service refuses, in this order,
a negative `min_instances`, `max_instances` or `instance_parallelism`
(`runtime_spec.tuning_invalid`), a `min_instances` or `max_instances` above 64
(`MaxInstanceIndex` + 1) or a minimum above a set maximum
(`runtime_spec.instances_invalid`; `instance_parallelism` has no upper bound;
checked whether or not the spec is replicable, so a setting that can never be met is not stored to take effect
the day the spec is switched on) and a replicable spec with a fixed `listen_port`
(`runtime_spec.instances_need_ephemeral_port`) — the agent would repair the same
shapes silently (§6.1), and a repair the operator never sees is a setting that
does something else (`validateRuntimeSpecInstances`,
`internal/portal/service_runtime.go`).

**The effective idle timeout.** For a replicable spec the document pushes

`idle_timeout_seconds = max(manual, ceil(factor × startup / 1000), floor)`, with
`startup = max(startup_measured_ms, load_time_ms)`

— the agent's measured startup (§10) and the mapping's benchmark cold start, the
larger of the two — under `OP_AI_GATEWAY_INSTANCE_IDLE_FACTOR` (default 5) and
`OP_AI_GATEWAY_INSTANCE_IDLE_FLOOR_SECONDS` (default 120), held at about 68 years
(`math.MaxInt32` seconds) so the agent's `time.Duration` cannot wrap
(`effectiveIdleTimeoutSeconds`). The product is rounded to the whole millisecond
before it is rounded up to seconds, so a fractional factor such as 1.1 does not
add a second through binary floating point. On a replicable spec a manual `0`
means **no manual override**, not "never unload": a replicable spec is never pushed
0, so its unprotected instances always idle out. A spec that is not replicable — and
any spec on an agent known not to run instances — is pushed its stored value as
before, `0` still meaning never. Because the two measurements are written outside
the portal (the ingest writes the startup, a benchmark the load time), each of
those writers pushes the server's document itself when the spec is replicable. The
spec `GET` echoes both read-only: `startup_measured_ms` (agent-owned, kept across
every write) and `effective_idle_timeout_seconds` (derived on every read from the
same function as the pushed document, so the two cannot disagree); neither has a
`PUT` counterpart.

**What the screens show** (`RuntimeAdminSection.tsx`,
`components/shared/runtimeInstances.ts`, `ModelServersSection.tsx`):

- The spec editor has a **Multiple instances** checkbox; ticked, it shows the
  minimum (empty = 0), the maximum (empty = unlimited) and the parallel requests
  per instance (default 1), validated client-side (whole numbers 0…64, parallelism
  1…1024, minimum ≤ a set maximum), and a read-only line with the measured startup
  and, for a stored replicable spec, the idle timeout in effect (`0` read as
  "never unloaded"). Unticked, it sends the three counts as 0 and validates none of
  them.
- The status tab lists **one row per instance**, keyed by spec id and instance,
  with an **Instance** column (`#k`); the spec list's live-status column
  aggregates (`2 running · min 1 · max ∞`). Where one row has to speak for a spec
  — its state chip, RAM and probe columns, the spec-wide override actions — it is
  the running instance-0 row, else the running row with the lowest index, else
  the instance-0 row, else the row with the lowest index (`primaryStatusRows`,
  the gateway's own rule, `representativeRowIndex`), so the runtime list never
  shows a spec in a state the models catalog does not: a crashed instance 0
  beside a burst instance that serves does not read the model as down. The restart sequence waits
  for **every** row of the spec to stop (`specStopState`), since under
  `force_stopped` all instances drain at once, so its state gate reads every row
  too (`restartGate`): the speaking row must be in a restartable state, and every
  other row of a protected instance either restartable or already `stopped`. A
  protected sibling resting at `not_permitted` or `pending_vram_unknown` has no
  process to drain and would never report `stopped`, so Restart stays disabled
  there and says why on hover. A burst sibling in those states does not block:
  the protected count under `force_stopped` is the larger of a replicable spec's
  minimum, 1 for a pinned spec and 1 for instance 0 (`ProtectedCount`, with
  `force_running` gone), and the `force_stopped` push retires every burst
  instance with no process and nothing queued, so its row leaves the stream and
  does not count in the wait. Without the stored spec every row counts as
  protected.
- **The status rows' process actions** (`components/shared/runtimeActions.ts`,
  `runtimeRowPlan`). Beside the log view, which every row keeps, a row offers
  at most three, each placed by one rule, plus Clear override and Restart on
  the row that speaks for the spec (§11.2):
  - **Start** (Play) calls `POST /api/portal/mappings/{id}/runtime/start`,
    which writes nothing: the gateway picks the instance by the scaler's index
    rule and asks the agent's ensure route for it, and afterwards the instance
    follows the normal idle, eviction and burst rules
    ([ADR-095](../09-architecture-decisions.md#adr-095--manual-start-and-stop-are-transient-pin-is-the-persistent-override-and-a-stop-goes-highest-index-first-never-below-the-protected-floor)).
    It sits on the speaking row.
    A spec that is not replicable shows it only while its one instance neither
    runs nor starts. A replicable spec keeps it while instances run, its hover
    saying it starts one more, and shows it disabled with a reason once no
    index is left below `max_instances` (0: the 64 an address can carry) — by
    the gateway's rule as far as the stream shows it: instance 0 taken while it
    runs or starts, an index k ≥ 1 while it is listed in any state but
    `crashed`, `start_failed` and `not_permitted`, so a burst instance that
    still drains, or rests at `stopped` before it is retired, keeps its index
    (the hover says to wait for it or to raise the maximum). It is disabled
    with a reason, too, when the start would pick an instance k ≥ 1 (instance
    0 runs or starts) and `agent_features` lacks `runtime_instances`, which the
    gateway would refuse. While the spec is
    `force_stopped` it is disabled with the hover "Pinned as stopped: clear the
    override first", since the gateway refuses every start then. A 202 answer
    (the agent did not report the instance up within 5 s) says the instance is
    starting and that the status rows show its progress.
  - **Stop** calls `POST …/runtime/stop` with `{"instance": k}` and also writes
    nothing: the agent drains that instance, and demand may start it again
    (`POST /stop/{model}`, §4.1). It sits on the row of the spec's highest
    running or starting instance, because instances stop highest first. It is
    shown disabled with a reason, checked in this order: when the runtime
    report's `agent_features` lacks `runtime_stop` (§7), which no spec setting
    lifts; on an instance the agent keeps up, an index below the larger of a
    replicable spec's `min_instances` and 1 for a spec `pinned` or
    `force_running` (the agent's `ProtectedCount`), which the agent would
    refuse with `runtime.instance_protected`, with a hover naming the ways out
    — clear the override, lower the minimum instances, untick Pinned, or set
    the form's admin override to "Force stop"; and while a higher instance of
    the spec still drains, since the agent refuses a stop while a higher
    sibling has any process (`runtime.instance_not_highest`), so stepping down
    one instance at a time waits for each drain to end. Under `force_stopped`
    the agent drains every instance at once and takes a stop of any of them,
    so the drain rule does not apply there. The report is read once per
    screen, so an agent that changed since is caught by the gateway's
    `409 runtime.agent_feature_missing`, which the portal renders naming the
    feature. Stop also waits while a Start of the same spec is in flight: the
    agent answers a stop of the instance that start waits on by failing the
    start, whose toast would then blame a lack of room.
  - **Pin** sits on the speaking row while the spec carries no override, and
    pins the state the operator sees: "Pin as running" while any instance of
    the spec runs or starts, writing `force_running`, otherwise "Pin as
    stopped", writing `force_stopped`. It is the persistent override, written
    through the same fresh-read full-document PUT as Clear override (§11.1),
    which stays its unpin. The rows no longer offer Force start and Force stop;
    the spec form's admin-override select keeps all three values.

  A start or stop in flight disables its own button (and a start the spec's
  Stop, as above); all of them, and the
  override writes, wait while a restart or an override write runs (§11.2). The
  answer, or the refusal translated in both languages, shows in the screen's
  toast; every code of the two endpoints is mapped
  ([HTTP API Surface](../reference/api-surface.md#agent-managed-model-runtime)). The status table keeps up
  to five actions inline, which a replicable spec's speaking row reaches (Logs,
  Start, Stop, Pin, Restart).
- The log view of a replicable spec — or of any spec once more than one instance
  is known to it — offers tabs: **All** shows every instance's output as it
  arrives, lines of instance k ≥ 1 prefixed `[#k]` by the agent (§6.1) and
  instance 0's lines prefixed `[#0]` by the view, and one tab per instance shows
  only that instance's output, without the prefix
  ([§14.2](#142-retention-belongs-to-the-spec-not-the-process)). Opened from an
  instance's row, the view starts on that instance's tab. A spec that is not
  replicable, and for which no instance k ≥ 1 is known, shows no tabs.
- The Models catalog's model-servers row carries `running_instances` (one per
  running status row of the spec, so 1 for a running spec that is not replicable)
  and the spec's `replicable` flag; the count is shown for a replicable spec or
  whenever more than one instance runs.

## 12. The timeout budget

Five bounds sit on one request to a cold managed model, and they are only
consistent if configured together.

| Bound | Where | Default | Covers |
|---|---|---|---|
| `Application.timeout_ms` | Gateway, per application | 600000 for `server_agent`, `stable_diffusion_cpp`, `audio_cpp` and `vllm_sr` (30000 elsewhere) | **Total** deadline of a non-streaming request, never reset by upstream activity. On the gateway's own benchmark streams it also sets the first-data budget (below). |
| `OP_AI_GATEWAY_STREAM_IDLE_TIMEOUT` | Gateway | 120 s (2 min on a benchmark stream when set to `0` or less) | Idle watchdog on streaming responses. On a benchmark stream the router's heartbeats also reset it until the first event, up to the first-data budget (below). |
| `spec.admission_wait_timeout_seconds` | Agent, per spec | `0` = until the client disconnects | Queueing for a slot. |
| `spec.startup_timeout_seconds` | Agent, per spec | 180 (floored at 30 when unset) | Process start until first green health probe. |
| `spec.health_timeout_seconds` | Agent, per spec | 5 (agent falls back to 2 when unset) | One health probe. |

The two parenthesised fallbacks belong to the agent; the headline numbers
belong to the gateway. `180` and `5` are what `PutRuntimeSpec` normalises a
gateway-authored spec to, so a spec that reaches the agent through the portal
never exercises the fallbacks. A **file-mode** document (§8.2) uses the same
schema with **no** such normalisation, so a field left out there gets 30 s of
startup budget and a 2 s probe timeout instead. A model server whose health
endpoint answers slowly under load is where that difference shows.

`timeout_ms_below_startup_timeout`, the one runtime warning (§11.5) about this
table, exists because the gateway's total deadline keeps running while the
agent's router holds the request: **the agent runtime alone does not heal the
30 s case.**

Streaming heartbeats (§4.4) re-arm some of the timers on this path and not
others, and the honest limits are worth stating rather than presenting
heartbeats as the general cold-load fix:

- **They do help** the gateway's native passthrough path — the path Codex and
  Claude Code use — whose idle watchdog is byte-based, and nginx's own 3600 s
  timer.
- **They help the gateway's own benchmark streams, up to a bound.** The load
  run, the context probe, the VRAM probe, and the speed, capacity and vision
  benchmarks count every SSE comment line as a sign of life until the first
  event, but only up
  to the **first-data budget**: the larger of `timeout_ms` and the idle
  budget, 600 s by default for `server_agent`. A child still silent after that
  ends the stream with `provider.timeout`. There is no credit
  when `timeout_ms` does not exceed the idle budget, and the credit needs an
  idle budget above the 10 s heartbeat interval. A Load retries a 503 until the
  larger of 5 minutes and that budget, 10 minutes by default, and holds the
  server's benchmark reservation all the while. The model warmer gets the same
  credit but stays under its own 60 s ceiling ([Compatibility & Inference
  §7.2](compatibility-and-inference.md#72-the-benchmark-stream-watchdog)). An
  images-only Load or VRAM probe streams nothing: each attempt is one bodiless
  `POST /ensure/{model}` (§4.1), held under that same loop deadline, the router
  sends no heartbeat on it, and none of the bundled hops between the gateway
  and the router has an idle timer for its silence to trip
  ([§11.9](#119-manual-runs-on-an-images-only-mapping)); a proxy an operator
  adds in between must allow that silence
  ([Risks §11.1](../11-risks-and-technical-debt.md#111-operational-risks)).
- **They do not help** the gateway's *translate*-path idle watchdog, whose reset
  is event-based and whose scanner skips SSE comment lines.
- **They do not help the non-streaming total deadline at all.**

The remedy for the last two is the deferred routing-integration work: deadlines
computed from measured load time and prompt-token rate. Immediate operator
relief, independent of this feature: raise `timeout_ms` on applications serving
large models, and raise `OP_AI_GATEWAY_STREAM_IDLE_TIMEOUT` — at the cost of
detecting genuine hangs later.

## 13. Known limitations and accepted risks

The operational risks and deliberate acceptances live in
[§11 Risks & Technical Debt](../11-risks-and-technical-debt.md). The ones an
operator meets first:

- **The agent is a single point of failure for its server's managed models.**
  Mitigated only by the migration path: classic non-managed applications may
  coexist on the same server, so llama-swap and the managed runtime can run side
  by side.
- **A portal admin with server-management rights effectively chooses what runs on
  the AI servers**, bounded solely by the agent-local binary allowlist (§3.1).
- **WebSocket-serving model servers are not supported** through a `server_agent`
  application (§4.5), with one exception: `/v1/realtime` (agent 0.20.0, the
  `realtime_proxy` feature, [ADR-104](../09-architecture-decisions.md#adr-104--v1realtime-a-websocket-relayed-through-a-new-agent-realtimemodel-route-that-holds-the-spec-admitted-for-the-session-meters-one-usage-row-and-is-served-only-by-an-agent-that-declared-realtime_proxy)). Every other
  server's HTTP/JSON endpoints work, its socket endpoints do not.
- **Realtime residuals** ([ADR-104](../09-architecture-decisions.md#adr-104--v1realtime-a-websocket-relayed-through-a-new-agent-realtimemodel-route-that-holds-the-spec-admitted-for-the-session-meters-one-usage-row-and-is-served-only-by-an-agent-that-declared-realtime_proxy)):
  a gone instance k≥1 is not re-selected on the dial (the session fails with the dial's
  502); a peer that freezes
  mid-frame during a close handshake is unbounded in coder/websocket; and nginx does
  not upgrade `/v1/realtime/` with a trailing slash. Nothing is written for a request
  refused before a target is chosen. A session is admitted once; the gateway then
  re-checks its credential, token quota and cost budget every minute and ends it at a
  maximum lifetime (`OP_AI_GATEWAY_REALTIME_MAX_SESSION`, default 60 minutes), but the
  session's own running consumption reaches the aggregate those checks read only with
  the one row written when it ends, so a single session can overrun a token quota or
  cost budget by up to what it consumes within that lifetime (unbounded when the
  operator sets `0`). The agent route itself has no lifetime bound, only its 15-minute
  idle limit: the bound is the gateway's. The loopback leg's admission
  (`loopbackPrincipal`, shared by every internal route) does not check a user's
  status, so a disabled user's loopback session is admitted and ended only at the
  first re-check, within one re-check interval.
- **Device names follow the backend's enumeration where the agent renders a host
  index** (§3.2, §3.6). A `${DEVICES}`-style token without an injected
  visibility variable renders the declared GPU indices under the backend prefix,
  but the number the backend gives a card is its own: CUDA matches `nvidia-smi`
  only with `CUDA_DEVICE_ORDER=PCI_BUS_ID` (which the agent sets only for a `wsl`
  spec, [§3.8](#38-execution-modes-wsl2)), and Vulkan enumerates independently.
  Vulkan is mapped where the agent knows the cards' ordinals: with
  `GGML_VK_VISIBLE_DEVICES` injected the names are `Vulkan0..k-1` in declared
  order, and a host with NVIDIA and AMD GPUs refuses every Vulkan path without
  that injection instead of guessing (§3.10). On the remaining paths the operator
  verifies with `--list-devices`.
- **A direct-mode cluster member cannot defend itself.** The connection observer
  reports an unexpected peer but cannot stop it, and a second head blocks and then
  takes the member over when the first leaves; only the member's bind address,
  the network's policy and the relay's allowlist narrow exposure (§3.6). A head
  whose address is only a name is allowed by the IPv4 addresses that name
  resolves to, so DNS is in the trust path and an IPv6-only head is never
  allowed.
- **VRAM measurement covers NVIDIA, and AMD on Linux only** (§5.3; on AMD ROCm/HIP
  and Vulkan through DRM fdinfo, ROCm/HIP alone on the KFD fallback, and nothing
  without the collector's PCI join). On Apple unified memory, GPU-less hosts, AMD on
  Windows and AMD cards the agent cannot join, the agent measures nothing, so `vram_estimate_mb` is
  authoritative for good and an unfilled estimate is not something waiting for
  the agent to resolve. Host RAM does not share the limit: it is measured on every
  platform whose OS exposes per-process memory to the agent (a container without
  `/proc` mounted is the realistic exception, and there the operator's
  `ram_estimate_mb` is the only number there will be).
- **The RAM axis is bounded by what it can see.** The pool follows the live
  available memory, the measured figure is the managed child's *own* pid (workers a
  server forks are not summed, which errs conservative; a `wsl` spec is the
  exception, measured over its whole scope, §3.8), the first-start guess
  cannot bound a model's true footprint, and the pool is unconstrained for the
  moments before the first hardware sample. Each is a recorded acceptance, with its
  mitigation, in
  [§11.4](../11-risks-and-technical-debt.md#114-deliberate-design-acceptances); so
  is the boot-time window in which the detected VRAM budgets can be absent.
- **`runtime_ram_measurement` and `runtime_ram_accounting` have no consumer yet**,
  the same recorded gap as `runtime_api_token`'s flag: nothing on the gateway or
  portal reads either name back today, so an operator who pairs an agent older than
  0.14.0 with a newer gateway gets no portal warning that its pushed `ram_mb` is
  silently ignored (§7).
- **A cluster head's VRAM cells do not follow the live frame.** The RAM column and
  every other spec's per-GPU and VRAM-total cells take the live status row into their
  `max()` (§10), but a head keeps the durable figures, because its cluster total is
  built from them and a live own figure next to a durable total would not add up. The
  live row is an in-RAM snapshot, so a stopped spec or a gateway restart falls back to
  the durable value until the next frame.
- **A *literal* secret written into a spec reaches the gateway unmasked** — in
  `args` in either mode, or in an `env` value of a gateway-authored spec, where
  the gateway holds the plaintext document anyway. A resolved secret of either
  kind can also reach it inside `last_error.stderr_tail` and the log stream: since
  agent 0.26.0 a literal echo of a resolved value of at least 8 bytes is masked
  there, but an encoded or line-split echo, a shorter value and an older agent's
  output are not (§3.2, §8.3). Reference secrets as `${AGENT_ENV:NAME}` and keep them in `env`:
  a placeholder-derived value is masked in the report's `env` and in the reported
  launch command's `args` and `env` alike
  ([§14.7](#147-the-resolved-command-what-actually-ran)).
- **Log files have limits of their own** ([§14.9](#149-log-files)): a `wsl` spec
  tails only `${CONFIG_DIR}` and `/mnt/<drive>` paths (a distro-internal path is
  refused until the `\\wsl.localhost` check is done, §3.8); a hard link swapped in
  between two steps of the anchored open is a narrow residual (§3.1.3); a few early
  bytes of the next generation can reach the previous one's stream on an external
  or stale path; and the Windows open path has compiled but not run on a Windows
  host.
- **The router authenticates nothing and its shipped default binds all
  interfaces** (§4.6).
- **A pairwise list plus per-GPU arithmetic cannot express every co-residency
  constraint** — exotic interconnect contention, for instance. The pair list's
  intent role (an explicit `forbid`, or an `opt_in` allow) covers the known
  non-VRAM cases.
- **The co-residency write is two store writes, and a full replace.** The mode and
  the explicit pairs are not one transaction (a failed pairs write after the mode
  write notifies the agent with the new mode and the old pairs: consistent, and the
  PUT is idempotent), and a PUT that omits the pairs erases every explicit verdict,
  which is why the editor always sends the whole document. Both are recorded as
  deliberate acceptances in
  [§11.4](../11-risks-and-technical-debt.md#114-deliberate-design-acceptances).
- **Role-aware eviction needs an agent from 0.15.0, and the grace window trades
  latency for stability.** An older agent ignores the `role` and the window and
  evicts least-recently-used ([§7.1](#71-agent-versioning)); on a current one a start
  can wait out the window (default 30 s) while an idle victim is in plain sight
  (§5.4), and `runtime_role_eviction` has no consumer yet, so the portal cannot
  yet say which agents behave this way.
- **Tightened limits are not retroactive** (§5.6).
- **File mode offers no remote operations**, and while an agent is in file mode
  the portal offers no way to view or delete the gateway-side specs that have
  become ineffective. To inspect or remove that dormant configuration, switch the
  source back to `gateway` first.
- **There is no one-shot "retry this model" action.** For a `stopped` row with a
  `last_error` — the headline failure case — restart is unavailable, so the only
  affordance is `force_running`, a **persistent** override that has to be cleared
  afterwards. That is a limitation of the state-shaped API, not of the screen.
- **The runtime report is fetched once per (api, server)**, with no polling
  refresh: a file-mode agent re-reports when its file changes, but the portal
  picks that up only on a remount or navigation. Live status, which changes second
  by second, rides the SSE stream instead.
- **The models list surfaces live state and load, but not `last_error`.**
  [§11.7](#117-live-runtime-state-on-the-models-catalog) puts a mapping's
  live state/context/active/queue on the Models catalog; "last load failed"
  — `runtimes[].last_error` — is still visible only on the runtime admin
  screen (§11.5), which is the only place that also lets an operator act on
  it (Start, inspect logs).
- **Capability auto-detection landed; the richer per-request telemetry the
  same endpoints carry did not.** Modality/capability detection is no longer
  out of scope — llama.cpp's `modalities`/`chat_template_caps` shipped with
  #49 sub-project 2 and Ollama's `capabilities` array with #54
  ([ADR-038](../09-architecture-decisions.md#adr-038--capability-detection-one-props-read-three-states-an-open-vocabulary)) —
  but prefix/KV-cache statistics and the other per-request figures these same
  documents expose are still not read here.
- **A *directly configured* Ollama application gets no capability detection at
  all.** Detection is agent-side only: it reads `/api/show` over loopback for
  a spec the agent manages. An ordinary (non-`server_agent`) application
  pointed straight at an `ollama serve` endpoint is probed by the gateway's
  own app-health pass, which issues `GET`s, so it never asks that endpoint
  anything. Closing it needs two things rather than one — a POST-capable
  `fetchModelInfo` on the gateway **and** a fan-out decision, because one
  Ollama endpoint serves MANY models, so a complete answer is one
  `/api/show` per mapping per probe cycle rather than one request per
  application. That is its own change with its own cost, deliberately not a
  footnote to this one. Nothing about the agent router's
  `GET`-only `/upstream/{model}/props` allowlist
  ([§4.1](#41-control-routes)) was widened either: that allowlist is a
  security boundary, and the loopback probe already reaches an Ollama child
  without it.
- **A Windows `direct` spec's stop is kill-only; graceful stop is opt-in.** Managed
  processes are started with `exec.Command` (never `CommandContext`) and, on unix, in
  their own process group so a stop signal reaches the whole tree; the
  platform-specific calls live in a build-tag split because the release pipeline
  really cross-compiles the agent for Windows. A native Windows spec with the default
  `process_tree: direct` has no graceful-drain equivalent — a stop terminates the
  child the agent exec'd, and nothing beneath it. A spec with `process_tree: job`
  ([§3.9](#39-the-windows-process-tree-process_tree)) gets `CREATE_NEW_PROCESS_GROUP`,
  Ctrl-Break (`GenerateConsoleCtrlEvent`) and a job-object kill of the whole tree; it
  is **not yet verified on Windows hardware**, and there is no graceful stop for a
  `direct` spec. A `wsl` spec is stopped gracefully from inside its distro, through
  its systemd scope ([§3.8](#38-execution-modes-wsl2)). **CI does not check it at all** — every job in
  `.github/workflows/ci.yml` runs on `ubuntu-latest` with no `GOOS` set, so
  `proc_windows.go` and `proc_job_windows.go` are never built there, and the
  Windows-tagged job tests (`proc_job_windows_test.go`) run only on a Windows host
  ([§11.1](../11-risks-and-technical-debt.md#111-operational-risks) and
  [§11.3](../11-risks-and-technical-debt.md#113-testing-blind-spots-to-remember);
  the same fact is stated in
  [§3.2](#32-placeholders-and-why-no-secret-enters-the-gateway) above, where the
  environment base is a union rather than a `GOOS` switch for exactly this
  reason). Cross-compile locally with
  `GOOS=windows GOARCH={amd64,arm64} go vet ./...` before changing it.
- **Strata leaves three gaps** ([§3.4](#34-runtime-server-kind-and-per-kind-probe-path-derivation)).
  `/v1/messages` and `/v1/responses` carry no `timings`, so a Claude Code or Codex request
  to Strata records only gateway-measured tokens per second (none when buffered; the
  prompt rate is time-to-first-token based, analytics-only and absent below 256 processed
  tokens); Strata's richer telemetry (`/v1/telemetry`, `/slots`,
  `/v1/status`, the `strata:*` counters) is reachable but not read; and a Strata target
  still fetches any http(s) image URL it is given, from the model host, as SGLang and
  vLLM targets do.
- **The WSL2 execution mode measures what Windows lets it see**
  ([§3.8](#38-execution-modes-wsl2)). A `wsl` workload's VRAM is a **start delta**,
  not a live per-process reading: growth after its start settled shows only in
  aggregate, as the VM's unattributed remainder, which admission charges in full.
  Every `vmwp` on the host is summed, so another Hyper-V VM's GPU memory counts as
  WSL remainder (the safe direction). A failed VM reading at the very first start,
  with nothing `wsl` live, cannot be told from an empty VM ([§11.4 of the risk
  register](../11-risks-and-technical-debt.md#114-deliberate-design-acceptances)). GPU-declaring
  `wsl` starts are serialized, one settle window at a time. A signal death and a
  workload's own exit code read the same (`exit(9)` and a SIGKILL both read `9`),
  and no OOM-kill signature is read from the scope, so the memory-pressure
  classification of a `wsl` bootstrap rests on one criterion alone: its last
  measured RAM against 90 % of the VM pool. A GPU also used by Windows processes the agent does not manage behaves as it
  always has: the agent never charges those. The WSL boundary is not a security
  boundary (§3.8), and the whole mode is outside CI
  ([§11.3](../11-risks-and-technical-debt.md#113-testing-blind-spots-to-remember)).
- **Three smaller accepted risks in the agent.** When a spec does not pin a
  listen port the agent binds `127.0.0.1:0`, reads the port back and closes the
  listener — an accepted TOCTOU window before the child's own bind. Measured VRAM
  is **beat-fresh, not continuously fresh**: it is dispatched from the 15 s
  housekeeping beat, from a child's first health pass, and synchronously from
  every admission snapshot (§5.3) — so a reported figure can be up to one beat
  old, and a target the measurer says nothing about keeps its previous value
  until the process exits. And work-directory containment is **lexical**: a symlink
  inside an allowed directory can point outside it — the binary allowlist, not
  the directory check, is the boundary.
- **Config files are written, never garbage-collected, and never hold a secret**
  ([§3.5](#35-config-files-the-agent-writes-before-it-launches-the-child)). A file dropped from a spec's `config_files`, and the whole
  `<spec-id>/` directory of a removed spec — and the `<spec-id>#<k>/` directory of
  a retired instance — stay on disk until an operator deletes them: the write is overwrite-on-launch only. A secret cannot be placed in a file
  at all (`${API_TOKEN}` and `${AGENT_ENV:…}` are refused in content, by the
  gateway at submit time and again by the agent), so a server that can take a
  credential only from a file cannot be fully provisioned this way. Containment
  of the per-instance directory is **lexical**, like the work-directory check: a
  symlink an operator planted under their own `config_files_dir` is theirs to
  explain. And an agent older than `0.10.0` silently ignores the facet (the portal
  warns, §7), so a spec whose `args` reference `${CONFIG_DIR}` launches against a
  missing file.
- **The feature ships no metrics** of its own beyond the telemetry sample and the
  status stream.
- **A key-protected vLLM child gets no context size in a benchmark**
  ([§10](#10-runtime-status-volatile-and-a-full-snapshot-every-time)). The
  agent's loopback probe carries no credential
  ([ADR-037](../09-architecture-decisions.md#adr-037--the-runtime-router-grows-a-get-only-per-model-props-passthrough-the-gateway-probes-through-it-with-the-specs-token)),
  and the router's `/upstream` allowlist forwards `/props`, an audio.cpp child's
  `/v1/audio/voices` (since 0.11.0) and its `/v1/models` (since 0.13.0, added for
  the audio.cpp language param and read only for an audio.cpp child, [ADR-074](../09-architecture-decisions.md#adr-074--portal-speech-language-a-per-thread-composer-control-injected-as-a-top-level-language-gated-by-a-cached-include_params-fact-with-a-fail-closed-agent-v1models-passthrough)),
  and vLLM serves neither of the first two. The `/v1/models` entry is a
  generic read-only relay, so it would reach a vLLM child too, but nothing in
  the benchmark path reads it for one, so this gap is **not** closed by it: closing it
  would mean the gateway's vLLM benchmark asking for the listing through that route,
  as its own change, because the allowlist is a security
  boundary (the voices and models reads were each added with their own flag and
  ADR: ADR-067, ADR-074). Two shortcuts were rejected: a
  gateway-side `POST /tokenize` counts as a use of the model and relies on an
  endpoint vLLM leaves unguarded, and parsing `--max-model-len` out of the
  launch args records a guess, not an observation.
- **A gateway that dies during a manual speed or both run leaves the run's
  overrides in the store until it starts again**
  ([§11.10](#1110-load-time-of-an-agent-model-the-stop-all-the-temporary-unpin-and-the-override-lease)).
  There are two windows. The unpin's lasts from the run's start to its end:
  every formerly pinned model can be idle-unloaded or evicted meanwhile, and
  loses its start at agent boot. Each stop-all's lasts from its stop write to
  its clear: every model it stopped refuses to start. Graceful restarts and
  deploys are included, because runs are not awaited on shutdown. Before it
  writes, the run records what it owes in the server's benchmark override
  lease, and a reconciler settles a leftover lease by compare-and-set, at
  gateway start before the listeners and at the next manual speed or both run
  on that server once that run has passed its own start gates, and logs every
  spec it clears or pins again at Warn. The VRAM benchmark's drain has the
  same window and the same remedy
  ([§11.6](#116-the-vram-benchmark-load-one-model-alone-and-measure-what-it-costs)).
  The windows stay open while the gateway is down, one gateway process per
  store is assumed, and a lease that failed to release, or one that keeps a
  clear or a re-pin which failed (it stays in the row whether or not the write
  stored its row, and also once the operator has fixed the spec by hand, as
  the benchmark panel asks), can undo an operator's later, deliberate
  `force_stopped` or unpin at the next reconcile
  ([§11.1 of the risk register](../11-risks-and-technical-debt.md#111-operational-risks)).
- **The runtime-spec API token cannot secure three of the backends it can be
  attached to.** Ollama has no native inbound-auth mechanism at all, LM
  Studio's token is a GUI-only toggle with no headless equivalent, and
  llama-swap only reads `apiKeys` from its own YAML — wiring `${API_TOKEN}`
  into any of the three launches a child that never checks it. This is
  structural, not a bug: the portal warns generally (§3.2), because a
  `server_agent` runtime spec carries no field naming which child backend it
  launches, so there is nothing to gate a backend-specific refusal on.
- **`runtime_api_token`'s capability flag has no consumer yet.** Unlike
  `gpu_selection`, which drives a non-blocking "agent too old" advisory
  ([§7](#7-feature-negotiation)), nothing on the gateway or portal side reads
  this flag back today; an operator who configures `set`/`random` against an
  agent older than `0.5.0` gets no portal warning before the spec fails to
  start with an unresolved `${API_TOKEN}`.
- **An install script, and the package it builds, is trusted as far as the account it runs as.**
  The start check of an installed entry point catches a tree changed after its install; it does
  not contain a malicious package, which can write the ledger natively, undo the seal, or leave a
  `setsid` process behind. A WSL spec waiting for RAM or VRAM re-verifies its installed entry
  point through the helper about every 30 s, a slow first verification of a large cold package can
  time its request out, and a distro that stops between the running list and a helper call is
  started by that call
  ([Storage Servers §20.6](storage-servers.md#206-known-limitations)).

## 14. Managed-process logs (T3)

The last piece of the original requirement: the agent streams each running
model process's stdout **and** stderr to the gateway, and the portal shows it
per running process. It exists for one job — an operator looking at a row that
says `crashed`, or at a model that will not finish loading, has to be able to
see what the process is actually printing.

Since agent 0.26.0 a spec can also declare **log files** its server writes; the
agent tails each into a stream of its own beside the process output, under the
same rules (in memory, bounded, on demand), and the portal shows each as a
source tab ([§14.9](#149-log-files)).

### 14.1 Collection is unconditional; streaming is on demand

These are two different mechanisms and conflating them is the mistake to avoid.

**Collection always runs.** Every byte a managed process writes goes into an
in-memory buffer whether or not anyone is watching, because the operator
normally arrives *after* the incident.

**Streaming runs only while someone is watching.** A portal log view subscribes
to the gateway; the gateway tells that server's agent, over the existing agent
WebSocket, the full set of spec ids whose output it should send; the last viewer
closing makes the gateway send the smaller (often empty) set and the agent
stops. An unwatched fleet therefore produces **no log traffic at all** — which
is what makes the feature affordable, and what keeps a continuous flow of
potentially prompt-bearing text off the wire when nobody has asked for it.

This needs the WebSocket transport. Under `transport: post` there is no
gateway→agent direction, so nothing can ask; the portal reports `offline`
rather than showing an empty view.

### 14.2 Retention belongs to the SPEC, not the process

The buffer is per spec and **outlives the process that filled it**. That is the
whole difference between a usable feature and a useless one: the earlier
process-scoped buffer was destroyed by `st.proc = nil` on exit, so a crash
erased the output at exactly the moment it became valuable, leaving only the
~2 KB copied into `last_error.stderr_tail`.

**A restart appends; it does not replace.** For a crash loop — the case an
operator is most often staring at — the pattern *across* attempts is the
diagnosis ("it dies at the same layer every time" versus "the third one got
further"), and replacing on restart throws that comparison away. The boundary
stays visible as a **typed marker** carrying the pid and exit code, never as
synthesized text: the event kind is a closed set — `started`, `exited`, and
`start_failed` for a generation that never became a process
([§14.7](#147-the-resolved-command-what-actually-ran)) — which the gateway
allow-lists on ingest, so an agent cannot put free text where an operator reads
a portal-authored sentence.

**Instances share their spec's buffer.** Every instance of a replicable spec
writes into the one buffer of its **base** spec (`LogStore.newInstanceProc`), and
each line instance k ≥ 1 writes is prefixed `[#k] ` while instance 0's output is
recorded exactly as written; the typed markers need no prefix, they carry the pid.
So the view, the watch command (which names spec ids) and `Retain` (which keeps
spec ids) cover every instance with nothing per instance to track, a crashed burst
instance's output survives the retirement of its row, and a spec running many
instances spends one buffer of the per-spec budget, not one per instance.

**Every entry names its instance.** Each text entry and each generation marker
carries `instance`, the index of the instance whose generation produced it —
omitted for instance 0, which is also what an agent from before instances sends.
The text keeps its prefix, so the combined history reads the same to every
consumer, the stderr tail included. A gap belongs to no instance: the bytes lost
may have come from any of them. The agent stamps a gap onto the first entry after
it, and that entry keeps naming the instance whose text it carries; only an entry
the agent makes for a gap with nothing to stamp it onto carries `dropped_bytes`
alone and names no instance. When a frame's room ends inside a record, the agent
cuts the record's text but never inside the `[#k] ` opening one of its lines: a
cut that would fall there moves back to the start of that line, so a reader can
always find the prefix whole.

**The portal's log view splits the history per instance.** For a replicable spec,
or once more than one instance is known — the ones the opening row's spec lists,
plus every one the stream names while the dialog is open, kept as a union — the
view offers tabs. Each time the dialog opens it starts on the tab of the instance
whose row it was opened from; a view that opens without tabs opens on **All**
(*Gesamt*) and stays there if the stream later names a further instance. **All**
shows the interleaved history as it arrives, the agent's `[#k] ` prefixes
included, and adds `[#0] ` at the start of every line of instance 0's output, so
that no line in it is left unattributed. It tracks instance 0's line state the
way the instance tabs do (below): a chunk that continues instance 0's open line
keeps its first bytes unprefixed, a gap or one of instance 0's generation
markers opens a new line, a blank line is a line, and the empty piece after a
trailing newline is not; gap notices and generation markers are never prefixed.
Each **Instance k** tab shows only the entries of instance k, its generation
markers and their resolved commands included, with the `[#k] ` prefix removed
from every line the agent prefixed: at the start of a chunk and after every
newline inside it. An
entry is a chunk of output, not a line, so the view tracks per instance whether
the previous chunk ended inside a line and leaves a continuing chunk's first
bytes alone; a generation marker opens a new line. Where that state is unknown —
at the head of the window and after a gap — a chunk is read as opening a line,
which leaves one ambiguity the text cannot resolve: process output that itself
begins with the exact prefix at such a boundary loses it in that tab (All still
shows it). The `[#0] ` prefix lives only in All: instance 0's own tab shows its
output exactly as written. Gaps — `dropped_bytes` and the view's own trim notice
([§14.5](#145-overflow-is-always-visible)) — appear in **every** tab, because a
gap cannot be attributed to an instance, and a tab for an instance with no output
in the history says so in a sentence rather than staying blank (a gap alone is no
instance's output, instance 0's included). A replicable spec shows the tabs even
while only instance 0 runs. A spec that is not replicable, and for which no
instance k ≥ 1 is known — from the opening row or from the open stream — shows no
tabs and looks exactly as before, with no `[#0] ` prefix.

### 14.3 The memory bound is the operator's to set

Capacity is an agent-local operator setting with the same provenance as
`runtime_allowed_binaries` — local file or environment, never gateway-supplied.
Memory on an AI server is the operator's tradeoff, and the gateway must not be
able to make that host spend more of it.

| Setting | Default | Governs |
|---|---|---|
| `runtime_log_buffer_bytes` | 1 MiB | The ring of each spec's **process output**, and the upper limit of each of its log-file rings. Values below 64 KiB are raised to it. |
| `runtime_log_buffer_total_bytes` | 16 MiB | A hard byte ceiling over **every ring of every spec**, log files included. Raised to at least the per-spec size plus 4 × 64 KiB. |

1 MiB per spec is sized against what has to fit: the predecessor's 64 KiB was
chosen for "the one `CUDA error: out of memory` line and its neighbours" and is
often less than a single vLLM or llama.cpp startup, so the interesting part had
already scrolled out by the time the failure line appeared.

**One ring per stream** (`LogStore`, `logs.go`; #430). A spec holds one ring for
its process output (the stream `""`) and one per declared log file
([§14.9](#149-log-files)). The process ring's cap is the per-spec size; a file
ring's cap is `fileCap = min(perSpec, max(64 KiB, (total − perSpec) / 4))`
(`NewLogStore`), so at the defaults every ring holds 1 MiB, and the file rings
shrink only when one spec's five rings would not fit the total. A ring is
trimmed against its own cap (`trimRing`), so a log file that floods can never
push the process output, or another file, out of the history, and each ring
counts its own gap.

**The total is a hard byte bound**, not a count of buffers. `used`, the sum of
every ring of every spec including per-record overhead (`logRecord.size`), never
exceeds `total` after any write (`enforceTotalLocked`). Over it, the agent first
drops whole **unwatched** specs, every stream together, least-recently-written
first (`evictLocked`; never the spec just written, never a watched one). If that
is not enough because every other spec is watched, the ring just written gives up
its own oldest bytes, counted as its gap; the one exception is a marker just
appended, which is never trimmed away (it has no text a gap could stand for), and
the room it needs is taken from the oldest bytes anywhere in the store instead
(`trimOldestLocked`). `NewLogStore` raises the total to at least
`perSpec + 4 × 64 KiB`, so one spec with four log files always fits
(`perSpec + 4 × fileCap ≤ total` by construction), and `Capacity` reports the
effective numbers for the startup log line. The consequence to size against: a
spec with four log files can hold up to five times the per-spec size, so fewer
specs fit under the same total.

Worst case, precisely: the total, plus at most 64 KiB of live queue per
**watched (spec, stream) unit** (`logPendingBytes`; five units for a spec with
four files), plus — while a history replay is in flight for a spec — a
scrollback snapshot that shares its strings with the retention rings
(`specLog.snapshot`). A replay is chunked, so that snapshot lives for as long as
the replay does rather than for a single 250 ms flush window: roughly two windows
per full 1 MiB ring, and longer at a raised buffer. With the defaults and the one
or two specs an operator watches at a time, that is 16 MiB steady-state and under
17 MiB while watching a spec without log files; each watched file adds at most
64 KiB of live queue.

### 14.4 The wire

| Frame | Direction | Payload |
|---|---|---|
| `runtime_log_config` | gateway → agent | `{"spec_ids":[…],"epochs":{…}}` — the **full** desired set, never a delta. Self-contained and idempotent, so last-one-wins and a dropped frame costs nothing; the epoch adds no state to the frame, it makes "a viewer arrived" expressible. `epochs` is one counter per spec id, bumped whenever a **viewer arrives**, and the agent re-snapshots any spec whose epoch differs from the one its last snapshot was taken for — even one it is already streaming. That is the fact the agent cannot derive for itself: watching is a *set*, so a second viewer of the same spec produces a byte-identical `spec_ids`, and a rule keyed to "this id is new" leaves that viewer's window blank while the agent believes it delivered. Compared with `!=`, never `<`, because a gateway restart resets the counters. Re-sent on **every** new agent connection, including the empty set and with every epoch bumped, so neither a watch set nor a history the gateway owes can outlive the connection it was issued on. |
| `runtime_log` | agent → gateway | One batch for one spec — either the entries accumulated since the previous flush **or one chunk of a history replay**: `{"spec_id", "scrollback", "scrollback_more", "entries":[{"pid","at","text","dropped_bytes","event","exit_code","command","instance","stream"}]}`. A retained history no longer necessarily fits one frame ([§14.3](#143-the-memory-bound-is-the-operators-to-set)), so a replay is a *sequence* of batches, every one flagged `scrollback` and every one but the last also flagged `scrollback_more` ("another chunk of this replay follows"). `event` is a closed set — `started`, `exited`, `start_failed` — and `command` is the resolved launch command, present only on an **opening** marker ([§14.7](#147-the-resolved-command-what-actually-ran)). `instance` is the index of the spec instance that produced a text entry or marker, omitted for instance 0 ([§14.2](#142-retention-belongs-to-the-spec-not-the-process)); the gateway relays it unchanged, reading a negative value as 0. `stream` names the declared log file an entry belongs to, omitted for process output ([§14.9](#149-log-files)); an entry of a file stream carries its own closed event set (`file_opened`, `file_rotated`, `file_truncated`, `file_line_cut`, `file_stale`, `file_waiting`, `file_not_permitted`, `file_binary`, `file_missing`), disjoint from the process set. One batch may mix streams of its spec. |

The markers are **typed records carrying no text** — `event` plus `pid`/
`exit_code`/`command`, with the `── … ──` line written by the portal. That is
deliberate: text an agent emits is indistinguishable from output the process
printed, and therefore forgeable — a model server printing a convincing marker
line would be read as a portal statement. The same rule is why the resolved
command is a typed field rather than a rendered command line in the stream.

A list of spec ids, each carrying a counter, is deliberately the entire
expressive power of the command. The ids name specs the gateway itself supplied
in the runtime-config document, and a counter can say nothing except "take a
fresh snapshot of one of them", so the frame still cannot express anything the
agent was not already going to do — the same boundary the `cert_update` doorbell
draws.

**`scrollback` does not mean the same thing on the two hops**, and since a
replay became chunked, a sentence that does not say which hop it describes is
ambiguous rather than merely brief.

*Gateway → portal* it is exactly what it always was, and deliberately so:
`scrollback: true` marks the one-shot replay of the agent's retained history
that a subscribe produces. The portal **resets** its view on it rather than
appending (an agent reconnect delivers a fresh scrollback, and appending would
duplicate the history), and an **empty** scrollback batch is itself an answer —
"the agent's buffer holds nothing", which is what an agent restart leaves
behind. The gateway guarantees that shape *per subscriber*: it sets `scrollback`
on exactly the first chunk each subscriber receives, clears it on the rest, and
never lets `scrollback_more` reach a portal at all. A portal therefore needs no
notion of chunking, and one written before chunking existed renders a chunked
replay correctly.

*Agent → gateway* it is broader: it marks **any** chunk of a replay, and it is a
routing key rather than a reset signal. The gateway hands a replay only to
subscribers that have not already completed one, which is what lets a second
viewer arrive, receive the whole history with one reset, and leave the viewer
already watching undisturbed — its live stream unbroken and nothing of the
replay delivered to it.

### 14.5 Overflow is always visible

A gap rendered as silence would be a lie about what the process printed, and
silence is exactly what the operator is trying to interpret. Output can be lost
in **four** places, and they do not all emit the same signal — flattening them
into one is what hid the one that emits nothing.

`dropped_bytes` means one thing wherever it appears: *N bytes the process
printed are missing immediately before this entry's text*. **Three** of the four
produce it, and those three are deliberately indistinguishable to the reader,
who needs only the one fact: eviction from the agent's retention buffer, the
agent's live queue of one (spec, stream) unit overflowing between flushes, and the
gateway's per-subscriber queue overflowing. A log-file stream adds one more source
of the same signal, the tailer's own read-rate cap and the masking carry it
discards at a cut ([§14.9](#149-log-files)). Every gap names its stream
(`stream` on the entry), so a file's loss is shown in that file's tab and never
blamed on the process output, or the reverse.

The fourth is the **browser's own display cap** (4,000 rendered entries), and it
produces a *different* signal, because the bytes it drops were delivered and are
still in the agent's buffer. It raises a view-level notice — "older output is no
longer shown in this view (N bytes); reopen the window to reload the agent's
retained history in full" — not a `dropped_bytes` gap in the output. **Both
arrival paths raise it**: a live stream trimmed from the front as it grows, and
a **scrollback longer than the cap**, which is trimmed from the front the moment
it arrives. The scrollback path was silent once — it reset the counter to zero
and sliced the tail — which is why the view now counts what it discards in one
place that both paths go through, rather than once per path. The cap applies to
the one window all tabs of a replicable spec's view are filtered from, so the
notice, like every `dropped_bytes` gap, is shown in every tab
([§14.2](#142-retention-belongs-to-the-spec-not-the-process)).

The count is **UTF-8 bytes**, the same quantity `dropped_bytes` carries
(`len(e.Text)` in Go). The browser's obvious `String.length` is UTF-16 code
units and is *not* that number: the two agree only on ASCII and diverge by up to
4× on German, Chinese or emoji, so the view encodes with `TextEncoder` rather
than presenting two counts labelled bytes that mean different quantities.

The structural check in
[§14.7](#147-the-resolved-command-what-actually-ran) is separate and still
applies: when the visible history begins with output instead of with an opening
marker, the view says so — and it distinguishes the two causes, because they
need opposite remedies. A marker lost **upstream** (the agent sent its retained
history whole and it starts with output) is gone and reopening cannot recover
it; a head trimmed **locally** by this cap is not, and reopening reloads it.
Saying "the agent no longer retains it" for a local trim would contradict the
trimmed notice rendered directly above it.

The gateway's per-subscriber queue drops **text only, never a boundary marker**.
Markers, and the resolved commands riding them, are rescued out of a batch that
did not fit and delivered in front of the next batch that does: losing "the
process exited, code 1" would be losing the very fact the operator is reading
the stream to find, and `dropped_bytes` cannot honestly carry it. A subscriber
so far behind that even that rescue ceiling is exhausted has its stream **ended**
instead of degraded — its `EventSource` reconnects, a reconnect re-snapshots,
and it comes back with a complete history rather than a silently incomplete one.

Rate limits, all only in effect while someone is watching: the agent sends at
most **one batch per (spec, stream) unit per 250 ms flush**, and one replay chunk
per spec, covering all its streams; at most 64 KiB per unit per window of live
output; at most 128 KiB per window across all units (process units first, then
file units, each group round-robin, so the budget cannot starve whichever unit
sorts last, [§14.9](#149-log-files)); and,
on a budget of its own, at most one frame's worth of history replay per window
**fleet-wide** (`maxLogBatchBytes`, just under 1 MiB). The replay budget is
separate because a replay is one-shot and only ever follows a viewer arriving,
so it should not compete with live output — but it is bounded, which is what
stops a full retention buffer from producing a single frame the gateway's 1 MiB
read limit refuses outright. The fleet-wide bounds exist because every frame the
agent's **run loop** writes — telemetry, the reports, and these — leaves on the
one agent WebSocket from that one goroutine. That is a property of the run
loop's frames, not of the connection: under `transport: websocket` with
`runtime_source: file`, the file-mode runtime report is written from the
runtime-sync goroutine too, which `internal/client/ws.go` records as a defect to
fix rather than an invariant to rely on.

### 14.6 Nothing is persisted, anywhere

Captured output can contain prompt fragments from a chatty model server. It is
therefore held in memory, bounded, and **never** written to disk, never stored
in the gateway's database, and never put into a log line on either side — not
even truncated, not even at debug level. That rule is the reason this feature
needs no data-retention decision at all: there is nothing retained to decide
about. Four tests assert it rather than arguing it, in two mirrored pairs: one
walks the agent's sandboxed working tree after a real child process has printed
and crashed, and one attaches a real SQLite store to the gateway, relays fifty
frames carrying a needle, closes the store so the WAL is checkpointed, and
searches every byte of the directory — and each has a twin doing the same for the
resolved command ([§14.7](#147-the-resolved-command-what-actually-ran)), whose
argv and environment are not prompt-bearing but are closer to user data than
status ever was, and have no more business on disk. The agent-side twin plants
two needles, one in a plain argument and one behind `${AGENT_ENV:…}`: finding the
first would mean it was persisted, finding the second would mean the masking was
bypassed. Log files (#430) add one more pair: the agent-side
`TestManagerLogFileRetentionIsNotWrittenToDisk` has a child write a needle into
its declared log file and finds it on disk in that file and nowhere else (the
agent reads the file into memory only), and the gateway-side
`TestRuntimeLogFileStreamNeverReachesDiskOrDatabase` relays a file stream and a
`last_error.log_file_tails` entry carrying a needle through the real ingest paths
with a SQLite store attached, then searches the directory.

The portal's authorization boundary is the ordinary one — server
ownership/admin-group via the same `authorizeServer` path as the live-status
stream, with the 404-no-leak collapse — deliberately not a laxer path because it
is "just logs". `spec_id` needs no **authorization** check of its own: fan-out
is keyed by (server, spec) and an agent only ever reports its own server's
specs, so an id belonging to another server can only ever receive nothing.

It does need a **validity** check, and stating the authorization reason alone is
what left it without one. The id is not only a fan-out key: it is also a value
the gateway **ships to the agent** inside the `runtime_log_config` command,
where every subscribed id for that server is marshaled into one frame. Request
headers may be up to 1 MiB, so one authorized caller holding two GETs with
~600 KiB of `spec_id` each produced a frame over the agent's own 1 MiB read
limit — and because a fresh connection is answered with an unconditional
restate, the agent's WebSocket then flapped for as long as those requests were
held open. The agent's own watched-spec ceiling runs only *after* the frame has
been read, so it never got the chance. The subscribe path therefore bounds both
the id's length (128 bytes) and the number of distinct specs one server may have
under view (64), and it **rejects** rather than clamps: ingest clamps a reported
id, so a subscription on a longer one could never match a published batch, and
clamping here would hand back a window guaranteed to stay empty forever — the
outcome this feature exists to eliminate. See
[HTTP API Surface](../reference/api-surface.md) for the codes.

### 14.7 The resolved command: what actually ran

Attached to each generation's **start marker**, inline in the output and
collapsed by default, the portal shows the command the agent **actually
executed**. An operator debugging a spec that will not start is otherwise
looking at a template: `${PORT}`, `${MODEL}`, `${HOST_GPU_IDS}`, `${CONFIG_DIR}`
and `${AGENT_ENV:NAME}` are all resolved at launch (§3.2), the binary came from the
agent-local allowlist (§3.1), and the working directory may not be what they
assume. The gap between what was typed and what ran is where the bug tends to
be. Binary, argv, working directory and the **complete** effective environment
are reported; nothing was retained before this existed, because
`ExpandPlaceholders` built the resolved form, `exec.Command` consumed it, and it
was dropped. For an `rpc_server` member the report includes what the agent
adds after the expansion (§3.6): the `-d`, `-H`, `-p` and `-c` arguments after
the operator's, and `GGML_RPC_NO_RDMA` and `LLAMA_CACHE` in the environment.
These are exactly the values `exec.Command` receives, and they carry no secret
span. A head's `--rpc` and `--device` values come from the
`${RPC_SERVERS}`/`${RPC_DEVICES}` placeholders, which the expansion resolves,
so the report shows them expanded. For a `wsl` spec
([§3.8](#38-execution-modes-wsl2)) the binary is the `wsl.exe` the agent exec'd,
the argv is the whole wrapper (`-d … --exec systemd-run … -- <binary> <args…>`)
with the operator's own arguments masked at their shifted positions, the working
directory is the Linux one inside the distro (`--cd`), and the environment includes
what the launcher added (`WSLENV`, `XDG_RUNTIME_DIR`, `WSL_UTF8`,
`PYTHONUNBUFFERED`, and `CUDA_DEVICE_ORDER` beside a `CUDA_VISIBLE_DEVICES`).

**On the marker, and that is the design.** `${PORT}` is resolved afresh on every
start, so across a crash loop the command *differs* between attempts. Because it
is a typed field on the record that already marks the generation boundary and
already carries the pid, attribution holds **structurally** rather than by a
rule: the command cannot drift onto the wrong attempt, and the operator reads
each attempt's own command beside its own output — including the fact that the
port differed, which a single "latest command" panel could not show. There is no
second channel, no per-spec slot, and nothing to keep in sync with which
generation is being read.

**A typed field, never text in the stream.** This is the same rule the markers
themselves follow (§14.4) and for the same reason: synthesized text is
indistinguishable from what the process printed, and therefore forgeable. The
gateway allow-lists the command exactly as it allow-lists the event kind —
stripped from any entry that is not an opening marker, so it can never appear
attached to a line of output, where it would describe nothing.

**A generation that never became a process** gets its own marker kind,
`start_failed`: the exec itself failed (a missing binary, an unusable
`work_dir`), so there is no pid, no output, and no exit code coming. Reusing
`started` with pid 0 was the alternative and it would have been a lie — that
marker means "output begins here, from this pid". It is not an edge case: a spec
that cannot start prints nothing, so the command is the entire content of the log
view, which is why the portal opens *that* block expanded while every other one
starts collapsed. (A real command is thirty-odd lines with one argument per line;
rendered flat before every attempt of a crash loop it would bury the output this
view exists to show.)

**Masking is provenance-based, not blanket**, and the rule is one sentence:

> A value is shown only if the gateway already has it, or the agent itself
> computed it.

Which resolves to exactly two masking cases. They are two **different facts**
about the same command and travel as two independent flags — `masked` and
`env_redacted` — because the portal must tell an operator which mask they are
looking at, and the two ask opposite things of them. Both can be set at once:

1. `masked` — **Every `${AGENT_ENV:NAME}`- or `${API_TOKEN}`-derived span,
   wherever it landed** — in an argument as much as in an env value — is
   replaced by *its own placeholder*, e.g. `--api-key ${AGENT_ENV:HF_TOKEN}`
   or `--api-key ${API_TOKEN}`. `${AGENT_ENV:NAME}` is the one class of value
   the gateway is never given at all (ADR-027); `${API_TOKEN}` is the opposite
   — the gateway is the party that generated or holds it — but the flag is
   the same, because the operator-facing question is identical either way:
   "is this the placeholder, or the value?". A resolved copy must not travel
   upward just because a view wants to be helpful, in both cases. The two
   provenances are recorded through **independent code**, never a shared
   branch — `${AGENT_ENV:NAME}` reads `getenv`, `${API_TOKEN}` reads the wire
   `Spec.api_token` field, and conflating them would let one variable's
   masking rule silently govern the other — but both record a byte span at
   the moment of substitution and both feed the same `maskSecretSpans` pass,
   so masking is never a search for the secret's *value* for either one — a
   one-character secret would otherwise mask every occurrence of that
   character in `--port 54331`.
2. `env_redacted` — **On a file-mode agent only, every spec-supplied `env`
   value**, masked in full with keys intact. That is not a new rule: it is
   precisely the line the upward report already draws (§8.3), because a local
   `runtime.json` is the operator's own document and may legitimately hold a
   plaintext secret. The view inherits the report's decision rather than
   inventing a second one that could drift from it.

The two flags were one flag once, and the cost was concrete: a file-mode
operator read `HF_TOKEN=•••` under an alert that explained only
`${AGENT_ENV:NAME}` placeholders — telling them to go and check a host variable
that nothing in their spec had named. The mask that appears is not the same
mask, and the remedy is not the same remedy: case 1 names a variable on the AI
server; case 2 points at the operator's own file.

**The masking claim is scoped to the reported command**, in the operator-facing
string as much as here. A model server that prints its own argv or environment
at startup — llama.cpp and vLLM both do — puts the resolved value into the very
stream this command rides on, and `last_error.stderr_tail` is a second route to
the same screen (§8.3). Since agent 0.26.0 the agent masks literal occurrences
of the values it resolved itself (at least 8 bytes) in that output too
([§3.2](#resolved-secrets-are-masked-in-the-output-too-agent-0260)), but not an
encoded or line-split echo, a shorter value, or anything an older agent sends, so
the alert says exactly that and carries the guidance that follows: secrets go in
`env` as `${AGENT_ENV:NAME}`, never as plain text in an argument.

And, equally deliberately, what is **not** masked, because masking it would cost
the feature its whole reason for existing while protecting nothing: the resolved
`${PORT}`/`${MODEL}`/`${HOST_GPU_IDS}`/`${CONFIG_DIR}` (a path the agent chose,
which records no secret span), the agent-provided base environment, the
GPU visibility variable a `set_visible_devices` spec receives ("the variable was
actually set, to *these* cards" is among the most useful things this can say),
and literal text from the spec — binary, args, `work_dir`, env keys in both
modes, env values in gateway mode. In gateway mode that text is in the gateway's
own database and the portal's spec editor renders it back to the same admins; in
file mode the report already sends binary/args/`work_dir`/env keys verbatim. Either
way, showing it exports nothing the gateway does not already hold. A spec's config-file
**content** is no part of the command at all: it is written to disk (§3.5) and
never reported here.

The mask **is** the placeholder rather than a row of bullets, and that does two
jobs: it is unmistakably not a value (so the block cannot be misread as leaking
one, including on a screen-share), and it names the variable, so the operator
knows exactly what to go and check on the host. It reveals nothing new — the
placeholder is the operator's own template text, which the spec editor already
shows them.

**There is deliberately no copy affordance, and adding one would be a
regression.** Even completely unmasked this is not a runnable command line: the
reported environment *replaces* the process environment rather than adding to it,
the port was ephemeral and is stale (or taken) by the time anyone reads it, and a
`set_visible_devices` child renumbers its GPUs from zero, so any device-numbering
argument means something else outside that environment. A copy button would
promise reproduction and hand over a broken paste. The fields are rendered as
plain selectable monospace text — argv **one argument per line**, the same shape
the spec editor demands on input — which promises nothing.

**What is retained is already masked.** Masking happens where the substitution
happens, so the plaintext resolved command exists only as the local variables
`exec.Command` is handed; the record, the frame and the gateway never hold it.
The gateway therefore does **not** re-mask — it cannot, having no provenance, and
its only options would be to mask everything (destroying the field) or to guess
by pattern (worse than not masking, because it looks like a guarantee). It clamps
sizes instead, dropping over-long entries **whole** and setting `truncated`, and
relays the rest verbatim. A command is capped at 16 KiB and **charged against the
process ring's capacity** like the output text, so §14.3's memory bound stays
true with no new number in it.

**The accepted cost, stated as a decision.** Living on a record inside the
bounded ring means a marker can be **evicted**: a generation that prints more
than the per-spec capacity loses its own opening marker, and with it the only
copy of its command. That is a real loss in the tail-a-busy-model case, accepted
in exchange for exact per-generation attribution — and it must never read as
"there was no command". The portal detects it structurally (the visible history
begins with output rather than with a marker) and says so, the same discipline as
the dropped-bytes markers and the empty-buffer notice. Later generations still
carry theirs.

No new feature flag: `runtime_logs` already gates this frame, and both halves
ship in the same agent version, so an agent that declares the name necessarily
reports the command.

### 14.8 The accepted boundary

Retention lives in the agent's memory, so **it does not survive an agent
restart**, and there is nothing to show for a server whose agent is down.
Covering that would need gateway-side retention, which means continuous
fleet-wide traffic and prompt-bearing text sitting in gateway memory — a
materially different decision, deliberately not taken here.

What the design does insist on is that the portal never lets that read as "the
process printed nothing": an agent with an empty buffer sends an empty
scrollback, and the view says the buffer is empty. Same rule as the overflow
markers.

### 14.9 Log files

Some model servers write the diagnostics that explain a failure only to a **log
file**, not to stdout or stderr: Strata's engine log names the commit-limit death
and the per-GPU free VRAM, and llama.cpp (`--log-file`), vLLM and SGLang can do
the same. A spec can therefore declare up to four log files; the agent tails each
into a **stream** of its own beside the process output, holds the text under the
rules of §14.1–§14.6, and adds the end of each file to a failed generation's
`last_error` (#430, agent 0.26.0, feature `runtime_log_files`,
[ADR-121](../09-architecture-decisions.md#adr-121--the-agent-may-read-files-the-gateway-names-under-these-rules)).
The agent honours `log_files` only while the gateway declares `runtime_log_files`
too, in file mode as well; otherwise the declaration is as absent (§7).
Nothing is inferred from `args` or a config file's content: only the explicit
field counts.

#### The declaration

`log_files: [{name, path}]`, at most four entries. The **name** is the tab label
and the stream id: `^[A-Za-z0-9._-]{1,32}$`, unique case-insensitively, and never
`process` in any case (the wire's omitted `stream` is the process output, and the
portal labels it). The **path** is 1–1024 bytes, may use the non-secret
placeholders of config-file content (`${CONFIG_DIR}`, `${PORT}`, `${MODEL}`, …) and
never `${API_TOKEN}` or `${AGENT_ENV:…}`, because a secret must never become part
of a path the agent opens or reports. It is expanded per instance, so each
instance of a replicable spec tails its own `${CONFIG_DIR}` file. The rules are
enforced three times:

- the gateway's spec PUT (`validateRuntimeSpecLogFiles`,
  `internal/portal/service_runtime.go`), the last validation in its order, which
  also refuses a control character and requires a path that starts with
  `${CONFIG_DIR}` followed by a separator or the end, or is absolute in POSIX or
  Windows form, and refuses a path that is exactly `${CONFIG_DIR}/<name>` or
  `${CONFIG_DIR}\<name>` for a `<name>` of the spec's own `config_files`
  (case-insensitively, `logFilePathIsConfigFile`), because the agent removes such a
  file before exec; it answers `400 runtime_spec.log_files_invalid` with the entry and
  the rule, **never the path**
  ([HTTP API Surface](../reference/api-surface.md)). The list is stored as opaque
  JSON in `agent_runtime_specs.log_files` (migration 118) and carried on the
  spec GET and in the agent's runtime document (`omitempty` there, so a spec
  without log files hashes as before);
- the agent's `ParseConfig` (`checkLogFiles`), whose failure is the file-mode
  parse-error code `invalid_log_files` (§8.3);
- the agent's path policy at tail time (§3.1.3, and §3.8 for a `wsl` spec), which
  alone knows `${CONFIG_DIR}` and the allowlist, plus its refusal of a
  `${CONFIG_DIR}` file named like one of the spec's config files (§3.5), which it
  marks `file_not_permitted` instead of removing that file.

The portal's spec editor (at most four rows of name and path) applies the
gateway's rules, explains the `${CONFIG_DIR}/…` form and the allowlist in its hint,
and warns, without blocking the save, when the connected agent does not declare
`runtime_log_files`. A
`log_files` change is not launch-affecting (§5.6): it applies at the next
generation start.

#### The lifecycle of one generation

`manager_log_files.go` wires the declarations into a generation N:

- **Before exec** (`startProcess`): `prepareLogFiles` resolves every declaration,
  creates the instance's `${CONFIG_DIR}` if a file lies directly in it, and
  removes each such file, or marks its name stale when that fails (§3.5). A
  refused name — by the path policy, or because it names one of the spec's config
  files (`logFileShadowsConfigFile`) — is only remembered: a log file never fails a
  start.
  `endPredecessorGraces` then ends the grace of generation N−1's tailers for the
  same names (`fileTailer.EndGrace`), so their final read starts before N runs.
- **After exec**, once the started marker is recorded: `startLogFileTailers`
  starts one tailer per accepted declaration, writing into the generation's
  sibling stream (`procLog.ForStream`), which carries the generation, the instance
  prefix and the generation's secret masker (§3.2). A refused name gets
  `file_not_permitted` on its stream (not when the exec itself fails); a stale name
  `file_stale`, and its tail starts at the end of what is there; an external path
  (one not directly in `${CONFIG_DIR}`) starts at its end as of this start, so
  earlier runs are not replayed; a `${CONFIG_DIR}` file starts at offset 0. A
  `${CONFIG_DIR}` stream therefore normally shows `file_waiting` and then
  `file_opened`.
- **At any exit**, before anything can start N+1, `onProcExited` stops every
  tailer of N first (`stopLogFileTailers`: its 2 s grace begins) and keeps them on
  the instance state until N+1 ends that grace. A superseded generation, a removed
  spec, a deleted instance state (`deleteState`) and the agent's shutdown end the
  grace at once.

**The N/N+1 residual.** `EndGrace` is not awaited, so N+1's exec does not wait for
N's last read and restart timing is unchanged. Where both generations read one
inode — an external path, or a stale `${CONFIG_DIR}` name — a few early bytes of
N+1 can therefore still reach N's stream. A `${CONFIG_DIR}` file that was removed
is fully separated: N's handle holds the unlinked file, and N's grace never adopts
the new one.

#### The tailer

One goroutine per generation and declared file (`fileTailer`,
`logfile_tailer.go`), polling every **250 ms** (`logFileTailInterval`); no
filesystem notification, for portability. Every poll **probes** the path through
the full policy (`openLogFile`, §3.1.3) instead of a plain `os.Stat`, which would
re-resolve every parent outside the `os.Root` anchor; the probe's handle is
compared with the held one (`os.SameFile`: inode and device, or file id and
volume serial) to see a rotation, and the file a rotation leaves behind the name
has passed every check before a byte of it is read.

- **Read.** The held handle is read from its offset; a size below the offset is a
  truncation (`file_truncated`, read from 0). After a rotation the old handle is
  read to its end first, then `file_rotated` and the new file from offset 0.
- **Missing.** Before the first open, a missing file is `file_waiting` once and
  is polled further; one that never appeared by the end is `file_missing`.
- **Refused.** A first open the policy refuses ends the tailer with
  `file_not_permitted`. After a successful open a refusal is retried on the next
  polls, because a rotation by `link()` + `unlink()` briefly gives the new file
  two links; three consecutive refusals (`logFileReopenRefusals`) end it, after
  the held handle was read to its end. Other open errors are retried quietly and
  logged once each, at most four (`logFileOpenErrLogs`).
- **Stop and the grace.** After `Stop`, the next poll is the **last** probe of the
  path; from then on the grace (`logFileTailGrace`, 2 s, the crash case) only
  drains the handle already held and never opens or adopts another file. In a
  crash loop the next generation recreates a `${CONFIG_DIR}` file under the same
  name; that file belongs to the next generation's tailer, never to this one.
  `EndGrace` ends the grace early with one final drain.
- **Caps.** At most **64 KiB per poll** (`logFileTickBytes`, 256 KiB/s); when more
  is waiting, the **older** excess is skipped and counted as a gap, the newest
  64 KiB are read, and reading resumes at the next line start (the partial line is
  dropped and counted too), so the lines a crashing server wrote last are kept. A
  line longer than **16 KiB** (`logFileMaxLine`) is cut: its first 16 KiB are
  written, the tailer inserts a newline, records `file_line_cut`, and discards the
  rest of that line.
- **Text.** Invalid UTF-8 becomes U+FFFD, and every control byte except `\t`, `\n`
  and `\r` is shown as `\xNN` (the ANSI ESC byte included), so nothing a terminal
  or a renderer would interpret reaches the ring. A file judged binary
  (`looksBinary`: over a window of at least 512 bytes, more than 30 % invalid UTF-8,
  NUL, DEL or control bytes that text does not use; ESC and the usual text
  controls count as text, so an ANSI-coloured UTF-8 log is text) gets
  `file_binary` and is no longer tailed for that generation. Known limits: a UTF-16
  log reads as binary, and a truncation followed by a rewrite past the old offset
  within one poll looks like an append (copytruncate's race).
- **Masking.** Every byte goes through the generation's masker in
  `procLog.Write` (§3.2). At a natural boundary (a rotation, a truncation, the end)
  the carry is resolved; at the tailer's own cuts it is discarded and counted as
  dropped, never emitted in clear.

#### Retention, the live queue and the replay

Each declared file is a ring of its own under the hard byte total of §14.3, its
gaps counted per stream; instances share each stream's ring, and a further
instance's file lines carry the same `[#k] ` prefix as its process output.
`LogStore.tail`, the source of `last_error.stderr_tail`, reads the **process
stream only**, so file text never leaks into it.

The live queue is per **(spec, stream) unit**, 64 KiB each (`logPendingBytes`),
so a file at its rate cap overflows its own queue, never the process output's.
`Drain` serves the **process units first** (round-robin among themselves), then
the file units (round-robin among themselves), at most one batch per unit and at
most 128 KiB per drain (`logDrainBudget`), the first unit of a round whatever its
size. Because `logDrainBudget > logPendingBytes` holds per unit, a unit's whole
queue always fits a fresh drain; a file can never defer or cost a byte of a
process unit, and a file unit waits only while the fleet's process output alone
sustains more than 256 KiB/s. One drain may send several batches for one spec. A
history replay stays one chunk sequence per spec (`specLog.snapshot`): the process
stream first, then the files by name, each ring's eviction gap stamped once on its
own stream's first record, and every chunk but the last flagged `scrollback_more`.

#### The gateway's half

Entries carry `stream`, omitted for the process output. On ingest
(`ingestRuntimeLog`, `internal/gateway/runtime_logs.go`) an entry whose `stream`
fails the name pattern or is `process` is dropped whole, because it cannot be
attributed and the name keys a portal tab. The file events are a closed set of
their own (`runtimeLogFileEvents`), valid only on an entry with a `stream` and
disjoint from the process set (`runtimeLogEvents`): an event outside the entry's
set degrades to a plain entry, and a file event has its text, exit code and pid
cleared, because it is a typed marker. The gateway does **not** check a stream
name against the spec's declaration (neither the ingest nor the registry knows the
runtime document); the portal shows tabs only for declared names, so an
undeclared stream is never rendered. Each subscriber counts its drops per stream,
the agent's own `dropped_bytes` included (saturating), and emits one gap entry per
lossy stream; a subscriber that sees more than 16 distinct streams
(`runtimeLogSubMaxStreams`) is resynced rather than let its map grow.

#### `last_error.log_file_tails`

When a generation fails, its `last_error` gains `log_file_tails: [{name, tail}]`:
the last at most 2048 bytes (`logFileTailBytes`, cut on a character boundary) of
each declared file's text that generation wrote, in declaration order, at most
four entries; a refused, missing, binary or empty file has none. The tails are
masked like every stream and never persisted, exactly like `stderr_tail`, and
`stderr_tail` stays process output only.

They arrive **after** the exit: `last_error` is recorded at the exit, and
`awaitLogFileTails` waits for every tailer of the generation to finish its grace,
then posts the tails to the owner (`cmdLogFileTails`). `handleLogFileTails`
attaches them only while the instance's `last_error` is still the very value that
failure recorded (pointer identity) and replaces it by a copy, so a last_error
replaced since — the next failure, a refusal, an admission wait — or cleared by a
successful start never gets another generation's tails. A portal therefore
briefly sees a `last_error` without file tails, then one with them. The
failures covered are every non-intentional exit and the failures the agent
records right **before** it kills the child for them (`noteGenerationFailure`:
the startup timeout, a relay that never listened, an RPC device-count mismatch, a
RAM bootstrap that never measured); a plain stop or a removal gets none. The
gateway clamps the list on ingest (`clampRuntimeLogFileTails`,
`internal/gateway/agent_ingest.go`): at most four entries, an invalid, duplicate or
`process` name dropped, each tail cut to its **last** 2048 bytes on a rune
boundary, kept in the volatile runtime registry only.

#### The portal

The live-log dialog keeps its instance row and adds a **source row** below it
(Process and one tab per declared file) only when the spec declares `log_files`,
for an agent without the feature too, so that its tabs can say why they are empty.
A spec without log files looks exactly as before. Each row keeps its selection
while the other changes, every opening starts on the process source, and under
All a file shows every instance's lines with their `[#k]` prefixes, the rule of
§14.2. The browser keeps one window of 4,000 entries **per stream**, so a chatty
file cannot trim the process output's view. A file tab with nothing to show says
why, in a portal-owned sentence: its latest status (under All only a status every
instance shares), an agent that lacks `runtime_log_files`, or nothing written yet.
A file-mode spec takes its log-file names from the agent's report. Text is never
rendered as HTML. The `last_error` block shows one section per `log_file_tails`
entry below the stderr tail, headed by the file name, as text
(`RuntimeLogView.tsx`, `RuntimeAdminSection.tsx`).

#### Accepted residuals

- **The N/N+1 overlap** on an external path or a stale name, above.
- **The hard-link window** of the anchored open (§3.1.3).
- **Masking catches literal occurrences only** (§3.2).
- **`wsl` specs tail only `${CONFIG_DIR}` and `/mnt/<drive>` paths**; distro-internal
  paths are refused until the `\\wsl.localhost` check is done (§3.8).
- **Not run on Windows.** The Windows open path compiles and passes `go vet`, but
  has not run on a Windows host; neither has a `wsl` spec's tail through
  `/mnt/<drive>` nor the forward-slash `${CONFIG_DIR}` inside a real Strata run
  (§3.1.3, [Risks](../11-risks-and-technical-debt.md)).

## 15. Configuration reference

Agent settings on the agent's existing precedence — flag, then environment,
then config file — except those marked **no flag form**, which resolve
environment, then file, then default; the five resource-accounting and eviction
settings at the end of the table are **env-only**: no flag, and no config-file key
either. Passing a flag the agent does not register
is a *startup error*, so that marking is load-bearing rather than editorial;
`scripts/check-docs.sh` gates it against the flags `server-agent` actually
registers, over the authoritative table in
[Configuration & Environment Variables](../reference/config-env.md).

| Setting / env var | Default | Governs |
|---|---|---|
| `runtime_source` / `OP_AGENT_RUNTIME_SOURCE` | `gateway` | `gateway` or `file` (§8). |
| `runtime_config` / `OP_AGENT_RUNTIME_CONFIG` | unset | Path to the local runtime-config JSON; required when the source is `file`. |
| `runtime_allowed_binaries` / `OP_AGENT_RUNTIME_ALLOWED_BINARIES` (**no flag form**) | empty | The binary allowlist: native absolute paths, and `wsl://<distro>/<absolute Linux path>` entries for binaries inside a WSL2 distro ([§3.8](#38-execution-modes-wsl2)). **Empty means nothing starts** (a `wsl` spec needs a `wsl://` entry for its distro). The earlier `runtime_wsl_allowed_*` settings are removed; an agent that still carries one starts and logs a warning. |
| `runtime_allowed_dirs` / `OP_AGENT_RUNTIME_ALLOWED_DIRS` (**no flag form**) | empty | Permitted work/model directories (a bare entry or a trailing `/*` both mean the subtree, §3.1.1). A spec that sets no `work_dir` runs beside its binary and is permitted regardless (§3.1); a spec that *does* set one must place it inside a permitted subtree. `wsl://<distro>/<path>` entries do the same for `wsl` specs of that distro and never affect native ones. |
| `runtime_allowed_log_dirs` / `OP_AGENT_RUNTIME_ALLOWED_LOG_DIRS` (**no flag form**) | empty | Directories, besides a spec's own `${CONFIG_DIR}`, from which the agent may tail the `log_files` a spec declares ([§3.1.3](#313-runtime_allowed_log_dirs-which-files-the-agent-may-read)). **Empty means only `${CONFIG_DIR}`** — the inverse of `runtime_allowed_dirs`, which is why that list is not reused. Same entry syntax (a bare entry or a trailing `/*` is the subtree); a relative entry is ignored with a startup warning. `wsl://<distro>/<path>` entries are accepted but permit nothing yet: a distro-internal log path is refused (§3.8). **The gateway never supplies it.** |
| `runtime_allow_binary_dirs` / `OP_AGENT_RUNTIME_ALLOW_BINARY_DIRS` (**no flag form**) | `false` | Auto-allow each allowed binary's parent directory as a `work_dir` subtree (§3.1.2). On while `runtime_allowed_dirs` is empty flips work-dir handling permissive→restrictive. |
| `runtime_wsl_exe` / `OP_AGENT_RUNTIME_WSL_EXE` (**no flag form**) | `C:\Program Files\WSL\wsl.exe` on Windows, empty elsewhere | The `wsl.exe` a `wsl` spec is launched through ([§3.8](#38-execution-modes-wsl2)). **Empty means no `wsl` spec starts.** |
| `runtime_wsl_user` / `OP_AGENT_RUNTIME_WSL_USER` (**no flag form**) | empty | The Linux user every `wsl.exe` call runs as (`-u`). `root` and UID 0 are refused. **Empty means no `wsl` spec starts.** |
| `runtime_allow_installed_binaries` / `OP_AGENT_RUNTIME_ALLOW_INSTALLED_BINARIES` (**no flag form**) | `false` | Lets a declared entry point of a package this agent installed through a verified copy job start without an allowlist entry, natively or (`wsl://`) in a WSL install root's distro, while its package verifies against the install ledger ([§3.1.4](#314-runtime_allow_installed_binaries-installed-binaries-under-the-local-opt-in), [§3.8](#38-execution-modes-wsl2)). Operator-only. |
| `install_allow_scripts` / `OP_AGENT_INSTALL_ALLOW_SCRIPTS` (**no flag form**) | `false` | Lets a binary package's `sh` install script run at its final path, natively (never on Windows, never as uid 0) and in a WSL install root as `runtime_wsl_user` ([Storage Servers §20](storage-servers.md#20-install-packages-descriptor-scripts-and-snapshots)). Operator-only. |
| `install_script_timeout` / `OP_AGENT_INSTALL_SCRIPT_TIMEOUT` (**no flag form**) | `2h` | Upper bound for one install script (`1m` to `24h`, anything else is a startup error). |
| `install_wsl_roots` / `OP_AGENT_INSTALL_WSL_ROOTS` (**no flag form**) | empty | One install root per WSL distro, `wsl://<distro>/<path>`, reported as copy target `wsl:<distro>` ([§3.8](#38-execution-modes-wsl2)). Needs `runtime_wsl_exe`, a non-root `runtime_wsl_user`, a native install directory and a helper per distro. |
| `install_wsl_helpers` / `OP_AGENT_INSTALL_WSL_HELPERS` (**no flag form**) | empty | The install helper per WSL install root's distro: the static Linux build of this agent inside the distro (§3.8). |
| `mirror_dir` / `OP_AGENT_MIRROR_DIR` (**no flag form**) | empty | The storage mirror's store; set, the storage server serves the mirror and declares `mirror_serve`. Needs a storage directory, absolute, must not overlap a storage or install directory ([Storage Mirror §2](storage-mirror.md#2-local-hard-switches)). |
| `mirror_allow_internet` / `OP_AGENT_MIRROR_ALLOW_INTERNET` (**no flag form**) | `false` | The local hard switch for the mirror's upstream fetches; effective internet is this **and** the portal's setting. Operator-only. |
| `mirror_max_bytes` / `OP_AGENT_MIRROR_MAX_BYTES` (**no flag form**) | `0` | Local size cap of the mirror store; the smaller of it and the portal's cap applies, `0` means none. |
| `mirror_tool_uv` / `OP_AGENT_MIRROR_TOOL_UV` (**no flag form**) | empty | Absolute path of `uv` for pypi prefill; empty fails pypi prefill entries. |
| `mirror_client` / `OP_AGENT_MIRROR_CLIENT` (**no flag form**) | `false` | The local opt-in for the mirror client: the forwarder, the client configuration and the `mirror_client` declaration. Operator-only. |
| `mirror_client_port` / `OP_AGENT_MIRROR_CLIENT_PORT` (**no flag form**) | `7480` | The forwarder's port on loopback (and on `docker0` with container access), `1024`..`65535`. |
| `runtime_cache` / `OP_AGENT_RUNTIME_CACHE` | next to the binary | Path to the persisted last-good runtime-config document. |
| `config_files_dir` / `OP_AGENT_CONFIG_FILES_DIR` | `server-agent-config-files` next to the binary | Base directory the agent writes spec config files under, one `<spec-id>/` subdirectory each; `${CONFIG_DIR}` resolves to it ([§3.5](#35-config-files-the-agent-writes-before-it-launches-the-child)). A relative config-file value resolves beside that file. **The gateway never supplies it.** |
| `runtime_router_bind` / `OP_AGENT_RUNTIME_ROUTER_BIND` | empty | Router bind host (§4.6). Empty derives the mesh identity, else all interfaces with a warning. **The gateway supplies only the port.** |
| `runtime_log_buffer_bytes` / `OP_AGENT_RUNTIME_LOG_BUFFER_BYTES` (**no flag form**) | 1 MiB | Managed-process output retained per spec, and the upper limit of each of its log-file rings ([§14.3](#143-the-memory-bound-is-the-operators-to-set)). Below 64 KiB is raised to it. |
| `runtime_log_buffer_total_bytes` / `OP_AGENT_RUNTIME_LOG_BUFFER_TOTAL_BYTES` (**no flag form**) | 16 MiB | A hard byte ceiling on that retention across every ring of every spec, log files included; raised to at least the per-spec size plus 4 × 64 KiB, and a log-file ring shrinks below the per-spec size only when one spec's rings would not fit it ([§14.3](#143-the-memory-bound-is-the-operators-to-set)). |
| `OP_AGENT_VRAM_HEADROOM_MB` (**no flag form**, env-only) | `0` | MB held back from each **auto-detected** per-GPU VRAM budget, for the driver, a display or another tenant; never applied to a budget the operator set ([§5.1](#51-the-per-gpu-data-model), [ADR-083](../09-architecture-decisions.md#adr-083--resource-accounting-is-on-by-default-vram-budgets-auto-detect-from-device-totals-and-an-operator-budget-overrides)). `0` is a real value; a negative or malformed one falls back to `0`. |
| `OP_AGENT_HOST_RAM_RESERVE_MB` (**no flag form**, env-only) | `2048` | Host RAM held back from the host-RAM admission pool (`MemAvailable` + what managed processes hold − this), room for the OS, the agent and whatever else shares the host ([§5.2](#52-the-three-gates), [ADR-085](../09-architecture-decisions.md#adr-085--ram-is-a-co-equal-host-scoped-admission-axis-one-host-wide-pool-on-live-available-memory)). `0` is a real value (reserve nothing); a negative or malformed one falls back to the default. |
| `OP_AGENT_RAM_BOOTSTRAP_GUESS_MB` (**no flag form**, env-only) | `4096` | Conservative host RAM charged to a spec of unknown RAM demand on its first start, until it is measured ([§5.3](#53-unknown-vram-resolves-itself-by-measurement), [ADR-086](../09-architecture-decisions.md#adr-086--cold-start-bootstrap-measure-first-safely-with-a-guarded-ram-start-a-one-shot-vram-eviction-and-a-bounded-failure-path)). Errs high on purpose; `0` turns the charge off (not the bootstrap interlock); a negative or malformed value falls back to the default. Raise it for a RAM-heavy model whose demand is not yet declared. |
| `OP_AGENT_WSL_RAM_RESERVE_MB` (**no flag form**, env-only) | `1024` | RAM held back from the WSL VM's own admission pool (the VM's `MemAvailable` + what the agent's scopes held in the same sample − this), which a `wsl` spec must fit besides the host pool ([§3.8](#38-execution-modes-wsl2)). `0` is a real value; a negative or malformed one falls back to the default. |
| `OP_AGENT_EVICTION_GRACE_SECONDS` (**no flag form**, env-only) | `30` | Seconds after a managed model was last used during which it is never an eviction victim, so a bursty pipeline (a voice chat's speech models, idle between turns) is not broken by a start that needs the room; a start that could only be made room for by evicting one waits, and is woken when the window expires ([§5.4](#54-eviction-queueing-and-drain), [ADR-089](../09-architecture-decisions.md#adr-089--eviction-is-role-aware-and-grace-protected-and-co-residency-rides-the-unchanged-wire-list-so-an-older-agent-stays-correct)). `0` turns the window off (an idle model is evictable at once); a negative, fractional, malformed or above-`86400` value falls back to the default. |

Gateway-side knobs are per-server and per-spec database columns, not environment
variables — apart from the two that derive a replicable spec's pushed idle timeout,
`OP_AI_GATEWAY_INSTANCE_IDLE_FACTOR` and `OP_AI_GATEWAY_INSTANCE_IDLE_FLOOR_SECONDS`
([§11.11](#1111-instances-in-the-portal-and-the-effective-idle-timeout)), and the
scaler's `OP_AI_GATEWAY_INSTANCE_SCALE_COOLDOWN_SECONDS`: `ai_servers.runtime_max_processes`,
`ai_servers.managed_runtime_only`, `ai_server_gpu_budgets.budget_mb`, the per-spec
timeouts, and the per-spec `ram_estimate_mb` (the operator's RAM floor). See [Data Model](../reference/data-model.md).

The full variable list is in
[Configuration & Environment Variables](../reference/config-env.md); the
mechanics of the generated agent config document are in
[Configuration](configuration.md).

## Related chapters

- [API Compatibility & Inference](compatibility-and-inference.md) — the timeout
  landscape §2 and §12 depend on, and the streaming paths heartbeats do and do
  not help.
- [Security, Authentication & Authorization](security-auth-rbac.md) — the RBAC
  rule for runtime writes, the token-derived-server rule for agent endpoints,
  and the report redaction chain.
- [Persistence](persistence.md) — migrations 65–68, the runtime tables, and the
  memory-vs-SQL conformance obligations.
- [Telemetry, Usage Analytics & Observability](telemetry-usage-observability.md)
  — the `capabilities` and `runtimes` sample keys and the status registry.
- [Networking & Mesh (NetBird)](networking-mesh.md) — the dual-mux registration
  of the three new agent endpoints and the `netbird_only` gate.
- [Routing & Model Selection](routing-and-model-selection.md) — `server_agent`
  as an application type and the provider dispatch it needs.
- [Theming & Internationalization](theming-and-i18n.md) — the three-colour status
  constraint the state badges live under.
- [HTTP API Surface](../reference/api-surface.md) and
  [Data Model](../reference/data-model.md) — the wire contracts and the schema.
- [Architecture Decisions](../09-architecture-decisions.md) — ADR-024 to
  ADR-029, ADR-031 to ADR-036, ADR-087 to ADR-089 (the co-residency mode,
  the derived role and role-aware eviction), ADR-090 to ADR-093 (model
  instances: addressing, burst admission, the scaler, the audio benchmark), and
  ADR-101 (the WSL2 execution mode), ADR-121 (the agent reads the log files a
  spec names, under its own rules), and ADR-122 (mixed NVIDIA + AMD hosts: GPU
  keys, DRM-fdinfo measurement, per-spec visibility, the Vulkan mapping and
  same-host RPC members).
