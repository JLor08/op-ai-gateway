// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package wslentry is the grammar of a WSL allowlist entry,
// wsl://<distro>/<absolute Linux path>, shared by every package that reads the
// agent's runtime_allowed_binaries / runtime_allowed_dirs or its
// install_wsl_roots / install_wsl_helpers: the config startup checks, the
// runtime policy, the binary inventory and the WSL install targets. It also
// holds the rules every agent call into a distro shares: the refused users,
// the helper-call argv and the reading of the running-distro list. It is a
// stdlib-only leaf package -- it imports nothing else from this module -- so
// config and install can use the rules without importing the runtime.
package wslentry

import (
	"regexp"
	"strings"
)

// UserRefused reports whether user may not run anything in a distro: empty,
// root by name, or root by UID ("0", "00", ...), which wsl.exe -u accepts as
// well. The one rule the runtime policy, every agent helper call, the WSL
// install targets and the config startup checks share, so no gateway-chosen
// argv or env and no agent call ever reaches a root process.
func UserRefused(user string) bool {
	return user == "" || user == "root" || isZeroUID(user)
}

// isZeroUID reports whether s is all ASCII digits and parses to 0 ("0", "00"):
// a numeric spelling of root.
func isZeroUID(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return strings.Trim(s, "0") == ""
}

// HelperArgs is the wsl.exe argv of an agent call into distro: the distro,
// always the configured user, "/" as the working directory, and the command
// through --exec, never a shell. Without --cd, wsl.exe starts the command in
// the translation of the caller's Windows working directory -- the agent's,
// which may have no mount in the distro at all (an operator may turn the
// drive mounts off) -- and fails or warns on stdout when it cannot; "/" needs
// no translation and exists in every distro.
func HelperArgs(user, distro string, command ...string) []string {
	return append([]string{"-d", distro, "-u", user, "--cd", "/", "--exec"}, command...)
}

// RunningArgs is the wsl.exe argv that lists the running distros, one name
// per line (ParseRunning). It addresses no distro, so it never starts the
// WSL VM: every agent check that must not boot it asks this first.
func RunningArgs() []string { return []string{"--list", "--running", "--quiet"} }

// ListArgs is the wsl.exe argv that lists the installed distros, one name
// per line (ParseRunning reads it too). Like RunningArgs it addresses no
// distro and never starts the WSL VM.
func ListArgs() []string { return []string{"--list", "--quiet"} }

// ParseRunning reads the output of wsl.exe --list --running --quiet (or
// --list --quiet, the same format): one name per line, returned lowercased
// (WSL distro names are case-insensitive).
// A wsl.exe that ignores WSL_UTF8 answers in UTF-16LE, which reads as
// NUL-interleaved bytes, so every NUL and the BOM (UTF-8 EF BB BF, or FF FE as
// UTF-16LE bytes) are dropped before splitting; CRs and blanks are trimmed per
// line.
func ParseRunning(out []byte) map[string]bool {
	up := map[string]bool{}
	clean := strings.NewReplacer("\x00", "", "\ufeff", "", "\xff\xfe", "").Replace(string(out))
	for _, line := range strings.Split(clean, "\n") {
		if name := strings.TrimSpace(line); name != "" {
			up[strings.ToLower(name)] = true
		}
	}
	return up
}

// Scheme prefixes an allowlist entry that names a binary (or a directory)
// inside a WSL2 distribution: wsl://<distro>/<absolute Linux path>, e.g.
// wsl://Ubuntu-24.04/home/ai/vllm-env/bin/vllm. The scheme is exactly
// lowercase; WSL:// or wsl:/ is not a WSL entry.
const Scheme = "wsl://"

// DistroPattern is what a WSL distribution name may look like: ASCII letters,
// digits, '.', '_' and '-', 1 to 64 characters, the first a letter or a digit.
// WSL's own names (Ubuntu-24.04, Debian, docker-desktop) fit, and nothing that
// could be read as an option (a leading '-' after wsl.exe -d), a path or a
// shell word does. The gateway's runtimeSpecWSLDistroPattern is the same rule.
var DistroPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ValidDistro reports whether name is an acceptable WSL distribution name
// (DistroPattern).
func ValidDistro(name string) bool {
	return DistroPattern.MatchString(name)
}

// Is reports whether entry carries the wsl:// scheme, well-formed or not. A
// native allowlist ignores every such entry, so a malformed one can never be
// misread as a native path.
func Is(entry string) bool {
	return strings.HasPrefix(entry, Scheme)
}

// Parse splits a well-formed wsl:// entry into its distro and Linux path. The
// distro is everything up to the first "/" after the scheme and must match
// DistroPattern; the Linux path is the rest INCLUDING that "/", with no NUL and
// no backslash, and is returned verbatim (no cleaning), exactly as a native
// entry is compared. ok is false for anything else.
func Parse(entry string) (distro, linuxPath string, ok bool) {
	if !Is(entry) {
		return "", "", false
	}
	rest := entry[len(Scheme):]
	i := strings.IndexByte(rest, '/')
	if i < 0 {
		return "", "", false
	}
	distro, linuxPath = rest[:i], rest[i:]
	if !ValidDistro(distro) || strings.ContainsAny(linuxPath, "\x00\\") {
		return "", "", false
	}
	return distro, linuxPath, true
}

// LooksLike reports whether entry is a failed attempt at a WSL entry: its
// lowercased form starts with "wsl:" but Parse rejects it. That covers a
// malformed wsl:// entry, a wrong-case WSL:// one, and a wsl:/ or wsl:x typo. It
// is the one look-alike rule shared by the fail-closed work_dir containment
// (the runtime policy) and the startup warnings in the config package.
func LooksLike(entry string) bool {
	if len(entry) < 4 || !strings.EqualFold(entry[:4], "wsl:") {
		return false
	}
	_, _, ok := Parse(entry)
	return !ok
}
