// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package claudedesktop

import (
	"errors"
	"io/fs"
	"op-ai-gateway-connect/internal/target"
	"os"
	"path/filepath"
	"strings"
)

func getenv(env target.Env, key string) string {
	if env.Getenv == nil {
		return ""
	}
	return env.Getenv(key)
}

// expandUser replaces a leading "~" with the user's home directory.
func expandUser(env target.Env, p string) string {
	if p == "~" {
		return env.Home
	}
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		return filepath.Join(env.Home, rest)
	}
	if rest, ok := strings.CutPrefix(p, `~\`); ok && env.GOOS == "windows" {
		return filepath.Join(env.Home, rest)
	}
	return p
}

// absolute expands "~" and makes p absolute without resolving symlinks.
func absolute(env target.Env, p string) string {
	p = expandUser(env, p)
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

func isFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}

// DefaultConfigLibrary locates this user's Claude Desktop profile library,
// including Windows' legacy Roaming location. It returns "" on platforms
// without a Desktop app.
func DefaultConfigLibrary(env target.Env) string {
	// Desktop uses this override directly: no Claude-3p suffix.
	if override := getenv(env, "CLAUDE_USER_DATA_DIR"); override != "" {
		return filepath.Join(expandUser(env, override), "configLibrary")
	}
	switch env.GOOS {
	case "windows":
		local := getenv(env, "LOCALAPPDATA")
		if local == "" {
			local = filepath.Join(env.Home, "AppData", "Local")
		}
		roaming := getenv(env, "APPDATA")
		if roaming == "" {
			roaming = filepath.Join(env.Home, "AppData", "Roaming")
		}
		current := filepath.Join(local, "Claude-3p", "configLibrary")
		legacy := filepath.Join(roaming, "Claude-3p", "configLibrary")
		// Desktop migrates Roaming only while the entire Local root is
		// absent, so an existing Local root wins even before its first
		// profile.
		if _, err := os.Stat(filepath.Dir(current)); err == nil {
			return current
		}
		for _, candidate := range []string{current, legacy} {
			if isFile(filepath.Join(candidate, "_meta.json")) {
				return candidate
			}
		}
		return current
	case "darwin":
		return filepath.Join(env.Home, "Library", "Application Support", "Claude-3p", "configLibrary")
	}
	return ""
}

// resolvePath resolves symlinks in the longest existing prefix of p, like
// Python's non-strict Path.resolve.
func resolvePath(p string) string {
	p = filepath.Clean(p)
	var rest []string
	for cur := p; ; {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(append([]string{resolved}, rest...)...)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return p
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		rest = append([]string{filepath.Base(cur)}, rest...)
		cur = parent
	}
}

// sameFileKey is the comparison key for "are these the same file", folding
// case because the default macOS and Windows file systems ignore it.
func sameFileKey(p string) string {
	return strings.ToLower(resolvePath(p))
}
