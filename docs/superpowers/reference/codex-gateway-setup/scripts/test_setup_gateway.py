#!/usr/bin/env python3
"""Offline tests; native Codex integration uses an isolated temporary home."""
import contextlib
import getpass
import http.server
import importlib.util
import io
import json
import os
from pathlib import Path
import stat
import subprocess
import tempfile
import threading
import unittest
from unittest import mock
import warnings

import update_model_catalog as updater

SCRIPT = Path(__file__).with_name('setup_gateway.py')
spec = importlib.util.spec_from_file_location('setup_gateway', SCRIPT) if SCRIPT.exists() else None
setup = importlib.util.module_from_spec(spec) if spec else None
if setup:
    spec.loader.exec_module(setup)


class SetupTests(unittest.TestCase):
    def setUp(self):
        self.assertIsNotNone(setup, 'setup_gateway.py must implement gateway setup')

    def test_normalizes_root_version_and_models_urls(self):
        for url in ('https://gateway.example', 'https://gateway.example/v1/',
                    'https://gateway.example/v1/models'):
            self.assertEqual(setup.normalize_base_url(url), 'https://gateway.example/v1')
        self.assertEqual(setup.normalize_base_url('http://[::1]:8080/v1/models'),
                         'http://[::1]:8080/v1')
        self.assertEqual(setup.normalize_base_url('https://gateway.example/proxy/v1'),
                         'https://gateway.example/proxy/v1')

    def test_rejects_credentials_query_fragments_and_nonlocal_http(self):
        for url in ('http://gateway.example', 'https://u:p@gateway.example',
                    'https://gateway.example?token=fake', 'https://gateway.example/#x',
                    'https://gateway.example/other', 'https://gateway.example/\npath',
                    'ftp://gateway.example', 'https://gateway.example:bad'):
            with self.subTest(url=url), self.assertRaises(ValueError):
                setup.normalize_base_url(url)

    def test_token_prompt_fails_before_echo_fallback(self):
        def no_terminal(*args, **kwargs):
            warnings.warn('cannot disable echo', getpass.GetPassWarning)
            self.fail('getpass fallback must never read input')
        with mock.patch.object(getpass, 'getpass', no_terminal):
            with self.assertRaisesRegex(ValueError, 'Terminal'):
                setup.prompt_token()

    def test_token_is_not_accepted_as_command_line_argument(self):
        with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit) as error:
            setup.main(['--token', 'fake-secret'])
        self.assertEqual(error.exception.code, 2)

    def test_provider_removes_competing_auth_preserves_other_options(self):
        result = setup.gateway_provider({
            'name': 'My Gateway', 'env_key': 'OLD', 'auth': {'command': 'helper'},
            'base_url': 'https://gateway.example/v1',
            'gateway_oauth': {}, 'requires_openai_auth': True,
            'http_headers': {'AUTHORIZATION': 'old', 'X-API-Key': 'old-key', 'X-Trace': 'yes'},
            'env_http_headers': {'Authorization': 'OLD', 'API-key': 'OLD_KEY', 'X-Region': 'REGION'},
            'request_max_retries': 7,
        }, 'https://gateway.example/v1', 'fake-new-token')
        self.assertEqual(result['experimental_bearer_token'], 'fake-new-token')
        self.assertFalse(result['requires_openai_auth'])
        self.assertEqual(result['http_headers'], {'X-Trace': 'yes'})
        self.assertEqual(result['env_http_headers'], {'X-Region': 'REGION'})
        self.assertEqual(result['request_max_retries'], 7)
        for key in ('auth', 'env_key', 'gateway_oauth'):
            self.assertNotIn(key, result)

    def test_provider_name_is_a_compatible_domain_instead_of_a_generic_or_stale_label(self):
        for url, expected in (
                ('https://op.ai-gw.net/v1', 'op_ai_gw_net'),
                ('https://API.Example.COM:8443/proxy/v1', 'api_example_com'),
                ('https://bücher.example/v1', 'xn_bcher_kva_example'),
                ('http://127.0.0.1:8080/v1', 'gateway_127_0_0_1'),
                ('http://[::1]:8080/v1', 'gateway_1'),
                ('https://openai/v1', 'gateway_openai')):
            with self.subTest(url=url):
                result = setup.gateway_provider({'name': 'OpenAI-compatible Gateway'}, url, 'fake')
                self.assertEqual(result['name'], expected)

    def test_domain_provider_does_not_overwrite_an_unrelated_existing_provider(self):
        config = {'model_provider': 'openai', 'model_providers': {
            'op_ai_gw_net': {'base_url': 'https://another.example/v1'},
            'op_ai_gw_net_2': {'base_url': 'https://third.example/v1'},
        }}
        self.assertEqual(setup.choose_provider(config, None, 'https://op.ai-gw.net/v1'),
                         'op_ai_gw_net_3')
        config['model_providers']['op_ai_gw_net']['base_url'] = 'https://op.ai-gw.net/v1'
        self.assertEqual(setup.choose_provider(config, None, 'https://op.ai-gw.net/v1'),
                         'op_ai_gw_net')

    def test_existing_and_explicit_provider_ids_survive_domain_naming(self):
        config = {'model_provider': 'legacy_gateway', 'model_providers': {
            'legacy_gateway': {'base_url': 'https://old.example/v1', 'wire_api': 'responses'}}}
        self.assertEqual(setup.choose_provider(config, None, 'https://new.example/v1'),
                         'legacy_gateway')
        self.assertEqual(setup.choose_provider(config, 'chosen_id', 'https://new.example/v1'),
                         'chosen_id')

    def test_domain_collision_with_unconfigured_provider_gets_a_new_id(self):
        config = {'model_providers': {'gateway_example': {'base_url': None}}}
        self.assertEqual(setup.choose_provider(config, None, 'https://gateway.example/v1'),
                         'gateway_example_2')

    def test_changed_gateway_origin_does_not_receive_old_header_or_query_credentials(self):
        result = setup.gateway_provider({
            'base_url': 'https://old.example/v1', 'query_params': {'api_key': 'old-secret'},
            'http_headers': {'X-Gateway-Token': 'old-secret'},
            'env_http_headers': {'X-Credential': 'OLD_SECRET'}, 'request_max_retries': 5,
        }, 'https://new.example/v1', 'fake-new-token')
        for key in ('http_headers', 'env_http_headers', 'query_params'):
            self.assertNotIn(key, result)
        self.assertEqual(result['request_max_retries'], 5)

    def test_install_aborts_if_either_file_changed(self):
        with tempfile.TemporaryDirectory() as directory:
            home = Path(directory)
            config, catalog = home / 'config.toml', home / 'model_catalog-local.json'
            config.write_bytes(b'edited elsewhere')
            catalog.write_bytes(b'old catalog')
            with self.assertRaisesRegex(ValueError, 'geändert'):
                setup.install_files(home, {config: b'new', catalog: b'new catalog'},
                                    {config: b'old', catalog: b'old catalog'}, False)
            self.assertEqual(catalog.read_bytes(), b'old catalog')
            self.assertEqual(config.read_bytes(), b'edited elsewhere')

    def test_install_rolls_back_catalog_if_config_replace_fails(self):
        with tempfile.TemporaryDirectory() as directory:
            home = Path(directory)
            config, catalog = home / 'config.toml', home / 'model_catalog-local.json'
            config.write_bytes(b'old config')
            catalog.write_bytes(b'old catalog')
            real_replace = os.replace
            def fail_config(source, destination):
                if Path(destination) == config:
                    raise OSError('simulated config write failure')
                return real_replace(source, destination)
            with mock.patch.object(os, 'replace', side_effect=fail_config):
                with self.assertRaises(OSError):
                    setup.install_files(home, {catalog: b'new catalog', config: b'new config'},
                                        {catalog: b'old catalog', config: b'old config'}, False)
            self.assertEqual(catalog.read_bytes(), b'old catalog')
            self.assertEqual(config.read_bytes(), b'old config')
            backups = list((home / 'backups').glob('gateway-setup-*'))
            self.assertEqual(len(backups), 1)
            self.assertEqual((backups[0] / 'config.toml').read_bytes(), b'old config')

    def test_concurrent_edit_of_installed_catalog_prevents_config_commit(self):
        with tempfile.TemporaryDirectory() as directory:
            home = Path(directory)
            config, catalog = home / 'config.toml', home / 'model_catalog-local.json'
            config.write_bytes(b'old config')
            catalog.write_bytes(b'old catalog')
            write = setup.atomic_write
            def concurrent_write(path, data):
                write(path, data)
                if path == catalog:
                    catalog.write_bytes(b'changed by another process')
            with mock.patch.object(setup, 'atomic_write', side_effect=concurrent_write):
                with self.assertRaises(ValueError):
                    setup.install_files(home, {catalog: b'new catalog', config: b'new config'},
                                        {catalog: b'old catalog', config: b'old config'}, False)
            self.assertEqual(config.read_bytes(), b'old config')
            self.assertEqual(catalog.read_bytes(), b'changed by another process')

    def test_windows_private_permissions_use_user_sid_and_inherited_child_access(self):
        identity = mock.Mock(returncode=0, stdout='"EXAMPLE\\user","S-1-5-21-111-1001"\n')
        success = mock.Mock(returncode=0)
        path = Path('/private-test-folder')
        with mock.patch.object(setup.os, 'name', 'nt'), mock.patch.object(setup, 'Path', type(path)):
            with mock.patch.object(subprocess, 'run', side_effect=[identity, success]) as calls:
                setup.secure_path(path, directory=True)
        args = calls.call_args_list[1].args[0]
        self.assertIn('/inheritance:r', args)
        self.assertIn('*S-1-5-21-111-1001:(OI)(CI)F', args)


class NativeSetupTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        try:
            cls.binary = updater.find_codex()
        except ValueError as error:
            raise unittest.SkipTest(str(error))

    def setUp(self):
        self.assertIsNotNone(setup, 'setup_gateway.py must implement gateway setup')
        self.temp = tempfile.TemporaryDirectory(prefix='codex-setup-test-')
        self.addCleanup(self.temp.cleanup)
        self.home = Path(self.temp.name) / 'home with ünicode'
        self.requests = []
        requests = self.requests
        self.rows = [{'id': 'qwen3.8-27b-loaded', 'context_length': 64000,
                      'capabilities': {'vision': True}}]
        rows = self.rows
        class Models(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                requests.append((self.path, self.headers.get('Authorization')))
                data = json.dumps({'data': rows}).encode()
                self.send_response(200)
                self.send_header('Content-Type', 'application/json')
                self.end_headers()
                self.wfile.write(data)
            def log_message(self, *args):
                pass
        self.server = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Models)
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        self.addCleanup(self.stop_server)
        self.url = 'http://127.0.0.1:%d/v1' % self.server.server_port

    def stop_server(self):
        self.server.shutdown()
        self.server.server_close()
        self.thread.join()

    def run_setup(self, dry_run=False):
        return setup.run_setup(self.binary, self.home, self.url, 'fake-test-token',
                               provider_id=None, model=None, timeout=5, dry_run=dry_run)

    def test_dry_run_validates_without_creating_target_home(self):
        result = self.run_setup(True)
        self.assertEqual(result['model'], 'qwen3.8-27b-loaded')
        self.assertFalse(self.home.exists())
        self.assertEqual(self.requests, [('/v1/models', 'Bearer fake-test-token')])

    def test_fresh_setup_prefers_qwen38_best_loaded_over_qwen36(self):
        self.rows[:] = [{'id': 'qwen3.6-best-loaded', 'context_length': 64000},
                        {'id': 'qwen3.8-best-loaded', 'context_length': 64000}]
        result = self.run_setup(True)
        self.assertEqual(result['model'], 'qwen3.8-best-loaded')

    def test_first_gateway_setup_does_not_reuse_openai_account_model(self):
        self.rows[:] = [{'id': 'gpt-current', 'context_length': 64000},
                        {'id': 'qwen3.8-best-loaded', 'context_length': 64000}]
        self.home.mkdir(parents=True)
        (self.home / 'config.toml').write_text('model = "gpt-current"\n', encoding='utf-8')
        result = self.run_setup(True)
        self.assertEqual(result['model'], 'qwen3.8-best-loaded')

    def test_configures_catalog_preserves_toml_and_creates_private_backup(self):
        self.home.mkdir()
        config = self.home / 'config.toml'
        original = b'# Keep this comment\napproval_policy = "on-request"\n[features]\nmulti_agent = true\n'
        config.write_bytes(original)
        result = self.run_setup()
        content = config.read_text(encoding='utf-8')
        self.assertIn('# Keep this comment', content)
        self.assertIn('approval_policy = "on-request"', content)
        self.assertIn('multi_agent = true', content)
        self.assertIn('experimental_bearer_token = "fake-test-token"', content)
        self.assertIn('model_provider = "gateway_127_0_0_1"', content)
        self.assertIn('name = "gateway_127_0_0_1"', content)
        self.assertIn('model = "qwen3.8-27b-loaded"', content)
        catalog = json.loads((self.home / 'model_catalog-local.json').read_bytes())
        local = next(m for m in catalog['models'] if m['slug'] == 'qwen3.8-27b-loaded')
        self.assertIn('Loaded', local['display_name'])
        self.assertEqual(local['context_window'], 64000)
        self.assertEqual(local['default_reasoning_level'], 'xhigh')
        self.assertIn('image', local['input_modalities'])
        self.assertEqual((Path(result['backup']) / 'config.toml').read_bytes(), original)
        if os.name != 'nt':
            self.assertEqual(stat.S_IMODE(config.stat().st_mode), 0o600)
        with setup.isolated_home(self.home):
            effective = updater.app_server_request(self.binary, self.home / 'model_catalog-local.json',
                                                   'config/read', {'includeLayers': False})['config']
        self.assertEqual(effective['model_provider'], 'gateway_127_0_0_1')
        self.assertEqual(effective['model_reasoning_effort'], 'xhigh')

    def test_reuses_existing_gateway_clears_old_auth_and_preserves_options(self):
        self.home.mkdir()
        config = self.home / 'config.toml'
        config.write_text('model_provider = "my_gateway"\nmodel = "qwen3.8-27b-loaded"\n'
                          '[model_providers.my_gateway]\nname = "Existing"\n'
                          'base_url = "' + self.url + '"\nenv_key = "UNSET_OLD_KEY"\n'
                          'wire_api = "responses"\nrequest_max_retries = 9\n'
                          '[model_providers.my_gateway.http_headers]\n'
                          'Authorization = "old-fake-token"\nX-Trace = "test"\n', encoding='utf-8')
        result = self.run_setup()
        self.assertEqual(result['provider'], 'my_gateway')
        content = config.read_text(encoding='utf-8')
        self.assertIn('name = "gateway_127_0_0_1"', content)
        self.assertIn('request_max_retries = 9', content)
        self.assertIn('X-Trace = "test"', content)
        self.assertNotIn('UNSET_OLD_KEY', content)
        self.assertNotIn('old-fake-token', content)
        self.assertEqual(self.requests, [('/v1/models', 'Bearer fake-test-token')])

    def test_nonreasoning_model_removes_incompatible_old_effort(self):
        self.rows[:] = [{'id': 'local-direct', 'context_length': 8192}]
        self.home.mkdir()
        config = self.home / 'config.toml'
        config.write_text('model_reasoning_effort = "high"\n', encoding='utf-8')
        self.run_setup()
        self.assertNotIn('model_reasoning_effort', config.read_text(encoding='utf-8'))

    def test_empty_gateway_does_not_change_existing_files(self):
        self.rows.clear()
        self.home.mkdir()
        config = self.home / 'config.toml'
        original = b'# stays as-is\napproval_policy = "on-request"\n'
        config.write_bytes(original)
        with self.assertRaisesRegex(ValueError, 'leer'):
            self.run_setup()
        self.assertEqual(config.read_bytes(), original)
        self.assertFalse((self.home / 'model_catalog-local.json').exists())
        self.assertFalse((self.home / 'backups').exists())

    def test_invalid_model_selection_does_not_install(self):
        with self.assertRaisesRegex(ValueError, 'Standardmodell'):
            setup.run_setup(self.binary, self.home, self.url, 'fake-test-token', model='absent', timeout=5)
        self.assertFalse(self.home.exists())

    def test_active_profile_cannot_silently_override_catalog(self):
        self.home.mkdir()
        config = self.home / 'config.toml'
        original = ('profile = "custom"\n[profiles.custom]\n'
                    'model_catalog_json = "' + str(self.home / 'profile-models.json') + '"\n').encode()
        config.write_bytes(original)
        with self.assertRaises(ValueError):
            self.run_setup()
        self.assertEqual(config.read_bytes(), original)
        self.assertFalse((self.home / 'model_catalog-local.json').exists())

    def test_active_profile_cannot_silently_override_reasoning(self):
        self.home.mkdir()
        self.rows[:] = [{'id': 'local-direct', 'context_length': 8192}]
        config = self.home / 'config.toml'
        original = b'profile = "custom"\n[profiles.custom]\nmodel_reasoning_effort = "high"\n'
        config.write_bytes(original)
        with self.assertRaises(ValueError):
            self.run_setup()
        self.assertEqual(config.read_bytes(), original)

    def test_hidden_higher_priority_catalog_override_prevents_install(self):
        request = updater.app_server_request
        def with_managed_layer(*args, **kwargs):
            response = request(*args, **kwargs)
            if args[2] == 'config/read':
                response['layers'].insert(-1, {
                    'name': {'type': 'user', 'profile': 'selected'}, 'version': 'test',
                    'config': {'model_catalog_json': '/other/catalog.json'}})
            return response
        with mock.patch.object(updater, 'app_server_request', side_effect=with_managed_layer):
            with self.assertRaisesRegex(ValueError, 'Profil'):
                self.run_setup()
        self.assertFalse(self.home.exists())

    def test_effective_reasoning_override_prevents_install(self):
        self.rows[:] = [{'id': 'local-direct', 'context_length': 8192}]
        request = updater.app_server_request
        def with_managed_effort(*args, **kwargs):
            response = request(*args, **kwargs)
            if args[2] == 'config/read':
                response['config']['model_reasoning_effort'] = 'high'
            return response
        with mock.patch.object(updater, 'app_server_request', side_effect=with_managed_effort):
            with self.assertRaisesRegex(ValueError, 'Profil'):
                self.run_setup()
        self.assertFalse(self.home.exists())

    def test_gateway_switch_restores_account_choices_and_keeps_login_and_token(self):
        self.home.mkdir()
        config = self.home / 'config.toml'
        config.write_text('# Keep me\nmodel = "gpt-account-original"\n'
                          'model_reasoning_effort = "high"\nmodel_context_window = 200000\n'
                          'model_auto_compact_token_limit = 180000\nreview_model = "gpt-review"\n'
                          'approval_policy = "on-request"\n', encoding='utf-8')
        auth = self.home / 'auth.json'
        auth.write_bytes(b'{"synthetic_login":"never change me"}')
        self.run_setup()
        gateway_catalog = (self.home / 'model_catalog-local.json').read_bytes()
        self.requests.clear()
        off = setup.switch_gateway(self.binary, self.home, False)
        content = config.read_text(encoding='utf-8')
        self.assertIn('model = "gpt-account-original"', content)
        self.assertIn('model_reasoning_effort = "high"', content)
        self.assertIn('model_context_window = 200000', content)
        self.assertIn('review_model = "gpt-review"', content)
        self.assertNotIn('model_catalog_json', content)
        self.assertIn('fake-test-token', content)
        self.assertEqual(off['provider'], 'openai')
        self.assertIsNone(setup.switch_gateway(self.binary, self.home, False)['backup'])
        # Choices made in account mode survive the next round trip too.
        config.write_text(content.replace('gpt-account-original', 'gpt-account-new'), encoding='utf-8')
        on = setup.switch_gateway(self.binary, self.home, True)
        content = config.read_text(encoding='utf-8')
        self.assertEqual(on['provider'], 'gateway_127_0_0_1')
        self.assertIn('model = "qwen3.8-27b-loaded"', content)
        self.assertNotIn('model_context_window', content)
        self.assertNotIn('review_model', content)
        self.assertIsNone(setup.switch_gateway(self.binary, self.home, True)['backup'])
        setup.switch_gateway(self.binary, self.home, False)
        self.assertIn('gpt-account-new', config.read_text(encoding='utf-8'))
        self.assertIn('# Keep me', config.read_text(encoding='utf-8'))
        self.assertIn('approval_policy = "on-request"', config.read_text(encoding='utf-8'))
        self.assertEqual(auth.read_bytes(), b'{"synthetic_login":"never change me"}')
        self.assertEqual((self.home / 'model_catalog-local.json').read_bytes(), gateway_catalog)
        self.assertNotIn(b'fake-test-token', (self.home / 'gateway-switch-state.json').read_bytes())
        self.assertEqual(self.requests, [], 'Switching must not contact the gateway')

    def test_switch_dry_run_preserves_all_files(self):
        self.run_setup()
        before = {p.name: p.read_bytes() for p in self.home.iterdir() if p.is_file()}
        backups = list((self.home / 'backups').iterdir())
        self.requests.clear()
        setup.switch_gateway(self.binary, self.home, False, dry_run=True)
        self.assertEqual(before, {p.name: p.read_bytes() for p in self.home.iterdir() if p.is_file()})
        self.assertEqual(backups, list((self.home / 'backups').iterdir()))
        self.assertEqual(self.requests, [])

    def test_legacy_gateway_can_be_disabled_and_enabled_without_old_account_snapshot(self):
        self.run_setup()
        (self.home / 'gateway-switch-state.json').unlink()
        config = self.home / 'config.toml'
        setup.switch_gateway(self.binary, self.home, False)
        content = config.read_text(encoding='utf-8')
        self.assertNotIn('model_catalog_json', content)
        self.assertNotIn('model = "qwen', content)
        self.assertIn('fake-test-token', content)
        setup.switch_gateway(self.binary, self.home, True)
        self.assertIn('model = "qwen3.8-27b-loaded"', config.read_text(encoding='utf-8'))

    def test_missing_gateway_catalog_does_not_block_disable_but_blocks_enable(self):
        self.run_setup()
        (self.home / 'model_catalog-local.json').unlink()
        setup.switch_gateway(self.binary, self.home, False)
        before = (self.home / 'config.toml').read_bytes()
        with self.assertRaises((ValueError, OSError)):
            setup.switch_gateway(self.binary, self.home, True)
        self.assertEqual((self.home / 'config.toml').read_bytes(), before)

    def test_switch_rolls_back_saved_state_when_config_write_fails(self):
        self.run_setup()
        config = self.home / 'config.toml'
        state = self.home / 'gateway-switch-state.json'
        before_config, before_state = config.read_bytes(), state.read_bytes()
        # Force the outgoing gateway snapshot to differ from the stored one.
        config.write_bytes(before_config.replace(b'model_reasoning_effort = "xhigh"',
                                               b'model_reasoning_effort = "low"'))
        before_config = config.read_bytes()
        replace = os.replace
        def fail_config(source, target):
            if Path(target).resolve() == config.resolve():
                raise OSError('simulated config replacement failure')
            return replace(source, target)
        with mock.patch.object(os, 'replace', side_effect=fail_config), self.assertRaises(OSError):
            setup.switch_gateway(self.binary, self.home, False)
        self.assertEqual(config.read_bytes(), before_config)
        self.assertEqual(state.read_bytes(), before_state)

    def test_active_profile_cannot_silently_keep_gateway_enabled(self):
        self.run_setup()
        config = self.home / 'config.toml'
        config.write_text('profile = "pinned"\n' + config.read_text(encoding='utf-8')
                          + '\n[profiles.pinned]\nmodel_provider = "gateway_127_0_0_1"\n', encoding='utf-8')
        before_config = config.read_bytes()
        before_state = (self.home / 'gateway-switch-state.json').read_bytes()
        with self.assertRaises(ValueError):
            setup.switch_gateway(self.binary, self.home, False)
        self.assertEqual(config.read_bytes(), before_config)
        self.assertEqual((self.home / 'gateway-switch-state.json').read_bytes(), before_state)

    def test_broken_saved_state_fails_without_changing_config_or_sending_requests(self):
        self.run_setup()
        state = self.home / 'gateway-switch-state.json'
        state.write_text('{"version":1,"openai":{"model_provider":"other"},"gateway":null}', encoding='utf-8')
        before = (self.home / 'config.toml').read_bytes()
        self.requests.clear()
        with self.assertRaisesRegex(ValueError, 'switch-state'):
            setup.switch_gateway(self.binary, self.home, False)
        self.assertEqual((self.home / 'config.toml').read_bytes(), before)
        self.assertEqual(self.requests, [])

    def test_reconfiguring_while_disabled_preserves_the_account_snapshot(self):
        self.home.mkdir()
        config = self.home / 'config.toml'
        config.write_text('model = "account-model"\n', encoding='utf-8')
        first = self.run_setup()
        setup.switch_gateway(self.binary, self.home, False)
        second = self.run_setup()
        self.assertEqual(second['provider'], first['provider'])
        setup.switch_gateway(self.binary, self.home, False)
        self.assertIn('model = "account-model"', config.read_text(encoding='utf-8'))

    def test_gateway_flag_and_menu_switch_without_asking_for_credentials(self):
        self.run_setup()
        with mock.patch.object(setup, 'prompt_token', side_effect=AssertionError('token requested')), \
                contextlib.redirect_stdout(io.StringIO()):
            self.assertEqual(setup.main(['--gateway', 'off', '--codex-home', str(self.home)]), 0)
            with mock.patch('builtins.input', return_value='2'):
                self.assertEqual(setup.main(['--codex-home', str(self.home)]), 0)
        self.assertIn('model_provider = "gateway_127_0_0_1"',
                      (self.home / 'config.toml').read_text(encoding='utf-8'))

    def test_menu_updates_saved_gateway_catalog_without_leaving_account_mode(self):
        self.run_setup()
        setup.switch_gateway(self.binary, self.home, False)
        before_config = (self.home / 'config.toml').read_bytes()
        before_state = (self.home / 'gateway-switch-state.json').read_bytes()
        self.rows.append({'id': 'new-local-model', 'context_length': 131072})
        self.requests.clear()
        output = io.StringIO()
        with mock.patch('builtins.input', return_value='4'), \
                mock.patch.object(setup, 'prompt_token', side_effect=AssertionError('token requested')), \
                contextlib.redirect_stdout(output):
            code = setup.main(['--codex-home', str(self.home)])
        self.assertEqual(code, 0, output.getvalue())
        models = json.loads((self.home / 'model_catalog-local.json').read_bytes())['models']
        self.assertIn('new-local-model', [m['slug'] for m in models if m['visibility'] == 'list'])
        self.assertEqual((self.home / 'config.toml').read_bytes(), before_config)
        self.assertEqual((self.home / 'gateway-switch-state.json').read_bytes(), before_state)
        self.assertEqual(self.requests, [('/v1/models', 'Bearer fake-test-token')])

    def test_update_action_dry_run_preserves_catalog_and_configuration(self):
        self.run_setup()
        before = {p.name: p.read_bytes() for p in self.home.iterdir() if p.is_file()}
        self.rows.append({'id': 'new-local-model', 'context_length': 131072})
        with mock.patch('builtins.input', side_effect=AssertionError('unexpected prompt')), \
                contextlib.redirect_stdout(io.StringIO()):
            self.assertEqual(setup.main(['--update', '--dry-run', '--codex-home', str(self.home)]), 0)
        self.assertEqual({p.name: p.read_bytes() for p in self.home.iterdir() if p.is_file()}, before)


if __name__ == '__main__':
    unittest.main()
