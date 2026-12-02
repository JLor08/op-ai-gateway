#!/usr/bin/env python3
"""Set up or switch Claude Desktop's gateway; Python 3.9+.

Use the menu, --setup, --update, or --gateway on/off. Keep update_desktop_gateway_models.py
next to this script. Setup only calls the two model catalog GET endpoints;
switching is local. Close Claude before applying configuration.
"""

import argparse
import copy
from datetime import datetime, timezone
import getpass
import hashlib
import json
import math
import os
from pathlib import Path
import re
import sys
import urllib.parse
import uuid
import warnings

from update_desktop_gateway_models import (
    ALIAS_PREFIX, SyncError, build_manifest, build_models, compatible_id, default_config_library, encode_json,
    fetch_rows, private_write, read_json, stage_file, validate_base, main as update_catalog,
)


PROFILE_ID = re.compile(r"[a-f0-9-]{36}")


def gateway_display_name(base):
    """Domain-derived ASCII name within Desktop's 60-character display limit."""
    host = urllib.parse.urlsplit(base).hostname or ""
    try:
        host = host.rstrip(".").encode("idna").decode("ascii").lower()
    except UnicodeError:
        raise SyncError("Aus der Gateway-Domain konnte kein gültiger Name erzeugt werden.") from None
    name = re.sub(r"[^a-z0-9]+", "_", host).strip("_") or "gateway"
    if name[0].isdigit():
        name = "gateway_" + name
    if len(name) > 60:
        name = name[:51].rstrip("_") + "_" + hashlib.sha256(host.encode("ascii")).hexdigest()[:8]
    return name


def name_gateway(meta, config, profile_id, base):
    name = gateway_display_name(base)
    config["deploymentDisplayName"] = name
    for entry in meta["entries"]:
        if entry["id"] == profile_id:
            entry["name"] = name
            break
    return name


def normalize_gateway_url(value):
    """Accept a gateway root or a known model API suffix, retaining its prefix."""
    if not isinstance(value, str):
        raise SyncError("Eine gültige Gateway-URL eingeben.")
    value = value.strip()
    if any(character.isspace() or ord(character) < 32 or ord(character) == 127 for character in value):
        raise SyncError("Die Gateway-URL darf keine Leer- oder Steuerzeichen enthalten.")
    try:
        parsed = urllib.parse.urlsplit(value)
        parsed.port  # Reject malformed or out-of-range ports before networking.
        if "\\" in value or any(part in (".", "..") for part in urllib.parse.unquote(parsed.path).split("/")):
            raise ValueError()
        base = validate_base(value)
    except ValueError:
        raise SyncError("Die Gateway-URL ist ungültig.") from None
    parsed = urllib.parse.urlsplit(base)
    for suffix in ("/anthropic/v1/models", "/anthropic/v1", "/v1/models", "/v1"):
        if parsed.path.endswith(suffix):
            return urllib.parse.urlunsplit(parsed._replace(path=parsed.path[:-len(suffix)].rstrip("/")))
    return base


def prompt_token():
    # getpass otherwise falls back to visible stdin on unsupported terminals.
    with warnings.catch_warnings():
        warnings.simplefilter("error", getpass.GetPassWarning)
        try:
            token = getpass.getpass("Gateway-Token (Eingabe unsichtbar): ")
        except getpass.GetPassWarning:
            raise SyncError("Verdeckte Token-Eingabe nicht verfügbar. In Terminal oder PowerShell starten.") from None
    if not isinstance(token, str) or not token.strip() or token != token.strip() or any(ord(c) < 32 or ord(c) == 127 for c in token):
        raise SyncError("Der Gateway-Token ist leer oder enthält ungültige Zeichen.")
    try:
        token.encode("ascii")
    except UnicodeEncodeError:
        raise SyncError("Der Gateway-Token muss ASCII-Zeichen enthalten.") from None
    return token


def snapshot_file(path):
    if path.is_symlink():
        raise SyncError("Zieldateien dürfen keine symbolischen Links sein.")
    try:
        return path.read_bytes()
    except FileNotFoundError:
        return None


def object_from_snapshot(raw):
    value = {} if raw is None else read_json(raw)
    if not isinstance(value, dict):
        raise SyncError("Eine vorhandene Konfigurationsdatei ist kein JSON-Objekt; nichts geändert.")
    return value


def read_library(library, activate=True):
    """Return a snapshot and a local gateway profile to reuse or newly create.

    Claude Desktop 2.37337.1 stores metadata as appliedId + entries[{id,name}].
    Profile creation uses UUIDs; activation removes the hybrid bootstrap pointer.
    With activate=False, only inspect the existing selection without creating one.
    """
    if library.is_symlink():
        raise SyncError("Die Konfigurationsbibliothek darf kein symbolischer Link sein.")
    meta_path = library / "_meta.json"
    meta_raw = snapshot_file(meta_path)
    expected = {meta_path: meta_raw}
    if meta_raw is None:
        # An orphaned library needs an explicit repair, not silently new metadata.
        if library.exists() and any(library.glob("*.json")):
            raise SyncError("Profildateien ohne _meta.json gefunden; Bibliothek zuerst prüfen.")
        meta = {"appliedId": "", "entries": []}
    else:
        meta = object_from_snapshot(meta_raw)
        entries, active = meta.get("entries"), meta.get("appliedId")
        if not isinstance(entries, list) or not isinstance(active, str):
            raise SyncError("Die Claude-Profilbibliothek hat kein gültiges Metadatenformat.")
        ids = set()
        for entry in entries:
            if (not isinstance(entry, dict) or not isinstance(entry.get("id"), str)
                    or not PROFILE_ID.fullmatch(entry["id"]) or not isinstance(entry.get("name"), str)
                    or entry["id"] in ids):
                raise SyncError("Die Claude-Profilbibliothek enthält ungültige Profileinträge.")
            ids.add(entry["id"])
        if active not in ids and (active or entries):
            raise SyncError("Das aktive Claude-Profil fehlt in der Profilbibliothek.")
    config, selected_id = {}, None
    active_path, active_config = None, {}
    if meta["appliedId"]:
        active_path = library / (meta["appliedId"] + ".json")
        active_raw = snapshot_file(active_path)
        if active_raw is None:
            raise SyncError("Die aktive Claude-Profildatei fehlt; Bibliothek zuerst prüfen.")
        expected[active_path] = active_raw
        active_config = object_from_snapshot(active_raw)
        bootstrap_active = (active_config.get("bootstrapEnabled") is True or
                            bool(active_config.get("bootstrapUrl")) and active_config.get("bootstrapEnabled") is not False)
        if active_config.get("inferenceProvider") == "gateway" and not bootstrap_active:
            config, selected_id = active_config, meta["appliedId"]
    if not activate:
        return expected, meta, active_path, active_config, False
    created = selected_id is None
    if created:
        selected_id = str(uuid.uuid4())
        meta["entries"].append({"id": selected_id, "name": "Gateway"})
    config_path = library / (selected_id + ".json")
    if config_path not in expected:
        expected[config_path] = snapshot_file(config_path)
        if expected[config_path] is not None:
            raise SyncError("Neue Profil-ID ist bereits vorhanden; Einrichtung erneut starten.")
    meta["appliedId"] = selected_id
    meta.pop("hybridPointer", None)
    return expected, meta, config_path, config, created


def check_snapshot(expected):
    for path, raw in expected.items():
        if snapshot_file(path) != raw:
            raise SyncError("Claude-Dateien wurden parallel geändert; Einrichtung erneut starten.")


def apply_setup(expected, desired, backup_root, dry_run=False,
                backup_prefix="desktop-gateway-setup-"):
    """Stage all writes, back up originals, and restore own writes on failure.

    Atomic replacement is per file. Keep Claude closed: no portable filesystem
    transaction can exclude another application's writes or survive every crash.
    """
    if len({str(path.resolve()).casefold() for path in expected}) != len(expected):
        raise SyncError("Konfiguration, Metadaten und Manifest müssen verschiedene Dateien sein.")
    check_snapshot(expected)
    changed = {path: encode_json(value) for path, value in desired.items()
               if expected[path] is None or object_from_snapshot(expected[path]) != value}
    result = {"changed_files": len(changed), "backup": None}
    if dry_run or not changed:
        return result
    backup_root.mkdir(parents=True, exist_ok=True, mode=0o700)
    stamp = datetime.now(timezone.utc).strftime("%Y%m%d-%H%M%S-%f")
    backup = backup_root / (backup_prefix + stamp)
    backup.mkdir(mode=0o700)
    states = []
    for index, path in enumerate(changed):
        old = expected[path]
        name = "%02d-%s" % (index, path.name)
        if old is not None:
            private_write(backup / name, old)
        states.append({"path": str(path), "existed": old is not None,
                       "backup_file": name if old is not None else None})
    private_write(backup / "state.json", encode_json({"files": states}))
    staged, written = {}, []
    try:
        for path, raw in changed.items():
            staged[path] = stage_file(path, raw)
        current = dict(expected)
        check_snapshot(current)
        for path, temporary in staged.items():
            check_snapshot(current)
            os.replace(str(temporary), str(path))
            written.append(path)
            current[path] = changed[path]
        check_snapshot(current)
    except BaseException:
        rollback_failed = False
        for path in reversed(written):
            temporary = None
            try:
                if snapshot_file(path) != changed[path]:
                    rollback_failed = True
                    continue  # Preserve any change made by a different writer.
                if expected[path] is None:
                    path.unlink()
                else:
                    temporary = stage_file(path, expected[path])
                    os.replace(str(temporary), str(path))
            except (OSError, SyncError):
                rollback_failed = True
            finally:
                if temporary is not None:
                    temporary.unlink(missing_ok=True)
        if rollback_failed:
            raise SyncError("Schreibfehler: Rücknahme nicht vollständig möglich. Private Sicherung unter " + str(backup)) from None
        raise
    finally:
        for temporary in staged.values():
            temporary.unlink(missing_ok=True)
    result["backup"] = str(backup)
    return result


def run(args):
    library = (Path(args.config_library).expanduser() if args.config_library else default_config_library()).absolute()
    expected, meta, config_path, config, created = read_library(library)
    app_path = library.parent / "claude_desktop_config.json"
    manifest_path = Path(args.manifest).expanduser().absolute()
    if (app_path in expected or manifest_path in expected or app_path == manifest_path
            or manifest_path.resolve().parent == library.resolve()):
        raise SyncError("Konfiguration, Metadaten und Manifest müssen verschiedene Dateien sein.")
    expected[app_path] = snapshot_file(app_path)
    expected[manifest_path] = snapshot_file(manifest_path)
    app_config = object_from_snapshot(expected[app_path])
    # Validate an existing manifest before prompts/network, retaining corrupt data.
    object_from_snapshot(expected[manifest_path])
    print("Claude vor dem Anwenden vollständig beenden. Nur Modellkataloge werden abgefragt.")
    base = normalize_gateway_url(input("Gateway-URL (Root oder Modell-API-URL): "))
    secret = prompt_token()
    auth_scheme = args.auth_scheme
    rows = fetch_rows(base, secret, "/anthropic/v1/models", args.timeout, auth_scheme)
    alias_targets = {row.get("original_model_id") for row in rows if isinstance(row.get("original_model_id"), str)}
    missing_aliases = any(not compatible_id(row["id"]) and row["id"] not in alias_targets for row in rows)
    alias_hint = ("Lokale Modelle fehlen in der Auswahl; automatische Claude-Aliase für diesen Token "
                  "am Gateway aktivieren, anschließend den Updater erneut ausführen.")
    if rows and not any(compatible_id(row["id"]) for row in rows):
        raise SyncError("Keine verwendbaren Claude-Modelle gefunden. " + alias_hint)
    models = build_models(rows, config.get("inferenceModels", []))
    current_names = {model["name"] for model in models}
    removed_alias_count = sum(model["name"].startswith(ALIAS_PREFIX) and model["name"] not in current_names
                              for model in config.get("inferenceModels", []))
    optional_warning = False
    try:
        enrichment = fetch_rows(base, secret, "/v1/models", args.timeout, auth_scheme)
    except SyncError:
        enrichment, optional_warning = [], True
    manifest = build_manifest(base, rows, enrichment, models)
    updated = copy.deepcopy(config)
    updated.update({"inferenceProvider": "gateway", "inferenceCredentialKind": "static",
                    "inferenceGatewayBaseUrl": base, "inferenceGatewayApiKey": secret,
                    "inferenceGatewayAuthScheme": auth_scheme, "inferenceModels": models,
                    "modelDiscoveryEnabled": True, "builtinBrowserEnabled": True})
    gateway_name = name_gateway(meta, updated, meta["appliedId"], base)
    app_config["deploymentMode"] = "3p"
    # Activate only after the profile and manifest are present.
    desired = {config_path: updated, manifest_path: manifest,
               library / "_meta.json": meta, app_path: app_config}
    result = apply_setup(expected, desired, Path(args.backup_dir).expanduser(), args.dry_run)
    result.update({"dry_run": args.dry_run, "profile_created": created,
                   "gateway_name": gateway_name,
                   "config_library": str(library), "model_count": len(models),
                   "local_alias_count": len(manifest["models"]), "removed_alias_count": removed_alias_count})
    print(json.dumps(result, ensure_ascii=False, indent=2))
    if optional_warning:
        print("Hinweis: Optionale Kontext-/Capability-Daten konnten nicht geladen werden.")
    if missing_aliases:
        print("Hinweis: " + alias_hint)
    if removed_alias_count:
        print("Hinweis: %d bisherige lokale Aliase werden nicht mehr angeboten. Gateway-URL und Aliasfunktion prüfen."
              % removed_alias_count)
    print("Vorschau abgeschlossen; keine Dateien geschrieben." if args.dry_run
          else "Gateway eingerichtet. Claude vollständig neu starten.")
    return 0


def switch_gateway(args, enabled):
    """Change Desktop's native mode preference without signing out or erasing profiles."""
    library = (Path(args.config_library).expanduser() if args.config_library else default_config_library()).absolute()
    expected, meta, config_path, config, _ = read_library(library, activate=False)
    app_path = library.parent / "claude_desktop_config.json"
    expected[app_path] = snapshot_file(app_path)
    app_config = object_from_snapshot(expected[app_path])
    bootstrap_active = (config.get("bootstrapEnabled") is True or
                        bool(config.get("bootstrapUrl")) and config.get("bootstrapEnabled") is not False)
    if meta.get("hybridPointer") or bootstrap_active:
        raise SyncError("Das aktive Profil nutzt eine Bootstrap-/Organisationsverbindung. Den Modus dafür in Claude wechseln.")
    if (config.get("deploymentMode") not in (None, "any")
            or config.get("disableDeploymentModeChooser") is True):
        raise SyncError("Eine Modusvorgabe im aktiven Profil verhindert den freien Wechsel. Profil in Claude prüfen.")
    desired = {}
    name = None
    if enabled:
        if config_path is None or config.get("inferenceProvider") != "gateway":
            raise SyncError("Kein aktives Gateway-Profil gespeichert. Zuerst Gateway einrichten oder das gewünschte Profil in Claude wählen.")
        base = normalize_gateway_url(config.get("inferenceGatewayBaseUrl"))
        updated = copy.deepcopy(config)
        updated["builtinBrowserEnabled"] = True
        name = name_gateway(meta, updated, meta["appliedId"], base)
        desired.update({config_path: updated, library / "_meta.json": meta})
    app_config["deploymentMode"] = "3p" if enabled else "1p"
    desired[app_path] = app_config
    result = apply_setup(expected, desired, Path(args.backup_dir).expanduser(), args.dry_run,
                         backup_prefix="desktop-gateway-switch-")
    result.update({"dry_run": args.dry_run, "deployment_mode": app_config["deploymentMode"],
                   "config_library": str(library)})
    if name:
        result["gateway_name"] = name
    print(json.dumps(result, ensure_ascii=False, indent=2))
    if args.dry_run:
        print("Vorschau abgeschlossen; keine Dateien geschrieben.")
    else:
        print("Gateway aktiviert. Claude vollständig neu starten." if enabled
              else "Normaler Claude-Account ausgewählt. Claude vollständig neu starten; falls nötig dort anmelden.")
    return 0


def prompt_action():
    print("1  Gateway einrichten / URL und Token ändern")
    print("2  Gespeichertes Gateway aktivieren")
    print("3  Normalen Claude-Account verwenden (Gateway ausschalten)")
    print("4  Modellkatalog aktualisieren")
    print("0  Abbrechen")
    choice = input("Auswahl [1]: ").strip() or "1"
    if choice not in ("0", "1", "2", "3", "4"):
        raise SyncError("Bitte 0, 1, 2, 3 oder 4 wählen.")
    return {"0": "cancel", "1": "setup", "2": "on", "3": "off", "4": "update"}[choice]


def update_gateway_catalog(args):
    arguments = ["--manifest", args.manifest, "--backup-dir", args.backup_dir,
                 "--timeout", str(args.timeout)]
    if args.config_library:
        arguments.extend(["--config-library", args.config_library])
    if args.dry_run:
        arguments.append("--dry-run")
    return update_catalog(arguments)


def main(argv=None):
    for stream in (sys.stdout, sys.stderr):
        if hasattr(stream, "reconfigure"):
            stream.reconfigure(encoding="utf-8", errors="backslashreplace")
    parser = argparse.ArgumentParser(description=__doc__)
    actions = parser.add_mutually_exclusive_group()
    actions.add_argument("--gateway", choices=("on", "off"), help="Gespeichertes Gateway ein-/ausschalten, ohne URL-/Token-Abfrage")
    actions.add_argument("--setup", action="store_true", help="Gateway einrichten; Aktionsmenü überspringen")
    actions.add_argument("--update", action="store_true", help="Modellkatalog mit gespeicherten Zugangsdaten aktualisieren")
    parser.add_argument("--dry-run", action="store_true", help="Prüfen, keine Dateien schreiben")
    parser.add_argument("--config-library", help="Claude-Profilbibliothek (Standard: aktuelles Benutzerkonto)")
    parser.add_argument("--auth-scheme", choices=("bearer", "x-api-key"),
                        help="Gateway-Authentifizierung (Standard: bearer)")
    parser.add_argument("--manifest", default=str(Path.home() / ".claude/desktop-gateway-models.json"))
    parser.add_argument("--backup-dir", default=str(Path.home() / ".claude/backups"))
    parser.add_argument("--timeout", type=float, default=30, help="HTTP-Zeitlimit in Sekunden")
    args = parser.parse_args(argv)
    if not math.isfinite(args.timeout) or args.timeout <= 0:
        parser.error("--timeout muss positiv und endlich sein")
    if (args.gateway or args.update) and args.auth_scheme:
        parser.error("--auth-scheme ist nur bei der Einrichtung möglich, nicht mit --gateway oder --update")
    try:
        action = args.gateway or ("update" if args.update else
                                  "setup" if args.setup or args.auth_scheme else prompt_action())
        if action == "cancel":
            print("Abgebrochen.")
            return 0
        if action == "update":
            return update_gateway_catalog(args)
        if action == "setup":
            args.auth_scheme = args.auth_scheme or "bearer"
            return run(args)
        return switch_gateway(args, action == "on")
    except (KeyboardInterrupt, EOFError):
        print("\nEinrichtung abgebrochen.", file=sys.stderr)
        return 130
    except SyncError as error:
        print("Fehler: " + str(error), file=sys.stderr)
    except PermissionError:
        print("Fehler: Dateizugriff verweigert. Claude schließen und Dateiberechtigungen prüfen.", file=sys.stderr)
    except (OSError, ValueError, TypeError, KeyError):
        print("Fehler: Einrichtung fehlgeschlagen; lokale Dateien, URL und Konfiguration prüfen.", file=sys.stderr)
    return 1


if __name__ == "__main__":
    sys.exit(main())
