// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package forward

import (
	"context"
	"log/slog"
	"op-ai-server-agent/internal/mirror/clientcfg"
	"path/filepath"
	"slices"
	"time"
)

// Cleanup undoes an earlier mirror client for an agent whose mirror_client
// is off (spec 5.5: on disabling, the agent removes only the files that
// carry its marker). Without a client the gateway sends no mirror section,
// so nothing else would remove them, and pip and uv would keep pointing at
// a forwarder that no longer listens.
//
// It removes the native pip.conf and uv.toml below home ("" = none, as on
// Windows) at once, by marker (clientcfg.RemoveManaged: a user's file
// stays), then runs a removal pass over the WSL distros every minute: a
// running distro whose helper lists mirror_config gets mirror-config
// {"remove":true}; one whose helper lacks it never got mirror files. A
// stopped distro is never started; it is addressed at a pass after it runs.
// Cleanup returns when every distro was handled or ctx ends. The mirror
// environment needs no cleanup: without a client there is none.
func Cleanup(ctx context.Context, home string, wsl []HelperCaller) {
	t := time.NewTicker(wslPassInterval)
	defer t.Stop()
	cleanup(ctx, home, wsl, t.C)
}

func cleanup(ctx context.Context, home string, wsl []HelperCaller, tick <-chan time.Time) {
	if home != "" {
		for _, name := range []string{filepath.Join("pip", "pip.conf"), filepath.Join("uv", "uv.toml")} {
			path := filepath.Join(home, ".config", name)
			if managed, err := clientcfg.IsManagedFile(path); err != nil || !managed {
				continue
			}
			if st, err := clientcfg.RemoveManaged(path); err != nil {
				slog.Warn("mirror client off: removing the client config failed", "file", filepath.Base(path), "error", err)
			} else if st == clientcfg.StateRemoved {
				slog.Info("mirror client off: removed the client config the agent wrote", "file", filepath.Base(path))
			}
		}
	}
	pending := slices.Clone(wsl)
	for {
		pending = slices.DeleteFunc(pending, func(h HelperCaller) bool { return wslCleanupDone(ctx, h) })
		if len(pending) == 0 {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-tick:
		}
	}
}

// wslCleanupDone runs one removal attempt in a distro and reports whether
// the distro is handled: removed, or its helper has no mirror_config. A
// stopped distro, an unreachable helper or a failed removal is retried at
// the next pass.
func wslCleanupDone(ctx context.Context, h HelperCaller) bool {
	if ctx.Err() != nil || !call(ctx, h.Running) {
		return false
	}
	fctx, cancel := context.WithTimeout(ctx, wslCallTimeout)
	features, err := h.Features(fctx)
	cancel()
	if err != nil {
		return false
	}
	if !slices.Contains(features, featureMirrorConfig) {
		return true
	}
	mctx, cancel := context.WithTimeout(ctx, wslCallTimeout)
	_, _, err = h.MirrorConfig(mctx, mirrorConfigHeader{Remove: true})
	cancel()
	if err != nil {
		slog.Warn("mirror client off: WSL mirror-config remove failed", "distro", h.Distro(), "error", err)
		return false
	}
	return true
}
