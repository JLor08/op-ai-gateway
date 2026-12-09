// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package pkgfmt is the server agent's single place for the storage name
// rules and for inspecting package archives. It is stdlib only and mirrors
// the gateway's validators (routing.ValidStorageSegment and friends); both
// sides are pinned by identical test vectors.
package pkgfmt

import (
	"slices"
	"strings"
)

// Package kinds and archive formats.
const (
	KindBinary = "binary"
	KindModel  = "model"

	FormatZip   = "zip"
	FormatTarGz = "tar.gz"
)

// Package platforms of an op-package.json descriptor.
const (
	PlatformLinuxX8664   = "linux-x86_64"
	PlatformLinuxAarch64 = "linux-aarch64"
	PlatformDarwinArm64  = "darwin-arm64"
	PlatformWindowsX8664 = "windows-x86_64"
)

// Categories are the model categories of the catalog.
var Categories = []string{"chat", "embedding", "reranker", "image", "asr", "tts", "other"}

const (
	segmentMaxLen  = 128
	relPathMaxSegs = 8
	relPathMaxLen  = 512
)

// ValidSegment reports whether s is a safe name, version or path segment:
// [A-Za-z0-9._-]{1,128}, no leading dot (which also refuses "." and ".."), no
// trailing dot, and not a Windows reserved device name (CON, PRN, AUX, NUL,
// COM1-COM9, LPT1-LPT9, any case, with or without an extension).
func ValidSegment(s string) bool {
	if s == "" || len(s) > segmentMaxLen || s[0] == '.' || s[len(s)-1] == '.' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '_', c == '-':
		default:
			return false
		}
	}
	base, _, _ := strings.Cut(s, ".")
	return !reservedDeviceName(strings.ToUpper(base))
}

func reservedDeviceName(base string) bool {
	switch base {
	case "CON", "PRN", "AUX", "NUL":
		return true
	}
	if len(base) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) {
		return base[3] >= '1' && base[3] <= '9'
	}
	return false
}

// ValidRelPath reports whether p is a safe relative file path: 1 to 8 safe
// segments joined by "/", at most 512 bytes.
func ValidRelPath(p string) bool {
	if p == "" || len(p) > relPathMaxLen {
		return false
	}
	segs := strings.Split(p, "/")
	if len(segs) > relPathMaxSegs {
		return false
	}
	for _, seg := range segs {
		if !ValidSegment(seg) {
			return false
		}
	}
	return true
}

// ValidCategory reports whether c is one of Categories.
func ValidCategory(c string) bool { return slices.Contains(Categories, c) }

// ArchiveExt returns the file suffix of an archive format, "" for an unknown
// format.
func ArchiveExt(format string) string {
	switch format {
	case FormatZip:
		return ".zip"
	case FormatTarGz:
		return ".tar.gz"
	}
	return ""
}

// HasExeSuffix reports whether the last element of name ends in ".exe"
// (ASCII case-insensitive) after a non-empty stem. `/`, `\` and `:` separate
// elements, as Go's os/exec recognises them on Windows. It is the Windows
// executable-name rule: Windows runs a file by its name, not by a mode bit,
// and only ".exe" is accepted for installed binaries (no PATHEXT search, no
// cmd.exe for .bat/.cmd). The install record marks such a file executable on
// a Windows host, and the runtime permits an installed binary there only by
// such a name.
func HasExeSuffix(name string) bool {
	base := name[strings.LastIndexAny(name, `:\/`)+1:]
	const ext = ".exe"
	if len(base) <= len(ext) {
		return false
	}
	tail := base[len(base)-len(ext):]
	for i := 0; i < len(ext); i++ {
		c := tail[i]
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != ext[i] {
			return false
		}
	}
	return true
}
