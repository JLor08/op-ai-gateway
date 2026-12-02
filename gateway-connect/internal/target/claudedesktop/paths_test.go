// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package claudedesktop

import (
	"op-ai-gateway-connect/internal/target"
	"os"
	"path/filepath"
	"testing"
)

// pathEnv is an Env for path resolution with the given OS and variables.
func pathEnv(home, goos string, vars map[string]string) target.Env {
	return target.Env{Home: home, GOOS: goos, Getenv: func(k string) string { return vars[k] }}
}

func otherUserHome(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "Other User ü")
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertPath(t *testing.T, got, want string) {
	t.Helper()
	if got != want {
		t.Fatalf("library = %q, want %q", got, want)
	}
}

func TestMacOSUsesCurrentUsersHome(t *testing.T) {
	home := otherUserHome(t)
	assertPath(t, DefaultConfigLibrary(pathEnv(home, "darwin", nil)),
		filepath.Join(home, "Library", "Application Support", "Claude-3p", "configLibrary"))
}

func TestWindowsUsesLocalAppDataWithSpacesAndUnicode(t *testing.T) {
	home := otherUserHome(t)
	local := filepath.Join(home, "Local Daten")
	assertPath(t, DefaultConfigLibrary(pathEnv(home, "windows", map[string]string{"LOCALAPPDATA": local})),
		filepath.Join(local, "Claude-3p", "configLibrary"))
}

func TestWindowsWithoutEnvUsesCurrentUsersAppData(t *testing.T) {
	home := otherUserHome(t)
	assertPath(t, DefaultConfigLibrary(pathEnv(home, "windows", nil)),
		filepath.Join(home, "AppData", "Local", "Claude-3p", "configLibrary"))
	// A nil Getenv must not panic either.
	assertPath(t, DefaultConfigLibrary(target.Env{Home: home, GOOS: "windows"}),
		filepath.Join(home, "AppData", "Local", "Claude-3p", "configLibrary"))
}

func TestWindowsFindsLegacyLibraryButPrefersCurrentLibrary(t *testing.T) {
	home := otherUserHome(t)
	local, roaming := filepath.Join(home, "Local"), filepath.Join(home, "Roaming")
	env := pathEnv(home, "windows", map[string]string{"LOCALAPPDATA": local, "APPDATA": roaming})
	legacy := filepath.Join(roaming, "Claude-3p", "configLibrary")
	writeFile(t, filepath.Join(legacy, "_meta.json"), "{}")
	assertPath(t, DefaultConfigLibrary(env), legacy)
	current := filepath.Join(local, "Claude-3p", "configLibrary")
	writeFile(t, filepath.Join(current, "_meta.json"), "{}")
	assertPath(t, DefaultConfigLibrary(env), current)
}

func TestWindowsExistingLocalRootPreventsLegacyFallback(t *testing.T) {
	home := otherUserHome(t)
	local, roaming := filepath.Join(home, "Local"), filepath.Join(home, "Roaming")
	env := pathEnv(home, "windows", map[string]string{"LOCALAPPDATA": local, "APPDATA": roaming})
	writeFile(t, filepath.Join(roaming, "Claude-3p", "configLibrary", "_meta.json"), "{}")
	if err := os.MkdirAll(filepath.Join(local, "Claude-3p"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Desktop migrates Roaming only if the entire Local root is absent.
	assertPath(t, DefaultConfigLibrary(env), filepath.Join(local, "Claude-3p", "configLibrary"))
}

func TestExplicitUserDataOverrideIsExclusiveWithout3pSuffix(t *testing.T) {
	home := otherUserHome(t)
	override := filepath.Join(home, "Custom Claude")
	for _, goos := range []string{"darwin", "windows"} {
		t.Run(goos, func(t *testing.T) {
			env := pathEnv(home, goos, map[string]string{"CLAUDE_USER_DATA_DIR": override})
			assertPath(t, DefaultConfigLibrary(env), filepath.Join(override, "configLibrary"))
		})
	}
}

// Port of test_default_paths_follow_user_environment_and_literal_override.
func TestDefaultPathsFollowUserEnvironmentAndLiteralOverride(t *testing.T) {
	root := t.TempDir()
	assertPath(t, DefaultConfigLibrary(pathEnv(root, "darwin", nil)),
		filepath.Join(root, "Library", "Application Support", "Claude-3p", "configLibrary"))
	vars := map[string]string{"LOCALAPPDATA": filepath.Join(root, "Local"), "APPDATA": filepath.Join(root, "Roaming")}
	env := pathEnv(root, "windows", vars)
	assertPath(t, DefaultConfigLibrary(env), filepath.Join(root, "Local", "Claude-3p", "configLibrary"))
	writeFile(t, filepath.Join(root, "Roaming", "Claude-3p", "configLibrary", "_meta.json"), "{}")
	assertPath(t, DefaultConfigLibrary(env), filepath.Join(root, "Roaming", "Claude-3p", "configLibrary"))
	if err := os.MkdirAll(filepath.Join(root, "Local", "Claude-3p"), 0o700); err != nil {
		t.Fatal(err)
	}
	assertPath(t, DefaultConfigLibrary(env), filepath.Join(root, "Local", "Claude-3p", "configLibrary"))
	vars["CLAUDE_USER_DATA_DIR"] = filepath.Join(root, "literal custom")
	assertPath(t, DefaultConfigLibrary(env), filepath.Join(root, "literal custom", "configLibrary"))
}

func TestUserDataOverrideExpandsHome(t *testing.T) {
	home := otherUserHome(t)
	env := pathEnv(home, "darwin", map[string]string{"CLAUDE_USER_DATA_DIR": "~/Custom"})
	assertPath(t, DefaultConfigLibrary(env), filepath.Join(home, "Custom", "configLibrary"))
}

func TestUnsupportedPlatformHasNoDefault(t *testing.T) {
	assertPath(t, DefaultConfigLibrary(pathEnv(t.TempDir(), "linux", nil)), "")
}
