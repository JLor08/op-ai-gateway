#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
# Copyright (C) 2026 OnPrem AI Gateway contributors
#
# Headless SonarQube quality gate, driven entirely from the CLI (no browser
# needed) so a coding agent can start -> scan -> fetch findings -> tear down.
#
# Subcommands:
#   up                    start the SonarQube server (docker compose) and
#                         wait for it to come up, then bootstrap credentials.
#   bootstrap             idempotent: change the default admin password and
#                         mint an API token if we don't already have a
#                         working one. Called automatically by `up`/`scan`.
#   coverage              generate the three test-coverage reports the gate
#                         imports (frontend lcov via `npm run test:coverage`,
#                         Go coverprofiles for gateway/backend and
#                         server-agent). Reports land at gitignored paths
#                         (see sonar-project.properties' reportPaths).
#   scan                  run the scanner against the repo (see below), wait for
#                         the compute-engine task, report the quality gate.
#                         `--strict` exits non-zero when the gate fails
#                         (default: report only -- a legacy codebase's first
#                         scan is expected to fail the default gate). Does
#                         NOT regenerate coverage -- stale or absent report
#                         files are tolerated (scanner logs a WARN and skips
#                         the coverage metrics for that run); run `coverage`
#                         (or `gate`) first for a scan that reflects current
#                         coverage.
#   gate                  `coverage` then `scan` -- the full loop a coding
#                         agent should run before trusting new_coverage.
#                         Accepts `--strict` (forwarded to `scan`).
#   findings              fetch open issues + security hotspots as JSON,
#                         print a severity-sorted summary. `--severity MIN`
#                         limits the printed issue listing (BLOCKER >
#                         CRITICAL > MAJOR > MINOR > INFO); the JSON written
#                         to disk is always the full, unfiltered result.
#   down                  docker compose down (volumes/data kept).
#   purge                 docker compose down -v (drops all persisted data).
#
# Both images are pinned to exact releases: the server in docker-compose.yml
# (SONAR_IMAGE overrides it), the scanner below (SONAR_SCANNER_IMAGE overrides
# it). The server's embedded database cannot be upgraded or downgraded, so a
# server image that does not match the data volume can never come UP; `up`
# (and `scan`, when it has to start the server) detects both directions and
# fails fast, naming the two ways out, instead of waiting out the timeout.
# bootstrap -- which `up` and `scan` (so also `gate`) run -- records the UP
# server's version in .sonar-local/server-version, so that message can name the
# matching image; `findings` does not record.
#
# The scanner runs in one of two ways (SONAR_SCANNER_MODE=docker|native|auto,
# default auto):
#   docker   the pinned scanner image on the compose network (the original way).
#            That image is published for linux/amd64 only, so on an arm64 docker
#            host (Apple Silicon) the whole scanner -- JVM, the Node.js JS/TS
#            analyzer, the sonar-go converter binary -- runs emulated. Under
#            qemu that crashed the converter on a different set of Go packages
#            every run (those packages were silently never analyzed), and every
#            run was slow.
#   native   a sonar-scanner on the host (`brew install sonar-scanner`; or the
#            one SONAR_SCANNER_BIN names), at least the CLI release the pinned
#            image bundles. Only the CLI is local: the scanner engine, the JRE it
#            runs on and every language analyzer are downloaded from the pinned
#            server, for the host's own platform, so nothing runs emulated and the
#            CLI needs a floor, not a pin.
#   auto     native when a sonar-scanner is available and the docker host (or
#            this machine) is arm64; docker otherwise. The choice is printed.
# Both ways pass the same properties, token and server.
#
# The scanner is two JVMs: a thin launcher, and the engine that does the
# analysis. SONAR_SCANNER_OPTS sets the LAUNCHER's options (default -Xmx2048m);
# the heap that matters is the engine's, which SONAR_SCANNER_JAVA_OPTS sets
# (default -Xmx6g native, -Xmx5g docker; a set value always wins, and the
# effective options are printed). The Go analysis of this repo needs about 4 GB
# of it (out of heap at -Xmx3g, passes at -Xmx4g; SonarQube 26.8, sonar-go
# 1.40): sonar-go converts one package at a time,
# gateway/backend/internal/gateway holds 465 files, and it has no property that
# bounds that. The JVM's own default, a quarter of the memory, is about 3 GB
# inside a 12 GB docker VM: too little. Docker mode's -Xmx5g needs a docker VM
# of at least about 8 GB; with the JS/TS bridge's 4608 MB
# (sonar.javascript.node.maxspace in sonar-project.properties) and the server,
# roughly 12 GB. SONAR_SCANNER_EXTRA_ARGS adds arguments (such as
# -Dsonar.go.duration.statistics=true) to the scanner's command line, in both
# modes; it is split on whitespace.
#
# Credentials (admin password + API token) live in the gitignored
# .sonar-local/ directory (dir 0700, files 0600) -- never committed. That
# directory is the MAIN git worktree's, shared by every linked worktree (the
# docker volumes are globally named, so they're shared too); override with
# SONAR_LOCAL_DIR for non-standard setups. The server is loopback-only
# (127.0.0.1:9000).
set -euo pipefail

# ---------------------------------------------------------------------------
# Paths & constants
# ---------------------------------------------------------------------------

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"
COMPOSE_FILE="$SCRIPT_DIR/docker-compose.yml"
COMPOSE_PROJECT="op-ai-gateway-sonar"

SONAR_URL="http://127.0.0.1:9000"
PROJECT_KEY="op-ai-gateway"

# .sonar-local lives in ONE shared location (the main worktree's) so every git
# worktree uses the same credentials + exports as the globally-named, shared
# SonarQube docker volume. The resolution is shared with branch-findings.sh via
# local-dir.sh so the two cannot drift; override with SONAR_LOCAL_DIR.
# shellcheck source=scripts/sonar/local-dir.sh
. "$SCRIPT_DIR/local-dir.sh"
LOCAL_DIR="$(sonar_local_dir "$ROOT")"
CREDS_FILE="$LOCAL_DIR/credentials.json"
FINDINGS_FILE="$LOCAL_DIR/findings.json"
HOTSPOTS_FILE="$LOCAL_DIR/hotspots.json"
# Records which analysis the findings export describes (SCM revision + date), so
# branch-findings.sh can refuse a stale export whose revision is not HEAD (a
# scan that failed server-side, or another worktree's scan, leaves the server's
# LAST SUCCESSFUL analysis in place, and exporting it looks identical to a real
# pass -- issue #22, problem 4).
ANALYSIS_META_FILE="$LOCAL_DIR/analysis-meta.json"
# The SonarQube version that last came UP on the shared data volume. It lives
# next to the credentials because it describes the same volume they do, and it
# is what lets a version-mismatch failure say which image still opens it.
SERVER_VERSION_FILE="$LOCAL_DIR/server-version"

# Pinned like the server image, for the same reproducibility: a floating
# `latest` scanner can move ahead of the pinned server it has to talk to.
SCANNER_IMAGE_DEFAULT="sonarsource/sonar-scanner-cli:12.1.0.3233_8.0.1"
SCANNER_IMAGE="${SONAR_SCANNER_IMAGE:-$SCANNER_IMAGE_DEFAULT}"
# The oldest native scanner accepted: the SonarScanner CLI release the pinned
# image bundles (the tag's part after "_"), so the native path is never older
# than the tested one, and a bump of the pin raises it too.
NATIVE_SCANNER_MIN_VERSION="${SCANNER_IMAGE_DEFAULT##*_}"
# The scanner engine's JVM options when SONAR_SCANNER_JAVA_OPTS is unset. The Go
# analysis needs about 4 GB of heap; the JVM's own default (a quarter of the
# memory) falls short on a 16 GB host and inside a 12 GB docker VM. 5g still
# fits that VM next to the server; the VM needs at least about 8 GB for it.
ENGINE_JAVA_OPTS_NATIVE_DEFAULT="-Xmx6g"
ENGINE_JAVA_OPTS_DOCKER_DEFAULT="-Xmx5g"

UP_TIMEOUT="${SONAR_UP_TIMEOUT:-300}"     # seconds to wait for the server to report UP
CE_TIMEOUT="${SONAR_CE_TIMEOUT:-900}"     # seconds to wait for the compute-engine task
POLL_INTERVAL=3

# ---------------------------------------------------------------------------
# Small helpers
# ---------------------------------------------------------------------------

log() { printf '%s\n' "$*" >&2; }
die() { log "sonar.sh: error: $*"; exit 1; }

require_cmd() {
  for c in "$@"; do
    command -v "$c" >/dev/null 2>&1 || die "required command not found: $c"
  done
}

compose() {
  docker compose -f "$COMPOSE_FILE" -p "$COMPOSE_PROJECT" "$@"
}

# Random password of length $1 (default 24). SonarQube 26.x enforces a
# complexity policy (upper+lower+digit+special, min length); guarantee one
# of each class up front, then pad with random alnum for entropy.
# `head -c` closing early sends SIGPIPE to the `tr` upstream of it; under
# `set -o pipefail` that would otherwise abort the whole script, so that
# failure is masked explicitly -- only head's output matters here.
random_secret() {
  local len="${1:-24}"
  local specials='!@#%^&*-_=+'
  local special="${specials:$((RANDOM % ${#specials})):1}"
  local tail_len=$((len > 4 ? len - 4 : 1))
  local tail
  tail="$({ LC_ALL=C tr -dc 'A-Za-z0-9' </dev/urandom 2>/dev/null || true; } | head -c "$tail_len")"
  printf 'Aa1%s%s' "$special" "$tail"
}

ensure_local_dir() {
  mkdir -p "$LOCAL_DIR"
  chmod 700 "$LOCAL_DIR"
}

server_status() {
  curl -fsS "$SONAR_URL/api/system/status" 2>/dev/null | jq -r '.status // "UNREACHABLE"' 2>/dev/null || echo "UNREACHABLE"
}

# The running server's version ("26.8.0.126808"), or nothing when unreachable.
# The status endpoint reports it in every state, DB_MIGRATION_NEEDED included.
server_version() {
  curl -fsS "$SONAR_URL/api/system/status" 2>/dev/null | jq -r '.version // empty' 2>/dev/null || true
}

# The compose container's state ("running", "exited", ...), or nothing when it
# does not exist. `-a` is required: plain `ps` lists running containers only,
# so an exited server would be invisible and the wait would sit out its
# timeout.
container_state() {
  compose ps -a --format '{{.State}}' sonarqube 2>/dev/null | head -n 1 || true
}

# The SonarQube release of the image compose would run (SONAR_IMAGE, else the
# pin), read from the image's own SONAR_VERSION -- or nothing when the image is
# not available locally. Output is captured whole before it is cut, so no
# producer ever writes into a closed pipe (see wait_for_up).
configured_image_version() {
  local images env
  images="$(compose config --images 2>/dev/null || true)"
  [ -n "$images" ] || return 0
  env="$(docker image inspect --format '{{range .Config.Env}}{{println .}}{{end}}' "${images%%$'\n'*}" 2>/dev/null || true)"
  case "$env" in
    *SONAR_VERSION=*) env="${env#*SONAR_VERSION=}"; printf '%s\n' "${env%%$'\n'*}" ;;
  esac
}

record_server_version() {
  local version
  version="$(server_version)"
  [ -n "$version" ] || return 0
  ensure_local_dir
  printf '%s\n' "$version" >"$SERVER_VERSION_FILE"
}

# ---------------------------------------------------------------------------
# up / wait-for-up
# ---------------------------------------------------------------------------

# fail_version_mismatch <"an older"|"a newer"> <failing version> <what
# happened>: the data volume and the server image are different SonarQube
# releases, which the embedded database never survives -- in either
# direction. Stops the container (the volume is kept) and exits with the two
# ways out.
fail_version_mismatch() {
  local direction="$1" failing="$2" what="$3" recorded=""
  [ -f "$SERVER_VERSION_FILE" ] && recorded="$(head -n 1 "$SERVER_VERSION_FILE")"
  # A record naming the very release that just failed is stale: the volume was
  # recreated since by something that does not keep the record (an older
  # sonar.sh, or docker volume rm). Recommending it would repeat the failure.
  if [ -n "$failing" ] && [ "$recorded" = "$failing" ]; then
    recorded=""
  fi
  compose down >/dev/null 2>&1 || true
  log ""
  log "sonar.sh: error: ${what}"
  log "  The data volume op-ai-gateway-sonar-data was created by ${direction} SonarQube"
  log "  release than this image, and SonarQube's embedded database cannot be moved"
  log "  across releases (POST /api/system/migrate_db: 'Upgrade is not supported on"
  log "  embedded database'). The container has been stopped; the volume is untouched."
  log ""
  log "  Two ways out:"
  log "  1. Keep the local Sonar data: run the image that matches the volume. The"
  log "     override is not remembered, so export it for every sonar.sh / make"
  log "     sonar-* call until this worktree's branch pins that release, or until"
  log "     you purge (unset it before the purge):"
  if [ -n "$recorded" ]; then
    log "       export SONAR_IMAGE=sonarqube:${recorded}-community"
    log "     (${recorded} last came UP on this volume, per ${SERVER_VERSION_FILE})"
  else
    log "       export SONAR_IMAGE=sonarqube:<version>-community"
    log "     with the full release that last ran this volume. None is recorded in"
    log "     ${SERVER_VERSION_FILE}. An image's release is its SONAR_VERSION:"
    log "       docker image inspect --format '{{range .Config.Env}}{{println .}}{{end}}' <image> | grep SONAR_VERSION"
    log "     A volume from the old floating tag opens with sonarqube:community for as"
    log "     long as that local image has not been pulled again."
  fi
  log "  2. Drop the local Sonar data and start fresh on the image docker-compose.yml"
  log "     pins:"
  if [ -n "${SONAR_IMAGE:-}" ]; then
    log "       unset SONAR_IMAGE; $0 purge && $0 up"
    log "     (SONAR_IMAGE=${SONAR_IMAGE} is set; left set, it would recreate the"
    log "     volume on that release.)"
  else
    log "       $0 purge && $0 up"
  fi
  log "     This deletes every local analysis, the new-code baseline and the admin"
  log "     credentials; bootstrap creates new ones and the next scan sets a new"
  log "     baseline. The volume is shared by every worktree, so after this purge"
  log "     a worktree whose branch still pins another release fails this check"
  log "     the other way: there take way 1 or rebase, not a second purge."
  log ""
  log "  See 'Pinned images and deliberate upgrades' in"
  log "  docs/architecture/cross-cutting/development-and-quality.md."
  exit 1
}

wait_for_up() {
  local elapsed=0 status
  log "Waiting for SonarQube to report UP (timeout ${UP_TIMEOUT}s) ..."
  while [ "$elapsed" -lt "$UP_TIMEOUT" ]; do
    status="$(server_status)"
    case "$status" in
      UP) log "SonarQube is UP (after ${elapsed}s)."; return 0 ;;
      # Terminal on the embedded database: the migration it waits for is
      # refused, so it would sit here until the timeout.
      DB_MIGRATION_NEEDED)
        local running
        running="$(server_version)"
        fail_version_mismatch "an older" "$running" "SonarQube ${running:-(version unknown)} reports DB_MIGRATION_NEEDED."
        ;;
      DOWN|"" ) : ;; # transient during first-time ES bootstrap; keep polling
      *) log "  ... status=${status} (${elapsed}s elapsed)" ;;
    esac
    # A server that cannot open its database never answers at all -- the
    # status stays UNREACHABLE -- and its container exits (with code 0), so
    # the container is the only place that failure shows.
    #
    # The logs are captured whole and matched in the shell. Piping them into
    # `grep -q` would lose under pipefail: grep exits at the first match,
    # compose dies of SIGPIPE writing the stack trace that follows, and the
    # condition reads false.
    if [ "$(container_state)" = "exited" ]; then
      local logs
      logs="$(compose logs --tail=200 sonarqube 2>&1 || true)"
      case "$logs" in
        *'Database was upgraded to a more recent version of SonarQube'*)
          fail_version_mismatch "a newer" "$(configured_image_version)" \
            "the SonarQube container exited: its database was upgraded to a more recent version of SonarQube."
          ;;
      esac
      log "The SonarQube container exited before reaching UP. Recent container logs:"
      printf '%s\n' "$logs" | tail -n 60 >&2 || true
      die "SonarQube exited during startup"
    fi
    sleep "$POLL_INTERVAL"
    elapsed=$((elapsed + POLL_INTERVAL))
    if [ $((elapsed % 15)) -eq 0 ]; then
      log "  ... still waiting (status=${status}, ${elapsed}s elapsed)"
    fi
  done
  log "SonarQube did not reach UP within ${UP_TIMEOUT}s. Recent container logs:"
  compose logs --tail=60 sonarqube >&2 || true
  die "timed out waiting for SonarQube"
}

# A leftover SONAR_IMAGE export silently decides which release creates a fresh
# volume, so every start says when it is in effect.
note_image_override() {
  if [ -n "${SONAR_IMAGE:-}" ]; then
    log "note: SONAR_IMAGE=${SONAR_IMAGE} overrides the image docker-compose.yml pins."
  fi
}

cmd_up() {
  require_cmd docker curl jq
  note_image_override
  log "Starting SonarQube (docker compose) ..."
  compose up -d
  wait_for_up
  cmd_bootstrap
  log ""
  log "SonarQube ready:  ${SONAR_URL}"
  log "Credentials:      ${CREDS_FILE}"
}

# ---------------------------------------------------------------------------
# bootstrap (idempotent)
# ---------------------------------------------------------------------------

token_is_valid() {
  local token="$1"
  [ -n "$token" ] || return 1
  local resp
  resp="$(curl -fsS -u "${token}:" "$SONAR_URL/api/authentication/validate" 2>/dev/null)" || return 1
  [ "$(echo "$resp" | jq -r '.valid // false')" = "true" ]
}

password_is_valid() {
  local pass="$1"
  [ -n "$pass" ] || return 1
  local resp
  resp="$(curl -fsS -u "admin:${pass}" "$SONAR_URL/api/authentication/validate" 2>/dev/null)" || return 1
  [ "$(echo "$resp" | jq -r '.valid // false')" = "true" ]
}

mint_token() {
  local password="$1" resp
  # Revoke any stale token of the same name first (no-op if it doesn't exist).
  curl -fsS -u "admin:${password}" -X POST "$SONAR_URL/api/user_tokens/revoke" \
    --data-urlencode "name=agent-token" >/dev/null 2>&1 || true
  resp="$(curl -fsS -u "admin:${password}" -X POST "$SONAR_URL/api/user_tokens/generate" \
    --data-urlencode "name=agent-token")" || die "failed to generate API token"
  echo "$resp" | jq -r '.token'
}

write_creds() {
  local password="$1" token="$2"
  ensure_local_dir
  local tmp="$LOCAL_DIR/.credentials.json.tmp"
  jq -n --arg p "$password" --arg t "$token" \
    '{admin_password: $p, token: $t, login: "admin"}' >"$tmp"
  chmod 600 "$tmp"
  mv "$tmp" "$CREDS_FILE"
}

cmd_bootstrap() {
  require_cmd curl jq
  [ "$(server_status)" = "UP" ] || die "SonarQube is not UP yet; run 'sonar.sh up' first"
  # Every up and scan passes through here with the server UP, including a scan
  # against a server that was already running, so this keeps the record current.
  record_server_version

  ensure_local_dir
  local stored_password="" stored_token=""
  if [ -f "$CREDS_FILE" ]; then
    stored_password="$(jq -r '.admin_password // empty' "$CREDS_FILE" 2>/dev/null || true)"
    stored_token="$(jq -r '.token // empty' "$CREDS_FILE" 2>/dev/null || true)"
  fi

  # Case 1: we already have a working token (the common re-run path). Done.
  if token_is_valid "$stored_token"; then
    log "bootstrap: existing token in ${CREDS_FILE} is still valid; nothing to do."
    return 0
  fi

  # Case 2: token is gone/invalid but the stored admin password still works
  # (e.g. a token was revoked server-side, or credentials.json was rewritten
  # after a partial failure). Just mint a fresh token.
  if password_is_valid "$stored_password"; then
    log "bootstrap: stored admin password still valid; minting a new token."
    local token
    token="$(mint_token "$stored_password")"
    write_creds "$stored_password" "$token"
    log "bootstrap: new token stored."
    return 0
  fi

  # Case 3: fresh volume (or file-exists-but-volume-fresh) -- SonarQube still
  # has the factory default admin/admin and is waiting for the forced
  # first-login password change.
  local new_password
  new_password="$(random_secret 24)"
  local http_code body_file
  body_file="$(mktemp)"
  http_code="$(curl -s -o "$body_file" -w '%{http_code}' -u "admin:admin" \
    -X POST "$SONAR_URL/api/users/change_password" \
    --data-urlencode "login=admin" \
    --data-urlencode "previousPassword=admin" \
    --data-urlencode "password=${new_password}")"
  if [ "$http_code" = "204" ]; then
    rm -f "$body_file"
    log "bootstrap: default admin password changed."
    local token
    token="$(mint_token "$new_password")"
    write_creds "$new_password" "$token"
    log "bootstrap: new token stored."
    return 0
  fi

  # Case 4: genuinely locked out -- the volume persists with a non-default
  # admin password we do not know (credentials.json lost/stale and default
  # admin/admin already changed in a prior run). We cannot recover the
  # password without either the file or the DB; fail with an actionable
  # message instead of hanging or silently corrupting state.
  log "bootstrap: could not authenticate as admin. Response from change_password:"
  cat "$body_file" >&2 || true
  rm -f "$body_file"
  die "admin credentials are unknown (default admin/admin rejected, no valid stored password). The SonarQube data volume already has a custom admin password from a previous run that ${CREDS_FILE} no longer has a record of. Reset with: '$0 purge && $0 up' (drops all analysis history), or restore a working .sonar-local/credentials.json backup."
}

# ---------------------------------------------------------------------------
# coverage
# ---------------------------------------------------------------------------

# Run one coverage-generating step, timed, with clear start/end progress
# output (each step takes minutes; silent shells look hung).
run_timed() {
  local label="$1" report_rel="$2"
  shift 2
  log ""
  log "== coverage: ${label} =="
  local start_ts end_ts
  start_ts="$(date +%s)"
  ( "$@" )
  end_ts="$(date +%s)"
  log "== coverage: ${label} done in $((end_ts - start_ts))s -> ${report_rel} =="
}

cmd_coverage() {
  require_cmd npm go
  [ "$#" -eq 0 ] || die "coverage: unknown argument: $1"

  run_timed "frontend (vitest --coverage, lcov)" \
    "gateway/frontend/coverage/lcov.info" \
    bash -c "cd '$ROOT/gateway/frontend' && npm run test:coverage"

  run_timed "gateway/backend (go test -coverprofile)" \
    "gateway/backend/coverage.out" \
    bash -c "cd '$ROOT/gateway/backend' && go test ./... -coverprofile=coverage.out -covermode=atomic -timeout=25m"

  run_timed "server-agent (go test -coverprofile)" \
    "server-agent/coverage.out" \
    bash -c "cd '$ROOT/server-agent' && go test ./... -coverprofile=coverage.out -covermode=atomic -timeout=25m"

  run_timed "gateway-connect (go test -coverprofile)" \
    "gateway-connect/coverage.out" \
    bash -c "cd '$ROOT/gateway-connect' && go test ./... -coverprofile=coverage.out -covermode=atomic -timeout=25m"

  log ""
  log "coverage: all reports generated."
}

# ---------------------------------------------------------------------------
# scan
# ---------------------------------------------------------------------------

current_token() {
  [ -f "$CREDS_FILE" ] || die "no credentials yet; run 'sonar.sh up' first"
  jq -r '.token // empty' "$CREDS_FILE"
}

# A sonar-scanner on PATH, or nothing. Its own function so the offline tests can
# decide what PATH holds without rebuilding PATH.
scanner_on_path() {
  command -v sonar-scanner 2>/dev/null || true
}

# The native scanner to run: SONAR_SCANNER_BIN when set, else the one on PATH,
# else nothing.
native_scanner_bin() {
  if [ -n "${SONAR_SCANNER_BIN:-}" ]; then
    printf '%s\n' "$SONAR_SCANNER_BIN"
  else
    scanner_on_path
  fi
}

# The docker daemon's architecture ("aarch64", "x86_64"), or nothing when
# docker does not answer.
docker_host_arch() {
  docker info --format '{{.Architecture}}' 2>/dev/null || true
}

is_arm64() {
  case "$1" in
    arm64|aarch64) return 0 ;;
    *) return 1 ;;
  esac
}

# Prints the scanner mode to use (docker|native) and logs why.
select_scanner_mode() {
  local mode="${SONAR_SCANNER_MODE:-auto}"
  case "$mode" in
    docker|native)
      log "Scanner mode: ${mode} (SONAR_SCANNER_MODE=${mode})."
      printf '%s\n' "$mode"
      ;;
    auto)
      local bin docker_arch host_arch
      bin="$(native_scanner_bin)"
      if [ -z "$bin" ]; then
        log "Scanner mode: docker (auto: no sonar-scanner on PATH or in SONAR_SCANNER_BIN)."
        printf 'docker\n'
        return 0
      fi
      docker_arch="$(docker_host_arch)"
      host_arch="$(uname -m 2>/dev/null || true)"
      if is_arm64 "$docker_arch" || is_arm64 "$host_arch"; then
        log "Scanner mode: native (auto: ${bin} found; docker host ${docker_arch:-unknown}, this machine ${host_arch:-unknown} -- the scanner image is amd64-only and would run emulated)."
        printf 'native\n'
      else
        log "Scanner mode: docker (auto: docker host ${docker_arch:-unknown}, this machine ${host_arch:-unknown} run the amd64 scanner image natively)."
        printf 'docker\n'
      fi
      ;;
    *) die "SONAR_SCANNER_MODE must be docker, native or auto (got '${mode}')" ;;
  esac
}

# The release `<scanner> -v` reports ("8.4.0.16527"), or nothing. CLI 6+ prints
# "SonarScanner CLI 8.4.0.16527", older ones "SonarScanner 5.0.1.3006".
native_scanner_version() {
  local out re='SonarScanner( CLI)? ([0-9]+(\.[0-9]+)*)'
  out="$("$1" -v 2>&1 || true)"
  if [[ "$out" =~ $re ]]; then
    printf '%s\n' "${BASH_REMATCH[2]}"
  fi
}

# version_at_least <have> <want>: numeric, component by component.
version_at_least() {
  local have want i a b
  IFS=. read -r -a have <<<"$1"
  IFS=. read -r -a want <<<"$2"
  for i in 0 1 2 3; do
    a="${have[$i]:-0}"
    b="${want[$i]:-0}"
    if [ "$((10#$a))" -gt "$((10#$b))" ]; then return 0; fi
    if [ "$((10#$a))" -lt "$((10#$b))" ]; then return 1; fi
  done
  return 0
}

# Prints the native scanner to run, after checking it exists and is not older
# than NATIVE_SCANNER_MIN_VERSION.
resolve_native_scanner() {
  local bin version
  bin="$(native_scanner_bin)"
  [ -n "$bin" ] || die "native scanner mode needs a sonar-scanner on PATH or SONAR_SCANNER_BIN set to one; install it with 'brew install sonar-scanner', or use SONAR_SCANNER_MODE=docker"
  if [ ! -f "$bin" ] || [ ! -x "$bin" ]; then
    die "native scanner ${bin} is not an executable file (SONAR_SCANNER_BIN takes a path)"
  fi
  version="$(native_scanner_version "$bin")"
  [ -n "$version" ] || die "could not read a SonarScanner version from '${bin} -v'; check that it runs, or use SONAR_SCANNER_MODE=docker"
  if ! version_at_least "$version" "$NATIVE_SCANNER_MIN_VERSION"; then
    die "native sonar-scanner ${version} (${bin}) is older than ${NATIVE_SCANNER_MIN_VERSION}, the release the pinned scanner image bundles; upgrade it ('brew upgrade sonar-scanner'), or use SONAR_SCANNER_MODE=docker"
  fi
  log "Native scanner: ${bin} (SonarScanner CLI ${version}; minimum ${NATIVE_SCANNER_MIN_VERSION})."
  printf '%s\n' "$bin"
}

# engine_java_opts <mode>: the scanner engine's JVM options -- SONAR_SCANNER_JAVA_OPTS
# when set, else the mode's default.
engine_java_opts() {
  if [ -n "${SONAR_SCANNER_JAVA_OPTS:-}" ]; then
    printf '%s\n' "$SONAR_SCANNER_JAVA_OPTS"
  elif [ "$1" = native ]; then
    printf '%s\n' "$ENGINE_JAVA_OPTS_NATIVE_DEFAULT"
  else
    printf '%s\n' "$ENGINE_JAVA_OPTS_DOCKER_DEFAULT"
  fi
}

# log_engine_java_opts <mode> <effective options>: print what the analysis JVM
# gets, and where it came from. SONAR_SCANNER_OPTS looks like the knob for the
# analysis heap but only reaches the launcher JVM, so a heap size there, with
# SONAR_SCANNER_JAVA_OPTS unset, gets a note.
log_engine_java_opts() {
  if [ -n "${SONAR_SCANNER_JAVA_OPTS:-}" ]; then
    log "Engine JVM options: $2 (SONAR_SCANNER_JAVA_OPTS)."
  else
    log "Engine JVM options: $2 (the ${1} mode default; SONAR_SCANNER_JAVA_OPTS overrides it)."
    case "${SONAR_SCANNER_OPTS:-}" in
      *-Xmx*)
        log "note: SONAR_SCANNER_OPTS sizes only the scanner's launcher JVM; the analysis"
        log "      (engine) JVM takes its heap from SONAR_SCANNER_JAVA_OPTS."
        ;;
    esac
  fi
}

# run_docker_scanner <token> <project version> <engine JVM options> [extra scanner args...]
run_docker_scanner() {
  local token="$1" project_version="$2" engine_opts="$3"
  shift 3

  # ROOT is a linked git worktree: its .git is a *file* with an absolute
  # "gitdir:" pointer into the main repo's .git/worktrees/<name>, which lives
  # outside the mounted tree. The scanner's git SCM provider (JGit) needs
  # that absolute path to resolve inside the container too, so bind-mount
  # the common .git dir read-only at the identical path. Not needed (and
  # skipped) for a plain, non-worktree checkout where .git is already a real
  # directory inside ROOT.
  local extra_mounts=()
  if [ -f "$ROOT/.git" ]; then
    local git_common_dir
    git_common_dir="$(git -C "$ROOT" rev-parse --git-common-dir 2>/dev/null || true)"
    if [ -n "$git_common_dir" ] && [ -d "$git_common_dir" ]; then
      extra_mounts+=(-v "${git_common_dir}:${git_common_dir}:ro")
    fi
  fi
  # The image's default sonar.working.directory lives under /tmp inside the
  # container, which vanishes with --rm before we can read report-task.txt.
  # SCANNER_WORKDIR_PATH (supported by the image's entrypoint) points it at
  # the mounted tree instead so the report survives the container's exit.
  docker run --rm \
    --network sonar-net \
    -e SONAR_HOST_URL="http://sonarqube:9000" \
    -e SONAR_TOKEN="${token}" \
    -e SONAR_SCANNER_OPTS="${SONAR_SCANNER_OPTS:--Xmx2048m}" \
    -e SONAR_SCANNER_JAVA_OPTS="${engine_opts}" \
    -e SCANNER_WORKDIR_PATH="/usr/src/.scannerwork" \
    -v "${ROOT}:/usr/src" \
    ${extra_mounts[@]+"${extra_mounts[@]}"} \
    -w /usr/src \
    "$SCANNER_IMAGE" \
    -Dsonar.projectVersion="${project_version}" \
    "$@"
}

# run_native_scanner <scanner> <token> <project version> <engine JVM options> [extra scanner args...]
#
# The same properties the docker path passes, with the host's paths: the repo
# root instead of the /usr/src mount (so sonar-project.properties' relative
# report paths resolve against it), its .scannerwork as the working directory
# (where report-task.txt is read from), and the loopback server URL instead of
# the compose network's name. The token travels in the environment, like in the
# container, so it never shows in the host's process list. The git common dir
# needs no mount: the host sees it.
run_native_scanner() {
  local bin="$1" token="$2" project_version="$3" engine_opts="$4"
  shift 4
  (
    cd "$ROOT"
    SONAR_HOST_URL="$SONAR_URL" \
      SONAR_TOKEN="$token" \
      SONAR_SCANNER_OPTS="${SONAR_SCANNER_OPTS:--Xmx2048m}" \
      SONAR_SCANNER_JAVA_OPTS="$engine_opts" \
      "$bin" \
      -Dsonar.host.url="$SONAR_URL" \
      -Dsonar.projectBaseDir="$ROOT" \
      -Dsonar.working.directory="$ROOT/.scannerwork" \
      -Dsonar.projectVersion="${project_version}" \
      "$@"
  )
}

cmd_scan() {
  require_cmd curl jq
  local strict=0
  for arg in "$@"; do
    case "$arg" in
      --strict) strict=1 ;;
      *) die "scan: unknown argument: $arg" ;;
    esac
  done

  # Settled before anything starts, so a missing or too-old native scanner
  # fails fast.
  local mode scanner_bin=""
  mode="$(select_scanner_mode)"
  if [ "$mode" = native ]; then
    scanner_bin="$(resolve_native_scanner)"
  else
    require_cmd docker
  fi
  local engine_opts
  engine_opts="$(engine_java_opts "$mode")"
  log_engine_java_opts "$mode" "$engine_opts"
  local extra_args=()
  if [ -n "${SONAR_SCANNER_EXTRA_ARGS:-}" ]; then
    read -r -a extra_args <<<"$SONAR_SCANNER_EXTRA_ARGS"
  fi

  if [ "$(server_status)" != "UP" ]; then
    require_cmd docker
    log "SonarQube is not running yet; starting it ..."
    note_image_override
    compose up -d
    wait_for_up
  fi
  cmd_bootstrap
  local token
  token="$(current_token)"

  rm -rf "$ROOT/.scannerwork"

  # Give every analysis a distinct project version so the PREVIOUS_VERSION
  # new-code period has something to advance against. Without it every analysis
  # reports version "not provided", the version never changes, and the period
  # collapses to the project's FIRST-ever analysis -- so "new code" silently
  # means everything since the server was bootstrapped (issue #22). This does
  # NOT make the server gate a real "vs main" comparison -- Community Build
  # cannot (see branch-findings.sh) -- but it bounds the baseline to the last
  # scan instead of the first. `describe --tags --always --dirty` yields the
  # nearest tag or, with no tags, the short HEAD sha, and appends `-dirty` when
  # the working tree the scanner sees carries uncommitted edits -- so the value
  # is distinct across commits (the property the period needs) and a dirty
  # re-scan is still distinct from its clean counterpart.
  local project_version
  project_version="$(git -C "$ROOT" describe --tags --always --dirty 2>/dev/null || git -C "$ROOT" rev-parse --short HEAD 2>/dev/null || echo unknown)"

  log "Running sonar-scanner (${mode}) against ${ROOT} (version ${project_version}) ..."
  local start_ts end_ts
  start_ts="$(date +%s)"
  if [ "$mode" = native ]; then
    run_native_scanner "$scanner_bin" "$token" "$project_version" "$engine_opts" ${extra_args[@]+"${extra_args[@]}"}
  else
    run_docker_scanner "$token" "$project_version" "$engine_opts" ${extra_args[@]+"${extra_args[@]}"}
  fi
  end_ts="$(date +%s)"
  log "Scanner finished in $((end_ts - start_ts))s."

  local report_file="$ROOT/.scannerwork/report-task.txt"
  [ -f "$report_file" ] || die "scanner did not produce ${report_file}"

  local ce_task_url task_id
  ce_task_url="$(grep '^ceTaskUrl=' "$report_file" | cut -d= -f2- || true)"
  task_id="$(printf '%s' "$ce_task_url" | sed -n 's/.*[?&]id=\([^&]*\).*/\1/p')"
  [ -n "$task_id" ] || die "could not parse compute-engine task id from ${report_file}"

  log "Waiting for compute-engine task ${task_id} (timeout ${CE_TIMEOUT}s) ..."
  local elapsed=0 ce_status="" resp
  while [ "$elapsed" -lt "$CE_TIMEOUT" ]; do
    resp="$(curl -fsS -u "${token}:" "${SONAR_URL}/api/ce/task?id=${task_id}")"
    ce_status="$(echo "$resp" | jq -r '.task.status')"
    case "$ce_status" in
      SUCCESS|FAILED|CANCELED) break ;;
    esac
    sleep "$POLL_INTERVAL"
    elapsed=$((elapsed + POLL_INTERVAL))
    if [ $((elapsed % 15)) -eq 0 ]; then
      log "  ... status=${ce_status} (${elapsed}s elapsed)"
    fi
  done

  [ "$ce_status" = "SUCCESS" ] || die "compute-engine task ended with status=${ce_status}"

  local analysis_id
  analysis_id="$(echo "$resp" | jq -r '.task.analysisId')"
  log "Compute-engine task SUCCESS (analysisId=${analysis_id})."

  local gate_resp gate_status
  gate_resp="$(curl -fsS -u "${token}:" "${SONAR_URL}/api/qualitygates/project_status?analysisId=${analysis_id}")"
  gate_status="$(echo "$gate_resp" | jq -r '.projectStatus.status')"

  echo ""
  if [ "$gate_status" = "OK" ]; then
    echo "Quality gate: PASS"
  else
    echo "Quality gate: FAIL (status=${gate_status})"
  fi
  echo "$gate_resp" | jq -r '
    .projectStatus.conditions[]? |
    "  [\(.status)] \(.metricKey) \(.comparator) \(.errorThreshold // "-") (actual: \(.actualValue // "-"))"
  '
  echo ""
  echo "Dashboard: ${SONAR_URL}/dashboard?id=${PROJECT_KEY}"
  echo ""
  echo "NOTE: this quality gate is ADVISORY. SonarQube Community Build cannot"
  echo "      compare a branch against main, so 'new code' here is measured"
  echo "      against the previous analysis on this shared server, NOT main."
  echo "      The enforcing 'did MY branch introduce this?' gate is:"
  echo "          make sonar-findings && make sonar-branch-findings"
  echo "      which computes the comparison from git (see branch-findings.sh)."
  echo "      This command exits 0 on an ADVISORY FAIL by design; pass --strict"
  echo "      to make it exit non-zero on the advisory verdict too."

  if [ "$strict" -eq 1 ] && [ "$gate_status" != "OK" ]; then
    die "quality gate failed (--strict)"
  fi
  return 0
}

# ---------------------------------------------------------------------------
# gate = coverage + scan
# ---------------------------------------------------------------------------

cmd_gate() {
  cmd_coverage
  cmd_scan "$@"
}

# ---------------------------------------------------------------------------
# findings
# ---------------------------------------------------------------------------

sev_rank() {
  case "$1" in
    BLOCKER) echo 0 ;;
    CRITICAL) echo 1 ;;
    MAJOR) echo 2 ;;
    MINOR) echo 3 ;;
    INFO) echo 4 ;;
    *) echo 9 ;;
  esac
}

fetch_paginated() {
  # $1 = output file, $2 = base URL (no p= param), $3 = jq field holding the array (issues|hotspots)
  local out="$1" base_url="$2" field="$3" token
  token="$(current_token)"
  local tmpdir page=1 resp n
  tmpdir="$(mktemp -d)"
  while :; do
    resp="$(curl -fsS -u "${token}:" "${base_url}&p=${page}")"
    echo "$resp" | jq ".${field}" >"${tmpdir}/page_$(printf '%05d' "$page").json"
    n="$(echo "$resp" | jq ".${field} | length")"
    if [ "$n" -lt 500 ]; then break; fi
    page=$((page + 1))
    if [ "$page" -gt 200 ]; then
      log "findings: aborting pagination for ${field} after 200 pages"
      break
    fi
  done
  jq -s '[.[][]]' "${tmpdir}"/page_*.json >"$out"
  rm -rf "$tmpdir"
}

cmd_findings() {
  require_cmd curl jq
  local min_sev=""
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --severity) min_sev="${2:-}"; shift 2 ;;
      *) die "findings: unknown argument: $1" ;;
    esac
  done
  [ "$(server_status)" = "UP" ] || die "SonarQube is not UP; run 'sonar.sh up' first"

  ensure_local_dir
  log "Fetching issues ..."
  fetch_paginated "$FINDINGS_FILE" \
    "${SONAR_URL}/api/issues/search?componentKeys=${PROJECT_KEY}&resolved=false&ps=500" \
    "issues"
  log "Fetching security hotspots ..."
  fetch_paginated "$HOTSPOTS_FILE" \
    "${SONAR_URL}/api/hotspots/search?projectKey=${PROJECT_KEY}&ps=500" \
    "hotspots"
  chmod 600 "$FINDINGS_FILE" "$HOTSPOTS_FILE"

  # Stamp the export with the analysis it describes (its SCM revision + date),
  # so branch-findings.sh can tell a fresh export from a stale one. The server's
  # issue search always returns its LAST SUCCESSFUL analysis, which a failed or
  # unrelated scan leaves untouched; without this stamp that reads as a pass.
  local meta_resp
  meta_resp="$(curl -fsS -u "$(current_token):" "${SONAR_URL}/api/project_analyses/search?project=${PROJECT_KEY}&ps=1" 2>/dev/null || true)"
  if [ -n "$meta_resp" ] && echo "$meta_resp" | jq -e '.analyses[0].revision' >/dev/null 2>&1; then
    echo "$meta_resp" | jq --arg exportedAt "$(date -u +%Y-%m-%dT%H:%M:%SZ)" '
      .analyses[0] | {revision: .revision, analysisKey: .key, analysisDate: .date, exportedAt: $exportedAt}
    ' >"$ANALYSIS_META_FILE"
    chmod 600 "$ANALYSIS_META_FILE"
  else
    rm -f "$ANALYSIS_META_FILE"
  fi

  local total_issues total_hotspots
  total_issues="$(jq 'length' "$FINDINGS_FILE")"
  total_hotspots="$(jq 'length' "$HOTSPOTS_FILE")"

  echo ""
  echo "Issues: ${total_issues} total"
  jq -r 'group_by(.severity) | map({severity: .[0].severity, n: length})[] | "  \(.severity): \(.n)"' "$FINDINGS_FILE" \
    | sort -t: -k1,1
  echo "By type:"
  jq -r 'group_by(.type) | map({type: .[0].type, n: length})[] | "  \(.type): \(.n)"' "$FINDINGS_FILE"
  echo ""
  echo "Hotspots: ${total_hotspots} total"
  jq -r 'group_by(.vulnerabilityProbability) | map({p: .[0].vulnerabilityProbability, n: length})[] | "  \(.p): \(.n)"' "$HOTSPOTS_FILE"
  echo ""

  local min_rank=9
  if [ -n "$min_sev" ]; then
    min_rank="$(sev_rank "$min_sev")"
    echo "Issues (severity >= ${min_sev}):"
  else
    echo "Issues:"
  fi

  jq -r --argjson minrank "$min_rank" '
    def rank: {"BLOCKER":0,"CRITICAL":1,"MAJOR":2,"MINOR":3,"INFO":4}[.severity] // 9;
    map(select(rank <= $minrank))
    | sort_by(rank)
    | .[]
    | "\(.severity) \(.type) \(.rule) \(.component | sub("^[^:]+:";"")):\(.line // (.textRange.startLine // "-")) \(.message)"
  ' "$FINDINGS_FILE"

  echo ""
  echo "Hotspots:"
  jq -r '
    .[]
    | "HOTSPOT \(.vulnerabilityProbability) \(.ruleKey // .rule // "-") \(.component | sub("^[^:]+:";"")):\(.line // "-") \(.message)"
  ' "$HOTSPOTS_FILE"

  echo ""
  echo "Raw JSON: ${FINDINGS_FILE} (${total_issues} issues), ${HOTSPOTS_FILE} (${total_hotspots} hotspots)"
  if [ -f "$ANALYSIS_META_FILE" ]; then
    echo "Analysis: revision $(jq -r '.revision // "?"' "$ANALYSIS_META_FILE") at $(jq -r '.analysisDate // "?"' "$ANALYSIS_META_FILE")"
  fi
}

# ---------------------------------------------------------------------------
# down / purge
# ---------------------------------------------------------------------------

cmd_down() {
  require_cmd docker
  compose down
}

cmd_purge() {
  require_cmd docker
  if [ -n "${SONAR_IMAGE:-}" ]; then
    log "note: SONAR_IMAGE=${SONAR_IMAGE} is set; unset it before the next up, or the"
    log "      fresh volume is created on that release instead of the pinned one."
  fi
  compose down -v
  # The recorded version described the volume that was just dropped.
  rm -f "$SERVER_VERSION_FILE"
}

# ---------------------------------------------------------------------------
# dispatch
# ---------------------------------------------------------------------------

usage() {
  cat <<EOF
Usage: $0 <up|bootstrap|coverage|scan|gate|findings|down|purge> [options]

  up                  start SonarQube, wait for it, bootstrap credentials
  bootstrap           idempotently ensure a working admin token exists
  coverage            generate frontend lcov + both Go coverprofiles
  scan [--strict]     run the scanner, report the quality gate
                      (--strict: exit non-zero if the gate fails). Uses
                      whatever coverage reports already exist on disk;
                      run 'coverage' or 'gate' first to refresh them.
  gate [--strict]     coverage, then scan (the full agent loop)
  findings [--severity MIN]
                      fetch issues + hotspots, print a summary
  down                docker compose down (keep volumes)
  purge               docker compose down -v (drop all data)

Environment:
  SONAR_IMAGE          server image (default: the pin in docker-compose.yml)
  SONAR_SCANNER_MODE   docker, native or auto (default: auto -- native when
                       a sonar-scanner is available and the docker host or
                       this machine is arm64, where the amd64-only scanner
                       image would run emulated)
  SONAR_SCANNER_BIN    native scanner to run (default: sonar-scanner on
                       PATH; 'brew install sonar-scanner'; at least
                       ${NATIVE_SCANNER_MIN_VERSION})
  SONAR_SCANNER_IMAGE  scanner image (default: ${SCANNER_IMAGE_DEFAULT})
  SONAR_SCANNER_OPTS   the scanner LAUNCHER's JVM options (default: -Xmx2048m)
  SONAR_SCANNER_JAVA_OPTS
                       the analysis (engine) JVM's options. The Go analysis
                       of this repo needs about 4 GB of heap (default:
                       ${ENGINE_JAVA_OPTS_NATIVE_DEFAULT} native, ${ENGINE_JAVA_OPTS_DOCKER_DEFAULT} docker; docker
                       mode needs a docker VM of at least about 8 GB)
  SONAR_SCANNER_EXTRA_ARGS
                       extra scanner arguments, split on whitespace, e.g.
                       -Dsonar.javascript.node.maxspace=4608
  SONAR_UP_TIMEOUT     seconds to wait for the server (default: 300)
  SONAR_CE_TIMEOUT     seconds to wait for the analysis (default: 900)
  SONAR_LOCAL_DIR      credentials and exports (default: the main worktree's
                       .sonar-local)
EOF
}

main() {
  local cmd="${1:-}"
  [ -n "$cmd" ] || { usage; exit 1; }
  shift
  case "$cmd" in
    up) cmd_up "$@" ;;
    bootstrap) cmd_bootstrap "$@" ;;
    coverage) cmd_coverage "$@" ;;
    scan) cmd_scan "$@" ;;
    gate) cmd_gate "$@" ;;
    findings) cmd_findings "$@" ;;
    down) cmd_down "$@" ;;
    purge) cmd_purge "$@" ;;
    -h|--help) usage ;;
    *) log "unknown subcommand: $cmd"; usage; exit 1 ;;
  esac
}

# Run only when executed, so scripts/sonar/sonar.test.sh can source the
# functions and drive them against stubs.
if [ "${BASH_SOURCE[0]}" = "$0" ]; then
  main "$@"
fi
