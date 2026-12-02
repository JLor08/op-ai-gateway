# gateway-connect — client setup tool as a Go executable

Status: draft for review · Branch: `feat/gateway-connect`

## Intent and why

Colleagues who hold an API token for this gateway should be able to connect
their local AI clients to it **without installing Python** and **without typing
the gateway URL**. Today this is done with two Python script packages
(reference copies under `docs/superpowers/reference/`):

- `claude-gateway-setup`: `setup_desktop_gateway.py`, `update_desktop_gateway_models.py`
  (Claude Desktop), `setup_cli_gateway.py`, `update_cli_gateway_models.py`
  (Claude Code CLI), plus tests and a detailed README.
- `codex-gateway-setup`: `setup_gateway.py`, `update_model_catalog.py`
  (Codex app **and** Codex CLI — both read the same `CODEX_HOME/config.toml`),
  plus tests and README.

They are replaced by one cross-compiled Go program, `gateway-connect`, that the
portal offers for download in a new area of the **API-Tokens** view — the same
way the server-agent is offered today. More client applications will be added
later, so the program is structured around pluggable targets.

## Goals

- Behaviour parity with the four Python flows: setup, switch gateway on/off
  (back to the normal Claude / OpenAI account), update model list, `--dry-run`,
  backups + atomic writes + rollback, concurrent-edit detection, URL
  normalisation and validation (HTTPS except loopback, no userinfo/query/fragment,
  no redirect following), domain-derived provider/profile names, private file
  permissions (0600 POSIX; Windows ACL via `icacls` as the Codex script does).
  The READMEs are the behavioural spec; the Python code is the reference
  implementation; the Python tests are the test inventory to port.
- Targets in v1: `claude-desktop`, `claude-code` (CLI), `codex` (app + CLI share
  one config). Every target gets `setup`, `on`, `off`, `update`; `status` is
  global. For `claude-desktop` and `codex` this is parity with the reference.
  For `claude-code` the switch is **new behaviour** (user decision), designed
  below. The `Target` interface still lets a future target declare an action
  unsupported, so the menu can hide it.
- **URL pre-filled** from a downloaded config file (see below); prompting for the
  URL only when no config file and no `--url` is present.
- **Token entry with visual feedback**: every typed character echoes as `*`,
  Backspace removes one, Enter confirms, Ctrl+C aborts cleanly, pasting works.
  The token never appears on screen, in argv, in logs, or in the config file.
  If the terminal cannot do raw mode, abort (as the Python scripts do) instead of
  falling back to visible input.
- Before writing anything, the token is validated with a `GET` on the model
  endpoint(s); a 401/403 gives a clear "token rejected" message.
- Interactive menu when started without arguments (so it also works when started
  by double-click on Windows): choose application → choose action. Subcommands
  for scripted use: `gateway-connect <target> <action> [flags]`.
- German user-facing text (the colleagues and the Python originals are German).
  English for code, comments, repo docs.

## Non-goals

- No change to gateway token semantics; the tool never writes portal/token
  settings (same as the scripts).
- No login/logout of Claude/OpenAI accounts; no edits to `auth.json`, keychain,
  shell startup files.
- No background service / auto-update / scheduled sync.
- No code signing / notarisation (user decision: no Apple Developer account).
  macOS friction is handled by the download path instead — see "macOS
  Gatekeeper" below.
- No re-implementation of TOML editing for Codex.

## Anti-goals (would make it a failure even if it "works")

- The token leaking into the downloaded config, URLs, argv, console output or
  error messages.
- Destroying unrelated user settings (other profiles, plugins, other providers,
  TOML comments).
- Patching bytes into the binary at download time (breaks the ad-hoc code
  signature Go places on darwin/arm64 binaries and the manifest SHA-256).

## Approaches considered

- **A — URL embedded at build time (`-ldflags -X`).** Single file, no config.
  Rejected by the user: one generic binary is preferred.
- **B — one generic binary, URL supplied separately.** *Chosen*, with the user's
  refinement: the portal also offers a small **config file containing the URL**,
  downloaded next to the binary, so nobody types the URL. The portal additionally
  shows ready-made terminal commands (curl / PowerShell) that fetch both files.
- **Rejected — patching the URL into the binary on download** (signature/checksum
  breakage, see anti-goals).

## Design

### Go module and layout

New top-level Go module `gateway-connect/` (sibling of `server-agent/`), its own
`go.mod`, `go 1.26`, minimal deps (`golang.org/x/term`, `golang.org/x/sys` for
Windows if needed). Wired into the root `Makefile` lint/fmt/test targets and CI
the same way `server-agent` is.

Proposed packages:

- `main.go` — flag parsing, menu, dispatch.
- `internal/connectcfg` — locate + parse the config file; URL precedence.
- `internal/prompt` — masked token input, menu prompts, yes/no.
- `internal/gatewayapi` — HTTP client for `/v1/models` and
  `/anthropic/v1/models` (bearer / x-api-key, timeout, no redirects).
- `internal/fsx` — snapshot/compare, private atomic write, backup dir +
  `state.json`/`restore-info.json`, rollback, Windows ACL.
- `internal/target` — `Target` interface + registry.
- `internal/target/claudedesktop`, `internal/target/claudecode`,
  `internal/target/codex` — one package per application.

`Target` interface (sketch):

```go
type Target interface {
    ID() string            // "claude-desktop"
    Title() string         // "Claude Desktop"
    Detect(env Env) Status // installed? gateway configured? active?
    Setup(ctx, env Env, conn Connection, opts SetupOptions) (Result, error)
    Switch(ctx, env Env, on bool, dryRun bool) (Result, error)
    Update(ctx, env Env, dryRun bool) (Result, error)
}
```

Adding an application later = one new package + one registry line.

### Config file (`gateway-connect.json`)

```json
{
  "schema": 1,
  "gateway_url": "https://gateway.example",
  "auth_scheme": "bearer"
}
```

- Served by the backend; contains **no token, no user identity**.
- URL source (*design call*): `config.PublicURL` when it was explicitly
  configured and passes the tool's own URL rules (HTTPS, or HTTP on loopback);
  otherwise the request origin (`requestOrigin(r)`, the address the colleague
  used to reach the portal — demonstrably reachable from their machine). The
  shipped default `http://localhost:8080` counts as "not configured". If neither
  candidate passes, the endpoint returns an error and the portal section shows a
  notice instead of the config button; the program itself still works with
  `--url` or the prompt.
- NetBird (*design call*): the `NetbirdAgentDownloadOnly` switch is about
  server-agents and does **not** gate these downloads, and the config never
  carries the mesh URL. Colleagues' clients talk to the normal API address, so
  the tool and its config are reachable wherever the API is.
- Lookup order: `--config PATH` → `gateway-connect.json` next to the executable
  (resolved via `os.Executable`, symlinks evaluated) → in the current directory.
- URL precedence: `--url` → config file → interactive prompt.
- URL is still normalised/validated by the same rules as the scripts; the file is
  untrusted input.

### Backend

Reuse the agent-binary pattern (`internal/gateway/agent_binaries.go`):

- Builder: the existing `agent-builder` image additionally copies
  `gateway-connect/` and builds it for the same six targets into a sub-directory
  (e.g. `/agents/connect/`) with its own `manifest.json` (same schema). Same
  `BUILD_AGENTS` gate. Binary name `gateway-connect` / `gateway-connect.exe`.
  `VERSION` from a `Version` constant in the module, embedded via `-ldflags -X`.
- Portal (session, scope `gateway:use`):
  - `GET /api/portal/connect-binaries` → manifest + gateway URL.
  - `GET /api/portal/connect-binaries/<os-arch>` → binary (whitelist, as agent).
  - `GET /api/portal/connect-binaries/config` → `gateway-connect.json`.
- Terminal download (for curl/PowerShell, which avoids the macOS quarantine flag):
  same three resources under an API-token-authenticated route
  (`Authorization: Bearer <API token>`), mirroring
  `/api/agent/v1/download/`. Route name and exact auth check: builder's call,
  but it must accept a normal API token of the caller, not only agent tokens.
- Shared serving code between agent and connect binaries is refactored rather
  than duplicated.

### Portal (frontend)

New section in the API-Tokens view ("Anwendungen anbinden"):

- Short explanation, version, build date.
- OS/arch detected from the browser pre-selects the matching download; all six
  are listed.
- Buttons: download program, download `gateway-connect.json`.
- Per-OS copyable commands: macOS/Linux `curl … -o gateway-connect && chmod +x`
  plus config; Windows PowerShell `Invoke-WebRequest …`; token placeholder, never
  a real token (the portal does not have the plaintext).
- Hint texts: macOS Gatekeeper (browser downloads are quarantined → use the
  terminal command or right-click → Öffnen), Windows SmartScreen ("Weitere
  Informationen → Trotzdem ausführen"), quit the application before setup.
- Empty state when binaries are not built (like the agent section).
- i18n de + en.

### macOS Gatekeeper (applies to gateway-connect **and** server-agent)

Browsers set the `com.apple.quarantine` attribute; Gatekeeper then rejects a
binary that is not Developer-ID-signed and notarised (Go's automatic ad-hoc
signature does not count), and since macOS 15 the right-click → Öffnen bypass is
gone (only System Settings → Datenschutz & Sicherheit → „Dennoch öffnen“).
`curl` sets no quarantine attribute. Without an Apple Developer account:

- For macOS the portal leads with the `curl` command (pre-selected tab), the
  browser button stays secondary.
- A hint names „Dennoch öffnen“ and `xattr -d com.apple.quarantine <datei>`.
- The same hint and ordering are added to the existing server-agent download
  section (`AgentTokenSection.tsx`), which already has curl commands.
- Signing stays a later option (rcodesign in the builder) if an account appears.

### CLI surface

```
gateway-connect                         # interactive menu
gateway-connect status
gateway-connect claude-desktop setup|on|off|update [--dry-run]
gateway-connect claude-code    setup|update [--from-desktop] [--dry-run]
gateway-connect codex          setup|on|off|update [--dry-run]
global: --url URL  --config PATH  --timeout SECONDS  --version  --help
```

Target-specific flags of the Python scripts are kept where they are useful
(`--config-library`, `--settings`, `--codex-home`, `--codex`, `--provider`,
`--model`, `--auth-scheme`, `--backup-dir`), documented under `--help`, not in the
menu.

### Per-target notes (parity anchors)

- **Claude Desktop**: config library paths per OS (`Claude-3p/configLibrary`,
  Windows Local vs Roaming rule, `CLAUDE_USER_DATA_DIR`), `_meta.json`
  `appliedId`, profile creation, `deploymentMode` 1p/3p,
  `deploymentDisplayName`, `builtinBrowserEnabled`, `modelDiscoveryEnabled`,
  manifest `~/.claude/desktop-gateway-models.json`, model list from
  `/anthropic/v1/models` with `original_model_id`, enrichment from `/v1/models`,
  ordering, `Loaded`/`MTP` label rules, `labelOverride` preserved.
- **Claude Code CLI**: `settings.json` (`CLAUDE_CONFIG_DIR`), `env`
  `ANTHROPIC_BASE_URL` + `ANTHROPIC_AUTH_TOKEN`/`ANTHROPIC_API_KEY`,
  `modelPicker.options` with `replaceBuiltInOptions`, `ANTHROPIC_DEFAULT_MODEL`,
  family/helper mappings, `--from-desktop`, embedded Anthropic reference
  descriptions (ported as embedded data, same reference date).
- **Claude Code CLI — on/off (new, no reference).** Modelled on the Codex
  switch semantics:
  - *Managed keys* are exactly what setup writes: `env.ANTHROPIC_BASE_URL`,
    `env.ANTHROPIC_AUTH_TOKEN`, `env.ANTHROPIC_API_KEY`, `env.ANTHROPIC_MODEL`,
    `env.ANTHROPIC_DEFAULT_MODEL`, `env.ANTHROPIC_DEFAULT_{OPUS,SONNET,HAIKU,FABLE}_MODEL`,
    `env.ANTHROPIC_SMALL_FAST_MODEL`, top-level `model`, `modelPicker`.
    Everything else in `settings.json` is never touched by a switch.
  - A state file `gateway-switch-state.json` next to `settings.json` keeps the
    values of the managed keys for both modes (key absent ≠ key empty).
    Because `off` removes the token from `settings.json`, the gateway mode's
    values in this file **include the token**; it gets the same private
    permissions (0600 / Windows ACL) as `settings.json` and is named in the
    "do not share" warnings. *Design call.*
  - First setup records the account-mode values before writing. `off` saves the
    current gateway values, then restores the account values (keys that were
    absent are removed). `on` saves the current account values, then restores
    the gateway values. Neither sends a request to the gateway.
  - A CLI set up before this tool existed (no state file): the first `off`
    stores the active gateway values and removes the managed keys, as the Codex
    script does for its legacy case.
  - `update` while off refreshes the stored gateway values (model list,
    defaults) without switching; while on it behaves like the reference.
  - Desktop and CLI switch independently (same as the reference); the menu
    may offer both in one step, as separate actions with separate backups.
- **Codex**: locate the native Codex binary (Windows app bin dirs incl. version
  subdirs and `.staging-*` skip, Program Files, Store packages via PowerShell
  `Get-AppxPackage` with 10 s timeout, PATH; macOS PATH/Applications), reject
  `.cmd`/`.bat`; drive `codex app-server --stdio` (`config/read`,
  `config/batchWrite`) and `debug models --bundled`/`debug models`; catalog build
  and ordering; `gateway-switch-state.json`; staged validation in a private temp
  `CODEX_HOME`; Qwen 3.8 reasoning levels; vision mapping.

## Constraints

- `CGO_ENABLED=0`, cross-compiled for linux/darwin/windows × amd64/arm64 in the
  existing pinned builder image (Go 1.26.5 pin rationale applies).
- golangci-lint (gofumpt, gocritic) per module; archtest allowlists if new
  packages are covered by them; Sonar new-code gate.
- No local host names / personal data in repo text.
- Branch-local docs under `docs/superpowers/` are removed before the PR; durable
  content goes into `docs/architecture/` (building-block view, deployment view,
  an ADR for "generic binary + config file").

## Delivery

**One pull request** (user decision), built in internal phases on the branch:

1. Module skeleton, shared packages (config file, masked prompt, HTTP client,
   fsx), CI/lint wiring.
2. `claude-desktop` and `claude-code` targets (incl. CLI on/off).
3. `codex` target.
4. Builder, backend routes, portal section.
5. `docs/architecture/` updates + ADR, removal of `docs/superpowers/`.

## Testing

- Port the Python test inventory to Go table tests with `t.TempDir()` and
  `httptest` servers and synthetic tokens.
- Masked input: unit-test the line-editing logic against a fake terminal
  (byte stream in, rendered output + result out).
- Codex integration tests run only when a native Codex binary is found (skip
  otherwise), like the Python tests.
- Backend: handler tests for list/binary/config/terminal routes, auth, whitelist.
- Frontend: vitest for the new section (OS pre-selection, commands, empty state).
- Manual: real setup on macOS against a dev gateway for all three targets.
  Windows native test is a known gap (as for the scripts).

## Risks

- Unsigned binaries: Gatekeeper/SmartScreen friction (mitigated by terminal
  commands and hints; signing is a later option).
- Client config formats are undocumented and move with app versions; the
  reference versions in the READMEs stay the parity baseline.
- Large port (≈2,400 lines of Python logic): phased delivery recommended.

## Left to the builder

Exact package split, refactor shape of the shared binary-serving code, route
name of the token-authenticated download, menu wording details, how much of the
Python test inventory maps 1:1 vs. is consolidated.
