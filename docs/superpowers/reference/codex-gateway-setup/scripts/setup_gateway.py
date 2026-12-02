#!/usr/bin/env python3
"""Configure or switch Codex's gateway (Python 3.9+, stdlib).

Run beside update_model_catalog.py:
  python3 scripts/setup_gateway.py
  python3 scripts/setup_gateway.py --gateway off
  python3 scripts/setup_gateway.py --gateway on
  python3 scripts/setup_gateway.py --update
  py -3 scripts/setup_gateway.py --codex "C:\\Tools\\Codex\\codex.exe"

Setup prompts for a URL and a hidden token; switching reuses stored settings.
The token stays in local config.toml. Never share it or private backups.
Setup only sends GET /models; switching makes no gateway requests.
"""

import argparse
from contextlib import contextmanager
import copy
import csv
from datetime import datetime
import getpass
import ipaddress
import json
import math
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import urllib.parse
import warnings

import update_model_catalog as updater


MODE_KEYS = ('model_provider', 'model', 'model_catalog_json', 'model_reasoning_effort',
             'review_model', 'model_context_window', 'model_auto_compact_token_limit')
SWITCH_STATE_FILE = 'gateway-switch-state.json'


def user_config(state):
    return next((layer['config'] for layer in state.get('layers', [])
                 if layer['name'].get('type') == 'user' and not layer['name'].get('profile')), {})


def mode_settings(state):
    raw = user_config(state)
    return {key: copy.deepcopy(raw[key]) for key in MODE_KEYS if raw.get(key) is not None}


def load_switch_state(raw):
    if raw is None:
        return {'version': 1, 'openai': {'model_provider': 'openai'}, 'gateway': None}
    try:
        saved = json.loads(raw)
        if not isinstance(saved, dict) or saved.get('version') != 1:
            raise ValueError()
        for mode in ('openai', 'gateway'):
            snapshot = saved[mode]
            if mode == 'gateway' and snapshot is None:
                continue
            if not isinstance(snapshot, dict) or set(snapshot) - set(MODE_KEYS):
                raise ValueError()
            for key, value in snapshot.items():
                if key in ('model_context_window', 'model_auto_compact_token_limit'):
                    if type(value) is not int:
                        raise ValueError()
                elif not isinstance(value, str) or not value.strip():
                    raise ValueError()
            provider = snapshot.get('model_provider', 'openai')
            if mode == 'openai' and provider != 'openai':
                raise ValueError()
            if mode == 'gateway' and (provider in ('openai', 'ollama', 'lmstudio')
                                     or not re.fullmatch(r'[A-Za-z_][A-Za-z0-9_-]*', provider)):
                raise ValueError()
        return saved
    except (ValueError, KeyError, TypeError):
        raise ValueError('Ungültige gateway-switch-state.json; private Sicherung wiederherstellen.') from None


def remember_mode(saved, state):
    provider = state['config'].get('model_provider') or 'openai'
    if provider == 'openai':
        saved['openai'] = mode_settings(state)
        return 'openai'
    settings = state['config'].get('model_providers', {}).get(provider, {})
    if (provider not in ('ollama', 'lmstudio') and settings.get('base_url')
            and settings.get('wire_api', 'responses') == 'responses'
            and not settings.get('requires_openai_auth')):
        saved['gateway'] = dict(mode_settings(state), model_provider=provider)
        return 'gateway'
    return None


def encode_switch_state(saved):
    return (json.dumps(saved, indent=2, ensure_ascii=False, sort_keys=True) + '\n').encode('utf-8')


def write_config_values(binary, bootstrap, staged_config, state, values):
    version = next((layer['version'] for layer in state.get('layers', [])
                    if layer['name'].get('type') == 'user' and not layer['name'].get('profile')), None)
    result = updater.app_server_request(binary, bootstrap, 'config/batchWrite', {
        'edits': [{'keyPath': key, 'value': value, 'mergeStrategy': 'replace'}
                  for key, value in values.items()],
        'filePath': str(staged_config), 'expectedVersion': version})
    overridden = result.get('overriddenMetadata') or {}
    bootstrap_override = (result.get('status') == 'okOverridden'
                          and overridden.get('overridingLayer', {}).get('name', {}).get('type') == 'sessionFlags'
                          and overridden.get('effectiveValue') == str(bootstrap))
    if result.get('status') != 'ok' and not bootstrap_override:
        raise ValueError('Codex hat die Konfiguration nicht übernommen; verwaltete Vorgaben prüfen.')
    return updater.app_server_request(binary, bootstrap, 'config/read', {'includeLayers': True})


def unmasked_catalog(state):
    value = None
    for layer in state.get('layers', []):
        if not layer.get('disabledReason') and layer['name'].get('type') != 'sessionFlags':
            if layer['config'].get('model_catalog_json') is not None:
                value = layer['config']['model_catalog_json']
    return value


def normalize_base_url(value):
    value = value.strip()
    if any(ord(c) < 32 or c.isspace() for c in value) or '\\' in value:
        raise ValueError('Die Gateway-URL enthält ungültige Zeichen.')
    try:
        parsed = urllib.parse.urlsplit(value)
        port = parsed.port
        host = parsed.hostname
    except ValueError:
        raise ValueError('Ungültige Gateway-URL.') from None
    if (parsed.scheme not in ('https', 'http') or not host or parsed.username is not None
            or parsed.password is not None or parsed.query or parsed.fragment
            or '?' in value or '#' in value):
        raise ValueError('Gateway-URL: HTTPS ohne Zugangsdaten, Query oder Fragment verwenden.')
    if parsed.scheme == 'http':
        try:
            loopback = ipaddress.ip_address(host).is_loopback
        except ValueError:
            loopback = host.lower() == 'localhost'
        if not loopback:
            raise ValueError('HTTP ist nur für localhost oder eine Loopback-IP erlaubt.')
    path = parsed.path.rstrip('/')
    if not path:
        path = '/v1'
    elif path.endswith('/v1/models'):
        path = path[:-len('/models')]
    elif not path.endswith('/v1'):
        raise ValueError('Gateway-URL muss die Basisadresse, /v1 oder /v1/models angeben.')
    if any(segment in ('.', '..') for segment in path.split('/')) or '%' in path:
        raise ValueError('Gateway-URL enthält einen mehrdeutigen Pfad.')
    return urllib.parse.urlunsplit((parsed.scheme, parsed.netloc, path, '', ''))


def prompt_token():
    # getpass otherwise falls back to visible stdin after this warning.
    try:
        with warnings.catch_warnings():
            warnings.simplefilter('error', getpass.GetPassWarning)
            token = getpass.getpass('Gateway-Token (Eingabe verborgen): ')
    except (getpass.GetPassWarning, EOFError):
        raise ValueError('Verborgene Eingabe nicht verfügbar. In einem interaktiven Terminal starten.') from None
    if not token or any(c.isspace() or ord(c) < 32 for c in token):
        raise ValueError('Der Token darf nicht leer sein oder Leer-/Steuerzeichen enthalten.')
    return token


def gateway_name(base_url):
    """A stable ASCII identifier from the hostname, without URL path or port."""
    host = urllib.parse.urlsplit(base_url).hostname or ''
    host = host.rstrip('.').encode('idna').decode('ascii').lower()
    name = re.sub(r'[^a-z0-9]+', '_', host).strip('_') or 'gateway'
    if name[0].isdigit() or name in ('openai', 'ollama', 'lmstudio'):
        name = 'gateway_' + name
    return name


def gateway_provider(existing, base_url, token):
    # config/read includes typed defaults and null optional fields.
    provider = copy.deepcopy({key: value for key, value in existing.items() if value is not None})
    def origin(url):
        try:
            parsed = urllib.parse.urlsplit(url or '')
            return parsed.scheme, parsed.hostname, parsed.port or (443 if parsed.scheme == 'https' else 80)
        except ValueError:
            return None
    if origin(provider.get('base_url')) != origin(base_url):
        # Custom headers and query parameters may also contain credentials.
        # Never forward those from an old service to a newly entered host.
        for key in ('query_params', 'http_headers', 'env_http_headers'):
            provider.pop(key, None)
    for key in ('env_key', 'env_key_instructions', 'auth', 'gateway_oauth'):
        provider.pop(key, None)
    for key in ('http_headers', 'env_http_headers'):
        if key in provider:
            provider[key] = {name: value for name, value in provider[key].items()
                             if name.lower() not in ('authorization', 'x-api-key', 'api-key')}
    provider.update(name=gateway_name(base_url),
                    base_url=base_url, experimental_bearer_token=token,
                    wire_api='responses', requires_openai_auth=False)
    return provider


@contextmanager
def isolated_home(home):
    """Run native Codex against only a private staging home and neutral cwd."""
    previous_home = os.environ.get('CODEX_HOME')
    previous_cwd = Path.cwd()
    try:
        os.environ['CODEX_HOME'] = str(home)
        os.chdir(home)
        yield
    finally:
        os.chdir(previous_cwd)
        if previous_home is None:
            os.environ.pop('CODEX_HOME', None)
        else:
            os.environ['CODEX_HOME'] = previous_home


def secure_path(path, directory=False):
    if os.name != 'nt':
        os.chmod(path, 0o700 if directory else 0o600)
        return
    # chmod on Windows does not restrict who can read a token. Set an explicit
    # DACL with the current user and SYSTEM before writing secret data.
    system = Path(os.environ.get('SystemRoot', r'C:\Windows')) / 'System32'
    identity = subprocess.run([str(system / 'whoami.exe'), '/user', '/fo', 'csv', '/nh'],
                              capture_output=True, encoding='utf-8', errors='replace',
                              timeout=15, shell=False)
    rows = list(csv.reader(identity.stdout.splitlines()))
    sid = rows[0][-1] if rows and rows[0] else ''
    if identity.returncode or not re.fullmatch(r'S-1-[0-9-]+', sid):
        raise ValueError('Windows-Benutzerrechte konnten nicht sicher ermittelt werden.')
    permissions = '(OI)(CI)F' if directory else 'F'
    result = subprocess.run([str(system / 'icacls.exe'), str(path), '/inheritance:r',
                             '/grant:r', '*' + sid + ':' + permissions,
                             '*S-1-5-18:' + permissions], stdout=subprocess.DEVNULL,
                            stderr=subprocess.DEVNULL, timeout=15, shell=False)
    if result.returncode:
        raise ValueError('Private Windows-Dateirechte konnten nicht gesetzt werden.')


def read_optional(path):
    if path.is_symlink():
        raise ValueError('Konfiguration/Katalog darf für das Setup kein symbolischer Link sein.')
    return path.read_bytes() if path.exists() else None


def write_private(path, data):
    with path.open('xb') as stream:
        secure_path(path)
        stream.write(data)
        stream.flush()
        os.fsync(stream.fileno())


def atomic_write(path, data):
    descriptor, temporary = tempfile.mkstemp(prefix='.' + path.name + '.', dir=str(path.parent))
    try:
        with os.fdopen(descriptor, 'wb') as stream:
            secure_path(temporary)
            stream.write(data)
            stream.flush()
            os.fsync(stream.fileno())
        os.replace(temporary, path)
    finally:
        if os.path.exists(temporary):
            os.unlink(temporary)


def install_files(home, candidates, originals, dry_run):
    """Install catalog first, config last; restore our own writes on failure."""
    expected = dict(originals)
    def check(path):
        if read_optional(path) != expected[path]:
            raise ValueError('Konfiguration oder Katalog wurde zwischenzeitlich geändert; erneut starten.')
    for path in candidates:
        check(path)
    if dry_run:
        return None
    changes = {path: data for path, data in candidates.items() if data != originals[path]}
    if not changes:
        return None
    home.mkdir(parents=True, exist_ok=True, mode=0o700)
    stamp = datetime.now().astimezone().strftime('%Y%m%d-%H%M%S-%f')
    backup = home / 'backups' / ('gateway-setup-' + stamp)
    backup.mkdir(parents=True, mode=0o700)
    secure_path(backup, directory=True)
    for path in candidates:
        if originals[path] is not None:
            write_private(backup / path.name, originals[path])
    write_private(backup / 'restore-info.json', (json.dumps({
        'files': {str(path): {'existed': originals[path] is not None} for path in candidates}
    }, indent=2) + '\n').encode('utf-8'))
    installed = []
    try:
        for path, data in changes.items():
            # Include already-installed files: another updater may have edited
            # the catalog while this setup was preparing the config swap.
            for observed in candidates:
                check(observed)
            atomic_write(path, data)
            installed.append(path)
            expected[path] = data
        for path in candidates:
            check(path)
    except BaseException:
        failed_rollback = False
        for path in reversed(installed):
            try:
                if read_optional(path) != candidates[path]:
                    failed_rollback = True  # Never overwrite another writer.
                elif originals[path] is None:
                    path.unlink()
                else:
                    atomic_write(path, originals[path])
            except (OSError, ValueError, subprocess.SubprocessError):
                failed_rollback = True
        if failed_rollback:
            raise ValueError('Installation abgebrochen; Wiederherstellung aus Sicherung nötig: ' + str(backup)) from None
        raise
    return str(backup)


def choose_provider(config, requested, base_url):
    current = config.get('model_provider')
    providers = config.get('model_providers') or {}
    if requested:
        chosen = requested
    elif (isinstance(current, str) and current not in ('openai', 'ollama', 'lmstudio')
          and re.fullmatch(r'[A-Za-z_][A-Za-z0-9_-]*', current)
          and providers.get(current, {}).get('base_url')
          and providers[current].get('wire_api', 'responses') == 'responses'):
        chosen = current
    else:
        stem = gateway_name(base_url)
        chosen = stem
        suffix = 2
        while chosen in providers:
            existing = providers[chosen]
            if ((existing.get('base_url') or '').rstrip('/') == base_url.rstrip('/')
                    and existing.get('wire_api', 'responses') == 'responses'):
                break
            chosen = '%s_%d' % (stem, suffix)
            suffix += 1
    if (not re.fullmatch(r'[A-Za-z_][A-Za-z0-9_-]*', chosen)
            or chosen in ('openai', 'ollama', 'lmstudio')):
        raise ValueError('Eigene Provider-ID aus Buchstaben, Ziffern, _ und - verwenden.')
    return chosen


def run_setup(binary, home, base_url, token, provider_id=None, model=None, timeout=30,
              dry_run=False):
    home = Path(home).expanduser().resolve()
    base_url = normalize_base_url(base_url)
    if not token or any(c.isspace() or ord(c) < 32 for c in token):
        raise ValueError('Ungültiger Gateway-Token.')
    config_path = home / 'config.toml'
    catalog_path = home / 'model_catalog-local.json'
    switch_path = home / SWITCH_STATE_FILE
    originals = {catalog_path: read_optional(catalog_path), switch_path: read_optional(switch_path),
                 config_path: read_optional(config_path)}
    saved = load_switch_state(originals[switch_path])
    previous = json.loads(originals[catalog_path]) if originals[catalog_path] else {'models': []}
    if not isinstance(previous, dict) or not isinstance(previous.get('models'), list):
        raise ValueError('Der vorhandene Katalog hat kein models-Array.')
    with tempfile.TemporaryDirectory(prefix='codex-gateway-setup-') as directory:
        stage = Path(directory).resolve()
        secure_path(stage, directory=True)
        with isolated_home(stage):
            # Read bundled metadata before copying config, which may reference
            # a catalog that does not exist yet on a new installation.
            bundled = updater.cli_json(binary, ['debug', 'models', '--bundled'])
            bootstrap = stage / 'bootstrap-models.json'
            write_private(bootstrap, json.dumps(bundled, ensure_ascii=False).encode('utf-8'))
            staged_config = stage / 'config.toml'
            write_private(staged_config, originals[config_path] or b'')
            state = updater.app_server_request(binary, bootstrap, 'config/read', {'includeLayers': True})
            config = state['config']
            outgoing = remember_mode(saved, state)
            selection = dict(config)
            if outgoing == 'openai' and saved['gateway']:
                selection['model_provider'] = saved['gateway']['model_provider']
            provider_id = choose_provider(selection, provider_id, base_url)
            provider = gateway_provider((config.get('model_providers') or {}).get(provider_id, {}),
                                        base_url, token)
            rows = updater.fetch_models(provider, timeout)
            catalog, notices = updater.build_catalog(rows, bundled, previous, provider_id)
            visible = [item for item in catalog['models'] if item['visibility'] == 'list']
            by_id = {item['slug']: item for item in visible}
            prior_gateway = saved['gateway'] or {}
            preferred = prior_gateway if outgoing == 'openai' else config
            selected = model or (preferred.get('model') if preferred.get('model') in by_id else None)
            if selected is None:
                selected = ('qwen3.8-best-loaded' if 'qwen3.8-best-loaded' in by_id else
                            min(visible, key=lambda item: (item.get('priority', 999), item['slug']))['slug'])
            if selected not in by_id:
                raise ValueError('Das gewünschte Standardmodell ist nicht in /models enthalten.')
            encoded = (json.dumps(catalog, ensure_ascii=False, indent=2) + '\n').encode('utf-8')
            candidate = stage / 'validated-models.json'
            write_private(candidate, encoded)
            updater.validate_catalog(binary, candidate)
            supported = {entry['effort'] for entry in by_id[selected].get('supported_reasoning_levels', [])}
            effort = preferred.get('model_reasoning_effort')
            if effort not in supported:
                effort = by_id[selected].get('default_reasoning_level')
            values = {'model_providers.' + provider_id: provider, 'model_provider': provider_id,
                      'model': selected, 'model_catalog_json': str(catalog_path),
                      'model_reasoning_effort': effort}
            if outgoing == 'openai':
                for key in ('review_model', 'model_context_window', 'model_auto_compact_token_limit'):
                    values[key] = prior_gateway.get(key)
            verification = write_config_values(binary, candidate, staged_config, state, values)
            verified = verification['config']
            written = user_config(verification)
            actual_provider = verified.get('model_providers', {}).get(provider_id, {})
            if (verified.get('model_provider') != provider_id or verified.get('model') != selected
                    or verified.get('model_reasoning_effort') != effort
                    or any(actual_provider.get(key) != value for key, value in provider.items())
                    or any(actual_provider.get(key) for key in ('env_key', 'auth', 'gateway_oauth'))
                    or written.get('model_providers', {}).get(provider_id) != provider
                    or written.get('model_catalog_json') != str(catalog_path)
                    or unmasked_catalog(verification) != str(catalog_path)
                    or any(verified.get(key) != values[key] for key in
                           ('review_model', 'model_context_window', 'model_auto_compact_token_limit')
                           if key in values)):
                raise ValueError('Profil oder verwaltete Vorgaben überschreiben die Gateway-Einstellungen.')
            saved['gateway'] = mode_settings(verification)
            candidate_config = staged_config.read_bytes()
        backup = install_files(home, {catalog_path: encoded, switch_path: encode_switch_state(saved),
                                      config_path: candidate_config},
                               originals, dry_run)
    return {'provider': provider_id, 'model': selected, 'model_count': len(visible),
            'catalog': str(catalog_path), 'config': str(config_path), 'backup': backup,
            'warnings': notices}


def switch_gateway(binary, home, enabled, dry_run=False):
    """Switch locally without touching auth.json, provider credentials or the gateway."""
    home = Path(home).expanduser().resolve()
    config_path, switch_path = home / 'config.toml', home / SWITCH_STATE_FILE
    originals = {switch_path: read_optional(switch_path), config_path: read_optional(config_path)}
    saved = load_switch_state(originals[switch_path])
    warnings_list = []
    with tempfile.TemporaryDirectory(prefix='codex-gateway-switch-') as directory:
        stage = Path(directory).resolve()
        secure_path(stage, directory=True)
        with isolated_home(stage):
            bootstrap = stage / 'models.json'
            write_private(bootstrap, json.dumps(updater.cli_json(
                binary, ['debug', 'models', '--bundled'])).encode('utf-8'))
            staged_config = stage / 'config.toml'
            write_private(staged_config, originals[config_path] or b'')
            state = updater.app_server_request(binary, bootstrap, 'config/read', {'includeLayers': True})
            outgoing = remember_mode(saved, state)
            if outgoing is None:
                raise ValueError('Der aktive Provider ist kein eingerichtetes Gateway oder OpenAI-Account.')
            mode = 'gateway' if enabled else 'openai'
            target = saved[mode]
            if target is None:
                raise ValueError('Kein Gateway gespeichert. Zuerst „Gateway einrichten“ ausführen.')
            if originals[switch_path] is None and outgoing == 'gateway' and not enabled:
                warnings_list.append('Keine früheren Account-Einstellungen gespeichert; OpenAI-Standardeinstellungen werden verwendet.')
            provider = target.get('model_provider', 'openai')
            if enabled:
                configured = state['config'].get('model_providers', {}).get(provider, {})
                if not configured.get('base_url') or configured.get('requires_openai_auth'):
                    raise ValueError('Der gespeicherte Gateway-Provider fehlt; Gateway erneut einrichten.')
            # Only the target catalog needs to exist: disabling also repairs an
            # active gateway whose catalog was removed or is no longer loadable.
            if target.get('model_catalog_json'):
                catalog = Path(target['model_catalog_json']).expanduser()
                if not catalog.is_absolute():
                    catalog = home / catalog
                updater.validate_catalog(binary, catalog)
            verification = write_config_values(binary, bootstrap, staged_config, state,
                                                {key: target.get(key) for key in MODE_KEYS})
            if (mode_settings(verification) != target
                    or unmasked_catalog(verification) != target.get('model_catalog_json')
                    or (verification['config'].get('model_provider') or 'openai') != provider
                    or any(verification['config'].get(key) != target.get(key)
                           for key in MODE_KEYS if key not in ('model_provider', 'model_catalog_json'))):
                raise ValueError('Profil oder verwaltete Vorgaben verhindern die Umschaltung; keine Dateien geändert.')
            candidate_config = staged_config.read_bytes()
        # No credential values are duplicated in this file; providers stay in TOML.
        backup = install_files(home, {switch_path: encode_switch_state(saved), config_path: candidate_config},
                               originals, dry_run)
    return {'provider': provider, 'model': target.get('model'), 'config': str(config_path),
            'backup': backup, 'warnings': warnings_list}


def prompt_action():
    print('1  Gateway einrichten / URL und Token ändern')
    print('2  Gespeichertes Gateway aktivieren')
    print('3  Normalen OpenAI-Account verwenden (Gateway ausschalten)')
    print('4  Modellkatalog aktualisieren')
    print('0  Abbrechen')
    choice = input('Auswahl [1]: ').strip() or '1'
    if choice not in ('0', '1', '2', '3', '4'):
        raise ValueError('Bitte 0, 1, 2, 3 oder 4 wählen.')
    return {'0': 'cancel', '1': 'setup', '2': 'on', '3': 'off', '4': 'update'}[choice]


def update_gateway_catalog(binary, home, provider=None, timeout=30, dry_run=False):
    home = Path(home).expanduser().resolve()
    if not home.is_dir():
        raise ValueError('Noch keine Codex-Konfiguration vorhanden. Zuerst Gateway einrichten.')
    saved = load_switch_state(read_optional(home / SWITCH_STATE_FILE)) if not provider else {}
    fallback = (saved.get('gateway') or {}).get('model_provider')
    arguments = ['--codex', binary, '--timeout', str(timeout),
                 '--output', str(home / 'model_catalog-local.json')]
    if provider:
        arguments.extend(['--provider', provider])
    if dry_run:
        arguments.append('--dry-run')
    # Codex's read-only commands may create logs/databases. Keep these in a
    # private staging home too, so even a dry run leaves the target untouched.
    config = read_optional(home / 'config.toml') or b''
    with tempfile.TemporaryDirectory(prefix='codex-gateway-update-') as directory:
        stage = Path(directory).resolve()
        secure_path(stage, directory=True)
        write_private(stage / 'config.toml', config)
        with isolated_home(stage):
            return updater.main(arguments, default_provider=fallback)


def main(argv=None):
    for stream in (sys.stdout, sys.stderr):
        if hasattr(stream, 'reconfigure'):
            stream.reconfigure(encoding='utf-8', errors='backslashreplace')
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    actions = parser.add_mutually_exclusive_group()
    actions.add_argument('--gateway', choices=('on', 'off'), help='Gespeichertes Gateway lokal ein-/ausschalten; ohne URL-/Token-Abfrage')
    actions.add_argument('--setup', action='store_true', help='Gateway einrichten; Aktionsmenü überspringen')
    actions.add_argument('--update', action='store_true', help='Modellkatalog mit gespeicherten Zugangsdaten aktualisieren')
    parser.add_argument('--url', help='Gateway-Basisadresse; sonst interaktive Abfrage')
    parser.add_argument('--provider', help='Eigene Provider-ID; Standard: vorhandener Gateway-Provider oder abgeleitet aus der Domain')
    parser.add_argument('--model', help='Standardmodell; muss in /models enthalten sein')
    parser.add_argument('--codex', help='Native Codex-CLI (Windows: codex.exe, keine .cmd/.bat)')
    parser.add_argument('--codex-home', type=Path, help='Zielverzeichnis; Standard: CODEX_HOME oder ~/.codex')
    parser.add_argument('--dry-run', action='store_true', help='Abrufen und vollständig prüfen, ohne Zieldateien zu ändern')
    parser.add_argument('--timeout', type=float, default=30, help='HTTP-Zeitlimit in Sekunden (Standard: 30)')
    args = parser.parse_args(argv)
    if not math.isfinite(args.timeout) or args.timeout <= 0:
        parser.error('--timeout muss eine positive endliche Zahl sein')
    if args.gateway and (args.url or args.provider or args.model):
        parser.error('--gateway nicht mit --url, --provider oder --model kombinieren')
    if args.update and (args.url or args.model):
        parser.error('--update nicht mit --url oder --model kombinieren')
    token = None
    try:
        binary = updater.find_codex(args.codex)
        home = args.codex_home or Path(os.environ.get('CODEX_HOME') or str(Path.home() / '.codex'))
        action = args.gateway or ('update' if args.update else
                                  'setup' if args.setup or args.url or args.provider or args.model else prompt_action())
        if action == 'cancel':
            print('Abgebrochen.')
            return 0
        if action == 'update':
            return update_gateway_catalog(binary, home, args.provider, args.timeout, args.dry_run)
        if action == 'setup':
            base_url = normalize_base_url(args.url or input('Gateway-URL (HTTPS, Basis oder /v1): '))
            print('Der Token wird lokal in config.toml gespeichert; Konfiguration und Sicherungen nicht weitergeben.')
            token = prompt_token()
            result = run_setup(binary, home, base_url, token, args.provider, args.model, args.timeout, args.dry_run)
            print('%s: %d Modelle, Provider %s, Standardmodell %s.' % (
                'Vorschau geprüft' if args.dry_run else 'Gateway eingerichtet', result['model_count'],
                result['provider'], result['model']))
        else:
            result = switch_gateway(binary, home, action == 'on', args.dry_run)
            label = 'Gateway aktiv' if action == 'on' else 'Normaler OpenAI-Account aktiv'
            print(('Vorschau geprüft: ' if args.dry_run else '') + label + '.')
            if action == 'off':
                print('Falls noch keine Anmeldung besteht, nach dem Neustart in Codex mit dem Account anmelden.')
        print('Konfiguration: ' + result['config'])
        if result.get('catalog'):
            print('Katalog: ' + result['catalog'])
        if result['backup']:
            print('Sicherung: ' + result['backup'])
        for notice in result['warnings']:
            print('Hinweis: ' + (notice.replace(token, '[VERBORGEN]') if token else notice))
        if not args.dry_run:
            print('Die Desktop-App vollständig beenden und neu starten. Danach einen neuen Chat öffnen.')
        return 0
    except KeyboardInterrupt:
        print('\nAbgebrochen.', file=sys.stderr)
        return 130
    except (ValueError, OSError, EOFError, subprocess.SubprocessError) as error:
        message = str(error)
        if token:
            message = message.replace(token, '[VERBORGEN]')
        print('Fehler: ' + message, file=sys.stderr)
        return 1


if __name__ == '__main__':
    sys.exit(main())
