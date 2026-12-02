#!/usr/bin/env python3
"""Set up Claude Code in the terminal; Python 3.9+, Claude Code 2.1.242+.

Prompt for gateway URL/token, or reuse the active Desktop gateway profile with
--from-desktop. Only model-catalog GET requests are sent. No background service.
"""

import argparse
import math
from pathlib import Path
import sys

from setup_desktop_gateway import normalize_gateway_url, object_from_snapshot, prompt_token, snapshot_file
from update_desktop_gateway_models import SyncError, selected_config
from update_cli_gateway_models import common_arguments, prepare_output, run_safely, sync_settings, validate_secret


def run(args):
    credentials, seed, expected = None, None, {}
    if args.from_desktop:
        path, selection = selected_config(args.config, args.config_library)
        raw = snapshot_file(path)
        profile = object_from_snapshot(raw)
        if (profile.get("inferenceProvider") != "gateway"
                or profile.get("inferenceCredentialKind", "static") != "static"):
            raise SyncError("Das Desktop-Profil muss einen Gateway mit statischem Token verwenden.")
        credentials = (normalize_gateway_url(profile.get("inferenceGatewayBaseUrl")),
                       validate_secret(profile.get("inferenceGatewayApiKey")),
                       profile.get("inferenceGatewayAuthScheme", "bearer"))
        seed = profile.get("inferenceModels", [])
        expected[path] = raw
        if selection:
            expected[selection[0]] = selection[1]
    else:
        # Refuse malformed destinations before asking for credentials.
        object_from_snapshot(snapshot_file(Path(args.settings).expanduser().absolute()))
        base = normalize_gateway_url(input("Gateway-URL (Root oder Modell-API-URL): "))
        credentials = (base, prompt_token(), args.auth_scheme)
    return sync_settings(args, credentials, seed, expected, setup=True)


def main(argv=None):
    prepare_output()
    parser = argparse.ArgumentParser(description=__doc__)
    common_arguments(parser)
    parser.add_argument("--from-desktop", action="store_true", help="URL, Token und Modellnamen aus Desktop übernehmen")
    parser.add_argument("--config", help="Explizites Desktop-Profil (nur mit --from-desktop)")
    parser.add_argument("--config-library", help="Desktop-Profilbibliothek (nur mit --from-desktop)")
    parser.add_argument("--auth-scheme", choices=("bearer", "x-api-key"), default="bearer")
    args = parser.parse_args(argv)
    if not math.isfinite(args.timeout) or args.timeout <= 0:
        parser.error("--timeout muss positiv und endlich sein")
    if (args.config or args.config_library) and not args.from_desktop:
        parser.error("--config/--config-library erfordern --from-desktop")
    return run_safely(lambda: run(args))


if __name__ == "__main__":
    sys.exit(main())
