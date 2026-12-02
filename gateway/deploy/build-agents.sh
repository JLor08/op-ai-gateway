#!/usr/bin/env sh
# SPDX-License-Identifier: AGPL-3.0-only
# Copyright (C) 2026 OnPrem AI Gateway contributors

# Cross-compile the server-agent for all supported targets into $AGENT_OUT_DIR and
# write manifest.json; do the same for gateway-connect (the second Go module) into
# $AGENT_OUT_DIR/connect. Gated by BUILD_AGENTS: unless true/1/yes this is a no-op
# (exit 0) so a deploy that does not need a rebuild stays fast and keeps the
# existing volume contents.
set -eu

OUT="${AGENT_OUT_DIR:-/agents}"
SRC="${AGENT_SRC_DIR:-/src}"
CONNECT_SRC="${CONNECT_SRC_DIR:-/src-connect}"
TARGETS="${AGENT_TARGETS:-linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64}"

case "${BUILD_AGENTS:-false}" in
  true|TRUE|True|1|yes|YES) ;;
  *) echo "build-agents: BUILD_AGENTS not enabled — skipping build, keeping existing $OUT"; exit 0 ;;
esac

GOVER="$(go version | awk '{print $3}')"
BUILT_AT="${AGENT_BUILT_AT:-$(date -u +%Y-%m-%dT%H:%M:%SZ)}"

# build_set <label> <src_dir> <out_dir> <binary_prefix> <version_file> <version_json_key>
# Cross-compiles the module in <src_dir> for every target into <out_dir> as
# <binary_prefix>-<os>-<arch>[.exe] and writes <out_dir>/manifest.json, whose
# version field is named <version_json_key>.
build_set() {
  label="$1"; src="$2"; out="$3"; prefix="$4"; vfile="$5"; vkey="$6"

  mkdir -p "$out"
  chmod 0755 "$out"
  cd "$src"

  # Single-source the version from the code (it is compiled into the binary too).
  version="$(sed -n 's/.*Version = "\(.*\)".*/\1/p' "$vfile" | head -n1)"

  entries=""
  for t in $TARGETS; do
    os="${t%/*}"; arch="${t#*/}"
    name="${prefix}-${os}-${arch}"
    [ "$os" = "windows" ] && name="${name}.exe"
    echo "build-agents: [$label] building $name"
    CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath -ldflags="-s -w" -o "$out/$name" .
    size="$(wc -c < "$out/$name" | tr -d ' ')"
    sha="$(sha256sum "$out/$name" | awk '{print $1}')"
    entry="{\"os\":\"$os\",\"arch\":\"$arch\",\"filename\":\"$name\",\"size\":$size,\"sha256\":\"$sha\"}"
    if [ -z "$entries" ]; then entries="$entry"; else entries="$entries,$entry"; fi
  done

  # Write atomically (temp in the same dir, then rename) so a reader never sees a
  # half-written manifest. NOTE: mktemp creates the temp 0600; chmod it to 0644 BEFORE
  # the rename so the nonroot backend (UID 65532) that serves this volume read-only can
  # actually read the manifest — otherwise loadAgentManifest gets permission-denied and
  # the download list shows as unavailable. (The go-build binaries are already 0755.)
  tmp="$(mktemp "$out/.manifest.XXXXXX")"
  printf '{"schema":1,"%s":"%s","go_version":"%s","built_at":"%s","binaries":[%s]}\n' \
    "$vkey" "$version" "$GOVER" "$BUILT_AT" "$entries" > "$tmp"
  chmod 0644 "$tmp"
  mv -f "$tmp" "$out/manifest.json"
  echo "build-agents: [$label] wrote $out/manifest.json (version=$version)"
}

build_set agent "$SRC" "$OUT" server-agent internal/agent/agent.go agent_version
build_set connect "$CONNECT_SRC" "$OUT/connect" gateway-connect internal/version/version.go version
