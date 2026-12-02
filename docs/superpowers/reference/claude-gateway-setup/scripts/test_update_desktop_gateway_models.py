"""Offline regression tests; all filesystem writes use temporary directories."""

import copy
import importlib.util
import json
import os
from pathlib import Path
import stat
import subprocess
import sys
import tempfile
import threading
import unittest
from unittest import mock
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


MODULE_PATH = Path(__file__).with_name("update_desktop_gateway_models.py")
sys.path.insert(0, str(MODULE_PATH.parent))
SPEC = importlib.util.spec_from_file_location("update_desktop_gateway_models", MODULE_PATH)
sync = importlib.util.module_from_spec(SPEC)
sys.modules[SPEC.name] = sync
SPEC.loader.exec_module(sync)

ALIAS_A = "anthropic-local-111111111111"
ALIAS_B = "anthropic-local-222222222222"
CLAUDE_A = "claude-opus-4-7"
CLAUDE_B = "claude-sonnet-4-6"
FAKE_SECRET = "synthetic-test-credential-never-use"


def alias_row(alias_id=ALIAS_A, target="qwen-local", label="Qwen Local"):
    return {"id": alias_id, "original_model_id": target, "display_name": label}


class PlatformPathsTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="claude-path-test-")
        self.addCleanup(self.temp.cleanup)
        self.home = Path(self.temp.name) / "Other User ü"

    def library(self, platform, env=None):
        return sync.default_config_library(home=self.home, environ=env or {}, platform=platform)

    def test_macos_uses_current_users_home(self):
        self.assertEqual(self.library("darwin"),
                         self.home / "Library/Application Support/Claude-3p/configLibrary")

    def test_windows_uses_localappdata_with_spaces_and_unicode(self):
        local = self.home / "Local Daten"
        self.assertEqual(self.library("win32", {"LOCALAPPDATA": str(local)}),
                         local / "Claude-3p/configLibrary")

    def test_windows_without_env_uses_current_users_appdata(self):
        self.assertEqual(self.library("win32"),
                         self.home / "AppData/Local/Claude-3p/configLibrary")

    def test_windows_finds_legacy_library_but_prefers_current_library(self):
        local, roaming = self.home / "Local", self.home / "Roaming"
        env = {"LOCALAPPDATA": str(local), "APPDATA": str(roaming)}
        legacy = roaming / "Claude-3p/configLibrary"
        legacy.mkdir(parents=True)
        (legacy / "_meta.json").write_text('{}', encoding="utf-8")
        self.assertEqual(self.library("win32", env), legacy)
        current = local / "Claude-3p/configLibrary"
        current.mkdir(parents=True)
        (current / "_meta.json").write_text('{}', encoding="utf-8")
        self.assertEqual(self.library("win32", env), current)

    def test_windows_existing_local_root_prevents_legacy_fallback(self):
        local, roaming = self.home / "Local", self.home / "Roaming"
        env = {"LOCALAPPDATA": str(local), "APPDATA": str(roaming)}
        legacy = roaming / "Claude-3p/configLibrary"
        legacy.mkdir(parents=True)
        (legacy / "_meta.json").write_text('{}', encoding="utf-8")
        (local / "Claude-3p").mkdir(parents=True)
        # Desktop migrates Roaming only if the entire Local root is absent.
        self.assertEqual(self.library("win32", env), local / "Claude-3p/configLibrary")

    def test_explicit_user_data_override_is_exclusive_without_3p_suffix(self):
        override = self.home / "Custom Claude"
        for platform in ("darwin", "win32"):
            with self.subTest(platform=platform):
                self.assertEqual(self.library(platform, {"CLAUDE_USER_DATA_DIR": str(override)}),
                                 override / "configLibrary")


class BuildModelsTests(unittest.TestCase):
    def test_existing_labels_and_unknown_fields_survive_sorted_refresh(self):
        existing = [
            {"name": ALIAS_B, "labelOverride": "Mein Qwen", "custom": {"keep": True}},
            {"name": CLAUDE_B, "labelOverride": "Mein Sonnet", "maxTokens": 12000},
        ]
        rows = [{"id": CLAUDE_A}, alias_row(), {"id": CLAUDE_B}, alias_row(ALIAS_B)]
        original_existing = copy.deepcopy(existing)
        original_rows = copy.deepcopy(rows)

        result = sync.build_models(rows, existing)

        self.assertEqual([m["name"] for m in result], [CLAUDE_A, CLAUDE_B, ALIAS_B, ALIAS_A])
        self.assertEqual({m["name"]: m for m in result if m["name"] in (ALIAS_B, CLAUDE_B)},
                         {m["name"]: m for m in original_existing})
        self.assertEqual(existing, original_existing)
        self.assertEqual(rows, original_rows)

    def test_new_real_models_precede_new_aliases_in_stable_order(self):
        rows = [alias_row(ALIAS_B, "z-local", "Z Local"), {"id": CLAUDE_B},
                alias_row(ALIAS_A, "a-local", "A Local"), {"id": CLAUDE_A}]

        result = sync.build_models(rows, [])

        self.assertEqual([m["name"] for m in result], [CLAUDE_A, CLAUDE_B, ALIAS_A, ALIAS_B])
        self.assertEqual(result, sync.build_models(list(reversed(rows)), []))

    def test_anthropic_models_first_then_local_models_by_display_label(self):
        rows = [alias_row(ALIAS_A, "z-local", "Zebra"),
                {"id": CLAUDE_B},
                alias_row(ALIAS_B, "a-local", "Alpha"),
                {"id": CLAUDE_A}]
        existing = [{"name": ALIAS_A, "labelOverride": "Zebra"},
                    {"name": ALIAS_B, "labelOverride": "Alpha"},
                    {"name": CLAUDE_B}, {"name": CLAUDE_A}]
        result = sync.build_models(rows, existing)
        self.assertEqual([m["name"] for m in result], [CLAUDE_A, CLAUDE_B, ALIAS_B, ALIAS_A])

    def test_missing_models_are_removed_without_losing_remaining_settings(self):
        existing = [{"name": "claude-obsolete", "custom": "gone"},
                    {"name": ALIAS_A, "labelOverride": "Keep Me", "custom": [1, 2]}]

        result = sync.build_models([alias_row()], existing)

        self.assertEqual(result, [existing[1]])

    def test_uses_discovered_alias_id_instead_of_recomputing_hash(self):
        supplied_id = "anthropic-local-baba5cebd14f"

        result = sync.build_models([alias_row(supplied_id, "qwen-example", "Qwen")], [])

        self.assertEqual(result[0]["name"], supplied_id)
        self.assertEqual(result[0]["labelOverride"], "Qwen")

    def test_mtp_aliases_are_distinct_and_generated_labels_migrate(self):
        mtp = "unsloth/Qwen3.8-27B-MTP-GGUF:UD-Q4_K_XL-Fix"
        plain = "unsloth/Qwen3.8-27B-GGUF:UD-Q4_K_XL-Fix"
        rows = [alias_row(ALIAS_A, mtp, mtp), alias_row(ALIAS_B, plain, plain)]
        existing = [{"name": ALIAS_A, "labelOverride": "Qwen 3.8 27B Q4"},
                    {"name": ALIAS_B, "labelOverride": "Qwen 3.8 27B Q4"}]
        result = sync.build_models(rows, existing)
        labels = {m["name"]: m["labelOverride"] for m in result}
        self.assertEqual(labels[ALIAS_A], "Qwen 3.8 27B MTP Q4")
        self.assertEqual(labels[ALIAS_B], "Qwen 3.8 27B Q4")

    def test_mtp_marker_comes_from_target_even_when_gateway_label_omits_it(self):
        result = sync.build_models([alias_row(ALIAS_A, "qwen3.8-27b-fp8-mtp", "Qwen 3.8 27B FP8")], [])
        self.assertEqual(result[0]["labelOverride"], "Qwen 3.8 27B FP8 MTP")

    def test_real_anthropic_marker_is_accepted(self):
        result = sync.build_models([{"id": "anthropic/claude-sonnet-4-6"}], [])
        self.assertEqual(result[0]["name"], "anthropic/claude-sonnet-4-6")

    def test_family_names_in_labels_are_allowed_but_filtered_from_ids(self):
        rows = [alias_row(label="Qwen GPT Local"), {"id": CLAUDE_B},
                {"id": "qwen3.8-fast-loaded"}, {"id": "gpt-5"},
                {"id": "claude-qwen-local"}, {"id": "anthropic-gpt-local"}]

        result = sync.build_models(rows, [])

        self.assertEqual({m["name"] for m in result}, {ALIAS_A, CLAUDE_B})
        alias = next(m for m in result if m["name"] == ALIAS_A)
        self.assertEqual(alias["labelOverride"], "Qwen GPT Local")

    def test_empty_or_unusable_catalog_fails(self):
        for rows in ([], [{"id": "qwen-local"}], [{"id": "gpt-5"}]):
            with self.subTest(rows=rows), self.assertRaises(sync.SyncError):
                sync.build_models(rows, [{"name": CLAUDE_A}])

    def test_malformed_catalog_rows_fail(self):
        invalid_catalogs = [None, {}, "not a catalog", [None], ["bad row"],
                            [{}], [{"id": ""}], [{"id": "   "}], [{"id": 42}]]
        for rows in invalid_catalogs:
            with self.subTest(rows=rows), self.assertRaises(sync.SyncError):
                sync.build_models(rows, [])

    def test_duplicate_discovery_ids_fail_including_filtered_models(self):
        for duplicate in (CLAUDE_A, "qwen-local"):
            rows = [{"id": CLAUDE_B}, {"id": duplicate}, {"id": duplicate}]
            with self.subTest(duplicate=duplicate), self.assertRaises(sync.SyncError):
                sync.build_models(rows, [])

    def test_generated_alias_requires_nonempty_original_model_id(self):
        for value in (None, "", "   ", 12):
            row = {"id": ALIAS_A, "display_name": "Qwen Local"}
            if value is not None:
                row["original_model_id"] = value
            with self.subTest(value=value), self.assertRaises(sync.SyncError):
                sync.build_models([{"id": CLAUDE_A}, row], [])


class ManifestTests(unittest.TestCase):
    def test_alias_metadata_joins_by_alias_id_and_uses_final_label(self):
        anthropic = [alias_row(), {"id": CLAUDE_A}]
        openai = [
            {"id": "qwen-local", "context_length": 999, "capabilities": {"vision": False}},
            {"id": ALIAS_A, "original_model_id": "qwen-local", "context_length": 131072,
             "capabilities": {"vision": True, "trained_for_tool_use": True}},
        ]
        models = [{"name": CLAUDE_A}, {"name": ALIAS_A, "labelOverride": "Mein Qwen"}]

        manifest = sync.build_manifest("https://gateway.example", anthropic, openai, models)

        self.assertEqual(manifest["gateway"], "https://gateway.example")
        self.assertEqual(len(manifest["models"]), 1)
        record = manifest["models"][0]
        self.assertEqual(record["id"], ALIAS_A)
        self.assertEqual(record["target"], "qwen-local")
        self.assertEqual(record["label"], "Mein Qwen")
        self.assertEqual(record["context_length"], 131072)
        self.assertEqual(record["capabilities"], {"vision": True, "trained_for_tool_use": True})

    def test_absent_context_is_unknown_instead_of_guessed(self):
        manifest = sync.build_manifest("https://gateway.example", [alias_row()], [],
                                       [{"name": ALIAS_A, "labelOverride": "Qwen"}])
        record = manifest["models"][0]
        self.assertIsNone(record["context_length"])
        if "capabilities" in record:
            self.assertIsInstance(record["capabilities"], dict)

    def test_manifest_does_not_copy_unrelated_fields_or_credentials(self):
        row = alias_row()
        row["apiKey"] = FAKE_SECRET
        models = [{"name": ALIAS_A, "labelOverride": "Qwen", "apiKey": FAKE_SECRET,
                   "custom": {"token": FAKE_SECRET}}]

        manifest = sync.build_manifest("https://gateway.example", [row], [], models)

        self.assertNotIn(FAKE_SECRET, json.dumps(manifest))
        self.assertNotIn("apiKey", manifest["models"][0])
        self.assertNotIn("custom", manifest["models"][0])


class ApplySyncTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="claude-model-sync-test-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.config_path = self.root / "config.json"
        self.manifest_path = self.root / "manifest.json"
        self.backup_root = self.root / "backups"
        self.old_config = {
            "apiKey": FAKE_SECRET,
            "unrelated": {"nested": [True, "keep"]},
            "inferenceModels": [{"name": "claude-obsolete"}],
        }
        self.expected_bytes = (json.dumps(self.old_config, indent=2) + "\n").encode("utf-8")
        self.config_path.write_bytes(self.expected_bytes)
        self.config_path.chmod(0o600)
        self.new_config = copy.deepcopy(self.old_config)
        self.new_config["inferenceModels"] = [{"name": ALIAS_A, "labelOverride": "Qwen"}]
        self.manifest = {
            "gateway": "https://gateway.example",
            "models": [{"id": ALIAS_A, "target": "qwen-local", "label": "Qwen",
                        "context_length": None}],
        }

    def apply(self, new_config=None, dry_run=False):
        return sync.apply_sync(
            self.config_path, self.expected_bytes,
            self.new_config if new_config is None else new_config,
            self.manifest_path, self.manifest, self.backup_root, dry_run=dry_run,
        )

    def test_dry_run_reports_changes_without_writes_or_backups(self):
        before = sorted(p.relative_to(self.root) for p in self.root.rglob("*"))

        result = self.apply(dry_run=True)

        self.assertTrue(result["config_changed"])
        self.assertTrue(result["manifest_changed"])
        self.assertIsNone(result["backup"])
        self.assertEqual(self.config_path.read_bytes(), self.expected_bytes)
        self.assertEqual(sorted(p.relative_to(self.root) for p in self.root.rglob("*")), before)

    def test_noop_preserves_bytes_and_does_not_create_backups(self):
        manifest_bytes = json.dumps(self.manifest, separators=(",", ":")).encode("utf-8")
        self.manifest_path.write_bytes(manifest_bytes)
        original_inode = self.config_path.stat().st_ino

        result = self.apply(new_config=copy.deepcopy(self.old_config))

        self.assertFalse(result["config_changed"])
        self.assertFalse(result["manifest_changed"])
        self.assertIsNone(result["backup"])
        self.assertFalse(self.backup_root.exists())
        self.assertEqual(self.config_path.read_bytes(), self.expected_bytes)
        self.assertEqual(self.manifest_path.read_bytes(), manifest_bytes)
        self.assertEqual(self.config_path.stat().st_ino, original_inode)

    def test_concurrent_config_edit_fails_without_overwriting_or_backing_up(self):
        intervening = b'{"edited_elsewhere":true}\n'
        self.config_path.write_bytes(intervening)

        with self.assertRaises(sync.SyncError):
            self.apply()

        self.assertEqual(self.config_path.read_bytes(), intervening)
        self.assertFalse(self.manifest_path.exists())
        self.assertFalse(self.backup_root.exists())

    def test_write_preserves_config_fields_and_keeps_manifest_credential_free(self):
        result = self.apply()

        written = json.loads(self.config_path.read_text(encoding="utf-8"))
        self.assertTrue(result["config_changed"])
        self.assertTrue(result["manifest_changed"])
        self.assertEqual(written, self.new_config)
        self.assertEqual(written["apiKey"], FAKE_SECRET)
        self.assertEqual(written["unrelated"], {"nested": [True, "keep"]})
        self.assertEqual(json.loads(self.manifest_path.read_text(encoding="utf-8")), self.manifest)
        self.assertNotIn(FAKE_SECRET, self.manifest_path.read_text(encoding="utf-8"))

    def test_changed_files_are_private_and_config_is_atomically_replaced(self):
        self.config_path.chmod(0o644)
        previous_inode = self.config_path.stat().st_ino

        self.apply()

        if os.name == "posix":
            self.assertEqual(stat.S_IMODE(self.config_path.stat().st_mode), 0o600)
            self.assertEqual(stat.S_IMODE(self.manifest_path.stat().st_mode), 0o600)
            self.assertNotEqual(self.config_path.stat().st_ino, previous_inode)
        self.assertEqual(json.loads(self.config_path.read_bytes()), self.new_config)

    def test_staging_does_not_require_unix_only_fchmod(self):
        with mock.patch.object(sync.os, "fchmod", side_effect=AssertionError("Unix-only call"), create=True):
            self.apply()
        self.assertEqual(json.loads(self.config_path.read_bytes()), self.new_config)

    def test_backup_contains_exact_previous_config_with_private_mode(self):
        result = self.apply()

        self.assertIsInstance(result["backup"], str)
        backup = Path(result["backup"])
        self.assertTrue(backup.exists())
        candidates = [backup] if backup.is_file() else list(backup.rglob("*"))
        files = [p for p in candidates if p.is_file()]
        self.assertTrue(files)
        self.assertTrue(any(p.read_bytes() == self.expected_bytes for p in files))
        if os.name == "posix":
            for path in files:
                with self.subTest(path=path.name):
                    self.assertEqual(stat.S_IMODE(path.stat().st_mode), 0o600)

    def test_manifest_only_change_preserves_config_bytes(self):
        result = self.apply(new_config=copy.deepcopy(self.old_config))

        self.assertFalse(result["config_changed"])
        self.assertTrue(result["manifest_changed"])
        self.assertEqual(self.config_path.read_bytes(), self.expected_bytes)
        self.assertEqual(json.loads(self.manifest_path.read_text(encoding="utf-8")), self.manifest)


class HTTPIntegrationTests(unittest.TestCase):
    def serve(self, routes):
        calls = []

        class Handler(BaseHTTPRequestHandler):
            def do_GET(self):
                calls.append((self.command, self.path, self.headers.get("Authorization"),
                              self.headers.get("x-api-key")))
                status, headers, body = routes.get(self.path, (404, {}, b""))
                self.send_response(status)
                for key, value in headers.items():
                    self.send_header(key, value)
                self.end_headers()
                self.wfile.write(body)

            def log_message(self, *args):
                pass

        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        worker = threading.Thread(target=server.serve_forever, daemon=True)
        worker.start()

        def close():
            server.shutdown()
            server.server_close()
            worker.join(timeout=3)

        self.addCleanup(close)
        return "http://127.0.0.1:%d" % server.server_port, calls

    def test_redirect_is_rejected_before_forwarding_credentials(self):
        base, calls = self.serve({
            "/anthropic/v1/models": (302, {"Location": "/credential-trap"}, b""),
            "/credential-trap": (200, {}, b'{"data":[]}'),
        })

        with self.assertRaises(sync.SyncError):
            sync.fetch_rows(base, FAKE_SECRET, "/anthropic/v1/models", 3)

        self.assertEqual([c[1] for c in calls], ["/anthropic/v1/models"])
        self.assertEqual(calls[0][2], "Bearer " + FAKE_SECRET)

    def test_incomplete_or_trailing_json_response_is_rejected(self):
        for payload in (b'{"data":[{"id":"claude-opus"}],"has_more":true}',
                        b'{"data":[{"id":"claude-opus"}]} trailing'):
            base, _ = self.serve({"/anthropic/v1/models": (200, {}, payload)})
            with self.subTest(payload=payload), self.assertRaises(sync.SyncError):
                sync.fetch_rows(base, FAKE_SECRET, "/anthropic/v1/models", 3)

    def test_cli_updates_only_active_profile_and_only_uses_discovery_gets(self):
        primary = json.dumps({"data": [{"id": CLAUDE_A}, alias_row()]}).encode()
        enrichment = json.dumps({"data": [{"id": ALIAS_A, "context_length": 131072,
                                           "capabilities": {"vision": True}}]}).encode()
        base, calls = self.serve({
            "/anthropic/v1/models": (200, {}, primary),
            "/v1/models": (200, {}, enrichment),
        })
        with tempfile.TemporaryDirectory(prefix="claude-sync-cli-test-ü space-") as tmp:
            root = Path(tmp)
            library = root / "library"
            library.mkdir()
            (library / "_meta.json").write_text('{"appliedId":"active-profile"}')
            inactive = library / "inactive-profile.json"
            inactive.write_bytes(b'{"must":"stay untouched"}\n')
            config = {"inferenceProvider": "gateway", "inferenceCredentialKind": "static",
                      "inferenceGatewayBaseUrl": base, "inferenceGatewayApiKey": FAKE_SECRET,
                      "inferenceGatewayAuthScheme": "x-api-key",
                      "inferenceModels": [], "modelDiscoveryEnabled": False,
                      "otherSetting": {"preserved": True}}
            path = library / "active-profile.json"
            path.write_text(json.dumps(config))
            manifest = root / "manifest.json"
            result = subprocess.run([sys.executable, str(MODULE_PATH),
                                     "--config-library", str(library), "--manifest", str(manifest),
                                     "--backup-dir", str(root / "backups")],
                                    capture_output=True, text=True, encoding="utf-8", timeout=15)

            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertNotIn(FAKE_SECRET, result.stdout + result.stderr)
            updated = json.loads(path.read_text(encoding="utf-8"))
            self.assertEqual(updated["inferenceGatewayApiKey"], FAKE_SECRET)
            self.assertEqual(updated["otherSetting"], config["otherSetting"])
            self.assertTrue(updated["modelDiscoveryEnabled"])
            self.assertEqual([m["name"] for m in updated["inferenceModels"]], [CLAUDE_A, ALIAS_A])
            self.assertEqual(inactive.read_bytes(), b'{"must":"stay untouched"}\n')
            self.assertNotIn(FAKE_SECRET, manifest.read_text(encoding="utf-8"))
            self.assertEqual([(c[0], c[1]) for c in calls],
                             [("GET", "/anthropic/v1/models"), ("GET", "/v1/models")])
            self.assertTrue(all(c[2] is None and c[3] == FAKE_SECRET for c in calls))


if __name__ == "__main__":
    unittest.main()
