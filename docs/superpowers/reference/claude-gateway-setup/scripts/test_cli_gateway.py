#!/usr/bin/env python3
"""Offline CLI gateway regression tests; temporary files and loopback HTTP only."""

import copy
import importlib.util
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


UPDATE = Path(__file__).with_name("update_cli_gateway_models.py")
SETUP = Path(__file__).with_name("setup_cli_gateway.py")
sys.path.insert(0, str(UPDATE.parent))
spec = importlib.util.spec_from_file_location("update_cli_gateway_models", UPDATE)
sync = importlib.util.module_from_spec(spec) if UPDATE.exists() else None
if sync is not None:
    sys.modules[spec.name] = sync
    spec.loader.exec_module(sync)

TOKEN = "synthetic-cli-test-token-never-real"
ALIAS_A = "anthropic-local-111111111111"
ALIAS_B = "anthropic-local-222222222222"
CLAUDE = "claude-sonnet-4-6"
PROFILE = "11111111-1111-4111-8111-111111111111"


def rows():
    return [{"id": ALIAS_A, "original_model_id": "qwen-local-loaded",
             "display_name": "Qwen Local Loaded"},
            {"id": ALIAS_B, "original_model_id": "qwen-local",
             "display_name": "Qwen Local"},
            {"id": "qwen-local-loaded"}, {"id": "qwen-local"}]


def enrichment():
    return [{"id": ALIAS_A, "context_length": 262144,
             "capabilities": {"vision": True, "trained_for_tool_use": True}},
            {"id": ALIAS_B, "context_length": 131072,
             "capabilities": {"vision": False, "trained_for_tool_use": True}}]


class CatalogServer:
    def __init__(self, primary=None, extra=None, status=200):
        self.primary = rows() if primary is None else primary
        self.extra = enrichment() if extra is None else extra
        self.status, self.requests = status, []

    def __enter__(self):
        owner = self

        class Handler(BaseHTTPRequestHandler):
            def handle_request(self):
                owner.requests.append((self.command, self.path, dict(self.headers)))
                allowed = self.command == "GET" and self.path in (
                    "/anthropic/v1/models", "/v1/models")
                status = owner.status if allowed else 405
                payload = owner.primary if self.path == "/anthropic/v1/models" else owner.extra
                body = json.dumps({"data": payload}).encode() if status == 200 else TOKEN.encode()
                self.send_response(status)
                self.send_header("Content-Type", "application/json")
                self.end_headers()
                self.wfile.write(body)

            do_GET = handle_request
            do_POST = handle_request

            def log_message(self, *args):
                pass

        self.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        self.url = "http://127.0.0.1:%d" % self.server.server_port
        return self

    def __exit__(self, *args):
        self.server.shutdown()
        self.server.server_close()
        self.thread.join()


class BuildCLISettingsTests(unittest.TestCase):
    def setUp(self):
        self.assertIsNotNone(sync, "CLI gateway updater implementation is missing")

    def build(self, current=None, primary=None, extra=None, scheme="bearer", seed=None):
        return sync.build_cli_settings(
            {} if current is None else current, "https://gateway.example", TOKEN, scheme,
            rows() if primary is None else primary,
            enrichment() if extra is None else extra, seed_models=seed)

    def test_default_path_respects_config_directory_without_adding_dotclaude(self):
        home = Path("/tmp/Other User ü")
        self.assertEqual(sync.default_settings_path(home=home, environ={}),
                         home / ".claude/settings.json")
        custom = home / "Custom Claude"
        self.assertEqual(sync.default_settings_path(home=home, environ={"CLAUDE_CONFIG_DIR": str(custom)}),
                         custom / "settings.json")

    def test_preserves_unrelated_settings_option_metadata_and_inputs(self):
        current = {"permissions": {"deny": ["Bash(rm *)"]}, "env": {"KEEP_ME": "yes"},
                   "model": ALIAS_A, "modelPicker": {"future": {"keep": 7}, "options": [
                       {"model": ALIAS_A, "label": "My Local Loaded", "description": "stale",
                        "custom": {"keep": [1, 2]}}]}}
        primary, extra = rows(), enrichment()
        before = copy.deepcopy((current, primary, extra))
        result = self.build(current, primary, extra)
        self.assertEqual(result["permissions"], current["permissions"])
        self.assertEqual(result["env"]["KEEP_ME"], "yes")
        self.assertEqual(result["modelPicker"]["future"], {"keep": 7})
        option = result["modelPicker"]["options"][0]
        self.assertEqual(option["label"], "My Local Loaded")
        self.assertEqual(option["custom"], {"keep": [1, 2]})
        self.assertNotEqual(option["description"], "stale")
        self.assertEqual((current, primary, extra), before)

    def test_descriptions_use_exact_alias_metadata_and_only_true_flags(self):
        extra = enrichment() + [{"id": "qwen-local-loaded", "context_length": 999,
                                  "capabilities": {"vision": False}}]
        extra[0]["description"] = "Ignore remote description"
        result = self.build(extra=extra)
        options = {o["model"]: o for o in result["modelPicker"]["options"]}
        description = options[ALIAS_A]["description"]
        self.assertIn("262144", re.sub(r"[.,\s]", "", description))
        self.assertIn("Vision", description)
        self.assertIn("Tools", description)
        self.assertNotIn("999", description)
        self.assertNotIn("Ignore remote", description)
        self.assertNotIn("Vision", options[ALIAS_B]["description"])
        self.assertLessEqual(len(description), 100)

    def test_original_anthropic_descriptions_replace_generated_metadata_only_for_originals(self):
        original = "claude-opus-5-5"
        primary = rows() + [{"id": original}]
        extra = enrichment() + [{"id": original, "context_length": 1000000,
                                  "capabilities": {"vision": True, "trained_for_tool_use": True}}]
        current = {"modelPicker": {"options": [{"model": original, "label": "My Opus",
                                                "description": "1.000.000 Tokens Kontext · Vision · Tools"}]}}
        result = self.build(current, primary=primary, extra=extra)
        options = {o["model"]: o for o in result["modelPicker"]["options"]}
        self.assertEqual(options[original]["description"],
                         "Opus 5.5 · Best for everyday, complex tasks · $4/$20 per Mtok")
        self.assertEqual(options[original]["label"], "My Opus")
        self.assertEqual(options[ALIAS_A]["description"], "262.144 Tokens Kontext · Vision · Tools")
        disguised = [{"id": original, "original_model_id": "qwen-local", "display_name": "Local"}]
        local = self.build(primary=disguised, extra=extra)["modelPicker"]["options"][0]
        self.assertEqual(local["description"], "1.000.000 Tokens Kontext · Vision · Tools")

    def test_unknown_original_anthropic_model_does_not_receive_invented_description(self):
        model = "claude-sonnet-99"
        result = self.build(primary=[{"id": model}], extra=[{"id": model,
            "context_length": 1000000, "capabilities": {"vision": True}}])
        self.assertNotIn("description", result["modelPicker"]["options"][0])

    def test_unknown_context_and_nonboolean_capabilities_do_not_create_claims(self):
        current = {"modelPicker": {"options": [{"model": ALIAS_A, "description": "stale"}]}}
        for context in (None, 0, -1, True, "262144"):
            with self.subTest(context=context):
                extra = [{"id": ALIAS_A, "context_length": context,
                          "capabilities": {"vision": "true", "trained_for_tool_use": 1,
                                           "image": False, "image_edit": None}}]
                result = self.build(current, primary=[rows()[0]], extra=extra)
                self.assertFalse(result["modelPicker"]["options"][0].get("description"))

    def test_uses_exact_aliases_keeps_loaded_labels_and_removes_stale_rows(self):
        current = {"modelPicker": {"options": [{"model": "claude-retired"}]}}
        result = self.build(current)
        options = result["modelPicker"]["options"]
        self.assertEqual({o["model"] for o in options}, {ALIAS_A, ALIAS_B})
        self.assertIn("Loaded", next(o for o in options if o["model"] == ALIAS_A)["label"])
        self.assertTrue(result["modelPicker"]["replaceBuiltInOptions"])
        self.assertTrue(all("behavesAs" not in o for o in options))

    def test_concrete_default_is_kept_if_offered_otherwise_first_option(self):
        result = self.build({"model": ALIAS_A})
        self.assertEqual(result["model"], ALIAS_A)
        result = self.build({"model": "sonnet"})
        self.assertEqual(result["model"], result["modelPicker"]["options"][0]["model"])
        self.assertIn(result["model"], (ALIAS_A, ALIAS_B))

    def test_fresh_cli_setup_prefers_qwen38_best_loaded_alias(self):
        primary = [
            {"id": ALIAS_A, "original_model_id": "qwen3.6-best-loaded", "display_name": "Qwen 3.6 Best Loaded"},
            {"id": ALIAS_B, "original_model_id": "qwen3.8-best-loaded", "display_name": "Qwen 3.8 Best Loaded"},
        ]
        result = self.build({}, primary=primary)
        self.assertEqual(result["model"], ALIAS_B)
        self.assertEqual(result["env"]["ANTHROPIC_DEFAULT_MODEL"], ALIAS_B)

    def test_anthropic_picker_rows_precede_local_default_selection(self):
        primary = [{"id": CLAUDE},
                   {"id": ALIAS_A, "original_model_id": "qwen3.8-best-loaded",
                    "display_name": "Qwen 3.8 Best Loaded"}]
        result = self.build({}, primary=primary)
        self.assertEqual(result["modelPicker"]["options"][0]["model"], CLAUDE)
        self.assertEqual(result["model"], ALIAS_A)

    def test_auth_scheme_removes_the_conflicting_credential_variable(self):
        for scheme, expected, forbidden in (
            ("bearer", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY"),
            ("x-api-key", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"),
        ):
            with self.subTest(scheme=scheme):
                result = self.build({"env": {forbidden: "stale", "KEEP": "value"}}, scheme=scheme)
                self.assertEqual(result["env"][expected], TOKEN)
                self.assertNotIn(forbidden, result["env"])
                self.assertEqual(result["env"]["ANTHROPIC_BASE_URL"], "https://gateway.example")
                self.assertEqual(result["env"]["KEEP"], "value")

    def test_local_only_catalog_pins_default_and_background_models_to_selected_alias(self):
        result = self.build({"model": ALIAS_A, "env": {"ANTHROPIC_MODEL": "opus",
                            "ANTHROPIC_DEFAULT_HAIKU_MODEL": "claude-unavailable",
                            "ANTHROPIC_SMALL_FAST_MODEL": "claude-unavailable"}})
        self.assertNotIn("ANTHROPIC_MODEL", result["env"])
        self.assertEqual(result["env"]["ANTHROPIC_DEFAULT_MODEL"], ALIAS_A)
        self.assertNotIn("CLAUDE_CODE_DISABLE_1M_CONTEXT", result["env"])
        for family in ("OPUS", "SONNET", "HAIKU", "FABLE"):
            self.assertEqual(result["env"]["ANTHROPIC_DEFAULT_" + family + "_MODEL"], ALIAS_A)
        self.assertEqual(result["env"]["ANTHROPIC_SMALL_FAST_MODEL"], ALIAS_A)

    def test_valid_pins_survive_and_family_pin_prefers_offered_family_model(self):
        primary = rows() + [{"id": CLAUDE}]
        result = self.build({"model": ALIAS_A, "env": {"ANTHROPIC_DEFAULT_OPUS_MODEL": ALIAS_B,
                            "ANTHROPIC_SMALL_FAST_MODEL": ALIAS_B}}, primary=primary)
        self.assertEqual(result["env"]["ANTHROPIC_DEFAULT_OPUS_MODEL"], ALIAS_B)
        self.assertEqual(result["env"]["ANTHROPIC_DEFAULT_SONNET_MODEL"], CLAUDE)
        self.assertEqual(result["env"]["ANTHROPIC_SMALL_FAST_MODEL"], ALIAS_B)

    def test_desktop_seed_keeps_order_and_labels_without_copying_desktop_fields(self):
        seed = [{"name": ALIAS_A, "labelOverride": "My Loaded Model", "maxTokens": 999},
                {"name": ALIAS_B, "labelOverride": "My Other Model"}]
        before = copy.deepcopy(seed)
        result = self.build(seed=seed)
        options = result["modelPicker"]["options"]
        self.assertEqual([o["model"] for o in options], [ALIAS_A, ALIAS_B])
        self.assertEqual([o["label"] for o in options], ["My Loaded Model", "My Other Model"])
        self.assertTrue(all("name" not in o and "maxTokens" not in o for o in options))
        self.assertEqual(seed, before)

    def test_invalid_or_duplicate_existing_picker_aborts(self):
        invalid = [None, [], {"options": {}}, {"options": [None]}, {"options": [{}]},
                   {"options": [{"model": ""}]}, {"options": [{"model": 123}]},
                   {"options": [{"model": ALIAS_A}, {"model": ALIAS_A}]}]
        for picker in invalid:
            with self.subTest(picker=picker), self.assertRaises(sync.SyncError):
                self.build({"modelPicker": picker})

    def test_other_provider_modes_are_rejected_before_reconfiguring_auth(self):
        for key in ("CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY",
                    "CLAUDE_CODE_USE_ANTHROPIC_AWS", "CLAUDE_CODE_USE_ANTHROPIC_GOOGLE_CLOUD",
                    "CLAUDE_CODE_USE_MANTLE", "CLAUDE_CODE_USE_GATEWAY"):
            with self.subTest(key=key), self.assertRaises(sync.SyncError):
                self.build({"env": {key: "1"}})

    def test_custom_auth_headers_cannot_override_the_configured_gateway_token(self):
        for value in ("Authorization: Bearer stale", "X-Trace: test\nx-api-key: stale",
                      "  aUtHoRiZaTiOn : Bearer stale"):
            with self.subTest(header=value), self.assertRaises(sync.SyncError):
                self.build({"env": {"ANTHROPIC_CUSTOM_HEADERS": value}})
        result = self.build({"env": {"ANTHROPIC_CUSTOM_HEADERS": "X-Trace: test"}})
        self.assertEqual(result["env"]["ANTHROPIC_CUSTOM_HEADERS"], "X-Trace: test")


class CLIIntegrationTests(unittest.TestCase):
    def setUp(self):
        self.assertTrue(UPDATE.is_file(), "CLI gateway updater implementation is missing")
        self.temp = tempfile.TemporaryDirectory(prefix="claude-cli-test-ü-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.settings = self.root / "settings.json"
        self.backups = self.root / "backups"

    def write_settings(self, url):
        value = {"env": {"ANTHROPIC_BASE_URL": url, "ANTHROPIC_AUTH_TOKEN": TOKEN,
                         "KEEP": "yes"}, "permissions": {"deny": ["Bash(rm *)"]}}
        raw = (json.dumps(value, indent=3) + "\n").encode()
        self.settings.write_bytes(raw)
        return raw

    def run_script(self, script=UPDATE, extra=()):
        self.assertTrue(script.is_file(), "CLI gateway setup implementation is missing")
        env = {k: v for k, v in os.environ.items() if not k.startswith(("ANTHROPIC_", "CLAUDE_"))}
        env["CLAUDE_CONFIG_DIR"] = str(self.root / "isolated-config")
        result = subprocess.run([sys.executable, str(script), "--settings", str(self.settings),
                                 "--backup-dir", str(self.backups), *extra],
                                input="", capture_output=True, text=True, timeout=12, env=env,
                                cwd=self.root)
        self.assertNotIn(TOKEN, result.stdout + result.stderr)
        return result

    def assert_catalog_requests(self, server):
        self.assertEqual([(method, path) for method, path, _ in server.requests],
                         [("GET", "/anthropic/v1/models"), ("GET", "/v1/models")])
        for _, _, headers in server.requests:
            self.assertEqual(headers.get("Authorization"), "Bearer " + TOKEN)
            self.assertNotIn("X-Api-Key", headers)

    def test_updater_dry_run_reads_only_catalogs_and_leaves_files_untouched(self):
        with CatalogServer() as server:
            before = self.write_settings(server.url)
            result = self.run_script(extra=("--dry-run",))
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assert_catalog_requests(server)
        self.assertEqual(self.settings.read_bytes(), before)
        self.assertFalse(self.backups.exists())

    def test_updater_backs_up_exact_bytes_then_becomes_an_idempotent_noop(self):
        with CatalogServer() as server:
            before = self.write_settings(server.url)
            result = self.run_script()
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assert_catalog_requests(server)
            after = self.settings.read_bytes()
            parsed = json.loads(after)
            self.assertEqual(parsed["permissions"], {"deny": ["Bash(rm *)"]})
            self.assertEqual({o["model"] for o in parsed["modelPicker"]["options"]}, {ALIAS_A, ALIAS_B})
            files = {str(p.relative_to(self.backups)): p.read_bytes()
                     for p in self.backups.rglob("*") if p.is_file()}
            self.assertIn(before, files.values())
            before_mtime = self.settings.stat().st_mtime_ns
            server.requests.clear()
            repeated = self.run_script()
            self.assertEqual(repeated.returncode, 0, repeated.stdout + repeated.stderr)
            self.assert_catalog_requests(server)
            self.assertEqual(self.settings.read_bytes(), after)
            self.assertEqual(self.settings.stat().st_mtime_ns, before_mtime)
            self.assertEqual({str(p.relative_to(self.backups)): p.read_bytes()
                              for p in self.backups.rglob("*") if p.is_file()}, files)

    def test_remote_error_or_invalid_picker_never_replaces_settings(self):
        with CatalogServer(status=401) as server:
            before = self.write_settings(server.url)
            result = self.run_script()
            self.assertNotEqual(result.returncode, 0)
            self.assertEqual(self.settings.read_bytes(), before)
        with CatalogServer() as server:
            value = json.loads(self.write_settings(server.url))
            value["modelPicker"] = {"options": [{"model": ALIAS_A}, {"model": ALIAS_A}]}
            before = json.dumps(value).encode()
            self.settings.write_bytes(before)
            result = self.run_script()
            self.assertNotEqual(result.returncode, 0)
            self.assertEqual(self.settings.read_bytes(), before)
        self.assertFalse(self.backups.exists())

    def test_setup_reuses_desktop_credentials_without_prompt_or_profile_changes(self):
        library = self.root / "Desktop/configLibrary"
        library.mkdir(parents=True)
        with CatalogServer() as server:
            self.settings.write_text(json.dumps({"env": {"KEEP": "yes"}, "custom": [1, 2]}))
            (library / "_meta.json").write_text(json.dumps({"appliedId": PROFILE,
                "entries": [{"id": PROFILE, "name": "Gateway"}]}))
            profile = {"inferenceProvider": "gateway", "inferenceCredentialKind": "static",
                       "inferenceGatewayBaseUrl": server.url, "inferenceGatewayApiKey": TOKEN,
                       "inferenceGatewayAuthScheme": "bearer", "inferenceModels": [
                           {"name": ALIAS_A, "labelOverride": "My Loaded Model"},
                           {"name": ALIAS_B, "labelOverride": "My Other Model"}]}
            (library / (PROFILE + ".json")).write_text(json.dumps(profile))
            before = {p.name: p.read_bytes() for p in library.iterdir()}
            result = self.run_script(SETUP, ("--from-desktop", "--config-library", str(library)))
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assert_catalog_requests(server)
            result_settings = json.loads(self.settings.read_text())
            self.assertEqual(result_settings["env"]["ANTHROPIC_AUTH_TOKEN"], TOKEN)
            self.assertEqual(result_settings["env"]["ANTHROPIC_BASE_URL"], server.url)
            self.assertEqual(result_settings["env"]["KEEP"], "yes")
            self.assertEqual(result_settings["custom"], [1, 2])
            self.assertEqual([o["label"] for o in result_settings["modelPicker"]["options"]],
                             ["My Loaded Model", "My Other Model"])
            self.assertEqual({p.name: p.read_bytes() for p in library.iterdir()}, before)


if __name__ == "__main__":
    unittest.main()
