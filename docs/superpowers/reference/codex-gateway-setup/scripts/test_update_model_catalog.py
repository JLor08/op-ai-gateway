import importlib.util
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from contextlib import redirect_stderr, redirect_stdout
from http.server import BaseHTTPRequestHandler, HTTPServer
from unittest.mock import patch


SCRIPT = Path(__file__).with_name('update_model_catalog.py')


class CatalogTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        if SCRIPT.exists():
            spec = importlib.util.spec_from_file_location('catalog_sync', SCRIPT)
            cls.sync = importlib.util.module_from_spec(spec)
            spec.loader.exec_module(cls.sync)

    def setUp(self):
        self.assertTrue(SCRIPT.exists(), 'The catalog update script is not implemented yet')
        self.bundled = {'models': [
            {'slug': 'gpt-current', 'display_name': 'GPT Current',
             'description': 'Official metadata', 'visibility': 'list',
             'supported_in_api': True, 'context_window': 272000,
             'max_context_window': 872000, 'base_instructions': 'Official prompt'},
            {'slug': 'internal-model', 'visibility': 'hide',
             'supported_in_api': True, 'base_instructions': 'Internal prompt'},
        ]}

    def test_builds_without_old_catalog_and_exposes_new_qwen_options(self):
        # Catches dependence on the old catalog and missing picker capabilities.
        data, warnings = self.sync.build_catalog([
            {'id': 'gpt-current'},
            {'id': 'unsloth/Qwen3.8-27B-MTP-GGUF:UD-Q4_K_XL-Fix',
             'context_length': 262144},
        ], self.bundled, {'models': []})
        qwen = next(m for m in data['models'] if 'Qwen' in m['slug'])
        self.assertEqual(qwen['display_name'], 'Qwen 3.8 27B MTP Q4')
        self.assertIn('unsloth/Qwen3.8-27B-MTP-GGUF:UD-Q4_K_XL-Fix', qwen['description'])
        self.assertEqual([r['effort'] for r in qwen['supported_reasoning_levels']],
                         ['none', 'low', 'medium', 'xhigh'])
        self.assertEqual(qwen['context_window'], 262144)
        self.assertEqual(warnings, [])

    def test_mtp_names_remain_distinct_and_old_generated_names_migrate(self):
        mtp = 'unsloth/Qwen3.8-27B-MTP-GGUF:UD-Q4_K_XL-Fix'
        plain = 'unsloth/Qwen3.8-27B-GGUF:UD-Q4_K_XL-Fix'
        rows = [{'id': mtp}, {'id': plain}]
        old = {'models': [
            {'slug': mtp, 'display_name': 'Qwen 3.8 27B Q4 (2)'},
            {'slug': plain, 'display_name': 'Qwen 3.8 27B Q4'},
        ]}
        models, _ = self.sync.build_catalog(rows, self.bundled, old)
        names = {m['slug']: m.get('display_name') for m in models['models']}
        self.assertEqual(names[mtp], 'Qwen 3.8 27B MTP Q4')
        self.assertEqual(names[plain], 'Qwen 3.8 27B Q4')

    def test_custom_mtp_name_survives_refresh(self):
        mtp = 'qwen3.8-27b-fp8-mtp'
        old = {'models': [{'slug': mtp, 'display_name': 'Mein schneller Qwen'}]}
        models, _ = self.sync.build_catalog([{'id': mtp}], self.bundled, old)
        self.assertEqual(next(m for m in models['models'] if m['slug'] == mtp)['display_name'],
                         'Mein schneller Qwen')

    def test_codex_models_first_then_other_visible_models_alphabetically(self):
        rows = [
            {'id': 'zeta-local'},
            {'id': 'gpt-6.2-sol'},
            {'id': 'gpt-oss-20b'},
            {'id': 'alpha-local'},
            {'id': 'gpt-current'},
        ]
        previous = {'models': [
            {'slug': 'zeta-local', 'display_name': 'Zeta', 'priority': 1},
            {'slug': 'gpt-6.2-sol', 'display_name': 'GPT-6.2-Sol', 'priority': 999},
            {'slug': 'gpt-oss-20b', 'display_name': 'GPT-OSS 20B', 'priority': 2},
            {'slug': 'alpha-local', 'display_name': 'Alpha', 'priority': 999},
        ]}
        catalog, _ = self.sync.build_catalog(rows, self.bundled, previous)
        visible = [m for m in catalog['models'] if m['visibility'] == 'list']
        self.assertEqual([m['slug'] for m in visible],
                         ['gpt-current', 'gpt-6.2-sol', 'alpha-local', 'gpt-oss-20b', 'zeta-local'])
        self.assertEqual([m['priority'] for m in visible], list(range(1, len(visible) + 1)))
        self.assertEqual(catalog['models'][-1]['slug'], 'internal-model')
        again, _ = self.sync.build_catalog(list(reversed(rows)), self.bundled, catalog)
        self.assertEqual([m['slug'] for m in again['models']],
                         [m['slug'] for m in catalog['models']])

    def test_refreshes_context_and_preserves_custom_local_metadata(self):
        # Catches stale fallback limits or lost user customizations during refresh.
        old = {'models': [{'slug': 'qwen3.6-bf16', 'display_name': 'Mein Modell',
                          'context_window': 32768, 'max_context_window': 32768,
                          'base_instructions': 'My prompt', 'input_modalities': ['text', 'image']} ]}
        data, _ = self.sync.build_catalog([
            {'id': 'qwen3.6-bf16', 'context_length': 262144}
        ], self.bundled, old)
        model = next(m for m in data['models'] if m['slug'] == 'qwen3.6-bf16')
        self.assertEqual(model['context_window'], 262144)
        self.assertEqual(model['max_context_window'], 262144)
        self.assertEqual(model['display_name'], 'Mein Modell')
        self.assertEqual(model['input_modalities'], ['text', 'image'])
        self.assertEqual(model['base_instructions'], 'My prompt')

    def test_missing_context_keeps_existing_limit_and_warns_for_new_models(self):
        old = {'models': [{'slug': 'existing', 'context_window': 131072,
                          'max_context_window': 131072}]}
        data, warnings = self.sync.build_catalog([
            {'id': 'existing'}, {'id': 'new-model'}
        ], self.bundled, old)
        models = {m['slug']: m for m in data['models']}
        self.assertEqual(models['existing']['context_window'], 131072)
        self.assertEqual(models['new-model']['context_window'], 32768)
        self.assertTrue(any('new-model' in warning for warning in warnings))

    def test_refreshes_bundled_metadata_and_hides_disappeared_models(self):
        old = {'models': [
            {'slug': 'gpt-current', 'base_instructions': 'Outdated prompt'},
            {'slug': 'removed-local', 'visibility': 'list', 'display_name': 'Keep me'},
        ]}
        data, _ = self.sync.build_catalog([{'id': 'gpt-current'}], self.bundled, old)
        models = {m['slug']: m for m in data['models']}
        self.assertEqual(models['gpt-current']['base_instructions'], 'Official prompt')
        self.assertEqual(models['internal-model']['visibility'], 'hide')
        self.assertEqual(models['removed-local']['visibility'], 'hide')
        self.assertEqual(models['removed-local']['display_name'], 'Keep me')

    def test_gateway_vision_enables_images_without_claiming_original_image_detail(self):
        # Catches keeping the generic text-only default despite explicit vision support.
        data, _ = self.sync.build_catalog([{
            'id': 'qwen3.8-27b-fp8', 'context_length': 262144,
            'capabilities': {'vision': True, 'image': False,
                             'image_edit': False, 'trained_for_tool_use': True},
        }], self.bundled, {'models': []})
        model = next(m for m in data['models'] if m['slug'] == 'qwen3.8-27b-fp8')
        self.assertEqual(model['input_modalities'], ['text', 'image'])
        self.assertFalse(model['supports_image_detail_original'])
        self.assertIn('Bildeingabe: ja', model['description'])
        self.assertIn('Bildgenerierung: nein', model['description'])
        self.assertIn('Bildbearbeitung: nein', model['description'])
        self.assertIn('Tool-Nutzung: ja', model['description'])
        self.assertEqual([r['effort'] for r in model['supported_reasoning_levels']],
                         ['none', 'low', 'medium', 'xhigh'])

    def test_gateway_vision_false_overrides_local_but_preserves_openai_image_support(self):
        self.bundled['models'][0].update(input_modalities=['text', 'image'],
                                         supports_image_detail_original=True)
        old = {'models': [{'slug': 'local', 'input_modalities': ['text', 'image'],
                          'supports_image_detail_original': True}]}
        data, _ = self.sync.build_catalog([
            {'id': 'gpt-current', 'capabilities': {'vision': False}},
            {'id': 'local', 'capabilities': {'vision': False}},
        ], self.bundled, old)
        models = {m['slug']: m for m in data['models']}
        self.assertEqual(models['gpt-current']['input_modalities'], ['text', 'image'])
        self.assertTrue(models['gpt-current']['supports_image_detail_original'])
        self.assertIn('Bildeingabe: ja', models['gpt-current']['description'])
        self.assertNotIn('Bildeingabe: nein', models['gpt-current']['description'])
        self.assertEqual(models['local']['input_modalities'], ['text'])
        self.assertFalse(models['local']['supports_image_detail_original'])

    def test_partial_capabilities_preserve_unspecified_features_and_do_not_imply_vision(self):
        # Image generation/editing must not be confused with reading input images.
        old = {'models': [{'slug': 'existing', 'input_modalities': ['text', 'image'],
                          'supports_image_detail_original': True}]}
        data, _ = self.sync.build_catalog([
            {'id': 'existing', 'capabilities': {'trained_for_tool_use': False}},
            {'id': 'new-model', 'capabilities': {'image': True, 'image_edit': True}},
        ], self.bundled, old)
        models = {m['slug']: m for m in data['models']}
        self.assertEqual(models['existing']['input_modalities'], ['text', 'image'])
        self.assertTrue(models['existing']['supports_image_detail_original'])
        self.assertEqual(models['new-model']['input_modalities'], ['text'])
        self.assertIn('Bildgenerierung: ja', models['new-model']['description'])
        self.assertIn('Tool-Nutzung: nein', models['existing']['description'])
        self.assertNotIn('Bildeingabe:', models['new-model']['description'])

    def test_rejects_malformed_capabilities_instead_of_treating_strings_as_true(self):
        for capabilities in ['vision', [], {'vision': 'false'}, {'image': 1},
                             {'image_edit': None}, {'trained_for_tool_use': 'yes'}]:
            with self.subTest(capabilities=capabilities), self.assertRaises(ValueError):
                self.sync.build_catalog([{'id': 'local', 'capabilities': capabilities}],
                                        self.bundled, {'models': []})

    def test_capability_refresh_is_idempotent_and_keeps_unique_image_modality(self):
        rows = [{'id': 'local', 'context_length': 131072,
                 'capabilities': {'vision': True, 'trained_for_tool_use': True}}]
        first, _ = self.sync.build_catalog(rows, self.bundled, {'models': []})
        second, _ = self.sync.build_catalog(rows, self.bundled, first)
        self.assertEqual(first, second)
        model = next(m for m in second['models'] if m['slug'] == 'local')
        self.assertEqual(model['input_modalities'], ['text', 'image'])
        self.assertEqual(model['description'].count('Bildeingabe: ja'), 1)

    def test_rejects_empty_duplicate_or_invalid_inventory(self):
        # Catches replacing a working catalog with a broken gateway response.
        for rows in [[], [{'id': 'same'}, {'id': 'same'}], [{'id': ''}],
                     [{'id': 'bad', 'context_length': -1}],
                     [{'id': 'bad', 'context_length': True}]]:
            with self.subTest(rows=rows), self.assertRaises(ValueError):
                self.sync.build_catalog(rows, self.bundled, {'models': []})

    def test_fetch_uses_provider_credentials_and_query_parameters(self):
        received = {}

        class Handler(BaseHTTPRequestHandler):
            def do_GET(self):
                received.update(path=self.path, auth=self.headers.get('Authorization'))
                self.send_response(200)
                self.send_header('Content-Type', 'application/json')
                self.end_headers()
                self.wfile.write(b'{"data":[{"id":"test-model"}]}')

            def log_message(self, *args):
                pass

        server = HTTPServer(('127.0.0.1', 0), Handler)
        worker = threading.Thread(target=server.serve_forever, daemon=True)
        worker.start()
        try:
            with patch.dict('os.environ', {'CATALOG_TEST_TOKEN': 'test-secret'}):
                result = self.sync.fetch_models({
                    'base_url': 'http://127.0.0.1:%d/v1' % server.server_port,
                    'env_key': 'CATALOG_TEST_TOKEN', 'query_params': {'api-version': '1'},
                }, 5)
            self.assertEqual(result, [{'id': 'test-model'}])
            self.assertEqual(received, {'path': '/v1/models?api-version=1',
                                        'auth': 'Bearer test-secret'})
        finally:
            server.shutdown()
            worker.join()
            server.server_close()

    def test_validation_failure_never_overwrites_catalog(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'catalog.json'
            original = b'{"models": []}\n'
            path.write_bytes(original)
            with patch.object(self.sync, 'validate_catalog', side_effect=ValueError('invalid')):
                with self.assertRaises(ValueError):
                    self.sync.install_catalog({'models': [{'slug': 'new'}]}, path,
                                              'codex', original, False)
            self.assertEqual(path.read_bytes(), original)
            self.assertFalse((Path(directory) / 'backups').exists())

    def test_install_is_backed_up_and_idempotent_and_dry_run_does_not_write(self):
        # Isolates only the external CLI; filesystem behavior is real.
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'catalog.json'
            old = b'{"models": []}\n'
            path.write_bytes(old)
            data = {'models': [{'slug': 'new'}]}
            with patch.object(self.sync, 'validate_catalog'):
                self.sync.install_catalog(data, path, 'codex', old, True)
                self.assertEqual(path.read_bytes(), old)
                self.assertFalse((Path(directory) / 'backups').exists())
                backup = self.sync.install_catalog(data, path, 'codex', old, False)
                self.assertEqual(backup.read_bytes(), old)
                self.assertEqual(json.loads(path.read_text()), data)
                current = path.read_bytes()
                self.assertIsNone(self.sync.install_catalog(data, path, 'codex', current, False))
                self.assertEqual(len(list((Path(directory) / 'backups').rglob('catalog.json'))), 1)
                with self.assertRaises(ValueError):
                    self.sync.install_catalog(data, path, 'codex', old, False)

    def test_windows_path_discovery_uses_native_exe_before_cmd_wrapper(self):
        with tempfile.TemporaryDirectory() as directory:
            native = Path(directory) / 'Codex Tools' / 'codex.exe'
            native.parent.mkdir()
            native.write_bytes(b'synthetic executable fixture')
            native.chmod(0o700)
            wrapper = native.with_suffix('.cmd')
            wrapper.write_text('@echo off\n', encoding='utf-8')
            wrapper.chmod(0o700)
            found = {'codex.exe': str(native), 'codex': str(wrapper)}
            with patch.object(self.sync.sys, 'platform', 'win32'), \
                    patch.dict('os.environ', {'CODEX_CLI_PATH': ''}), \
                    patch.object(self.sync.shutil, 'which', side_effect=found.get):
                self.assertEqual(self.sync.find_codex(), str(native.resolve()))

    def test_windows_desktop_cache_is_found_without_path_and_ignores_staging(self):
        # The desktop app extracts versioned runtimes; a PATH-only lookup misses them.
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            cache = root / 'OpenAI' / 'Codex' / 'bin'
            for folder, timestamp in [('oldhash', 100), ('newhash', 200), ('.staging-new', 300)]:
                binary = cache / folder / 'codex.exe'
                binary.parent.mkdir(parents=True)
                binary.write_bytes(b'fixture')
                binary.chmod(0o700)
                os.utime(binary, (timestamp, timestamp))
            with patch.object(self.sync.sys, 'platform', 'win32'), \
                    patch.dict(os.environ, {'LOCALAPPDATA': str(root)}, clear=True), \
                    patch.object(self.sync.shutil, 'which', return_value=None):
                self.assertEqual(self.sync.find_codex(), str((cache / 'newhash/codex.exe').resolve()))

    def test_windows_desktop_resources_and_standalone_bin_are_found_without_path(self):
        for layout in ('Programs/Codex/resources/codex.exe',
                       'Programs/OpenAI/Codex/bin/codex.exe'):
            with self.subTest(layout=layout), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                binary = root / layout
                binary.parent.mkdir(parents=True)
                binary.write_bytes(b'fixture')
                binary.chmod(0o700)
                with patch.object(self.sync.sys, 'platform', 'win32'), \
                        patch.dict(os.environ, {'LOCALAPPDATA': str(root)}, clear=True), \
                        patch.object(self.sync.shutil, 'which', return_value=None):
                    self.assertEqual(self.sync.find_codex(), str(binary.resolve()))

    def test_windows_store_package_location_is_queried_and_gui_executable_is_not_selected(self):
        # Store packages may live on a different drive, outside standard install roots.
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            package = root / 'Other drive' / 'OpenAI.Codex_1.0_x64__test'
            native = package / 'app/resources/codex.exe'
            native.parent.mkdir(parents=True)
            native.write_bytes(b'fixture')
            native.chmod(0o700)
            gui = package / 'app/Codex.exe'
            gui.write_bytes(b'GUI fixture')
            gui.chmod(0o700)
            ps = root / 'Windows/System32/WindowsPowerShell/v1.0/powershell.exe'
            ps.parent.mkdir(parents=True)
            ps.touch()
            output = subprocess.CompletedProcess([], 0, '\ufeff' + json.dumps([str(package)]), '')
            with patch.object(self.sync.sys, 'platform', 'win32'), \
                    patch.dict(os.environ, {'SystemRoot': str(root / 'Windows')}, clear=True), \
                    patch.object(self.sync.shutil, 'which', return_value=None), \
                    patch.object(self.sync.subprocess, 'run', return_value=output) as run:
                self.assertEqual(self.sync.find_codex(), str(native.resolve()))
            args, options = run.call_args
            self.assertEqual(args[0][0], str(ps))
            self.assertIn('-NoProfile', args[0])
            self.assertIn('Get-AppxPackage', args[0][-1])
            self.assertNotIn('-AllUsers', args[0][-1])
            self.assertFalse(options.get('shell', False))

    def test_failed_store_lookup_falls_back_to_path(self):
        for failure in (subprocess.TimeoutExpired('powershell', 10), OSError('unavailable')):
            with self.subTest(failure=type(failure).__name__), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                native = root / 'codex.exe'
                native.write_bytes(b'fixture')
                native.chmod(0o700)
                ps = root / 'System32/WindowsPowerShell/v1.0/powershell.exe'
                ps.parent.mkdir(parents=True)
                ps.touch()
                with patch.object(self.sync.sys, 'platform', 'win32'), \
                        patch.dict(os.environ, {'SystemRoot': str(root)}, clear=True), \
                        patch.object(self.sync.shutil, 'which', side_effect=lambda n: str(native) if n == 'codex.exe' else None), \
                        patch.object(self.sync.subprocess, 'run', side_effect=failure):
                    self.assertEqual(self.sync.find_codex(), str(native.resolve()))

    def test_windows_invalid_store_results_do_not_prevent_path_fallback(self):
        for output in ('', 'not JSON', '{}', '[null, 42, "relative/path"]'):
            with self.subTest(output=output), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                native = root / 'codex.exe'
                native.write_bytes(b'fixture')
                native.chmod(0o700)
                ps = root / 'System32/WindowsPowerShell/v1.0/powershell.exe'
                ps.parent.mkdir(parents=True)
                ps.touch()
                result = subprocess.CompletedProcess([], 0, output, '')
                with patch.object(self.sync.sys, 'platform', 'win32'), \
                        patch.dict(os.environ, {'SystemRoot': str(root)}, clear=True), \
                        patch.object(self.sync.shutil, 'which', side_effect=lambda n: str(native) if n == 'codex.exe' else None), \
                        patch.object(self.sync.subprocess, 'run', return_value=result):
                    self.assertEqual(self.sync.find_codex(), str(native.resolve()))

    def test_windows_cmd_and_bat_overrides_are_rejected_without_shell_execution(self):
        with tempfile.TemporaryDirectory() as directory:
            for suffix in ('.cmd', '.bat'):
                wrapper = Path(directory) / ('codex' + suffix)
                wrapper.write_text('@echo off\n', encoding='utf-8')
                wrapper.chmod(0o700)
                with self.subTest(suffix=suffix), \
                        patch.object(self.sync.sys, 'platform', 'win32'), \
                        self.assertRaises(ValueError):
                    self.sync.find_codex(str(wrapper))

    def test_explicit_native_cli_takes_precedence_over_environment(self):
        with tempfile.TemporaryDirectory() as directory:
            binary = Path(directory) / 'Benutzer Ä' / 'codex.exe'
            binary.parent.mkdir()
            binary.write_bytes(b'synthetic executable fixture')
            binary.chmod(0o700)
            with patch.object(self.sync.sys, 'platform', 'win32'), \
                    patch.dict('os.environ', {'CODEX_CLI_PATH': '/missing/environment/codex.exe'}):
                self.assertEqual(self.sync.find_codex(str(binary)), str(binary.resolve()))

    def test_invalid_environment_cli_does_not_silently_select_another_installation(self):
        with patch.dict('os.environ', {'CODEX_CLI_PATH': '/missing/configured/codex.exe'}), \
                self.assertRaises(ValueError):
            self.sync.find_codex()

    def test_cli_json_requests_utf8_and_preserves_argument_boundaries(self):
        command = [r'C:\Programme mit Leerzeichen\codex.exe', '-c', 'name="Ä & $HOME"']
        completed = subprocess.CompletedProcess(command, 0, '{"name":"Ä"}', '')
        with patch.object(self.sync.subprocess, 'run', return_value=completed) as run:
            result = self.sync.cli_json(command[0], command[1:])
        self.assertEqual(result, {'name': 'Ä'})
        args, kwargs = run.call_args
        self.assertEqual(args[0], command)
        self.assertEqual(kwargs.get('encoding'), 'utf-8')
        self.assertFalse(kwargs.get('shell', False))

    def test_app_server_works_with_nonselectable_pipes_and_utf8(self):
        child = """
import json, sys
for line in sys.stdin.buffer:
    request = json.loads(line)
    if request.get('id') == 1:
        result = {}
    elif request.get('id') == 2:
        result = {'config': {'label': 'Grüße', 'echo': request['params']}}
    else:
        continue
    response = {'id': request['id'], 'result': result}
    sys.stdout.buffer.write((json.dumps(response, ensure_ascii=False) + '\\n').encode('utf-8'))
    sys.stdout.buffer.flush()
"""
        original_popen = subprocess.Popen
        children = []

        class NonselectablePipe:
            def __init__(self, stream):
                self.stream = stream

            def readline(self):
                return self.stream.readline()

            def fileno(self):
                raise OSError('Anonymous Windows pipes are not selectable')

            def close(self):
                self.stream.close()

        def launch(*args, **kwargs):
            self.assertFalse(kwargs.get('shell', False))
            process = original_popen([sys.executable, '-u', '-c', child],
                                     stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                     stderr=subprocess.DEVNULL)
            process.stdout = NonselectablePipe(process.stdout)
            children.append(process)
            return process

        with patch.object(self.sync.subprocess, 'Popen', side_effect=launch):
            try:
                result = self.sync.app_server_request('native-codex', Path('Ä models.json'),
                                                      'config/read', {'user': 'Jörg'}, timeout=2)
                self.assertEqual(result, {'config': {'label': 'Grüße', 'echo': {'user': 'Jörg'}}})
                self.assertIsNotNone(children[0].poll(), 'App server remained running after response')
            finally:
                for process in children:
                    if process.poll() is None:
                        process.kill()
                    process.wait(timeout=5)
                    process.stdin.close()
                    process.stdout.close()

    def test_app_server_eof_reports_failure_and_reaps_process(self):
        child = "import sys; sys.stdin.buffer.readline()"
        original_popen = subprocess.Popen
        children = []

        def launch(*args, **kwargs):
            process = original_popen([sys.executable, '-u', '-c', child],
                                     stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                     stderr=subprocess.DEVNULL)
            children.append(process)
            return process

        with patch.object(self.sync.subprocess, 'Popen', side_effect=launch), \
                self.assertRaisesRegex(ValueError, 'beendet'):
            self.sync.app_server_request('native-codex', Path('models.json'), 'config/read', {}, timeout=2)
        self.assertIsNotNone(children[0].poll())

    def test_app_server_timeout_reaps_process(self):
        child = "import sys,time; sys.stdin.buffer.readline(); time.sleep(20)"
        original_popen = subprocess.Popen
        children = []

        def launch(*args, **kwargs):
            process = original_popen([sys.executable, '-u', '-c', child],
                                     stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                     stderr=subprocess.DEVNULL)
            children.append(process)
            return process

        started = time.monotonic()
        with patch.object(self.sync.subprocess, 'Popen', side_effect=launch), \
                self.assertRaisesRegex(ValueError, 'Zeitlimit'):
            self.sync.app_server_request('native-codex', Path('models.json'), 'config/read', {}, timeout=0.1)
        self.assertLess(time.monotonic() - started, 5)
        self.assertIsNotNone(children[0].poll())

    def test_main_uses_configured_provider_and_respects_codex_home(self):
        self.check_main_provider([], 'personal_gateway')

    def test_main_provider_argument_overrides_configured_provider(self):
        self.check_main_provider(['--provider', 'alternate'], 'alternate')

    def test_empty_codex_home_uses_current_users_default_directory(self):
        self.check_main_provider([], 'personal_gateway', empty_home=True)

    def test_redirected_cp1252_stdout_preserves_unicode_paths_as_utf8(self):
        output = io.BytesIO()
        stream = io.TextIOWrapper(output, encoding='cp1252', errors='strict')
        try:
            self.check_main_provider([], 'personal_gateway', output_stream=stream)
            stream.flush()
            self.assertIn('Nutzer 中文', output.getvalue().decode('utf-8'))
        finally:
            stream.close()

    def test_redirected_cp1252_stderr_reports_unicode_errors_as_utf8(self):
        output = io.BytesIO()
        stream = io.TextIOWrapper(output, encoding='cp1252', errors='strict')
        try:
            with patch.object(self.sync, 'find_codex', side_effect=ValueError('Pfad für 中文 ungültig')), \
                    redirect_stdout(io.StringIO()), redirect_stderr(stream):
                status = self.sync.main(['--dry-run'])
            stream.flush()
            self.assertEqual(status, 1)
            self.assertIn('Pfad für 中文 ungültig', output.getvalue().decode('utf-8'))
        finally:
            stream.close()

    def check_main_provider(self, arguments, expected_provider, empty_home=False, output_stream=None):
        providers = {'personal_gateway': {'base_url': 'https://gateway.example/v1'},
                     'alternate': {'base_url': 'https://other.example/v1'}}
        config = {'model_provider': 'personal_gateway', 'model_providers': providers}
        with tempfile.TemporaryDirectory() as directory:
            user_home = Path(directory) / 'Nutzer 中文'
            home = user_home / '.codex'
            rows = [{'id': 'local', 'context_length': 8192}]
            with patch.dict('os.environ', {'CODEX_HOME': '' if empty_home else str(home)}), \
                    patch.object(self.sync.Path, 'home', return_value=user_home), \
                    patch.object(self.sync, 'find_codex', return_value='native-codex'), \
                    patch.object(self.sync, 'cli_json', return_value=self.bundled), \
                    patch.object(self.sync, 'app_server_request', return_value={'config': config}), \
                    patch.object(self.sync, 'fetch_models', return_value=rows) as fetch, \
                    patch.object(self.sync, 'install_catalog', return_value=None) as install, \
                    redirect_stdout(output_stream if output_stream is not None else io.StringIO()), \
                    redirect_stderr(io.StringIO()):
                status = self.sync.main(['--dry-run'] + arguments)
            self.assertEqual(status, 0)
            self.assertEqual(fetch.call_args.args[0], providers[expected_provider])
            installed_args = install.call_args.args
            self.assertEqual(installed_args[1], home.resolve() / 'model_catalog-local.json')
            self.assertTrue(installed_args[4])
            local = next(m for m in installed_args[0]['models'] if m['slug'] == 'local')
            self.assertIn(expected_provider, local['description'])
            self.assertFalse(home.exists(), 'Dry-run created the real target directory')


if __name__ == '__main__':
    unittest.main()
