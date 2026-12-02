#!/usr/bin/env python3
"""Sync Claude Desktop from OP AI Gateway on macOS/Windows; Python 3.9+.

Only GET /anthropic/v1/models and GET /v1/models are sent to the gateway.
Credentials stay in the existing Desktop configuration and private backups.
Run with --dry-run to preview without writing files.
"""

import argparse
import copy
from datetime import datetime, timezone
import ipaddress
import json
import math
import os
from pathlib import Path
import re
import sys
import tempfile
import urllib.error
import urllib.parse
import urllib.request


ALIAS_PREFIX = "anthropic-local-"
# Observed in Claude Desktop 2.37337.1. Labels are deliberately not filtered.
BLOCKED_IDS = re.compile(
    r"ark-code|astron|command-r|deepseek|doubao|gemini|gemma|glm|gpt|grok|hermes|hy3|"
    r"kimi|lfm|\bling\b|llama|longcat|mimo|minimax|mistral|mixtral|moonshot|nemotron|"
    r"openai|phi-|qianfan|qwen|tc-code|\bunic\b|yi-|stepfun|step-3|seed-|bytedance|"
    r"hunyuan|granite|amazon\.nova|nova-|devstral|ministral|ernie|codex|arcee|trinity|"
    r"abab|phi\d|\bk2\.|\bm2\.|jamba|arctic|solar|mercury|zamba|kat-coder|\bds-|dpsk",
    re.IGNORECASE,
)
ANTHROPIC_MARKERS = re.compile(r"claude|anthropic|sonnet|opus|haiku|fable|mythos", re.I)


class SyncError(Exception):
    """An actionable, credential-free error safe to show on the console."""


def default_config_library(home=None, environ=None, platform=None):
    """Locate this user's Desktop library, including Windows' legacy path."""
    home = Path.home() if home is None else Path(home)
    environ = os.environ if environ is None else environ
    platform = sys.platform if platform is None else platform
    # Desktop uses this override directly: do not add a Claude-3p suffix.
    override = environ.get("CLAUDE_USER_DATA_DIR")
    if override:
        return Path(override).expanduser() / "configLibrary"
    if platform == "win32":
        local = Path(environ.get("LOCALAPPDATA") or home / "AppData/Local")
        roaming = Path(environ.get("APPDATA") or home / "AppData/Roaming")
        candidates = [root / "Claude-3p/configLibrary" for root in (local, roaming)]
        # Desktop migrates Roaming only while the entire Local root is absent.
        # An existing Local root therefore wins even before its first profile.
        if candidates[0].parent.exists():
            return candidates[0]
        return next((path for path in candidates if (path / "_meta.json").is_file()), candidates[0])
    if platform == "darwin":
        return home / "Library/Application Support/Claude-3p/configLibrary"
    raise SyncError("Desktop-Bibliothek nicht automatisch erkannt; --config oder --config-library angeben.")


def read_json(raw):
    def invalid_constant(value):
        raise ValueError("Non-finite JSON value")
    try:
        return json.loads(raw, parse_constant=invalid_constant)
    except (ValueError, UnicodeError):
        raise SyncError("Ungültiges JSON; keine Konfiguration geändert.") from None


def index_rows(rows):
    if not isinstance(rows, list):
        raise SyncError("Die Modellliste muss ein JSON-Array sein.")
    indexed = {}
    for row in rows:
        if not isinstance(row, dict):
            raise SyncError("Die Modellliste enthält einen ungültigen Eintrag.")
        model_id = row.get("id")
        if not isinstance(model_id, str) or not model_id.strip() or model_id != model_id.strip():
            raise SyncError("Die Modellliste enthält eine ungültige Modell-ID.")
        if model_id in indexed:
            raise SyncError("Der Katalog enthält doppelte Modell-IDs; Abgleich abgebrochen.")
        indexed[model_id] = row
    return indexed


def compatible_id(model_id):
    return bool(ANTHROPIC_MARKERS.search(model_id)) and not BLOCKED_IDS.search(model_id)


def short_name(name, preserve_mtp=True):
    """Shorten technical local model names without altering their routing IDs."""
    name = name.rsplit("/", 1)[-1]
    base, _, quant = name.partition(":")
    base = re.sub(r"-GGUF", "", base, flags=re.I)
    if not preserve_mtp:
        base = re.sub(r"-MTP", "", base, flags=re.I)
    base = re.sub(r"^qwen(\d+(?:\.\d+)?)", r"Qwen \1", base, flags=re.I)
    base = re.sub(r"^gpt-oss", "GPT-OSS", base, flags=re.I)
    base = base.replace("GPT-OSS", "GPT_OSS").replace("Flash-Next", "Flash_Next")
    base = base.replace("-", " ").replace("GPT_OSS", "GPT-OSS").replace("Flash_Next", "Flash-Next")
    base = re.sub(r"\b(\d+)b\b", r"\1B", base, flags=re.I)
    base = re.sub(r"\bfp8\b", "FP8", base, flags=re.I)
    base = re.sub(r"\bmtp\b", "MTP", base, flags=re.I)
    base = re.sub(r"\b(best|fast|coder|next|loaded)\b", lambda m: m[0].title(), base, flags=re.I)
    if quant:
        quant = re.sub(r"-Fix$", "", quant, flags=re.I)
        quant = re.sub(r"^UD-", "", quant, flags=re.I)
        quant = re.sub(r"^(Q\d+)_K_XL$", r"\1", quant, flags=re.I)
        base += " " + quant.replace("_T", "-T")
    return base.strip()


def existing_index(models):
    if not isinstance(models, list):
        raise SyncError("inferenceModels muss eine Liste sein.")
    indexed = {}
    for model in models:
        if not isinstance(model, dict) or not isinstance(model.get("name"), str) or not model["name"].strip():
            raise SyncError("Die vorhandene Desktop-Modellliste ist ungültig.")
        if model["name"] in indexed:
            raise SyncError("Die vorhandene Desktop-Modellliste enthält doppelte IDs.")
        indexed[model["name"]] = model
    return indexed


def build_models(rows, existing_models):
    indexed = index_rows(rows)
    existing = existing_index(existing_models)
    targets = set()
    for model_id, row in indexed.items():
        if model_id.startswith(ALIAS_PREFIX) or "original_model_id" in row:
            original = row.get("original_model_id")
            if not isinstance(original, str) or not original.strip() or original != original.strip() or original == model_id:
                raise SyncError("Ein Alias hat keine gültige original_model_id. Automatische Gateway-Aliase prüfen.")
            if not compatible_id(model_id):
                raise SyncError("Ein Gateway-Alias wird vom bekannten Claude-Modellfilter abgewiesen.")
            targets.add(original)
    chosen = {}
    for model_id, row in indexed.items():
        if model_id in targets or not compatible_id(model_id):
            continue
        entry = copy.deepcopy(existing.get(model_id, {"name": model_id}))
        if row.get("original_model_id"):
            label = row.get("display_name") or row["original_model_id"]
            if not isinstance(label, str):
                raise SyncError("Ein Modell-Anzeigename ist ungültig.")
            generated = short_name(label)
            target = row["original_model_id"]
            if (re.search(r"(?<![A-Za-z0-9])mtp(?![A-Za-z0-9])", target, re.I)
                    and not re.search(r"\bmtp\b", generated, re.I)):
                generated += " MTP"
            old_generated = short_name(label, preserve_mtp=False)
            if not entry.get("labelOverride") or entry["labelOverride"] == old_generated:
                entry["labelOverride"] = generated
        if (row.get("original_model_id", "").lower().endswith("-loaded")
                and not re.search(r"\bloaded\b", entry["labelOverride"], re.I)):
            entry["labelOverride"] += " Loaded"
        chosen[model_id] = entry
    if not chosen:
        raise SyncError("Keine verwendbaren Claude-Modelle gefunden; bestehende Liste bleibt erhalten.")
    def sort_key(name):
        label = chosen[name].get("labelOverride") or indexed[name].get("display_name") or name
        if not isinstance(label, str):
            raise SyncError("Ein Modell-Anzeigename ist ungültig.")
        return (bool(indexed[name].get("original_model_id")), label.casefold(), name.casefold())
    # Keep Anthropic originals together, then sort local aliases by the names
    # people actually see in Desktop and the terminal picker.
    return [chosen[name] for name in sorted(chosen, key=sort_key)]


def build_manifest(base_url, anthropic_rows, openai_rows, models):
    primary = index_rows(anthropic_rows)
    extra = index_rows(openai_rows)
    records = []
    for model in models:
        row = primary[model["name"]]
        original = row.get("original_model_id")
        if not original:
            continue
        # The alias wins; the source ID is a fallback for other API flavors.
        metadata = extra.get(row["id"], extra.get(original, {}))
        length = metadata.get("context_length", row.get("context_length"))
        if length is not None and (type(length) is not int or length <= 0):
            raise SyncError("Ungültige context_length im Modellkatalog.")
        record = {"id": row["id"], "target": original,
                  "label": model.get("labelOverride") or row.get("display_name") or original,
                  "context_length": length}
        capabilities = metadata.get("capabilities", row.get("capabilities"))
        if capabilities is not None:
            if not isinstance(capabilities, dict) or any(type(v) is not bool for v in capabilities.values()):
                raise SyncError("Ungültige capabilities im Modellkatalog.")
            record["capabilities"] = copy.deepcopy(capabilities)
        records.append(record)
    return {"schema_version": 1, "gateway": base_url,
            "source": "/anthropic/v1/models", "models": records}


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        raise SyncError("Gateway-Weiterleitung abgelehnt; konfigurierte Basis-URL prüfen.")


def validate_base(base):
    if not isinstance(base, str) or not base:
        raise SyncError("inferenceGatewayBaseUrl fehlt.")
    parsed = urllib.parse.urlsplit(base)
    if not parsed.hostname or parsed.username is not None or parsed.password is not None or parsed.query or parsed.fragment:
        raise SyncError("Die Gateway-URL darf keine Zugangsdaten, Query oder Fragment enthalten.")
    local = parsed.hostname.lower() == "localhost"
    try:
        local = local or ipaddress.ip_address(parsed.hostname).is_loopback
    except ValueError:
        pass
    if parsed.scheme != "https" and not (parsed.scheme == "http" and local):
        raise SyncError("HTTPS erforderlich; HTTP ist nur für Loopback-Adressen erlaubt.")
    return base.rstrip("/")


def fetch_rows(base, secret, endpoint, timeout, auth_scheme="bearer"):
    base = validate_base(base)
    headers = {"Accept": "application/json", "anthropic-version": "2023-06-01"}
    if auth_scheme == "bearer":
        headers["Authorization"] = "Bearer " + secret
    elif auth_scheme == "x-api-key":
        headers["x-api-key"] = secret
    else:
        raise SyncError("Unbekanntes inferenceGatewayAuthScheme; erwartet bearer oder x-api-key.")
    request = urllib.request.Request(base + endpoint, headers=headers, method="GET")
    try:
        with urllib.request.build_opener(NoRedirect()).open(request, timeout=timeout) as response:
            raw = response.read(16 * 1024 * 1024 + 1)
    except urllib.error.HTTPError as error:
        raise SyncError("GET %s: HTTP %d." % (endpoint, error.code)) from None
    except (urllib.error.URLError, TimeoutError, OSError):
        raise SyncError("Gateway nicht erreichbar, Zeitlimit oder TLS-Fehler.") from None
    if len(raw) > 16 * 1024 * 1024:
        raise SyncError("Die Modellantwort überschreitet 16 MiB.")
    payload = read_json(raw)
    if not isinstance(payload, dict) or not isinstance(payload.get("data"), list):
        raise SyncError("Die Modellantwort muss ein Objekt mit data-Liste sein.")
    if payload.get("has_more"):
        raise SyncError("Die Modellantwort ist paginiert/unvollständig; Abgleich abgebrochen.")
    index_rows(payload["data"])
    return payload["data"]


def encode_json(value):
    return (json.dumps(value, ensure_ascii=False, indent=2, allow_nan=False) + "\n").encode("utf-8")


def private_write(path, raw):
    fd = os.open(str(path), os.O_WRONLY | os.O_CREAT | os.O_EXCL | getattr(os, "O_BINARY", 0), 0o600)
    with os.fdopen(fd, "wb") as handle:
        handle.write(raw)
        handle.flush()
        os.fsync(handle.fileno())


def stage_file(path, raw):
    path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    fd, temporary = tempfile.mkstemp(prefix="." + path.name + ".", dir=str(path.parent))
    try:
        with os.fdopen(fd, "wb") as handle:
            # mkstemp creates mode 0600 on POSIX; Windows uses inherited ACLs.
            handle.write(raw)
            handle.flush()
            os.fsync(handle.fileno())
    except BaseException:
        Path(temporary).unlink(missing_ok=True)
        raise
    return Path(temporary)


def apply_sync(config_path, expected_bytes, new_config, manifest_path, manifest,
               backup_root, dry_run=False):
    config_path, manifest_path, backup_root = map(Path, (config_path, manifest_path, backup_root))
    if config_path.resolve() == manifest_path.resolve():
        raise SyncError("Konfiguration und Manifest müssen verschiedene Dateien sein.")
    if config_path.is_symlink() or manifest_path.is_symlink():
        raise SyncError("Konfiguration und Manifest dürfen keine symbolischen Links sein.")
    if config_path.read_bytes() != expected_bytes:
        raise SyncError("Die Desktop-Konfiguration wurde parallel geändert. Abgleich erneut starten.")
    old_config = read_json(expected_bytes)
    manifest_bytes = manifest_path.read_bytes() if manifest_path.exists() else None
    old_manifest = read_json(manifest_bytes) if manifest_bytes is not None else None
    result = {"config_changed": old_config != new_config,
              "manifest_changed": old_manifest != manifest, "backup": None}
    if dry_run or not (result["config_changed"] or result["manifest_changed"]):
        return result
    # Encode/validate before creating backups or replacing either target.
    config_raw, manifest_raw = encode_json(new_config), encode_json(manifest)
    backup_root.mkdir(parents=True, exist_ok=True, mode=0o700)
    stamp = datetime.now(timezone.utc).strftime("%Y%m%d-%H%M%S-%f")
    backup = backup_root / ("desktop-gateway-sync-" + stamp)
    backup.mkdir(mode=0o700)
    private_write(backup / "desktop-config.json", expected_bytes)
    if manifest_bytes is not None:
        private_write(backup / "desktop-gateway-models.json", manifest_bytes)
    private_write(backup / "state.json", encode_json({"config_path": str(config_path),
                                                     "manifest_path": str(manifest_path)}))
    staged = []
    try:
        if result["config_changed"]:
            staged.append((stage_file(config_path, config_raw), config_path))
        if result["manifest_changed"]:
            staged.append((stage_file(manifest_path, manifest_raw), manifest_path))
        current_manifest = manifest_path.read_bytes() if manifest_path.exists() else None
        if config_path.read_bytes() != expected_bytes or current_manifest != manifest_bytes:
            raise SyncError("Konfiguration oder Manifest wurde parallel geändert; nichts ersetzt.")
        for temporary, destination in staged:
            os.replace(str(temporary), str(destination))
    finally:
        for temporary, _ in staged:
            temporary.unlink(missing_ok=True)
    result["backup"] = str(backup)
    return result


def selected_config(explicit, library):
    if explicit:
        return Path(explicit).expanduser().absolute(), None
    library = default_config_library() if library is None else Path(library).expanduser()
    meta_path = library / "_meta.json"
    if not meta_path.is_file():
        raise SyncError("Keine aktive Claude-Konfigurationsbibliothek gefunden. Gateway-Profil in Claude einrichten "
                        "oder --config/--config-library angeben.")
    raw = meta_path.read_bytes()
    meta = read_json(raw)
    active = meta.get("appliedId") if isinstance(meta, dict) else None
    if not isinstance(active, str) or not re.fullmatch(r"[A-Za-z0-9_-]+", active):
        raise SyncError("Keine gültige appliedId in der Claude-Konfigurationsbibliothek.")
    return (meta_path.parent / (active + ".json")).absolute(), (meta_path, raw)


def run(args):
    config_path, selection = selected_config(args.config, args.config_library)
    raw = config_path.read_bytes()
    config = read_json(raw)
    if not isinstance(config, dict) or config.get("inferenceProvider") != "gateway":
        raise SyncError("Das aktive Desktop-Profil verwendet keinen Gateway-Provider.")
    base = validate_base(config.get("inferenceGatewayBaseUrl"))
    secret = config.get("inferenceGatewayApiKey")
    if config.get("inferenceCredentialKind", "static") != "static" or not isinstance(secret, str) or not secret.strip():
        raise SyncError("Unterstützt wird ein vorhandener statischer Gateway-Token in der Desktop-Konfiguration.")
    if "\r" in secret or "\n" in secret:
        raise SyncError("Ungültiger statischer Gateway-Token.")
    auth_scheme = config.get("inferenceGatewayAuthScheme", "bearer")
    rows = fetch_rows(base, secret, "/anthropic/v1/models", args.timeout, auth_scheme)
    existing = config.get("inferenceModels", [])
    models = build_models(rows, existing)
    generated = [row for row in rows if row.get("original_model_id")]
    if any(m["name"].startswith(ALIAS_PREFIX) for m in existing) and not generated:
        raise SyncError("Keine automatischen Aliase geliefert. Gateway-Schalter prüfen; bisherige Liste bleibt erhalten.")
    # Enrichment is optional: Messages-only models may have no OpenAI metadata.
    warnings = []
    try:
        enrichment = fetch_rows(base, secret, "/v1/models", args.timeout, auth_scheme)
    except SyncError as error:
        enrichment = []
        warnings.append("Optionale Kontext-/Capability-Daten fehlen: " + str(error))
    updated = copy.deepcopy(config)
    updated["inferenceModels"] = models
    # Desktop enriches the explicit list with /v1/models descriptions by exact ID.
    updated["modelDiscoveryEnabled"] = True
    manifest = build_manifest(base, rows, enrichment, models)
    if selection and selection[0].read_bytes() != selection[1]:
        raise SyncError("Das aktive Claude-Profil wurde parallel geändert. Abgleich erneut starten.")
    before, after = existing_index(existing), existing_index(models)
    changes = {"added": [name for name in after if name not in before],
               "removed": [name for name in before if name not in after],
               "updated": [name for name in after if name in before and after[name] != before[name]]}
    changes["removed_family_defaults"] = [name for name in changes["removed"] if before[name].get("isFamilyDefault")]
    changes["first_model_changed"] = (next(iter(before), None) != next(iter(after), None))
    result = apply_sync(config_path, raw, updated, Path(args.manifest).expanduser(), manifest,
                        Path(args.backup_dir).expanduser(), dry_run=args.dry_run)
    result.update({"dry_run": args.dry_run, "config_path": str(config_path),
                   "model_count": len(models), "local_alias_count": len(manifest["models"]),
                   "anthropic_model_count": len(models) - len(manifest["models"]),
                   "changes": changes, "warnings": warnings})
    print(json.dumps(result, ensure_ascii=False, indent=2))
    if result["config_changed"]:
        print("Vorschau: Claude nach dem Anwenden vollständig neu starten." if args.dry_run
              else "Claude vollständig neu starten, damit die neue Modellliste geladen wird.")
    else:
        print("Die Desktop-Modellliste ist aktuell; kein Neustart erforderlich.")
    return 0


def main(argv=None):
    # Keep redirected output consistent across Windows code pages and Unix.
    for stream in (sys.stdout, sys.stderr):
        if hasattr(stream, "reconfigure"):
            stream.reconfigure(encoding="utf-8", errors="backslashreplace")
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--dry-run", action="store_true", help="Änderungen anzeigen, keine Dateien schreiben")
    parser.add_argument("--config", help="Explizite Desktop-Gateway-Konfiguration statt aktivem Profil")
    parser.add_argument("--config-library", help="Claude-Konfigurationsbibliothek (Standard: automatisch für diesen Benutzer)")
    parser.add_argument("--manifest", default=str(Path.home() / ".claude/desktop-gateway-models.json"),
                        help="Credential-freies Alias-Manifest")
    parser.add_argument("--backup-dir", default=str(Path.home() / ".claude/backups"),
                        help="Verzeichnis für private Sicherungen")
    parser.add_argument("--timeout", type=float, default=30, help="HTTP-Zeitlimit in Sekunden (Standard: 30)")
    args = parser.parse_args(argv)
    if not math.isfinite(args.timeout) or args.timeout <= 0:
        parser.error("--timeout muss positiv und endlich sein")
    try:
        return run(args)
    except SyncError as error:
        print("Fehler: " + str(error), file=sys.stderr)
    except PermissionError:
        print("Fehler: Dateizugriff verweigert. Berechtigungen prüfen und Claude schließen, "
              "falls eine Datei gesperrt ist.", file=sys.stderr)
    except (OSError, ValueError, TypeError, KeyError):
        # Do not echo arbitrary OS/JSON/HTTP diagnostics containing secrets.
        print("Fehler: Abgleich konnte nicht abgeschlossen werden; lokale Dateien und Konfiguration prüfen.", file=sys.stderr)
    return 1


if __name__ == "__main__":
    sys.exit(main())
