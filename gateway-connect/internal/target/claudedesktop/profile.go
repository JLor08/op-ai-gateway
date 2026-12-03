// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package claudedesktop

import (
	"op-ai-gateway-connect/internal/claudecat"
	"op-ai-gateway-connect/internal/fsx"
	"op-ai-gateway-connect/internal/gatewayapi"
	"op-ai-gateway-connect/internal/target"
	"op-ai-gateway-connect/internal/targetutil"
)

// Profile is the static gateway connection stored in a Desktop profile,
// for clients that reuse it (Claude Code's setup --from-desktop).
type Profile struct {
	// Root is the normalised Claude root (gwurl.ClaudeRoot).
	Root   string
	Token  string
	Scheme gatewayapi.AuthScheme
	// Models are the profile's inferenceModels (labels to carry over).
	Models []claudecat.Model
	// Sources are the files the profile was read from: the profile and,
	// when it was selected through the library, _meta.json. A caller
	// writing elsewhere checks them for concurrent edits and identity.
	Sources []fsx.Snapshot
}

// ReadActiveProfile reads the explicit profile file config, or else the
// applied profile of library ("" = this user's default library), and
// returns its gateway connection. It never writes. Port of the --from-desktop
// branch of the reference's setup_cli_gateway.py.
func ReadActiveProfile(env target.Env, library, config string) (Profile, error) {
	path, selection, err := selectedConfig(env, config, library)
	if err != nil {
		return Profile{}, err
	}
	snap, err := targetutil.Snapshot(path)
	if err != nil {
		return Profile{}, err
	}
	if !snap.Exists {
		return Profile{}, targetutil.Fail(msgConfigMissing + path)
	}
	profile, err := targetutil.ObjectOf(snap)
	if err != nil {
		return Profile{}, err
	}
	kind, hasKind := profile.Get("inferenceCredentialKind")
	if targetutil.Get(profile, "inferenceProvider") != "gateway" || hasKind && kind != "static" {
		return Profile{}, targetutil.Fail("Das Desktop-Profil muss einen Gateway mit statischem Token verwenden.")
	}
	root, token, scheme, err := gatewayCredentials(profile)
	if err != nil {
		return Profile{}, err
	}
	models, _, err := existingModels(profile)
	if err != nil {
		return Profile{}, err
	}
	p := Profile{Root: root, Token: token, Scheme: scheme, Models: models, Sources: []fsx.Snapshot{snap}}
	if selection != nil {
		p.Sources = append(p.Sources, *selection)
	}
	return p, nil
}
