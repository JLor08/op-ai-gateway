#!/usr/bin/env python3
"""Update Claude Code's terminal model picker from a gateway; Python 3.9+.

Requires Claude Code 2.1.242+. Only the two model catalog GETs are sent.
Gateway credentials stay in the user's settings and private backups.
Keep all four gateway setup/update scripts in the same directory.
"""

import argparse
import copy
import json
import math
import os
from pathlib import Path
import re
import sys

from setup_desktop_gateway import (
    apply_setup, normalize_gateway_url, object_from_snapshot, snapshot_file,
)
from update_desktop_gateway_models import SyncError, build_models, fetch_rows, index_rows


PROVIDER_FLAGS = ("CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY",
                  "CLAUDE_CODE_USE_ANTHROPIC_AWS", "CLAUDE_CODE_USE_ANTHROPIC_GOOGLE_CLOUD",
                  "CLAUDE_CODE_USE_MANTLE", "CLAUDE_CODE_USE_GATEWAY")
CAPABILITY_LABELS = (("vision", "Vision"), ("trained_for_tool_use", "Tools"),
                     ("image", "Bildgenerierung"), ("image_edit", "Bildbearbeitung"))
# Original native picker text, captured from Claude Code 2.1.292 on 2026-10-15.
# These are exact model IDs, not family-wide guesses for future models.
# Prices, where present in the original text, are Anthropic list prices.
# Legacy text comes from its native per-version descriptors. Upgrade notices
# omit instructions to select a family alias, which a gateway may pin elsewhere.
ANTHROPIC_DESCRIPTIONS = {
    "claude-sonnet-4-5-20250929": "Newer version available",
    "claude-opus-4-5-20251101": "Newer version available",
    "claude-fable-5": "Fable 5 · Most capable for your hardest and longest-running tasks",
    "claude-fable-5-1": "Fable 5.1 · Most capable for your hardest and longest-running tasks · $10/$50 per Mtok",
    "claude-haiku-4-5-20251001": "Haiku 4.5 · Fastest for quick answers · $1/$5 per Mtok",
    "claude-opus-4-6": "Opus 4.6 · Legacy",
    "claude-opus-4-7": "Opus 4.7 · Legacy",
    "claude-opus-4-8": "Opus 4.8 · Legacy",
    "claude-opus-5": "Opus 5 · Previous Opus version",
    "claude-opus-5-5": "Opus 5.5 · Best for everyday, complex tasks · $4/$20 per Mtok",
    "claude-sonnet-4-6": "Sonnet 4.6 · Legacy",
    "claude-sonnet-5": "Sonnet 5 · Previous Sonnet version",
    "claude-sonnet-5-5": "Sonnet 5.5 · Efficient for routine tasks · $2/$10 per Mtok",
    # Exact description in Anthropic's public model catalog, version 2336:
    # https://downloads.claude.ai/model-catalog/v1/catalog.json (surface cc).
    "claude-haiku-5-5": "Fastest for quick answers",
}


def default_settings_path(home=None, environ=None):
    home = Path.home() if home is None else Path(home)
    environ = os.environ if environ is None else environ
    root = Path(environ["CLAUDE_CONFIG_DIR"]).expanduser() if environ.get("CLAUDE_CONFIG_DIR") else home / ".claude"
    return root / "settings.json"


def validate_secret(secret):
    if (not isinstance(secret, str) or not secret.strip() or secret != secret.strip()
            or any(ord(c) < 32 or ord(c) > 126 for c in secret)):
        raise SyncError("Ein gültiger statischer Gateway-Token fehlt.")
    return secret


def settings_env(current):
    env = current.get("env", {})
    if not isinstance(env, dict) or any(not isinstance(v, str) for v in env.values()):
        raise SyncError("env in den CLI-Einstellungen muss ein Objekt mit Textwerten sein.")
    for key in PROVIDER_FLAGS:
        if env.get(key, "").lower() in ("1", "true", "yes", "on"):
            raise SyncError("Ein anderer CLI-Provider ist aktiviert: " + key + ". Vor der Gateway-Einrichtung prüfen.")
    if re.search(r"^\s*(?:authorization|x-api-key)\s*:", env.get("ANTHROPIC_CUSTOM_HEADERS", ""), re.I | re.M):
        raise SyncError("ANTHROPIC_CUSTOM_HEADERS enthält einen eigenen Auth-Header. Vor der Gateway-Einrichtung prüfen.")
    return env


def picker_index(current):
    picker = current.get("modelPicker", {"options": []})
    if not isinstance(picker, dict) or not isinstance(picker.get("options"), list):
        raise SyncError("modelPicker muss ein Objekt mit einer options-Liste sein.")
    indexed = {}
    for option in picker["options"]:
        name = option.get("model") if isinstance(option, dict) else None
        if (not isinstance(name, str) or not name.strip() or name != name.strip()
                or name in indexed or "label" in option and not isinstance(option["label"], str)):
            raise SyncError("Die vorhandene CLI-Modellliste enthält ungültige oder doppelte Einträge.")
        indexed[name] = option
    return indexed


def is_anthropic_original(row):
    return not row.get("original_model_id") and row["id"].startswith("claude-")


def description_for(row, extra):
    if is_anthropic_original(row):
        return ANTHROPIC_DESCRIPTIONS.get(row["id"], "")
    metadata = extra.get(row["id"], extra.get(row.get("original_model_id"), {}))
    length = metadata.get("context_length", row.get("context_length"))
    parts = []
    if type(length) is int and length > 0:
        parts.append(format(length, ",").replace(",", ".") + " Tokens Kontext")
    capabilities = metadata.get("capabilities", row.get("capabilities"))
    if isinstance(capabilities, dict):
        parts.extend(label for key, label in CAPABILITY_LABELS if capabilities.get(key) is True)
    # These are display hints only. Missing or malformed metadata makes no claim.
    while parts and len(" · ".join(parts)) > 100:
        parts.pop()
    return " · ".join(parts)


def build_cli_settings(current, base, secret, auth_scheme, rows, enrichment, seed_models=None):
    if not isinstance(current, dict):
        raise SyncError("Die CLI-Einstellungen müssen ein JSON-Objekt sein.")
    base, secret = normalize_gateway_url(base), validate_secret(secret)
    if auth_scheme not in ("bearer", "x-api-key"):
        raise SyncError("Unbekanntes Gateway-Authentifizierungsschema.")
    env = copy.deepcopy(settings_env(current))
    old = picker_index(current)
    primary, extra = index_rows(rows), index_rows(enrichment)
    existing = [{"name": name, **({"labelOverride": entry["label"]} if entry.get("label") else {})}
                for name, entry in old.items()]
    if seed_models:
        existing.extend(copy.deepcopy(entry) for entry in seed_models if entry["name"] not in old)
    models = build_models(rows, existing)
    options = []
    for model in models:
        name = model["name"]
        option = copy.deepcopy(old.get(name, {}))
        option.update({"model": name, "label": model.get("labelOverride") or name})
        description = description_for(primary[name], extra)
        if description:
            option["description"] = description
        else:
            option.pop("description", None)
        options.append(option)
    offered = {option["model"] for option in options}
    selected = current.get("model")
    if not isinstance(selected, str) or selected not in offered:
        selected = next((model["name"] for model in models
                         if primary[model["name"]].get("original_model_id") == "qwen3.8-best-loaded"),
                        options[0]["model"])
    env["ANTHROPIC_BASE_URL"] = base
    chosen_key, other_key = (("ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY") if auth_scheme == "bearer"
                             else ("ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"))
    env[chosen_key] = secret
    env.pop(other_key, None)
    # A settings-scoped ANTHROPIC_MODEL would override the explicit default.
    env.pop("ANTHROPIC_MODEL", None)
    # Pin /model's Default row to an exact route instead of allowing the CLI
    # to choose a family alias and implicitly append a [1m] variant.
    env["ANTHROPIC_DEFAULT_MODEL"] = selected
    # /model retains a Default row. Its family and background choices must route
    # to offered IDs too, including when a token grants only local models.
    for family in ("OPUS", "SONNET", "HAIKU", "FABLE"):
        key = "ANTHROPIC_DEFAULT_" + family + "_MODEL"
        if env.get(key) not in offered:
            env[key] = next((m["name"] for m in models
                             if re.search(r"(?:^|[-_.])" + family.lower() + r"(?:$|[-_.])", m["name"].lower())), selected)
    if env.get("ANTHROPIC_SMALL_FAST_MODEL") not in offered:
        env["ANTHROPIC_SMALL_FAST_MODEL"] = env["ANTHROPIC_DEFAULT_HAIKU_MODEL"]
    updated = copy.deepcopy(current)
    updated["env"], updated["model"] = env, selected
    picker = copy.deepcopy(current.get("modelPicker", {}))
    picker.update({"options": options, "replaceBuiltInOptions": True})
    updated["modelPicker"] = picker
    return updated


def credentials_from_settings(current):
    env = settings_env(current)
    bearer, api_key = env.get("ANTHROPIC_AUTH_TOKEN"), env.get("ANTHROPIC_API_KEY")
    if bool(bearer) == bool(api_key):
        raise SyncError("Genau einen Gateway-Token in den CLI-Einstellungen hinterlegen; zuerst setup_cli_gateway.py ausführen.")
    return (normalize_gateway_url(env.get("ANTHROPIC_BASE_URL")),
            validate_secret(bearer or api_key), "bearer" if bearer else "x-api-key")


def sync_settings(args, credentials=None, seed_models=None, source_expected=None, setup=False):
    path = Path(args.settings).expanduser().absolute()
    raw = snapshot_file(path)
    current = object_from_snapshot(raw)
    # Validate local settings before contacting the gateway.
    settings_env(current)
    picker_index(current)
    base, secret, scheme = credentials or credentials_from_settings(current)
    expected = dict(source_expected or {})
    if any(path.resolve() == source.resolve() for source in expected):
        raise SyncError("CLI-Einstellungen und Desktop-Quelldateien müssen verschiedene Dateien sein.")
    expected[path] = raw
    rows = fetch_rows(base, secret, "/anthropic/v1/models", args.timeout, scheme)
    warnings = []
    try:
        extra = fetch_rows(base, secret, "/v1/models", args.timeout, scheme)
    except SyncError:
        extra = []
        warnings.append("Optionale Kontext-/Capability-Daten konnten nicht geladen werden.")
    updated = build_cli_settings(current, base, secret, scheme, rows, extra, seed_models)
    if current.get("availableModels") or current.get("deniedModels"):
        warnings.append("Vorhandene Modellbeschränkungen bleiben aktiv und können die Auswahl einschränken.")
    if any(os.environ.get(k) for k in ("ANTHROPIC_MODEL", "ANTHROPIC_BASE_URL", "ANTHROPIC_AUTH_TOKEN",
                                      "ANTHROPIC_API_KEY") + PROVIDER_FLAGS):
        warnings.append("Extern gesetzte Claude-Umgebungsvariablen können die lokale Konfiguration übersteuern.")
    backup = Path(args.backup_dir).expanduser() if args.backup_dir else path.parent / "backups"
    result = apply_setup(expected, {path: updated}, backup, args.dry_run,
                         backup_prefix="cli-gateway-setup-" if setup else "cli-gateway-sync-")
    result.update({"dry_run": args.dry_run, "settings_path": str(path),
                   "model_count": len(updated["modelPicker"]["options"]),
                   "description_count": sum(bool(m.get("description")) for m in updated["modelPicker"]["options"]),
                   "default_model": updated["model"], "warnings": warnings})
    print(json.dumps(result, ensure_ascii=False, indent=2))
    print("Vorschau abgeschlossen; keine Dateien geschrieben." if args.dry_run else
          "Claude Code im Terminal neu starten und /model öffnen." if result["changed_files"] else
          "Die CLI-Modellliste ist aktuell.")
    return 0


def common_arguments(parser):
    parser.add_argument("--settings", default=str(default_settings_path()), help="Ziel: CLI-Benutzereinstellungen")
    parser.add_argument("--backup-dir", help="Private Sicherungen (Standard: backups neben settings.json)")
    parser.add_argument("--timeout", type=float, default=30, help="HTTP-Zeitlimit in Sekunden")
    parser.add_argument("--dry-run", action="store_true", help="Kataloge abrufen und prüfen, keine Dateien schreiben")


def run_safely(action):
    try:
        return action()
    except (KeyboardInterrupt, EOFError):
        print("\nAbgebrochen.", file=sys.stderr)
        return 130
    except SyncError as error:
        print("Fehler: " + str(error), file=sys.stderr)
    except (OSError, ValueError, TypeError, KeyError):
        print("Fehler: CLI-Einrichtung fehlgeschlagen; Dateien und Gateway-Konfiguration prüfen.", file=sys.stderr)
    return 1


def prepare_output():
    for stream in (sys.stdout, sys.stderr):
        if hasattr(stream, "reconfigure"):
            stream.reconfigure(encoding="utf-8", errors="backslashreplace")


def main(argv=None):
    prepare_output()
    parser = argparse.ArgumentParser(description=__doc__)
    common_arguments(parser)
    args = parser.parse_args(argv)
    if not math.isfinite(args.timeout) or args.timeout <= 0:
        parser.error("--timeout muss positiv und endlich sein")
    return run_safely(lambda: sync_settings(args))


if __name__ == "__main__":
    sys.exit(main())
