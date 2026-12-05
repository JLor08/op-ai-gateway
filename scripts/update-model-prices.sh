#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
# Copyright (C) 2026 OnPrem AI Gateway contributors

#
# update-model-prices.sh
#
# Refresh the embedded vendor price snapshot used by internal/pricing from the
# LiteLLM price table (MIT licensed, data only). The upstream file is fetched
# at a pinned commit into a fresh temporary directory, filtered with jq, and
# only the filtered result is written into the repository. Nothing from the
# download is ever executed. The filter keeps text models (LiteLLM mode "chat"
# or "responses"; the Codex and pro families are responses-only) of the
# providers openai, anthropic, gemini, xai and openrouter, with their price
# fields only.
#
# Override the pinned commit with LITELLM_COMMIT=<sha>.
#
set -euo pipefail

LITELLM_COMMIT="${LITELLM_COMMIT:-00dcb768356a6d8c8fdfb840bd59c10a812be530}"

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
OUT="$ROOT/gateway/backend/internal/pricing/litellm_snapshot.json"
URL="https://raw.githubusercontent.com/BerriAI/litellm/${LITELLM_COMMIT}/model_prices_and_context_window.json"

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

curl -fsSL "$URL" -o "$TMP/raw.json"

FETCHED_AT="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

jq -S --arg commit "$LITELLM_COMMIT" --arg at "$FETCHED_AT" '
  def keep: ["input_cost_per_token", "output_cost_per_token",
             "cache_read_input_token_cost", "cache_creation_input_token_cost",
             "input_cost_per_token_above_200k_tokens",
             "output_cost_per_token_above_200k_tokens"];
  {
    "_meta": {"source_commit": $commit, "fetched_at": $at},
    "models": (
      to_entries
      | map(select(.key != "sample_spec"
                   and (.value | type) == "object"
                   and (.value.mode == "chat" or .value.mode == "responses")
                   and (.value.litellm_provider as $p
                        | ["openai", "anthropic", "gemini", "xai", "openrouter"] | index($p))))
      | map({key: .key,
             value: ({litellm_provider: .value.litellm_provider}
                     + (.value | with_entries(select(.key as $k | keep | index($k)))))})
      | from_entries
    )
  }' "$TMP/raw.json" > "$TMP/filtered.json"

mkdir -p "$(dirname "$OUT")"
mv "$TMP/filtered.json" "$OUT"
echo "wrote $OUT ($(jq '.models | length' "$OUT") models, commit $LITELLM_COMMIT)"
