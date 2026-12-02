#!/usr/bin/env python3
"""Build a Codex model catalog from the configured gateway; Python 3.9+, no packages.

Examples:
  python3 update_model_catalog.py --dry-run
  py -3 update_model_catalog.py --dry-run --codex "C:\\Tools\\Codex\\codex.exe"
  python3 update_model_catalog.py --output ./new-catalog.json

Uses Codex itself to read TOML and supply version-matched built-in metadata.
Only GET /models is sent to the gateway; no inference requests are made.
"""

import argparse
import copy
from datetime import datetime
import json
import os
from pathlib import Path
import queue
import re
import shutil
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request


QWEN_LEVELS = [
    {'effort': 'none', 'description': 'Thinking aus: direkte Antwort ohne Reasoning.'},
    {'effort': 'low', 'description': 'Geringer Reasoning-Aufwand: auf Geschwindigkeit und Kosten optimiert.'},
    {'effort': 'medium', 'description': 'Mittlerer Reasoning-Aufwand: ausgewogen zwischen Genauigkeit und Geschwindigkeit.'},
    {'effort': 'xhigh', 'description': 'Sehr hoher Reasoning-Aufwand: gründliche Analyse komplexer Aufgaben; Qwen-Standard.'},
]

CAPABILITY_LABELS = {
    'vision': 'Bildeingabe',
    'image': 'Bildgenerierung',
    'image_edit': 'Bildbearbeitung',
    'trained_for_tool_use': 'Tool-Nutzung',
}


def windows_store_locations():
    """Ask Windows for this user's registered packages, including other drives."""
    system_root = os.environ.get('SystemRoot')
    if not system_root:
        return []
    powershell = Path(system_root) / 'System32/WindowsPowerShell/v1.0/powershell.exe'
    command = (
        "$ErrorActionPreference = 'Stop'; "
        "[Console]::OutputEncoding = New-Object System.Text.UTF8Encoding($false); "
        "$locations = @(Get-AppxPackage | Where-Object { "
        "$_.Name -like 'OpenAI.Codex*' -or $_.Name -like 'OpenAI.ChatGPT*' "
        "} | Sort-Object Version -Descending | ForEach-Object { $_.InstallLocation }); "
        "ConvertTo-Json -InputObject $locations -Compress"
    )
    try:
        if not powershell.is_file():
            return []
        result = subprocess.run([str(powershell), '-NoLogo', '-NoProfile', '-NonInteractive',
                                 '-Command', command], capture_output=True, text=True,
                                encoding='utf-8-sig', timeout=10, shell=False)
        if result.returncode:
            return []
        locations = json.loads(result.stdout.lstrip('\ufeff'))
        if isinstance(locations, list):
            return [Path(p) for p in locations if isinstance(p, str) and Path(p).is_absolute()]
    except (OSError, ValueError, subprocess.SubprocessError):
        pass
    return []


def windows_codex_candidates():
    """Discover the native core, never the Desktop GUI or unfinished extractions."""
    local = os.environ.get('LOCALAPPDATA')
    if local:
        cache = Path(local) / 'OpenAI/Codex/bin'
        versions = []
        try:
            for binary in cache.glob('*/codex.exe'):
                if binary.parent.name.startswith('.'):
                    continue
                try:
                    versions.append((binary.stat().st_mtime_ns, str(binary)))
                except OSError:
                    continue  # An app update may remove an older extraction.
        except OSError:
            pass
        for _, binary in sorted(versions, reverse=True):
            yield Path(binary)
        yield cache / 'codex.exe'

    roots = []
    if local:
        roots.extend(Path(local) / folder for folder in (
            'Programs/Codex', 'Programs/OpenAI/Codex', 'Codex',
            'Programs/ChatGPT', 'Programs/OpenAI/ChatGPT'))
    for key in ('ProgramW6432', 'ProgramFiles', 'ProgramFiles(x86)'):
        if os.environ.get(key):
            roots.extend(Path(os.environ[key]) / folder
                         for folder in ('Codex', 'OpenAI/Codex', 'ChatGPT', 'OpenAI/ChatGPT'))
    for root in roots:
        for relative in ('resources/codex.exe', 'resources/bin/codex.exe',
                         'app/resources/codex.exe', 'app/resources/bin/codex.exe', 'bin/codex.exe'):
            yield root / relative
    for root in windows_store_locations():
        for relative in ('app/resources/codex.exe', 'app/resources/bin/codex.exe',
                         'resources/codex.exe', 'resources/bin/codex.exe'):
            yield root / relative


def find_codex(explicit=None):
    def native_path(candidate):
        if not candidate:
            return None
        path = Path(candidate).expanduser()
        if path.suffix.lower() in ('.cmd', '.bat'):
            return None
        if sys.platform == 'win32' and path.suffix.lower() != '.exe':
            return None
        try:
            if path.is_file() and os.access(path, os.X_OK):
                return str(path.resolve())
        except OSError:
            pass
        return None

    # An explicitly configured installation must never silently select another
    # version. Batch wrappers may invoke cmd.exe even with shell=False.
    configured = explicit or os.environ.get('CODEX_CLI_PATH')
    if configured:
        binary = native_path(configured)
        if binary:
            return binary
        source = '--codex' if explicit else 'CODEX_CLI_PATH'
        raise ValueError(source + ' muss auf eine ausführbare Codex-Datei zeigen '
                         '(Windows: native codex.exe; keine .cmd/.bat-Wrapper).')

    if sys.platform == 'win32':
        for candidate in windows_codex_candidates():
            binary = native_path(candidate)
            if binary:
                return binary
    names = ('codex.exe', 'codex') if sys.platform == 'win32' else ('codex',)
    candidates = [shutil.which(name) for name in names]
    if sys.platform == 'darwin':
        # Known desktop bundles are optional fallbacks, including per-user
        # installations. Other layouts can always use PATH or an explicit path.
        for applications in (Path('/Applications'), Path.home() / 'Applications'):
            candidates.extend([
                applications / 'ChatGPT.app/Contents/Resources/codex-cli/CodexCLI.app/Contents/MacOS/codex',
                applications / 'Codex.app/Contents/Resources/codex',
            ])
    for candidate in candidates:
        binary = native_path(candidate)
        if binary:
            return binary
    raise ValueError('Codex-Programmdatei nicht gefunden. Desktop-App installieren und einmal starten. '
                     'Bei einem eigenen Installationspfad --codex oder CODEX_CLI_PATH '
                     'auf die ausführbare Datei setzen (Windows: codex.exe, keine .cmd/.bat-Wrapper).')


def cli_json(binary, arguments):
    result = subprocess.run([binary] + arguments, capture_output=True, text=True,
                            encoding='utf-8', timeout=60, shell=False)
    if result.returncode:
        # Do not print arbitrary configuration diagnostics that might contain credentials.
        raise ValueError('Codex-Aufruf fehlgeschlagen (Exit %d): %s' %
                         (result.returncode, ' '.join(arguments[:2])))
    return json.loads(result.stdout)


def app_server_request(binary, bootstrap_catalog, method, params, timeout=30):
    """Read structured configuration without implementing a partial TOML parser."""
    process = subprocess.Popen([
        binary, '-c', 'model_catalog_json=' + json.dumps(str(bootstrap_catalog)),
        'app-server', '--stdio',
    ], stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, shell=False)
    messages = queue.Queue()

    def read_stdout():
        # Anonymous subprocess pipes cannot be selected on Windows. The reader
        # owns stdout and the main thread applies the timeout to queue.get().
        try:
            for line in iter(process.stdout.readline, b''):
                messages.put(line)
        except (OSError, ValueError):
            pass
        finally:
            messages.put(None)
            process.stdout.close()

    reader = threading.Thread(target=read_stdout, name='codex-app-server-reader', daemon=True)
    reader.start()

    def send(message):
        try:
            process.stdin.write((json.dumps(message, ensure_ascii=False) + '\n').encode('utf-8'))
            process.stdin.flush()
        except OSError:
            raise ValueError('Codex-App-Server wurde vor seiner Antwort beendet.') from None

    def receive(request_id):
        deadline = time.monotonic() + timeout
        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise ValueError('Zeitlimit beim Lesen der Codex-Konfiguration erreicht.')
            try:
                line = messages.get(timeout=remaining)
            except queue.Empty:
                raise ValueError('Zeitlimit beim Lesen der Codex-Konfiguration erreicht.') from None
            if line is None:
                raise ValueError('Codex-App-Server wurde vor seiner Antwort beendet.')
            try:
                response = json.loads(line.decode('utf-8'))
            except (ValueError, UnicodeError):
                raise ValueError('Codex-App-Server liefert keine gültige UTF-8-JSON-Antwort.') from None
            if not isinstance(response, dict):
                raise ValueError('Codex-App-Server liefert kein JSON-Objekt.')
            if response.get('id') == request_id:
                if 'error' in response:
                    error = response['error']
                    code = error.get('code') if isinstance(error, dict) else None
                    raise ValueError('Codex-App-Server lehnt die Anfrage ab (Code %s).' % code)
                if 'result' not in response:
                    raise ValueError('Codex-App-Server liefert kein Ergebnis.')
                return response['result']

    try:
        send({'id': 1, 'method': 'initialize', 'params': {
            'clientInfo': {'name': 'model_catalog_sync', 'version': '1.0'}}})
        receive(1)
        send({'method': 'initialized', 'params': {}})
        send({'id': 2, 'method': method, 'params': params})
        return receive(2)
    finally:
        if process.poll() is None:
            try:
                process.terminate()
            except ProcessLookupError:
                pass
        try:
            process.wait(timeout=5)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait(timeout=5)
        try:
            process.stdin.close()
        except OSError:
            pass
        # A descendant could retain a pipe; never block on its stream lock.
        # The daemon reader closes stdout itself when the pipe reaches EOF.
        reader.join(timeout=1)


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, request, response, code, message, headers, url):
        # Gateway credentials must not follow a redirect to a different service.
        raise ValueError('Der Modell-Endpunkt antwortet mit einer Weiterleitung. base_url prüfen.')


def fetch_models(provider, timeout):
    base = provider.get('base_url')
    if not isinstance(base, str) or not base:
        raise ValueError('Beim Provider fehlt base_url.')
    parsed = urllib.parse.urlsplit(base)
    if parsed.scheme not in ('http', 'https') or not parsed.netloc or parsed.username:
        raise ValueError('base_url muss eine HTTP(S)-Adresse ohne eingebettete Zugangsdaten sein.')
    query = urllib.parse.parse_qsl(parsed.query, keep_blank_values=True)
    query.extend((provider.get('query_params') or {}).items())
    url = urllib.parse.urlunsplit((parsed.scheme, parsed.netloc,
                                  parsed.path.rstrip('/') + '/models',
                                  urllib.parse.urlencode(query), ''))
    headers = {'Accept': 'application/json'}
    headers.update(provider.get('http_headers') or {})
    for name, variable in (provider.get('env_http_headers') or {}).items():
        if variable not in os.environ:
            raise ValueError('Umgebungsvariable fehlt: ' + variable)
        headers[name] = os.environ[variable]
    variable = provider.get('env_key')
    if variable:
        token = os.environ.get(variable)
        if not token:
            raise ValueError('Umgebungsvariable fehlt: ' + variable)
    else:
        token = provider.get('experimental_bearer_token')
    if token:
        headers['Authorization'] = 'Bearer ' + token
    elif provider.get('auth') or provider.get('gateway_oauth') or provider.get('requires_openai_auth'):
        raise ValueError('Diese Authentifizierung benötigt einen Credential-Helper. '
                         'Unterstützt sind env_key, experimental_bearer_token und HTTP-Header.')
    request = urllib.request.Request(url, headers=headers)
    try:
        with urllib.request.build_opener(NoRedirect()).open(request, timeout=timeout) as response:
            payload = json.load(response)
    except urllib.error.HTTPError as error:
        raise ValueError('GET /models fehlgeschlagen: HTTP %d.' % error.code) from None
    except urllib.error.URLError:
        raise ValueError('Gateway nicht erreichbar oder TLS-Prüfung fehlgeschlagen.') from None
    if not isinstance(payload, dict) or not isinstance(payload.get('data'), list):
        raise ValueError('/models muss ein JSON-Objekt mit einer data-Liste liefern.')
    return payload['data']


def short_name(slug, preserve_mtp=True):
    name = slug.rsplit('/', 1)[-1]
    base, _, quant = name.partition(':')
    base = re.sub(r'-GGUF', '', base, flags=re.IGNORECASE)
    if not preserve_mtp:
        base = re.sub(r'-MTP', '', base, flags=re.IGNORECASE)
    base = re.sub(r'-loaded$', ' Loaded', base, flags=re.IGNORECASE)
    base = re.sub(r'^qwen(\d+(?:\.\d+)?)', r'Qwen \1', base, flags=re.IGNORECASE)
    base = re.sub(r'^gpt-oss', 'GPT-OSS', base, flags=re.IGNORECASE)
    base = base.replace('GPT-OSS', 'GPT_OSS').replace('Flash-Next', 'Flash_Next')
    base = base.replace('-', ' ').replace('GPT_OSS', 'GPT-OSS').replace('Flash_Next', 'Flash-Next')
    base = re.sub(r'\b(\d+)b\b', r'\1B', base, flags=re.IGNORECASE)
    base = re.sub(r'\bfp8\b', 'FP8', base, flags=re.IGNORECASE)
    base = re.sub(r'\bmtp\b', 'MTP', base, flags=re.IGNORECASE)
    base = re.sub(r'\b(best|fast)\b', lambda match: match[0].title(), base, flags=re.IGNORECASE)
    if quant:
        quant = re.sub(r'-Fix$', '', quant, flags=re.IGNORECASE)
        quant = re.sub(r'^UD-', '', quant)
        quant = re.sub(r'^(Q\d+)_K_XL$', r'\1', quant)
        base += ' ' + quant.replace('_T', '-T')
    return base


def local_template(bundled):
    template = next((m for m in bundled if m['slug'] == 'gpt-5.5'), bundled[0])
    prompt = template.get('base_instructions', 'You are Codex, a coding agent.')
    _, separator, rest = prompt.partition('\n')
    prompt = ('You are Codex, a coding agent. You and the user share one workspace; '
              'help the user complete their requested work.') + separator + rest
    return {
        'base_instructions': prompt, 'model_messages': None,
        'default_reasoning_level': None, 'supported_reasoning_levels': [],
        'shell_type': 'shell_command', 'supported_in_api': True,
        'additional_speed_tiers': [], 'service_tiers': [],
        'availability_nux': None, 'upgrade': None,
        'default_reasoning_summary': 'none', 'support_verbosity': False,
        'default_verbosity': None, 'apply_patch_tool_type': None,
        'truncation_policy': {'mode': 'tokens', 'limit': 10000},
        'effective_context_window_percent': 90, 'experimental_supported_tools': [],
        'input_modalities': ['text'], 'supports_image_detail_original': False,
        'supports_search_tool': False, 'use_responses_lite': False,
        'supports_reasoning_effort_updates': False,
    }


def order_catalog_models(merged, remote, builtins):
    """Place Codex routes first, then other visible routes by display name."""
    visible = [merged[slug] for slug in remote]
    official = [model for model in visible if model['slug'] in builtins]
    added_codex = [model for model in visible if model['slug'] not in builtins
                   and re.match(r'^gpt-\d', model['slug'], re.I)]
    other = [model for model in visible if model['slug'] not in builtins
             and not re.match(r'^gpt-\d', model['slug'], re.I)]
    official.sort(key=lambda model: (model.get('priority', 999)
                                    if type(model.get('priority')) is int else 999,
                                    model['slug']))
    alpha = lambda model: (model.get('display_name', model['slug']).casefold(), model['slug'].casefold())
    added_codex.sort(key=alpha)
    other.sort(key=alpha)
    ordered = official + added_codex + other
    # Codex may use either catalog order or priority in its picker. Keep both
    # aligned so newly discovered GPT routes stay above local models.
    for priority, model in enumerate(ordered, 1):
        model['priority'] = priority
    hidden = [model for model in merged.values() if model['visibility'] != 'list']
    return ordered + hidden


def build_catalog(rows, bundled, existing, provider_name='Gateway'):
    if not rows:
        raise ValueError('/models ist leer; der vorhandene Katalog bleibt erhalten.')
    remote = {}
    for row in rows:
        if not isinstance(row, dict):
            raise ValueError('Ungültiger Eintrag in /models.')
        slug = row.get('id')
        if not isinstance(slug, str) or not slug.strip() or any(ord(c) < 32 for c in slug):
            raise ValueError('Modell-ID fehlt oder ist ungültig.')
        if slug in remote:
            raise ValueError('Doppelte Modell-ID: ' + slug)
        context = row.get('context_length')
        if context is not None and (type(context) is not int or context <= 0):
            raise ValueError('Ungültige context_length für ' + slug)
        capabilities = row.get('capabilities')
        if capabilities is not None:
            if not isinstance(capabilities, dict):
                raise ValueError('capabilities muss ein Objekt sein: ' + slug)
            for key in CAPABILITY_LABELS:
                if key in capabilities and type(capabilities[key]) is not bool:
                    raise ValueError('capabilities.%s muss true oder false sein: %s' % (key, slug))
        remote[slug] = row
    if not bundled.get('models'):
        raise ValueError('Codex hat keinen eingebauten Modellkatalog geliefert.')
    builtins = {m['slug']: m for m in bundled['models']}
    previous = {m['slug']: m for m in existing.get('models', [])}
    merged = copy.deepcopy(builtins)
    for slug, model in previous.items():
        if slug not in merged:
            merged[slug] = copy.deepcopy(model)
    for model in merged.values():
        model['visibility'] = 'hide'
    generic = local_template(bundled['models'])
    warnings = []
    for index, (slug, row) in enumerate(sorted(remote.items())):
        context = row.get('context_length')
        if slug in builtins:
            model = merged[slug]
            detail = model.get('description', '')
        else:
            model = copy.deepcopy(generic)
            model.update(copy.deepcopy(previous.get(slug, {})))
            model['slug'] = slug
            previous_name = model.get('display_name')
            old_auto_name = short_name(slug, preserve_mtp=False)
            generated_mtp_name = (re.search(r'(?<![A-Za-z0-9])mtp(?![A-Za-z0-9])', slug, re.I)
                                  and isinstance(previous_name, str)
                                  and re.fullmatch(re.escape(old_auto_name) + r'(?: \([2-9]\d*\))?', previous_name))
            if not previous_name or previous_name == slug or generated_mtp_name:
                model['display_name'] = short_name(slug)
            model.setdefault('priority', 100 + index)
            if context is None:
                context = model.get('context_window') or 32768
                detail = ('Lokales Modell über %s. Kontext nicht gemeldet; '
                          'vorläufiges Limit: %d Token.' % (provider_name, context))
                warnings.append('%s: context_length fehlt; verwende %d Token.' % (slug, context))
            else:
                detail = 'Lokales Modell über %s. Kontext: %d Token (/v1/models).' % (provider_name, context)
            if 'qwen3.8' in slug.lower():
                if not model.get('supported_reasoning_levels'):
                    model['supported_reasoning_levels'] = copy.deepcopy(QWEN_LEVELS)
                if not model.get('default_reasoning_level'):
                    model['default_reasoning_level'] = 'xhigh'
        # Older catalogs omitted the loaded-group suffix; keep custom labels
        # while restoring that distinction once, including on later syncs.
        display_name = model.get('display_name') or short_name(slug)
        if slug.lower().endswith('-loaded') and not re.search(r'\bloaded\b', display_name, re.IGNORECASE):
            model['display_name'] = display_name + ' Loaded'
        capabilities = dict(row.get('capabilities') or {})
        # Keep Vision enabled for the known OpenAI routes, even when the
        # gateway reports false. Local routes follow the gateway flag.
        if slug in builtins and 'image' in builtins[slug].get('input_modalities', []):
            capabilities['vision'] = True
        if 'vision' in capabilities:
            # Reading images is separate from generating/editing them. Missing
            # flags preserve existing metadata; local false overrides it.
            modalities = [value for value in model.get('input_modalities', ['text'])
                          if value != 'image']
            if capabilities['vision']:
                modalities.append('image')
            else:
                model['supports_image_detail_original'] = False
            model['input_modalities'] = modalities
        capability_details = ['%s: %s' % (label, 'ja' if capabilities[key] else 'nein')
                              for key, label in CAPABILITY_LABELS.items() if key in capabilities]
        if capability_details:
            detail += '\nFähigkeiten: ' + '; '.join(capability_details) + '.'
        model['description'] = 'Modell-ID: ' + slug + '\n' + detail
        model['visibility'] = 'list'
        model['supported_in_api'] = True
        if context is not None:
            model['context_window'] = context
            if row.get('context_length') is not None or not model.get('max_context_window'):
                model['max_context_window'] = context
        merged[slug] = model
    used_names = set()
    for slug in sorted(remote):
        model = merged[slug]
        name = model.get('display_name') or slug
        suffix = 2
        unique = name
        while unique in used_names:
            unique = '%s (%d)' % (name, suffix)
            suffix += 1
        model['display_name'] = unique
        used_names.add(unique)
    return {'models': order_catalog_models(merged, remote, builtins)}, warnings


def validate_catalog(binary, path):
    loaded = cli_json(binary, ['-c', 'model_catalog_json=' + json.dumps(str(path)), 'debug', 'models'])
    expected = json.loads(path.read_text(encoding='utf-8'))
    visible = lambda data: {m['slug'] for m in data['models'] if m['visibility'] == 'list'}
    if visible(loaded) != visible(expected):
        raise ValueError('Codex liefert nach dem Laden eine abweichende Modellauswahl.')


def install_catalog(catalog, output, binary, expected_bytes, dry_run):
    encoded = (json.dumps(catalog, indent=2, ensure_ascii=False) + '\n').encode('utf-8')
    # Validate in a temporary directory even when the target does not yet exist.
    with tempfile.TemporaryDirectory(prefix='codex-catalog-check-') as directory:
        candidate = Path(directory) / 'models.json'
        candidate.write_bytes(encoded)
        validate_catalog(binary, candidate)
    current = output.read_bytes() if output.exists() else None
    if current != expected_bytes:
        raise ValueError('Der Katalog wurde zwischenzeitlich geändert. Bitte erneut ausführen.')
    if dry_run or current == encoded:
        return None
    output.parent.mkdir(parents=True, exist_ok=True)
    backup = None
    if current is not None:
        stamp = datetime.now().astimezone().strftime('%Y%m%d-%H%M%S-%f')
        folder = output.parent / 'backups' / ('model-catalog-sync-' + stamp)
        folder.mkdir(parents=True, mode=0o700)
        backup = folder / output.name
        with backup.open('xb') as stream:
            os.chmod(backup, 0o600)
            stream.write(current)
    descriptor, temporary = tempfile.mkstemp(prefix='.' + output.name + '.', dir=str(output.parent))
    try:
        with os.fdopen(descriptor, 'wb') as stream:
            stream.write(encoded)
            stream.flush()
            os.fsync(stream.fileno())
        os.replace(temporary, output)
    finally:
        if os.path.exists(temporary):
            os.unlink(temporary)
    return backup


def main(argv=None, default_provider=None):
    # Redirected Windows streams may otherwise use a legacy code page that
    # cannot represent model names or the current user's home directory.
    for stream in (sys.stdout, sys.stderr):
        if hasattr(stream, 'reconfigure'):
            stream.reconfigure(encoding='utf-8', errors='backslashreplace')
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument('--provider', help='Provider aus config.toml (Standard: konfigurierter model_provider)')
    parser.add_argument('--codex', help='Pfad zur nativen Codex-CLI (Windows: codex.exe, keine .cmd/.bat)')
    parser.add_argument('--output', type=Path, help='Ziel; Standard: $CODEX_HOME/model_catalog-local.json')
    parser.add_argument('--dry-run', action='store_true', help='Abrufen und prüfen, ohne den Katalog zu ersetzen')
    parser.add_argument('--timeout', type=float, default=30, help='HTTP-Zeitlimit in Sekunden (Standard: 30)')
    args = parser.parse_args(argv)
    if args.timeout <= 0:
        parser.error('--timeout muss positiv sein')
    home = Path(os.environ.get('CODEX_HOME') or str(Path.home() / '.codex')).expanduser().resolve()
    output = (args.output or home / 'model_catalog-local.json').expanduser().resolve()
    try:
        binary = find_codex(args.codex)
        bundled = cli_json(binary, ['debug', 'models', '--bundled'])
        # Bootstrapping also works if the configured custom catalog is missing.
        with tempfile.TemporaryDirectory(prefix='codex-catalog-bootstrap-') as directory:
            bootstrap = Path(directory) / 'models.json'
            bootstrap.write_text(json.dumps(bundled), encoding='utf-8')
            config = app_server_request(binary, bootstrap, 'config/read', {'includeLayers': False})['config']
        provider_name = args.provider or config.get('model_provider')
        # The setup menu can supply its saved gateway while account mode is on.
        # An explicit provider or an active custom provider still takes precedence.
        if not args.provider and provider_name in (None, 'openai') and default_provider:
            provider_name = default_provider
        if not isinstance(provider_name, str) or not provider_name.strip():
            raise ValueError('Kein model_provider konfiguriert. Gateway in config.toml einrichten '
                             'oder --provider angeben.')
        provider = config.get('model_providers', {}).get(provider_name)
        if not provider:
            raise ValueError('Provider nicht gefunden: ' + provider_name)
        original = output.read_bytes() if output.exists() else None
        previous = json.loads(original) if original is not None else {'models': []}
        if not isinstance(previous, dict) or not isinstance(previous.get('models'), list):
            raise ValueError('Der vorhandene Katalog hat kein models-Array.')
        rows = fetch_models(provider, args.timeout)
        catalog, warnings = build_catalog(rows, bundled, previous, provider_name)
        backup = install_catalog(catalog, output, binary, original, args.dry_run)
        visible = [m for m in catalog['models'] if m['visibility'] == 'list']
        prior = {m['slug']: m for m in previous['models']}
        print('%s: %d sichtbare Modelle, %d ausgeblendete Einträge.' %
              ('Vorschau geprüft' if args.dry_run else 'Katalog geprüft', len(visible),
               len(catalog['models']) - len(visible)))
        with_images = {m['slug'] for m in visible if 'image' in m.get('input_modalities', [])}
        prior_images = {slug for slug, m in prior.items()
                        if m.get('visibility') == 'list' and 'image' in m.get('input_modalities', [])}
        print('Bildeingabe: %d Modelle (neu: %d, entfernt: %d).' %
              (len(with_images), len(with_images - prior_images), len(prior_images - with_images)))
        for model in visible:
            before = prior.get(model['slug'], {}).get('context_window')
            after = model.get('context_window')
            if after != before:
                print('  Kontext %s: %s -> %s' % (model['display_name'], before or 'neu', after))
        for warning in warnings:
            print('Hinweis: ' + warning)
        if backup:
            print('Sicherung: ' + str(backup))
        print('Ziel: ' + str(output))
        if not args.dry_run:
            print('Für die aktualisierte Auswahl die Desktop-App vollständig neu starten.')
        return 0
    except (ValueError, OSError, subprocess.SubprocessError) as error:
        print('Fehler: ' + str(error), file=sys.stderr)
        return 1


if __name__ == '__main__':
    sys.exit(main())
