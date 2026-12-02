#!/usr/bin/env python3
"""Temporary-file and loopback-only tests; no real credentials or app changes."""

import contextlib
import getpass
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import importlib.util
import io
import json
import os
from pathlib import Path
import tempfile
import threading
import unittest
from unittest.mock import patch
import warnings


SCRIPT = Path(__file__).with_name("setup_desktop_gateway.py")
spec = importlib.util.spec_from_file_location("setup_desktop_gateway", SCRIPT)
setup = importlib.util.module_from_spec(spec) if SCRIPT.exists() else None
if setup is not None:
    spec.loader.exec_module(setup)

TOKEN = "synthetic-test-token-never-real"
OLD_ID = "11111111-1111-4111-8111-111111111111"
OTHER_ID = "22222222-2222-4222-8222-222222222222"
ROWS = [{"id": "claude-sonnet-4-5"},
        {"id": "anthropic-local-aa", "original_model_id": "local/model-loaded",
         "display_name": "Local Model Loaded"}]


class Server:
    def __init__(self, payload=None, status=200, hook=None):
        self.payload = {"data": ROWS} if payload is None else payload
        self.status, self.hook, self.requests = status, hook, []

    def __enter__(self):
        owner = self
        class Handler(BaseHTTPRequestHandler):
            def do_GET(self):
                owner.requests.append((self.command, self.path, dict(self.headers)))
                if owner.hook:
                    owner.hook(self.path)
                self.send_response(owner.status)
                self.send_header("Content-Type", "application/json")
                self.end_headers()
                body = owner.payload if isinstance(owner.payload, bytes) else json.dumps(owner.payload).encode()
                self.wfile.write(body)

            def log_message(self, *args):
                pass
        self.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        self.url = "http://127.0.0.1:%d/prefix" % self.server.server_port
        return self

    def __exit__(self, *args):
        self.server.shutdown()
        self.server.server_close()
        self.thread.join()


class SetupTests(unittest.TestCase):
    def setUp(self):
        self.assertIsNotNone(setup, "The initial setup script must exist")
        self.temp = tempfile.TemporaryDirectory(prefix="Claude setup ü ")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.library = self.root / "app/configLibrary"
        self.manifest = self.root / "home/.claude/desktop-gateway-models.json"
        self.backups = self.root / "home/.claude/backups"
        self.options = ["--config-library", str(self.library), "--manifest", str(self.manifest),
                        "--backup-dir", str(self.backups)]

    def write(self, path, value):
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(json.dumps(value, ensure_ascii=False), encoding="utf-8")

    def invoke(self, url, extra=(), secret=TOKEN):
        stdout, stderr = io.StringIO(), io.StringIO()
        with patch("builtins.input", return_value=url), patch.object(setup.getpass, "getpass", return_value=secret):
            with contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
                result = setup.main(self.options + ["--setup"] + list(extra))
        output = stdout.getvalue() + stderr.getvalue()
        self.assertNotIn(TOKEN, output)
        return result, output

    def snapshot(self):
        return {str(p.relative_to(self.root)): p.read_bytes() for p in self.root.rglob("*") if p.is_file()}

    def existing(self, gateway=True):
        meta = {"appliedId": OLD_ID, "entries": [{"id": OLD_ID, "name": "Own profile"},
                {"id": OTHER_ID, "name": "Other profile", "extra": True}], "future": {"keep": 7}}
        config = {"inferenceProvider": "gateway" if gateway else "anthropic",
                  "inferenceModels": [{"name": "claude-sonnet-4-5", "labelOverride": "My Sonnet"}],
                  "customSetting": {"enabled": True}}
        self.write(self.library / "_meta.json", meta)
        self.write(self.library / (OLD_ID + ".json"), config)
        self.write(self.library / (OTHER_ID + ".json"), {"untouched": True})
        self.write(self.library.parent / "claude_desktop_config.json", {"deploymentMode": "1p", "mcpServers": {"keep": {}}})

    def test_url_normalization_preserves_custom_prefix(self):
        pairs = [("https://gateway.example", "https://gateway.example"),
                 ("https://v1", "https://v1"),
                 (" https://gateway.example/team/anthropic/v1/models/ ", "https://gateway.example/team"),
                 ("https://gateway.example/team/anthropic/v1", "https://gateway.example/team"),
                 ("https://gateway.example/team/v1", "https://gateway.example/team"),
                 ("https://gateway.example/team/v1/models", "https://gateway.example/team"),
                 ("https://gateway.example/custom/prefix", "https://gateway.example/custom/prefix"),
                 ("http://[::1]:8080/anthropic/v1/models", "http://[::1]:8080")]
        for value, expected in pairs:
            with self.subTest(value=value):
                self.assertEqual(setup.normalize_gateway_url(value), expected)

    def test_url_rejects_credentials_cleartext_remote_and_invalid_ports(self):
        for value in ["http://gateway.example", "https://user:pw@gateway.example", "https://gateway.example?token=x",
                      "https://gateway.example/#frag", "https://gateway.example:bad", "https://gateway.example:99999",
                      "https://gateway.example/a\nb", "https://gateway.example/a b", "https://gateway.example/../x"]:
            with self.subTest(value=value), self.assertRaises(setup.SyncError):
                setup.normalize_gateway_url(value)

    def test_fresh_profile_created_activated_and_catalog_fetched_only(self):
        with Server() as server:
            result, output = self.invoke(server.url + "/anthropic/v1/models")
        self.assertEqual(result, 0, output)
        meta = json.loads((self.library / "_meta.json").read_text())
        self.assertRegex(meta["appliedId"], r"^[a-f0-9-]{36}$")
        self.assertEqual(meta["entries"], [{"id": meta["appliedId"], "name": "gateway_127_0_0_1"}])
        config = json.loads((self.library / (meta["appliedId"] + ".json")).read_text())
        self.assertEqual(config["inferenceGatewayBaseUrl"], server.url)
        self.assertEqual(config["inferenceGatewayApiKey"], TOKEN)
        self.assertEqual(config["inferenceCredentialKind"], "static")
        self.assertEqual(config["inferenceGatewayAuthScheme"], "bearer")
        self.assertTrue(config["modelDiscoveryEnabled"])
        self.assertIs(config.get("builtinBrowserEnabled"), True)
        self.assertEqual(config["deploymentDisplayName"], "gateway_127_0_0_1")
        self.assertEqual([m["name"] for m in config["inferenceModels"]], ["claude-sonnet-4-5", "anthropic-local-aa"])
        self.assertEqual(json.loads((self.library.parent / "claude_desktop_config.json").read_text()), {"deploymentMode": "3p"})
        self.assertEqual([(m, p) for m, p, _ in server.requests], [("GET", "/prefix/anthropic/v1/models"), ("GET", "/prefix/v1/models")])
        self.assertTrue(all(h["Authorization"] == "Bearer " + TOKEN for _, _, h in server.requests))
        self.assertNotIn(TOKEN, self.manifest.read_text())

    def test_fresh_profile_lists_anthropic_models_before_local_aliases(self):
        preferred = {"id": "anthropic-local-best", "original_model_id": "qwen3.8-best-loaded",
                     "display_name": "Qwen 3.8 Best Loaded"}
        older = {"id": "anthropic-local-old", "original_model_id": "qwen3.6-best-loaded",
                 "display_name": "Qwen 3.6 Best Loaded"}
        with Server(payload={"data": ROWS + [older, preferred]}) as server:
            result, output = self.invoke(server.url)
        self.assertEqual(result, 0, output)
        meta = json.loads((self.library / "_meta.json").read_text())
        config = json.loads((self.library / (meta["appliedId"] + ".json")).read_text())
        self.assertEqual(config["inferenceModels"][0]["name"], "claude-sonnet-4-5")
        self.assertIn(preferred["id"], [m["name"] for m in config["inferenceModels"]])

    def test_existing_gateway_preserves_settings_other_profiles_and_backups(self):
        self.existing()
        before = self.snapshot()
        with Server() as server:
            result, output = self.invoke(server.url, ["--auth-scheme", "x-api-key"])
        self.assertEqual(result, 0, output)
        meta = json.loads((self.library / "_meta.json").read_text())
        self.assertEqual(meta["appliedId"], OLD_ID)
        self.assertEqual(meta["future"], {"keep": 7})
        self.assertEqual((self.library / (OTHER_ID + ".json")).read_bytes(), before["app/configLibrary/" + OTHER_ID + ".json"])
        config = json.loads((self.library / (OLD_ID + ".json")).read_text())
        self.assertEqual(config["customSetting"], {"enabled": True})
        self.assertEqual(config["inferenceModels"][0]["labelOverride"], "My Sonnet")
        self.assertEqual(json.loads((self.library.parent / "claude_desktop_config.json").read_text())["mcpServers"], {"keep": {}})
        copies = [p.read_bytes() for p in self.backups.rglob("*.json")]
        self.assertIn(before["app/configLibrary/" + OLD_ID + ".json"], copies)
        self.assertTrue(all(h["X-Api-Key"] == TOKEN for _, _, h in server.requests))

    def test_non_gateway_profile_retained_and_new_profile_selected(self):
        self.existing(gateway=False)
        before = (self.library / (OLD_ID + ".json")).read_bytes()
        meta = json.loads((self.library / "_meta.json").read_text())
        meta["hybridPointer"] = {"bootstrapUrl": "https://org.example/bootstrap"}
        self.write(self.library / "_meta.json", meta)
        with Server() as server:
            result, output = self.invoke(server.url)
        self.assertEqual(result, 0, output)
        updated = json.loads((self.library / "_meta.json").read_text())
        self.assertNotEqual(updated["appliedId"], OLD_ID)
        self.assertEqual(len(updated["entries"]), 3)
        self.assertNotIn("hybridPointer", updated)
        self.assertEqual((self.library / (OLD_ID + ".json")).read_bytes(), before)

    def test_dry_run_and_invalid_catalog_never_write_files(self):
        for payload, options in [({"data": ROWS}, ["--dry-run"]), ({"data": []}, []),
                                 ({"data": "broken"}, []), (b"{invalid", []),
                                 ({"data": ROWS, "has_more": True}, [])]:
            with self.subTest(payload=payload):
                before = self.snapshot()
                with Server(payload=payload) as server:
                    result, _ = self.invoke(server.url, options)
                self.assertEqual(result, 0 if options else 1)
                self.assertEqual(self.snapshot(), before)

    def test_http_error_has_no_remote_body_or_token_and_no_changes(self):
        with Server(payload=(TOKEN + " denied").encode(), status=401) as server:
            result, _ = self.invoke(server.url)
        self.assertEqual(result, 1)
        self.assertEqual(self.snapshot(), {})

    def test_unaliased_local_models_report_actionable_warning(self):
        with Server(payload={"data": [{"id": "claude-sonnet-4-5"}, {"id": "qwen-3-local"}]}) as server:
            result, output = self.invoke(server.url)
        self.assertEqual(result, 0, output)
        self.assertIn("automatische Claude-Aliase", output)
        self.assertIn("für diesen Token", output)

    def test_only_unaliased_models_report_how_to_enable_aliases(self):
        with Server(payload={"data": [{"id": "qwen-3-local"}]}) as server:
            result, output = self.invoke(server.url)
        self.assertEqual(result, 1)
        self.assertIn("automatische Claude-Aliase", output)
        self.assertEqual(self.snapshot(), {})

    def test_existing_bootstrap_gateway_is_preserved_as_separate_profile(self):
        self.existing()
        path = self.library / (OLD_ID + ".json")
        config = json.loads(path.read_text())
        config["bootstrapUrl"] = "https://org.example/bootstrap"
        self.write(path, config)
        before = path.read_bytes()
        with Server() as server:
            result, output = self.invoke(server.url)
        self.assertEqual(result, 0, output)
        self.assertEqual(path.read_bytes(), before)
        self.assertNotEqual(json.loads((self.library / "_meta.json").read_text())["appliedId"], OLD_ID)

    def test_manifest_must_not_overwrite_an_inactive_profile(self):
        self.existing()
        before = self.snapshot()
        with Server() as server:
            result, _ = self.invoke(server.url, ["--manifest", str(self.library / (OTHER_ID + ".json"))])
        self.assertEqual(result, 1)
        self.assertEqual(self.snapshot(), before)

    def test_invalid_metadata_aborts_without_changing_files(self):
        self.write(self.library / "_meta.json", {"appliedId": "../outside", "entries": []})
        before = self.snapshot()
        result, _ = self.invoke("https://gateway.example")
        self.assertEqual(result, 1)
        self.assertEqual(self.snapshot(), before)

    def test_repeated_setup_has_no_file_changes_or_new_backup(self):
        with Server() as server:
            first, output = self.invoke(server.url)
            self.assertEqual(first, 0, output)
            before = self.snapshot()
            second, output = self.invoke(server.url)
        self.assertEqual(second, 0, output)
        self.assertEqual(self.snapshot(), before)

    def test_invalid_token_is_never_saved(self):
        for token in ("", " token ", "token\r\nheader", "token\x00", "token\x7f", "tökén"):
            with self.subTest(token_kind=len(token)):
                result, _ = self.invoke("https://gateway.example", secret=token)
                self.assertEqual(result, 1)
                self.assertEqual(self.snapshot(), {})

    def test_previously_available_alias_removal_is_visible(self):
        with Server() as server:
            first, output = self.invoke(server.url)
            self.assertEqual(first, 0, output)
            server.payload = {"data": [{"id": "claude-sonnet-4-5"}]}
            result, output = self.invoke(server.url)
        self.assertEqual(result, 0, output)
        self.assertIn("bisherige lokale Aliase", output)

    def test_fresh_setup_failure_removes_new_files(self):
        original_replace = os.replace
        def fail_activation(source, destination):
            if Path(destination).name == "claude_desktop_config.json":
                raise PermissionError("synthetic failure")
            return original_replace(source, destination)
        with Server() as server, patch.object(setup.os, "replace", side_effect=fail_activation):
            result, _ = self.invoke(server.url)
        self.assertEqual(result, 1)
        self.assertEqual({k: v for k, v in self.snapshot().items() if not k.startswith("home/.claude/backups/")}, {})

    def test_concurrent_meta_change_aborts_before_writes(self):
        self.existing()
        profile_before = (self.library / (OLD_ID + ".json")).read_bytes()
        def change(path):
            if path.endswith("/anthropic/v1/models"):
                meta = json.loads((self.library / "_meta.json").read_text())
                meta["externalChange"] = True
                self.write(self.library / "_meta.json", meta)
        with Server(hook=change) as server:
            result, _ = self.invoke(server.url)
        self.assertEqual(result, 1)
        self.assertEqual((self.library / (OLD_ID + ".json")).read_bytes(), profile_before)
        self.assertFalse(self.manifest.exists())

    def test_partial_write_failure_rolls_back_existing_files(self):
        self.existing()
        before = self.snapshot()
        original_replace = os.replace
        def fail_meta(source, destination):
            if Path(destination) == self.library.parent / "claude_desktop_config.json":
                raise PermissionError("synthetic failure")
            return original_replace(source, destination)
        with Server() as server, patch.object(setup.os, "replace", side_effect=fail_meta):
            result, _ = self.invoke(server.url)
        self.assertEqual(result, 1)
        after = self.snapshot()
        self.assertEqual({k: v for k, v in after.items() if not k.startswith("home/.claude/backups/")}, before)

    def test_cancelled_hidden_token_does_not_write(self):
        for failure in (KeyboardInterrupt(), EOFError()):
            stdout, stderr = io.StringIO(), io.StringIO()
            with patch("builtins.input", return_value="https://gateway.example"), patch.object(setup.getpass, "getpass", side_effect=failure):
                with contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
                    self.assertEqual(setup.main(self.options + ["--setup"]), 130)
            self.assertEqual(self.snapshot(), {})

    def test_getpass_fallback_is_refused_before_visible_input(self):
        def fallback(*args, **kwargs):
            warnings.warn("Password input may be echoed.", getpass.GetPassWarning)
            self.fail("Visible input must never execute")
        with patch.object(setup.getpass, "getpass", side_effect=fallback), self.assertRaises(setup.SyncError):
            setup.prompt_token()

    def test_default_paths_follow_user_environment_and_literal_override(self):
        fn = setup.default_config_library
        self.assertEqual(fn(home=self.root, environ={}, platform="darwin"), self.root / "Library/Application Support/Claude-3p/configLibrary")
        env = {"LOCALAPPDATA": str(self.root / "Local"), "APPDATA": str(self.root / "Roaming")}
        self.assertEqual(fn(home=self.root, environ=env, platform="win32"), self.root / "Local/Claude-3p/configLibrary")
        self.write(self.root / "Roaming/Claude-3p/configLibrary/_meta.json", {})
        self.assertEqual(fn(home=self.root, environ=env, platform="win32"), self.root / "Roaming/Claude-3p/configLibrary")
        (self.root / "Local/Claude-3p").mkdir(parents=True)
        self.assertEqual(fn(home=self.root, environ=env, platform="win32"), self.root / "Local/Claude-3p/configLibrary")
        env["CLAUDE_USER_DATA_DIR"] = str(self.root / "literal custom")
        self.assertEqual(fn(home=self.root, environ=env, platform="win32"), self.root / "literal custom/configLibrary")

    def switch(self, enabled, extra=()):
        stdout, stderr = io.StringIO(), io.StringIO()
        with patch("builtins.input", side_effect=AssertionError("Unexpected prompt")), \
                patch.object(setup.getpass, "getpass", side_effect=AssertionError("Unexpected token prompt")), \
                patch.object(setup, "fetch_rows", side_effect=AssertionError("Switching contacted the gateway")), \
                contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
            result = setup.main(self.options + ["--gateway", "on" if enabled else "off"] + list(extra))
        output = stdout.getvalue() + stderr.getvalue()
        self.assertNotIn(TOKEN, output)
        return result, output

    def test_domain_names_are_compatible_and_fit_the_desktop_limit(self):
        for url, expected in (("https://op.ai-gw.net/team", "op_ai_gw_net"),
                              ("https://BÜCHER.example", "xn_bcher_kva_example"),
                              ("http://[::1]:8080", "gateway_1")):
            self.assertEqual(setup.gateway_display_name(url), expected)
        a = setup.gateway_display_name("https://" + "a" * 50 + "." + "b" * 50 + ".example")
        b = setup.gateway_display_name("https://" + "a" * 50 + "." + "b" * 49 + "c.example")
        self.assertLessEqual(len(a), 60)
        self.assertRegex(a, r"^[a-z][a-z0-9_]*$")
        self.assertNotEqual(a, b)

    def test_switch_preserves_gateway_credentials_models_and_normal_account_data(self):
        self.existing()
        login = self.root / "normal-Claude/auth.json"
        self.write(login, {"session": "synthetic-login-never-change"})
        with Server() as server:
            code, output = self.invoke(server.url)
        self.assertEqual(code, 0, output)
        profile = self.library / (OLD_ID + ".json")
        original_profile = profile.read_bytes()
        original_meta = (self.library / "_meta.json").read_bytes()
        original_login = login.read_bytes()
        app = self.library.parent / "claude_desktop_config.json"
        for enabled, mode in ((False, "1p"), (True, "3p"), (False, "1p")):
            code, output = self.switch(enabled)
            self.assertEqual(code, 0, output)
            self.assertEqual(json.loads(app.read_bytes())["deploymentMode"], mode)
            self.assertEqual(json.loads(app.read_bytes())["mcpServers"], {"keep": {}})
            self.assertEqual(profile.read_bytes(), original_profile)
            self.assertEqual((self.library / "_meta.json").read_bytes(), original_meta)
            self.assertEqual(login.read_bytes(), original_login)
            before = self.snapshot()
            code, output = self.switch(enabled)
            self.assertEqual(code, 0, output)
            self.assertEqual(self.snapshot(), before)

    def test_switch_dry_run_does_not_write_or_create_backups(self):
        with Server() as server:
            self.assertEqual(self.invoke(server.url)[0], 0)
        before = self.snapshot()
        code, output = self.switch(False, ["--dry-run"])
        self.assertEqual(code, 0, output)
        self.assertEqual(self.snapshot(), before)

    def test_existing_gateway_gets_domain_name_when_enabled_without_setup(self):
        self.existing()
        path = self.library / (OLD_ID + ".json")
        config = json.loads(path.read_bytes())
        config.update(inferenceGatewayBaseUrl="https://op.ai-gw.net", inferenceGatewayApiKey=TOKEN)
        self.write(path, config)
        code, output = self.switch(True)
        self.assertEqual(code, 0, output)
        self.assertEqual(json.loads(path.read_bytes())["deploymentDisplayName"], "op_ai_gw_net")
        self.assertIs(json.loads(path.read_bytes()).get("builtinBrowserEnabled"), True)
        meta = json.loads((self.library / "_meta.json").read_bytes())
        self.assertEqual(meta["entries"][0]["name"], "op_ai_gw_net")
        self.assertEqual(meta["entries"][1]["name"], "Other profile")

    def test_enabling_without_gateway_does_not_create_a_profile(self):
        before = self.snapshot()
        code, _ = self.switch(True)
        self.assertEqual(code, 1)
        self.assertEqual(self.snapshot(), before)

    def test_forced_or_bootstrapped_profile_is_not_silently_overridden(self):
        for change in ({"deploymentMode": "3p"}, {"bootstrapUrl": "https://org.example/bootstrap"},
                       {"disableDeploymentModeChooser": True}):
            with self.subTest(change=change):
                self.existing()
                path = self.library / (OLD_ID + ".json")
                config = json.loads(path.read_bytes())
                config.update(change)
                self.write(path, config)
                before = self.snapshot()
                code, _ = self.switch(False)
                self.assertEqual(code, 1)
                self.assertEqual(self.snapshot(), before)

    def test_switch_failure_rolls_back_profile_rename(self):
        self.existing()
        profile = self.library / (OLD_ID + ".json")
        config = json.loads(profile.read_bytes())
        config["inferenceGatewayBaseUrl"] = "https://gateway.example"
        self.write(profile, config)
        before = self.snapshot()
        replace = os.replace
        def fail_mode(source, target):
            if Path(target).name == "claude_desktop_config.json":
                raise OSError("synthetic failure")
            return replace(source, target)
        with patch.object(setup.os, "replace", side_effect=fail_mode):
            self.assertEqual(self.switch(True)[0], 1)
        self.assertEqual({k: v for k, v in self.snapshot().items()
                          if not k.startswith("home/.claude/backups/")}, before)

    def test_menu_switches_to_normal_account_without_token_prompt(self):
        with Server() as server:
            self.assertEqual(self.invoke(server.url)[0], 0)
        with patch("builtins.input", return_value="3"), \
                patch.object(setup.getpass, "getpass", side_effect=AssertionError("Token requested")), \
                contextlib.redirect_stdout(io.StringIO()):
            self.assertEqual(setup.main(self.options), 0)
        self.assertEqual(json.loads((self.library.parent / "claude_desktop_config.json").read_bytes())["deploymentMode"], "1p")

    def test_menu_updates_gateway_catalog_without_switching_account_mode(self):
        with Server() as server:
            code, output = self.invoke(server.url)
            self.assertEqual(code, 0, output)
            self.assertEqual(self.switch(False)[0], 0)
            app = self.library.parent / "claude_desktop_config.json"
            before_app = app.read_bytes()
            before_meta = (self.library / "_meta.json").read_bytes()
            server.payload = {"data": ROWS + [{"id": "claude-extra-model"}]}
            server.requests.clear()
            with patch("builtins.input", return_value="4"), \
                    patch.object(setup.getpass, "getpass", side_effect=AssertionError("Token requested")), \
                    contextlib.redirect_stdout(io.StringIO()):
                self.assertEqual(setup.main(self.options), 0)
        meta = json.loads(before_meta)
        profile = json.loads((self.library / (meta["appliedId"] + ".json")).read_bytes())
        self.assertIn("claude-extra-model", [m["name"] for m in profile["inferenceModels"]])
        self.assertEqual(app.read_bytes(), before_app)
        self.assertEqual((self.library / "_meta.json").read_bytes(), before_meta)
        self.assertTrue(all(h["Authorization"] == "Bearer " + TOKEN for _, _, h in server.requests))
        self.assertEqual([(m, p) for m, p, _ in server.requests],
                         [("GET", "/prefix/anthropic/v1/models"), ("GET", "/prefix/v1/models")])

    def test_update_action_dry_run_keeps_all_files(self):
        with Server() as server:
            self.assertEqual(self.invoke(server.url)[0], 0)
            before = self.snapshot()
            server.payload = {"data": ROWS + [{"id": "claude-extra-model"}]}
            with patch("builtins.input", side_effect=AssertionError("Unexpected prompt")), \
                    patch.object(setup.getpass, "getpass", side_effect=AssertionError("Token requested")), \
                    contextlib.redirect_stdout(io.StringIO()):
                self.assertEqual(setup.main(self.options + ["--update", "--dry-run"]), 0)
            self.assertEqual(self.snapshot(), before)


if __name__ == "__main__":
    unittest.main()
