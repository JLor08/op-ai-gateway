# gateway-connect Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Replace the Claude/Codex Python setup scripts with one cross-compiled Go program, `gateway-connect`, offered for download (with a URL config file) in the portal's API-Tokens view.

**Architecture:** New top-level Go module `gateway-connect/` with shared packages (URL rules, config file, masked prompt, gateway HTTP client, transactional file writes) and one package per client application behind a `target.Target` interface. The existing agent-builder cross-compiles it next to the server-agent; the backend serves binaries and a generated `gateway-connect.json` via portal-session and API-token routes; a new portal section offers them, curl-first on macOS.

**Tech Stack:** Go 1.26 (`golang.org/x/term`, `golang.org/x/net/idna`), backend Go module `gateway/backend`, React/TypeScript/MUI portal (`gateway/frontend`), POSIX sh builder script.

**Spec:** `docs/superpowers/specs/2026-12-02-gateway-connect-design.md`

**Parity reference (behavioural spec for the ports):**
`docs/superpowers/reference/claude-gateway-setup/` and
`docs/superpowers/reference/codex-gateway-setup/` (READMEs + scripts + tests).
Below, `CD/` = `claude-gateway-setup/scripts/`, `CX/` = `codex-gateway-setup/scripts/`.
"Port X" means: same inputs accepted/rejected, same files and keys written, same
German messages (wording may be tightened, meaning not changed), same
idempotence/backup/rollback behaviour. Read the referenced Python lines before
writing the Go function.

## Global Constraints

- Module path `op-ai-gateway-connect`, directory `gateway-connect/`, `go 1.26`, `CGO_ENABLED=0`.
- Targets built: linux/darwin/windows × amd64/arm64; binary names `gateway-connect-<os>-<arch>[.exe]`.
- Every new Go/TS/sh file starts with the SPDX header used repo-wide (`AGPL-3.0-only`, `Copyright (C) 2026 OnPrem AI Gateway contributors`).
- User-facing program text German; code, comments, repo docs, commit messages English.
- Token never in argv, stdout/stderr, logs, error messages, URLs, or `gateway-connect.json`.
- HTTP only for loopback hosts; reject userinfo, query, fragment; never follow redirects.
- Private files: mode `0600` (dirs `0700`) on POSIX; Windows ACL current-user SID + `S-1-5-18`, inheritance removed (port `CX/setup_gateway.py:224-246`).
- `gateway-connect.json` schema exactly `{"schema":1,"gateway_url":"<root>","auth_scheme":"bearer"}`.
- Config lookup order: `--config PATH` → next to the executable (`os.Executable` + `filepath.EvalSymlinks`) → current directory. URL precedence: `--url` → config → prompt.
- golangci-lint per module (`golangci-lint fmt --diff` + `golangci-lint run`, repo `.golangci.yml`) must be clean; frontend `npm run format:check`, `lint`, `build`, `test` clean.
- No local host names or personal data in any committed text.
- `docs/implementation-status.md` updated after each task (branch-local).

## Review Focus

1. **Settings file with comments or BOM / non-object JSON** (`settings.json`, desktop profile): the user expects a clear German error and no write, never a silently reformatted or truncated file. → Task 9 `TestUpdateRejectsNonObjectOrBOMSettingsWithoutWriting`, Task 10 same for CLI.
2. **Ctrl+C or closed stdin during the token prompt**: terminal must be restored (echo back on), nothing written, exit code 130. → Task 4 `TestTokenRestoresTerminalOnAbort`, Task 7 `TestRunAbortDuringTokenExitsWith130AndWritesNothing`.
3. **Config file next to a symlinked binary / binary started from another directory** (double-click, PATH): config next to the *real* executable is found. → Task 3 `TestLocateFollowsExecutableSymlink`.
4. **Gateway answers 401/403 on setup**: user sees "Token wurde vom Gateway abgelehnt", gets re-prompted (interactive, max 3 tries), no file touched. → Task 7 `TestRunRepromptsTokenOnUnauthorized`.
5. **Windows paths with spaces/Unicode and `%LOCALAPPDATA%` unset**: paths resolve per the reference rules, no panic. → Task 9 ports `test_windows_uses_localappdata_with_spaces_and_unicode` and `test_windows_without_env_uses_current_users_appdata`; Task 12 ports the Windows locate tests.

---

### Task 1: Module skeleton and repo wiring

**Files:**
- Create: `gateway-connect/go.mod`, `gateway-connect/main.go`, `gateway-connect/internal/version/version.go`, `gateway-connect/internal/version/version_test.go`, `gateway-connect/README.md`
- Modify: `Makefile` (fmt, lint-go, lint-fix, test-go), `.github/workflows/ci.yml` (Go job), `scripts/git-hooks/pre-commit:29`, `scripts/sonar/sonar.sh` (coverage step ~489), `sonar-project.properties` (`sonar.sources`, `sonar.tests`, `sonar.go.coverage.reportPaths`), `.gitignore` if `coverage.out` is not already ignored generically, `AGENTS.md` (Repository Layout, toolchain line), `docs/implementation-status.md` (create)

**Interfaces:**
- Produces: `version.Version` (`const Version = "0.1.0"`, single line matching `sed -n 's/.*Version = "\(.*\)".*/\1/p'`).

- [ ] **Step 1:** Create `go.mod` (`module op-ai-gateway-connect`, `go 1.26`), `version.go`, and `version_test.go` with `TestVersionIsSemver` (regexp `^\d+\.\d+\.\d+$`).
- [ ] **Step 2:** `main.go`: for now prints `gateway-connect <Version>` on `--version`, exit 0; otherwise exit 2. (Replaced in Task 7.)
- [ ] **Step 3:** Run `cd gateway-connect && go test ./... && golangci-lint fmt --diff && golangci-lint run` — expect PASS/clean.
- [ ] **Step 4:** Add `gateway-connect` to every place `server-agent` is iterated: Makefile fmt/lint-go/lint-fix/test-go, CI step "Format check + lint + test (gateway-connect)" (copy of the server-agent step, `working-directory: gateway-connect`), pre-commit module loop, sonar coverage run + properties. Rename the CI job title to `Go (backend + agent + connect)`.
- [ ] **Step 5:** Run `make lint-go test-go` from repo root — expect success for all three modules.
- [ ] **Step 6:** Create `docs/implementation-status.md` (task list of this plan, Task 1 done). Commit `build: add gateway-connect Go module skeleton and CI wiring`.

### Task 2: URL rules and domain names (`internal/gwurl`)

**Files:**
- Create: `gateway-connect/internal/gwurl/gwurl.go`, `gwurl_test.go`

**Interfaces:**
- Produces:
  - `func ClaudeRoot(raw string) (string, error)` — port `CD/setup_desktop_gateway.py:58-79` (`normalize_gateway_url`, incl. its port/loopback checks).
  - `func CodexBase(raw string) (string, error)` — port `CX/setup_gateway.py:125-157` (`normalize_base_url`); `CodexBase("https://gateway.example") == "https://gateway.example/v1"`.
  - `func ClaudeDisplayName(root string) string` — port `CD/setup_desktop_gateway.py:33-47` (punycode, `gateway_` prefix on leading digit, >60 chars truncated + stable short hash exactly as reference).
  - `func CodexProviderName(base string) string` — port `CX/setup_gateway.py:171-180` (incl. reserved-ID prefix).
  - Errors are `*Error{Msg string}` with the reference's German messages; `Error()` returns `Msg`.

- [ ] **Step 1:** Port as table tests: `test_url_normalization_preserves_custom_prefix`, `test_url_rejects_credentials_cleartext_remote_and_invalid_ports`, `test_domain_names_are_compatible_and_fit_the_desktop_limit` (CD), `test_normalizes_root_version_and_models_urls`, `test_rejects_credentials_query_fragments_and_nonlocal_http`, `test_provider_name_is_a_compatible_domain_instead_of_a_generic_or_stale_label` (CX). Go names: `Test` + CamelCase of the Python name without `test_` (rule for every ported test in this plan). Copy every literal input/expected pair from the Python tests.
- [ ] **Step 2:** `go test ./internal/gwurl/` — FAIL (undefined).
- [ ] **Step 3:** Implement with `net/url`, `net/netip` (loopback: `localhost`, `127.0.0.0/8`, `::1`), `golang.org/x/net/idna` (`idna.Lookup.ToASCII`).
- [ ] **Step 4:** `go test ./internal/gwurl/` — PASS. Commit `feat(connect): URL normalisation and domain-derived names`.

### Task 3: Config file (`internal/connectcfg`)

**Files:**
- Create: `gateway-connect/internal/connectcfg/connectcfg.go`, `connectcfg_test.go`

**Interfaces:**
- Produces:
  - `const FileName = "gateway-connect.json"`
  - `type File struct { Schema int \`json:"schema"\`; GatewayURL string \`json:"gateway_url"\`; AuthScheme string \`json:"auth_scheme"\` }`
  - `func Locate(explicit, exePath, cwd string) (path string, found bool, err error)` — explicit path missing → error `Konfigurationsdatei nicht gefunden: <path>`; `exePath` symlinks evaluated, then `dir(exe)/FileName`, then `cwd/FileName`.
  - `func Load(path string) (File, error)` — `schema` must be `1`; `gateway_url` non-empty; `auth_scheme` `""`→`"bearer"`, else must be `bearer`|`x-api-key`; unknown fields ignored; max file size 64 KiB.
  - `func ResolveURL(flagURL string, f *File, ask func() (string, error)) (string, error)` — precedence flag → `f.GatewayURL` → `ask()`.

- [ ] **Step 1:** Tests: `TestLocateExplicitMissingIsError`, `TestLocatePrefersExecutableDirOverCwd`, `TestLocateFollowsExecutableSymlink` (symlink in dir A → binary in dir B with config in B → found B), `TestLocateNotFound`, `TestLoadDefaultsAuthSchemeToBearer`, `TestLoadRejectsUnknownSchemaEmptyURLAndBadScheme`, `TestResolveURLPrecedence` (flag wins; file second; ask only called when both empty).
- [ ] **Step 2:** Run — FAIL. **Step 3:** Implement. **Step 4:** Run — PASS. Commit `feat(connect): gateway-connect.json lookup and URL precedence`.

### Task 4: Prompts with masked token input (`internal/prompt`)

**Files:**
- Create: `gateway-connect/internal/prompt/prompt.go`, `masked.go`, `prompt_test.go`

**Interfaces:**
- Produces:
  - `var ErrAborted = errors.New("Abgebrochen.")`, `var ErrNoTerminal = errors.New("Das Terminal erlaubt keine verdeckte Eingabe. Bitte in einem interaktiven Terminal starten.")`
  - `type Prompter struct { In *bufio.Reader; Out io.Writer; MakeRaw func() (restore func() error, err error) }` — `MakeRaw == nil` means "not a terminal".
  - `func NewStdio() Prompter` — `In: bufio.NewReader(os.Stdin)`, `Out: os.Stdout`, `MakeRaw` via `term.IsTerminal(int(os.Stdin.Fd()))` + `term.MakeRaw`/`term.Restore` (nil when not a terminal).
  - `func ReadMasked(in io.ByteReader, out io.Writer) (string, error)` — pure line editor.
  - `func (p Prompter) Token(label string) (string, error)` — prints label, raw mode, `ReadMasked(p.In, p.Out)`, always restores (also on error/panic via defer); `MakeRaw == nil` → `ErrNoTerminal` **before** printing anything readable.
  - `func (p Prompter) Line(label string) (string, error)` — trimmed line; EOF → `ErrAborted`.
  - `type Option struct { Key, Label string }`; `func (p Prompter) Choose(title string, opts []Option) (string, error)` — prints title, `Key – Label` lines plus `0 – Abbrechen`; re-asks on invalid input; `0` or EOF → `ErrAborted`.

`ReadMasked` rules (the user explicitly asked for visible feedback):
  - bytes `0x20–0x7e`: append, write `*`;
  - `0x7f`/`0x08`: if non-empty drop last, write `"\b \b"`;
  - `\r` or `\n`: write `"\r\n"`, return;
  - `0x03` (Ctrl+C), `0x04` (Ctrl+D) on empty input, EOF: write `"\r\n"`, return `ErrAborted`;
  - `ESC [ 2 0 0 ~` … `ESC [ 2 0 1 ~` (bracketed paste): markers dropped, content handled by the rules above (newlines inside a paste are ignored, not Enter);
  - any other `ESC` sequence (`ESC [` + params + final byte `0x40–0x7e`, or `ESC O x`): ignored, no echo;
  - other control bytes: ignored.

- [ ] **Step 1:** Tests: `TestReadMaskedEchoesOneStarPerCharacter` (in `"abc\r"` → `"abc"`, out `"***\r\n"`), `TestReadMaskedBackspaceRemovesLastAndErasesStar` (`"ab\x7fc\r"` → `"ac"`, out `"**\b \b*\r\n"`), `TestReadMaskedBackspaceOnEmptyWritesNothing`, `TestReadMaskedCtrlCAborts`, `TestReadMaskedCtrlDOnEmptyAborts`, `TestReadMaskedEOFAborts`, `TestReadMaskedBracketedPasteIgnoresNewlinesAndMarkers` (`"\x1b[200~to\nken\x1b[201~\r"` → `"token"`, out `"*****\r\n"`), `TestReadMaskedIgnoresArrowKeys` (`"a\x1b[Db\r"` → `"ab"`), `TestTokenWithoutTerminalFailsBeforePrompt` (port of `test_getpass_fallback_is_refused_before_visible_input` / `test_token_prompt_fails_before_echo_fallback`: out stays empty, `ErrNoTerminal`), `TestTokenRestoresTerminalOnAbort` (fake `MakeRaw` records restore called exactly once on Ctrl+C), `TestTokenNeverEchoesSecret` (out contains no byte of the secret), `TestChooseReasksOnInvalidAndZeroAborts`.
- [ ] **Step 2:** Run — FAIL. **Step 3:** Implement. **Step 4:** Run — PASS. Commit `feat(connect): prompts with masked token input`.

### Task 5: Gateway HTTP client (`internal/gatewayapi`)

**Files:**
- Create: `gateway-connect/internal/gatewayapi/client.go`, `client_test.go`

**Interfaces:**
- Produces:
  - `type AuthScheme string`; `const Bearer AuthScheme = "bearer"; XAPIKey AuthScheme = "x-api-key"`
  - `type Row = map[string]any` (numbers decoded with `UseNumber`)
  - `type Client struct { Token string; Scheme AuthScheme; Header http.Header; Timeout time.Duration; HTTP *http.Client }`
  - `func New(token string, scheme AuthScheme, timeout time.Duration) *Client` — `HTTP.CheckRedirect` returns `http.ErrUseLastResponse`.
  - `func (c *Client) Rows(ctx context.Context, endpoint string) ([]Row, error)` — GET absolute URL; header `Authorization: Bearer <t>` or `x-api-key: <t>` (+ `anthropic-version: 2023-06-01` only if the reference sends it — check `CD/update_desktop_gateway_models.py:223-250`); body must be one JSON object with array `data` of objects and nothing after it; 3xx → error `Weiterleitung abgelehnt`; 401/403 → `ErrUnauthorized`; other non-2xx → `*StatusError{Code int}` (message `Gateway antwortete mit HTTP <code>`, never the body).
  - `var ErrUnauthorized = errors.New("Token wurde vom Gateway abgelehnt.")`
  - `func Int(row Row, key string) (int64, bool)` — true only for JSON integer literals > 0 (no `.`/`e`, not bool) — mirrors Python `type(x) is int`.
  - `func Bool(row Row, key string) (value, present bool)` — present only for real JSON booleans.

- [ ] **Step 1:** Tests (httptest): `TestRowsSendsBearerOrAPIKeyHeader`, `TestRedirectIsRejectedBeforeForwardingCredentials` (port; redirect target server must see zero requests), `TestIncompleteOrTrailingJSONResponseIsRejected` (port), `TestUnauthorizedMapsToErrUnauthorized` (401 and 403), `TestHTTPErrorHasNoRemoteBodyOrToken` (port of `test_http_error_has_no_remote_body_or_token_and_no_changes`: error text contains neither body nor token), `TestIntAcceptsOnlyIntegerLiterals`, `TestBoolRejectsStrings`.
- [ ] **Step 2–4:** FAIL → implement → PASS. Commit `feat(connect): gateway model-list client`.

### Task 6: Transactional private file writes (`internal/fsx`)

**Files:**
- Create: `gateway-connect/internal/fsx/fsx.go`, `apply.go`, `secure_unix.go` (`//go:build !windows`), `secure_windows.go` (`//go:build windows`), `secure_windows_logic.go` (pure arg builder, no build tag), `fsx_test.go`, `apply_test.go`, `secure_windows_logic_test.go`

**Interfaces:**
- Produces:
  - `type Snapshot struct { Path string; Exists bool; Data []byte }`
  - `func Read(path string) (Snapshot, error)`; `func (s Snapshot) Check() error` → `ErrConcurrentEdit` if the file now differs (existence or bytes).
  - `var ErrConcurrentEdit = errors.New("Die Datei wurde während des Laufs von einem anderen Programm geändert; keine Änderungen geschrieben.")`
  - `func WritePrivate(path string, data []byte) error` — temp file in same dir, `0600`, `Sync`, rename over target (Windows: `os.Rename` replaces), then `SecurePath`; parent dirs created `0700`.
  - `func SecurePath(path string, dir bool) error`
  - `func icaclsArgs(path, sid string, dir bool) []string` (pure; tested on all OSes) and `var runCommand = func(ctx context.Context, name string, args ...string) ([]byte, error)` hook.
  - `type Change struct { Expected Snapshot; Data []byte; Remove bool }`
  - `type ApplyOptions struct { BackupRoot, Prefix, StateName string; DryRun bool; Now func() time.Time }`
  - `type ApplyResult struct { Changed []string; BackupDir string; RollbackIncomplete bool }`
  - `func Apply(changes []Change, o ApplyOptions) (ApplyResult, error)`:
    1. drop changes whose result equals current bytes; none left → empty result, no backup dir;
    2. `Check()` every remaining `Expected` → `ErrConcurrentEdit` before any write;
    3. `DryRun` → return `Changed` only;
    4. backup dir `<BackupRoot>/<Prefix><Now UTC 20060102-150405>/` (`0700`, suffix `-2`, `-3` … if taken) with private copies of existing originals and `<StateName>` JSON `{"created_at":"…","files":[{"path":"…","backup":"<name or empty>","existed":bool}]}`;
    5. write in slice order; on error roll back already-written files in reverse **only if** their current bytes equal what Apply wrote (new files removed, existing restored); any skipped/failed rollback → `RollbackIncomplete=true` and error text names the backup dir.

- [ ] **Step 1:** Tests: `TestWritePrivateIsAtomicAndMode0600` (POSIX only, `t.Skip` on windows), `TestWritePrivateReplacesExistingFileAndTightensMode` (pre-existing `0644` file → content replaced, mode `0600`; POSIX only), `TestApplyNoopCreatesNoBackup`, `TestApplyDryRunWritesNothing`, `TestApplyConcurrentEditAbortsBeforeAnyWrite`, `TestApplyBackupContainsExactPreviousBytesPrivate`, `TestApplyRollsBackOnPartialWriteFailure` (second target is a directory → write fails → first restored), `TestApplyRollbackKeepsForeignChange` (hook between writes modifies first file → not overwritten, `RollbackIncomplete`), `TestApplyFreshSetupFailureRemovesNewFiles`, `TestICACLSArgsUseUserSIDSystemAndNoInheritance` (port of `test_windows_private_permissions_use_user_sid_and_inherited_child_access`, exact arg list from `CX/setup_gateway.py:224-246`).
- [ ] **Step 2–4:** FAIL → implement → PASS (also `GOOS=windows go vet ./internal/fsx/`). Commit `feat(connect): private atomic writes with backup and rollback`.

### Task 7: Target interface and CLI (`internal/target`, `internal/cli`)

**Files:**
- Create: `gateway-connect/internal/target/target.go`, `gateway-connect/internal/target/fake/fake.go` (test double), `gateway-connect/internal/cli/cli.go`, `menu.go`, `cli_test.go`
- Modify: `gateway-connect/main.go`

**Interfaces:**
- Consumes: Tasks 3, 4, 5.
- Produces (`internal/target`):
  ```go
  type Action string
  const (ActionSetup Action = "setup"; ActionOn = "on"; ActionOff = "off"; ActionUpdate = "update")
  type Env struct { Home string; Getenv func(string) string; GOOS string; Out io.Writer; Now func() time.Time }
  type Connection struct { Root string; Token string; Scheme gatewayapi.AuthScheme }
  type Options struct { DryRun bool; Timeout time.Duration; Extra map[string]string }
  type FlagSpec struct { Name, Usage string }
  type Status struct { Installed, Configured, Active bool; Detail string }
  type Result struct { Changed []string; BackupDir string; Warnings []string; Message string }
  type Target interface {
      ID() string
      Title() string
      Supports(a Action) bool
      Flags() []FlagSpec
      NeedsCredentials(a Action, o Options) bool
      Status(ctx context.Context, env Env, o Options) Status
      Setup(ctx context.Context, env Env, c Connection, o Options) (Result, error)
      Switch(ctx context.Context, env Env, on bool, o Options) (Result, error)
      Update(ctx context.Context, env Env, o Options) (Result, error)
  }
  ```
  `Result.Message` is the restart hint (e.g. `Claude vollständig neu starten.`).
- Produces (`internal/cli`):
  - `type Deps struct { Targets []target.Target; Prompt prompt.Prompter; Env target.Env; ExePath, Cwd string; Err io.Writer }`
  - `func Run(ctx context.Context, args []string, d Deps) int` — exit codes `0` ok, `1` error, `2` usage, `130` aborted.
- Command surface (exact):
  ```
  gateway-connect                      menu (pauses with "Zum Beenden Enter drücken." before exit)
  gateway-connect status
  gateway-connect <target-id> <setup|on|off|update> [flags]
  gateway-connect --version | --help
  global flags: --url URL --config PATH --timeout SECONDS (default 30) --dry-run
  target flags: from Target.Flags(), stored in Options.Extra
  ```
  Unknown target/action/flag or unsupported action → usage text, exit 2. `--url` with `on`/`off`/`update` → usage error (reference rule).
- Credential flow for `setup` when `NeedsCredentials`: URL via `connectcfg.Locate/Load/ResolveURL` (ask = `Prompt.Line("Gateway-URL: ")`), scheme from `--auth-scheme` extra flag else config else bearer, token via `Prompt.Token("Gateway-Token (Eingabe wird als * angezeigt): ")`. On `gatewayapi.ErrUnauthorized` from `Setup`: print message, re-prompt token, max 3 attempts in total, then exit 1.
- Menu: choose target (title + status detail), then action: `1 – Gateway einrichten / URL und Token ändern`, `2 – Gespeichertes Gateway aktivieren`, `3 – Normalen Account verwenden (Gateway ausschalten)`, `4 – Modellkatalog aktualisieren`, `0 – Abbrechen` (only supported actions shown). Prints `Result` (changed files, backup dir, warnings, message) — never the token.

- [ ] **Step 1:** Tests with `fake.Target` (records calls, configurable errors): `TestRunVersion`, `TestRunStatusListsEveryTarget`, `TestRunUnknownTargetIsUsageError`, `TestRunURLWithSwitchIsUsageError`, `TestRunSetupUsesConfigFileURLWithoutPrompt` (config next to `ExePath`; prompt input contains only the token), `TestRunSetupFlagURLOverridesConfig`, `TestRunSetupPromptsURLWhenNoConfig`, `TestRunRepromptsTokenOnUnauthorized` (fake returns ErrUnauthorized twice then ok → 3 Setup calls, exit 0; and always-unauthorized → exit 1 after 3), `TestRunAbortDuringTokenExitsWith130AndWritesNothing`, `TestRunOutputNeverContainsToken` (stdout+stderr), `TestMenuShowsOnlySupportedActions`, `TestMenuSwitchDoesNotAskForCredentials` (port intent of `test_menu_switches_to_normal_account_without_token_prompt`), `TestMenuPausesBeforeExit`, `TestTokenIsNotAcceptedAsCommandLineArgument` (port: `--token x` → exit 2).
- [ ] **Step 2–4:** FAIL → implement → PASS. `main.go` builds `Deps` with `prompt.NewStdio()`, `os.UserHomeDir`, `os.Getenv`, `runtime.GOOS`, `os.Executable`, `os.Getwd`, `signal.NotifyContext(os.Interrupt)`, targets list `[]target.Target{claudedesktop.New(), claudecode.New(), codex.New()}` (added as each target lands; until then empty list → menu says `Keine Anwendungen verfügbar.`). Commit `feat(connect): target interface, CLI and menu`.

### Task 8: Shared Claude catalog logic (`internal/claudecat`)

**Files:**
- Create: `gateway-connect/internal/claudecat/catalog.go`, `fetch.go`, `catalog_test.go`

**Interfaces:**
- Consumes: Task 5 (`gatewayapi.Row`, `Client`), Task 2.
- Produces (ports of `CD/update_desktop_gateway_models.py`):
  - `type Model = map[string]any` (an `inferenceModels` entry)
  - `func IndexRows(rows []gatewayapi.Row) (map[string]gatewayapi.Row, error)` — :74-89
  - `func CompatibleID(id string) bool` — :90-93
  - `func ShortName(name string, preserveMTP bool) string` — :94-116
  - `func ExistingIndex(models []Model) (map[string]Model, error)` — :117-129
  - `func BuildModels(rows []gatewayapi.Row, existing []Model) ([]Model, []string /*warnings*/, error)` — :130-174
  - `func BuildManifest(root string, anthropicRows, openaiRows []gatewayapi.Row, models []Model) map[string]any` — :175-200
  - `func Fetch(ctx context.Context, c *gatewayapi.Client, root string) (anthropic, openai []gatewayapi.Row, warnings []string, err error)` — `/anthropic/v1/models` authoritative (error aborts), `/v1/models` optional (failure → warning) — :223-250 + :339-392 semantics.

- [ ] **Step 1:** Port these tests from `CD/test_update_desktop_gateway_models.py`: `existing_labels_and_unknown_fields_survive_sorted_refresh`, `new_real_models_precede_new_aliases_in_stable_order`, `anthropic_models_first_then_local_models_by_display_label`, `missing_models_are_removed_without_losing_remaining_settings`, `uses_discovered_alias_id_instead_of_recomputing_hash`, `mtp_aliases_are_distinct_and_generated_labels_migrate`, `mtp_marker_comes_from_target_even_when_gateway_label_omits_it`, `real_anthropic_marker_is_accepted`, `family_names_in_labels_are_allowed_but_filtered_from_ids`, `empty_or_unusable_catalog_fails`, `malformed_catalog_rows_fail`, `duplicate_discovery_ids_fail_including_filtered_models`, `generated_alias_requires_nonempty_original_model_id`, `alias_metadata_joins_by_alias_id_and_uses_final_label`, `absent_context_is_unknown_instead_of_guessed`, `manifest_does_not_copy_unrelated_fields_or_credentials`.
- [ ] **Step 2–4:** FAIL → implement → PASS. Commit `feat(connect): shared Claude model catalog logic`.

### Task 9: Claude Desktop target (`internal/target/claudedesktop`)

**Files:**
- Create: `gateway-connect/internal/target/claudedesktop/paths.go`, `library.go`, `desktop.go`, `*_test.go`
- Modify: `gateway-connect/main.go` (register)

**Interfaces:**
- Consumes: Tasks 2, 5, 6, 7, 8.
- Produces: `func New() target.Target` with `ID() == "claude-desktop"`, `Title() == "Claude Desktop"`, supports all four actions, `Flags()`: `config-library`, `config` (update only), `manifest`, `backup-dir`, `auth-scheme`.
  - `func DefaultConfigLibrary(env target.Env) string` — port :42-63 incl. `CLAUDE_USER_DATA_DIR`, Windows Local-vs-Roaming rule.
  - Setup = port `CD/setup_desktop_gateway.py:113-308` (`read_library`, `name_gateway`, `apply_setup`, `run`): profile create/update, `_meta.json` `appliedId`, `deploymentMode: "3p"`, `hybridPointer` removed, `deploymentDisplayName`, `builtinBrowserEnabled: true`, `modelDiscoveryEnabled: true`, manifest `~/.claude/desktop-gateway-models.json`, backups `~/.claude/backups/desktop-gateway-setup-*`, warnings for unaliased local models and removed aliases.
  - Switch = port :309-349 (backup prefix `desktop-gateway-switch-`), no HTTP.
  - Update = port `update_desktop_gateway_models.py:278-392` (prefix `desktop-gateway-sync-`).
  - All writes through `fsx.Apply` with `StateName: "state.json"`.

- [ ] **Step 1:** Port every test of `CD/test_setup_desktop_gateway.py` except the URL/prompt/name tests already ported in Tasks 2/4, and the path + file tests of `CD/test_update_desktop_gateway_models.py` (`macos_uses_current_users_home`, `windows_uses_localappdata_with_spaces_and_unicode`, `windows_without_env_uses_current_users_appdata`, `windows_finds_legacy_library_but_prefers_current_library`, `windows_existing_local_root_prevents_legacy_fallback`, `explicit_user_data_override_is_exclusive_without_3p_suffix`, `dry_run_reports_changes_without_writes_or_backups`, `noop_preserves_bytes_and_does_not_create_backups`, `concurrent_config_edit_fails_without_overwriting_or_backing_up`, `write_preserves_config_fields_and_keeps_manifest_credential_free`, `changed_files_are_private_and_config_is_atomically_replaced`, `backup_contains_exact_previous_config_with_private_mode`, `manifest_only_change_preserves_config_bytes`, `cli_updates_only_active_profile_and_only_uses_discovery_gets`). Plus `TestUpdateRejectsNonObjectOrBOMSettingsWithoutWriting` (Review Focus 1). Gateway fake: httptest serving `/anthropic/v1/models` and `/v1/models`, counting requests per method.
- [ ] **Step 2–4:** FAIL → implement → PASS. Register in `main.go`. Commit `feat(connect): Claude Desktop target`.

### Task 10: Claude Code CLI target — setup and update (`internal/target/claudecode`)

**Files:**
- Create: `gateway-connect/internal/target/claudecode/settings.go`, `descriptions.go`, `descriptions.json`, `code.go`, `settings_test.go`, `code_test.go`
- Modify: `gateway-connect/main.go` (register)

**Interfaces:**
- Consumes: Tasks 2, 5, 6, 7, 8, 9 (`claudedesktop` exports `func ReadActiveProfile(env target.Env, library, config string) (root, token string, scheme gatewayapi.AuthScheme, models []claudecat.Model, err error)` for `--from-desktop` — add it to Task 9's package in this task).
- Produces: `func New() target.Target`, `ID() == "claude-code"`, `Title() == "Claude Code (Terminal)"`, supports all four actions (on/off land in Task 11; until then `Supports` returns false for them), `Flags()`: `settings`, `backup-dir`, `auth-scheme`, `from-desktop` (bool, `"true"` in Extra), `config`, `config-library`. `NeedsCredentials(setup)` false when `from-desktop`.
  - `func DefaultSettingsPath(env target.Env) string` — port `CD/update_cli_gateway_models.py:54-60`.
  - Ordered JSON object (so a user-edited `settings.json` keeps its key order): `type Object struct{…}`; `func DecodeObject(data []byte) (*Object, error)` (nested objects → `*Object`, arrays → `[]any`, numbers → `json.Number`; rejects BOM, comments, non-object top level, trailing data); methods `Get(key string) (any, bool)`, `Set(key string, v any)` (appends new keys at the end, keeps position of existing ones), `Delete(key string)`, `Keys() []string`, `MarshalIndent() []byte` (2-space indent + trailing newline).
  - `func BuildSettings(current *Object, root, token string, scheme gatewayapi.AuthScheme, rows, enrichment []gatewayapi.Row, seed []claudecat.Model) (*Object, error)` — port :115-172 (incl. `settings_env` provider-flag and custom-auth-header rejection, `picker_index`, `description_for`).
  - `descriptions.json`: the reference's `ANTHROPIC_DESCRIPTIONS` dict verbatim (`go:embed`), `CAPABILITY_LABELS` and `PROVIDER_FLAGS` as Go literals copied from the reference.
  - Setup/Update = port :182-258 (`sync_settings`, backups prefixes `cli-gateway-setup-` / `cli-gateway-sync-`, `StateName: "state.json"`).
  - Claude Desktop files (Task 9) are app-managed and may be written with plain maps (sorted keys); only `settings.json` needs `Object`.

- [ ] **Step 1:** Port all tests of `CD/test_cli_gateway.py` plus `TestBuildSettingsPreservesKeyOrder` and `TestUpdateRejectsNonObjectOrBOMSettingsWithoutWriting`.
- [ ] **Step 2–4:** FAIL → implement → PASS. Register. Commit `feat(connect): Claude Code CLI target`.

### Task 11: Claude Code CLI on/off (new behaviour)

**Files:**
- Create: `gateway-connect/internal/target/claudecode/switch.go`, `switch_test.go`
- Modify: `gateway-connect/internal/target/claudecode/code.go`

**Interfaces:**
- Consumes: Task 10.
- Produces:
  - `const SwitchStateFile = "gateway-switch-state.json"` (next to `settings.json`, private).
  - Managed keys (exact): `env.ANTHROPIC_BASE_URL`, `env.ANTHROPIC_AUTH_TOKEN`, `env.ANTHROPIC_API_KEY`, `env.ANTHROPIC_MODEL`, `env.ANTHROPIC_DEFAULT_MODEL`, `env.ANTHROPIC_DEFAULT_OPUS_MODEL`, `env.ANTHROPIC_DEFAULT_SONNET_MODEL`, `env.ANTHROPIC_DEFAULT_HAIKU_MODEL`, `env.ANTHROPIC_DEFAULT_FABLE_MODEL`, `env.ANTHROPIC_SMALL_FAST_MODEL`, `model`, `modelPicker`.
  - `type ModeValues map[string]json.RawMessage` (key = managed key; absent key = not set; an empty string value is present).
  - State JSON: `{"schema":1,"gateway":ModeValues|null,"account":ModeValues|null}`.
  - `func Capture(settings *Object) ModeValues`; `func Restore(settings *Object, v ModeValues) *Object` (removes managed keys absent from `v`; drops `env` object if it becomes empty **only if** it did not exist before the gateway was set up — record `env` existence as managed key `env` presence marker `"env":true` in account values).
  - `func CurrentMode(settings *Object) string` → `"gateway"` if `env.ANTHROPIC_BASE_URL` is set, else `"account"`.
  - Behaviour:
    - Setup: if state has no `account` and current mode is account → capture account values first; after setup, `gateway` values = captured new settings. Setup always activates the gateway.
    - Off: current gateway → save `gateway` = capture; settings = Restore(account) (no state file / no `account` → remove all managed keys, warning `Keine früheren Account-Einstellungen gespeichert; Claude-Standardeinstellungen werden verwendet.`). Already account → no-op.
    - On: needs saved `gateway` (else error `Kein Gateway gespeichert. Zuerst „Gateway einrichten“ ausführen.`); current account → save `account` = capture; settings = Restore(gateway). Already on → no-op.
    - Update while account mode: rebuild gateway values from stored `gateway` + fresh catalog (apply `BuildSettings` to a scratch settings object made of current settings + Restore(gateway)), store them in the state file only; `settings.json` untouched.
    - Switch never performs HTTP. Writes: state file first, then `settings.json`, one `fsx.Apply` (prefix `cli-gateway-switch-`).
- Tests (exact names): `TestFirstSetupRecordsAccountValues`, `TestSwitchOffRestoresAccountValuesAndKeepsOtherSettings` (plugins/permissions/theme/other env vars byte-equal after on→off), `TestSwitchOnRestoresGatewayValuesWithoutRequests` (httptest server fails test on any request), `TestSwitchRoundTripIsLossless` (account → setup → off → on → off: settings equal to after first off), `TestLegacyGatewayOffWithoutStateRemovesManagedKeysAndWarns`, `TestOnWithoutSavedGatewayFails`, `TestSwitchIsIdempotentWithoutBackup`, `TestSwitchDryRunWritesNothing`, `TestSwitchConcurrentEditAborts`, `TestSwitchStateFileIsPrivateAndHoldsTokenOnlyAfterOff`, `TestUpdateWhileOffRefreshesStoredGatewayValuesOnly`, `TestSetupWhileOffActivatesGatewayAndKeepsAccountSnapshot`, `TestBrokenStateFileFailsWithoutChangingSettings`.

- [ ] **Step 1:** Write the tests. **Step 2:** FAIL. **Step 3:** Implement; flip `Supports(on/off)` to true. **Step 4:** PASS. Commit `feat(connect): switch Claude Code CLI between gateway and account`.

### Task 12: Codex binary discovery and app-server transport

**Files:**
- Create: `gateway-connect/internal/target/codex/locate.go`, `appserver.go`, `locate_test.go`, `appserver_test.go`, `testdata/fakecodex/main.go`

**Interfaces:**
- Consumes: Task 7 (`target.Env`).
- Produces:
  - `type Locator struct { Env target.Env; StoreLookup func(ctx context.Context) ([]string, error); Stat func(string) (os.FileInfo, error) }`
  - `func (l Locator) Find(ctx context.Context, explicit string) (string, error)` — port `CX/update_model_catalog.py:47-165` (`--codex` > `CODEX_CLI_PATH`; invalid explicit → error, no fallback; Windows order: `%LOCALAPPDATA%\OpenAI\Codex\bin` incl. version subdirs newest first, skip `.staging-*`; Program Files variants; Store via `StoreLookup` with 10 s timeout; PATH; macOS PATH + `/Applications` + `~/Applications`; reject `.cmd`/`.bat`; never the GUI exe).
  - `func DefaultStoreLookup(ctx context.Context) ([]string, error)` — PowerShell `-NoLogo -NoProfile -NonInteractive` `Get-AppxPackage` exactly as reference :47-76.
  - `func CLIJSON(ctx context.Context, binary string, args ...string) (any, error)` — :167-176 (UTF-8, no shell).
  - `func AppServerRequest(ctx context.Context, binary, bootstrapCatalog, method string, params any, timeout time.Duration, env []string) (map[string]any, error)` — :177-260 (JSON-RPC over `app-server --stdio`, reader goroutine, process reaped on EOF/timeout/ctx cancel, stderr discarded, error text without raw CLI output).
  - Fake: `testdata/fakecodex` built once per test binary in `TestMain` (`go build -o <tmp>/codex[.exe]`); behaviour by env `FAKECODEX_MODE` = `ok` (answers `initialize`, `config/read`, echoes UTF-8), `eof`, `hang`; `debug models --bundled` prints a fixed JSON.

- [ ] **Step 1:** Port tests: all `test_windows_*`, `failed_store_lookup_falls_back_to_path`, `explicit_native_cli_takes_precedence_over_environment`, `invalid_environment_cli_does_not_silently_select_another_installation`, `cli_json_requests_utf8_and_preserves_argument_boundaries`, `app_server_works_with_nonselectable_pipes_and_utf8`, `app_server_eof_reports_failure_and_reaps_process`, `app_server_timeout_reaps_process` (Windows-path tests run on every OS by injecting `Env.GOOS="windows"`, `Getenv`, `Stat` over a temp dir).
- [ ] **Step 2–4:** FAIL → implement → PASS. Commit `feat(connect): locate Codex and talk to its app-server`.

### Task 13: Codex model catalog

**Files:**
- Create: `gateway-connect/internal/target/codex/catalog.go`, `catalog_test.go`

**Interfaces:**
- Consumes: Tasks 5, 6, 12.
- Produces (ports of `CX/update_model_catalog.py`):
  - `func FetchModels(ctx context.Context, provider map[string]any, timeout time.Duration) ([]gatewayapi.Row, error)` — :267-309 (uses provider `base_url`, `experimental_bearer_token`, `query_params`, `http_headers`).
  - `func ShortName(slug string, preserveMTP bool) string` — :310-332
  - `func BuildCatalog(rows []gatewayapi.Row, bundled, existing map[string]any, providerName string) (catalog map[string]any, warnings []string, err error)` — :333-487 (`local_template`, `order_catalog_models`, Qwen 3.8 reasoning `none/low/medium/xhigh` default `xhigh`, vision mapping, 32 768 fallback + warning, hidden disappeared models, priority/order).
  - `func ValidateCatalog(ctx context.Context, binary, path string) error` — :488-495
  - `func InstallCatalog(ctx context.Context, catalog map[string]any, output, binary string, expected fsx.Snapshot, dryRun bool) (fsx.ApplyResult, error)` — :496-530 (backup prefix `model-catalog-sync-` next to target).
- [ ] **Step 1:** Port all non-Windows/non-transport tests of `CX/test_update_model_catalog.py` (`builds_without_old_catalog…` through `install_is_backed_up_and_idempotent_and_dry_run_does_not_write`); `ValidateCatalog`/`InstallCatalog` tests use the fake codex (`ok` mode accepts any catalog; add `FAKECODEX_MODE=reject-catalog`).
- [ ] **Step 2–4:** FAIL → implement → PASS. Commit `feat(connect): Codex model catalog builder`.

### Task 14: Codex target (setup, on/off, update)

**Files:**
- Create: `gateway-connect/internal/target/codex/gateway.go`, `codex.go`, `gateway_test.go`, `integration_test.go`
- Modify: `gateway-connect/main.go` (register)

**Interfaces:**
- Consumes: Tasks 2, 5, 6, 7, 12, 13.
- Produces: `func New() target.Target`, `ID() == "codex"`, `Title() == "Codex (App und CLI)"`, all four actions, `Flags()`: `codex-home`, `codex`, `provider`, `model`, `output` (update only). Port of `CX/setup_gateway.py` (`user_config`…`update_gateway_catalog`, :42-530): `CODEX_HOME` resolution, isolated staging home, `gateway-switch-state.json` (no credentials), provider choice/collision rules, competing-auth removal, origin-change header/query stripping, `qwen3.8-best-loaded` preference, reasoning-effort fix-up, profile/managed override detection, install order catalog → switch state → config, backups `CODEX_HOME/backups/gateway-setup-…` with `StateName: "restore-info.json"`. Restart hint `Codex vollständig neu starten und einen neuen Chat öffnen.`
- [ ] **Step 1:** Port the pure tests of `CX/test_setup_gateway.py` (provider naming/collision/auth/origin, install abort/rollback, Windows ACL already in Task 6) to `gateway_test.go`; port the CLI-dependent ones (`dry_run_validates_without_creating_target_home` … `update_action_dry_run_preserves_catalog_and_configuration`) to `integration_test.go` with `func requireCodex(t *testing.T) string` that `t.Skip`s when `Locator.Find` fails — same policy as the reference.
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** `go test ./...` PASS; on the dev Mac with Codex installed, confirm integration tests ran (not skipped): `go test ./internal/target/codex/ -run Integration -v | grep -c -- '--- PASS'`. Register. Commit `feat(connect): Codex target`.

### Task 15: Cross-compile in the agent-builder

**Files:**
- Modify: `gateway/deploy/build-agents.sh`, `gateway/deploy/Dockerfile.agent-builder`

**Interfaces:**
- Produces: `$AGENT_OUT_DIR/connect/manifest.json` = `{"schema":1,"version":"<version.Version>","go_version":"…","built_at":"…","binaries":[{"os","arch","filename","size","sha256"}…]}` and binaries `gateway-connect-<os>-<arch>[.exe]`, dir and files readable by UID 65532 (`0755` dir, `0644` manifest).

- [ ] **Step 1:** Refactor the build loop into a shell function `build_set <label> <src_dir> <out_dir> <binary_prefix> <version_file> <version_json_key>`; call it for the agent (unchanged output, key `agent_version`) and for connect (`CONNECT_SRC_DIR`, default `/src-connect`, out `$OUT/connect`, key `version`). Same `BUILD_AGENTS` gate.
- [ ] **Step 2:** Dockerfile: second `WORKDIR /src-connect`, `COPY gateway-connect/go.mod gateway-connect/go.sum ./`, `RUN go mod download`, `COPY gateway-connect/ ./`, `ENV CONNECT_SRC_DIR=/src-connect`; keep the Go 1.26.5 pin and comment.
- [ ] **Step 3:** Verify locally without Docker: `BUILD_AGENTS=true AGENT_SRC_DIR=$PWD/server-agent CONNECT_SRC_DIR=$PWD/gateway-connect AGENT_OUT_DIR=$(mktemp -d) AGENT_TARGETS="darwin/arm64 windows/amd64" sh gateway/deploy/build-agents.sh` (if `sha256sum` is missing on macOS, run with a `sha256sum` shim `shasum -a 256 "$@"` on PATH) — expect both manifests, valid JSON (`jq . <out>/connect/manifest.json`), agent manifest byte-identical in shape to before. Docker build only with the user's OK (Docker Desktop restarts their stack).
- [ ] **Step 4:** Commit `build: cross-compile gateway-connect in the agent-builder`.

### Task 16: Backend download routes

**Files:**
- Create: `gateway/backend/internal/gateway/connect_binaries.go`, `connect_binaries_test.go`
- Modify: `gateway/backend/internal/gateway/agent_binaries.go` (extract shared serving), `gateway/backend/internal/gateway/server.go` (`routes()` near line 1895), `docs/architecture/reference/openapi.yaml`, `docs/architecture/reference/api-surface.md`

**Interfaces:**
- Consumes: Task 15 manifest format; `s.agentBinaryDir`, `s.PublicURL`, `requestOrigin`, `requireWebScope`, `requireScope`, `scopeGatewayUse`, `writeJSON`, `apierror.Response`.
- Produces:
  - `func serveManifestBinary(w http.ResponseWriter, r *http.Request, dir string, binaries []agentBinary, target string)` — extracted from `serveAgentBinary` (whitelist + manifest lookup + `X-Checksum-SHA256` + `ServeContent`); `serveAgentBinary` becomes a thin wrapper (existing agent tests must stay green unchanged).
  - `type connectManifest struct { Schema int; Version string \`json:"version"\`; GoVersion string \`json:"go_version"\`; BuiltAt string \`json:"built_at"\`; Binaries []agentBinary \`json:"binaries"\` }`
  - `func loadConnectManifest(dir string) (connectManifest, error)` — dir `filepath.Join(agentBinaryDir, "connect")`, `""` if `agentBinaryDir == ""`; same unavailable semantics as `loadAgentManifest`.
  - `const defaultPublicURL = "http://localhost:8080"` (must equal `config.go:280` default; test pins it).
  - `func connectGatewayURL(publicURL, origin string) (string, bool)` — first candidate that is not `defaultPublicURL`, parses, has no path beyond `/`, no userinfo/query/fragment, and is `https` or `http` with loopback host; candidates `[publicURL, origin]`; returns trimmed `scheme://host[:port]`.
  - `func buildConnectConfigJSON(gatewayURL string) []byte` — `json.MarshalIndent` of the schema with two-space indent + `\n`.
  - Routes:
    - `GET /api/portal/connect-binaries` (session, `scopeGatewayUse`) → `{"version","go_version","built_at","binaries":[…],"gateway_url":"<url or empty>"}`; 200 with `binaries: []` when not built (the portal still offers the config).
    - `GET /api/portal/connect-binaries/config` and `/api/portal/connect-binaries/<os-arch>` (session).
    - `GET /api/connect/v1/download/<os-arch|config|manifest>` (`s.requireScope(w, r, scopeGatewayUse)` — normal API token).
    - config: `Content-Disposition: attachment; filename="gateway-connect.json"`, `Content-Type: application/json; charset=utf-8`; no usable URL → `409` `connect.gateway_url_unavailable` `"no HTTPS gateway URL configured (set OP_AI_GATEWAY_PUBLIC_URL)"`.
    - Error codes: `connect.binary_not_found`, `connect.binaries_unavailable`.
- [ ] **Step 1:** Tests: `TestConnectGatewayURLPrefersConfiguredHTTPSPublicURL`, `TestConnectGatewayURLFallsBackToOriginForDefaultOrHTTPPublicURL`, `TestConnectGatewayURLAcceptsLoopbackHTTPAndRejectsRemoteHTTP`, `TestDefaultPublicURLMatchesConfigDefault`, `TestBuildConnectConfigJSONHasNoTokenAndExactSchema`, `TestPortalConnectBinariesListsManifestAndURL`, `TestPortalConnectBinariesEmptyWhenNotBuilt`, `TestPortalConnectConfigServedWithoutBinaries`, `TestPortalConnectConfig409WithoutUsableURL`, `TestConnectDownloadRequiresGatewayUseToken` (no token 401, `llm:invoke`-only service token 403, user token 200), `TestConnectDownloadRejectsUnknownTargetAndTraversal` (`../manifest.json`, `linux-mips`), `TestConnectDownloadServesChecksumHeader`, `TestConnectRoutesIgnoreNetbirdAgentDownloadOnly` (restriction on → still 200).
- [ ] **Step 2:** FAIL. **Step 3:** Implement + register. **Step 4:** `cd gateway/backend && go test ./internal/gateway/ -run 'Connect|AgentBinar|AgentDownload' && golangci-lint run` PASS; then `go test ./...` (memory: two known load flakes in this package — re-run once in isolation before chasing). Add the four paths to `openapi.yaml` and `api-surface.md`; `make lint-docs` PASS. Commit `feat(gateway): serve gateway-connect binaries and config`.

### Task 17: Portal section and macOS hints

**Files:**
- Create: `gateway/frontend/src/components/ConnectAppsSection.tsx`, `ConnectAppsSection.test.tsx`, `gateway/frontend/src/components/shared/downloadTargets.ts`, `downloadTargets.test.ts`
- Modify: `gateway/frontend/src/api/servers.ts` (next to `agentBinaries`, ~line 848), `gateway/frontend/src/components/views.tsx` (tokens view render ~line 158), `gateway/frontend/src/components/AgentTokenSection.tsx`, `AgentTokenSection.test.tsx`, `gateway/frontend/src/i18n.ts` (de + en)

**Interfaces:**
- Consumes: Task 16 payloads.
- Produces:
  - API: `type ConnectBinaries = { version: string; go_version: string; built_at: string; binaries: AgentBinaryEntry[]; gateway_url: string }`; `connectBinaries(): Promise<ConnectBinaries>`; `downloadConnectBinary(target: string): Promise<Blob>`; `downloadConnectConfig(): Promise<Blob>` (same error mapping as `downloadAgentBinary`; share one private helper).
  - `downloadTargets.ts`: move `OS_LABEL`, `ARCH_LABEL`, `targetKey`, `targetLabel` out of `AgentTokenSection.tsx` (re-used by both); add `detectClientTarget(nav: Pick<Navigator, 'userAgent' | 'platform'> & { userAgentData?: { platform?: string } }): string | null` → `darwin-arm64` | `darwin-amd64` | `windows-amd64` | `linux-amd64` | null (macOS → `darwin-arm64` unless UA says Intel; ARM Windows → `windows-arm64` when UA contains `ARM64`).
  - Terminal commands (token placeholder text `<API-TOKEN>`, never a real token; `base` = `gateway_url` or `window.location.origin`):
    - macOS/Linux: `curl -fL -H "Authorization: Bearer <API-TOKEN>" <base>/api/connect/v1/download/<os-arch> -o gateway-connect && curl -fL -H "Authorization: Bearer <API-TOKEN>" <base>/api/connect/v1/download/config -o gateway-connect.json && chmod +x gateway-connect && ./gateway-connect`
    - Windows (PowerShell): `$h=@{Authorization='Bearer <API-TOKEN>'}; iwr -Headers $h <base>/api/connect/v1/download/<os-arch> -OutFile gateway-connect.exe; iwr -Headers $h <base>/api/connect/v1/download/config -OutFile gateway-connect.json; .\gateway-connect.exe`
  - `ConnectAppsSection({ t, api })` rendered below `TokenList` in the tokens view (fragment); heading `Anwendungen anbinden` / `Connect applications`; short text naming Claude Desktop, Claude Code, Codex; system select pre-set by `detectClientTarget`; for `darwin-*` the terminal command block comes first and the browser button is a secondary button; buttons „Programm herunterladen“ and „Konfiguration herunterladen“ (config button hidden + notice text when `gateway_url` empty); hints: macOS Gatekeeper (`Dennoch öffnen` in Systemeinstellungen → Datenschutz & Sicherheit, or `xattr -d com.apple.quarantine gateway-connect`), Windows SmartScreen („Weitere Informationen → Trotzdem ausführen“), quit the app before setup; empty state when `binaries` is empty (`Noch nicht gebaut. Deploy mit BUILD_AGENTS=true ausführen.`).
  - `AgentTokenSection.tsx`: same macOS hint under the curl block when the selected target is `darwin-*`, and for `darwin-*` show the curl command before the download button.
- [ ] **Step 1:** Tests: `downloadTargets.test.ts` — `detectClientTarget` for Mac ARM/Intel, Windows x64/ARM64, Linux, unknown; `ConnectAppsSection.test.tsx` — `preselects the detected macOS target and shows curl first`, `curl and PowerShell commands contain the placeholder and never a token`, `hides config download and shows notice without gateway_url`, `shows empty state when no binaries`, `downloads binary and config through the api`; `AgentTokenSection.test.tsx` — `shows the macOS Gatekeeper hint for darwin targets only`. Assert blobs by type+size+bytes, not `toBeInstanceOf(Blob)` (memory: CI realm issue).
- [ ] **Step 2:** `cd gateway/frontend && npx vitest run src/components/ConnectAppsSection.test.tsx src/components/shared/downloadTargets.test.ts src/components/AgentTokenSection.test.tsx` — FAIL.
- [ ] **Step 3:** Implement; no ES2023 lib calls (`findLast` etc. — memory: build fails).
- [ ] **Step 4:** `npm run format:check && npm run lint && npm run build && npm test` — all PASS. Commit `feat(portal): connect-applications download section with macOS hints`.

### Task 18: Documentation, end-to-end check, cleanup

**Files:**
- Modify: `docs/architecture/05-building-block-view.md`, `docs/architecture/07-deployment-view.md`, `docs/architecture/09-architecture-decisions.md` (new ADR "gateway-connect: generic binary + downloaded URL config, no code signing"), `docs/architecture/02-constraints.md` or `11-risks-and-technical-debt.md` (unsigned macOS binaries, client config formats track app versions, no native Windows test), `docs/architecture/cross-cutting/development-and-quality.md` (third Go module in CI/Sonar/hooks), `docs/architecture/12-glossary.md` (gateway-connect), `README.md` (feature list + setup pointer), `AGENTS.md` (layout, toolchain), `gateway-connect/README.md` (user guide in German: download, start, menu, subcommands, flags, files written, backups, on/off semantics incl. CLI state file with token, macOS/Windows hints)
- Delete: `docs/superpowers/`, `docs/implementation-status.md`

- [ ] **Step 1:** Manual check on macOS against a dev gateway (`make dev`): build `gateway-connect` for darwin/arm64, put a downloaded `gateway-connect.json` next to it, run menu → each target setup (with `--dry-run` first, then real with `CLAUDE_CONFIG_DIR`, `CLAUDE_USER_DATA_DIR`/`--config-library`, `CODEX_HOME` pointed at temp dirs so the user's real configs stay untouched), on/off, update; confirm masked `*` echo by eye in a real terminal; confirm a curl-downloaded binary starts without Gatekeeper prompt. Record results in the PR description.
- [ ] **Step 2:** Portal screenshot check: if the API-Tokens screenshot in `docs/images/` shows the area, regenerate per AGENTS.md capture rules.
- [ ] **Step 3:** Write the docs listed above; `make lint-docs` PASS.
- [ ] **Step 4:** Full verification: `make lint-go test-go`, frontend `npm run format:check && npm run lint && npm run build && npm test`, `make sonar-gate` (background) then `make sonar-findings && make sonar-branch-findings`; fix branch-attributed findings.
- [ ] **Step 5:** `git rm -r docs/superpowers docs/implementation-status.md`; `git diff --name-only main...HEAD | grep -E '^docs/(superpowers|implementation-status)'` → no output. Commit `docs: gateway-connect architecture, ADR and user guide`.
