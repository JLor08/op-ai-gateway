// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package pkgfmt

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
)

// DescriptorName is the package descriptor's file name at the archive root.
const DescriptorName = "op-package.json"

const (
	maxDescriptorBytes = 64 << 10
	maxEntrypoints     = 16
)

// CodeDescriptorInvalid refuses a malformed or inconsistent op-package.json.
const CodeDescriptorInvalid = "archive.descriptor_invalid"

// Descriptor is the content of op-package.json.
type Descriptor struct {
	Platform      string   `json:"platform"`
	InstallScript string   `json:"install_script,omitempty"`
	Entrypoints   []string `json:"entrypoints,omitempty"`
	Network       bool     `json:"network,omitempty"`
}

func descriptorErr(detail string) error {
	return archiveErr(CodeDescriptorInvalid, DescriptorName, detail)
}

// ParseDescriptor decodes and checks the shape of a descriptor: size, known
// fields only, platform, path syntax and entry point count. Rules that need
// the archive's entries live in CheckAgainst.
func ParseDescriptor(b []byte) (Descriptor, error) {
	if len(b) > maxDescriptorBytes {
		return Descriptor{}, descriptorErr("descriptor too large")
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var d Descriptor
	if err := dec.Decode(&d); err != nil {
		return Descriptor{}, descriptorErr("not a valid descriptor object")
	}
	if _, err := dec.Token(); err != io.EOF {
		return Descriptor{}, descriptorErr("trailing data after the descriptor")
	}
	switch d.Platform {
	case PlatformLinuxX8664, PlatformLinuxAarch64, PlatformDarwinArm64, PlatformWindowsX8664:
	case "":
		return Descriptor{}, descriptorErr("platform is required")
	default:
		return Descriptor{}, descriptorErr("unknown platform")
	}
	if d.InstallScript != "" {
		if d.Platform == PlatformWindowsX8664 {
			return Descriptor{}, descriptorErr("install_script is not supported on windows")
		}
		if !validDescriptorPath(d.InstallScript) {
			return Descriptor{}, descriptorErr("install_script is not a valid relative path")
		}
	}
	if len(d.Entrypoints) > maxEntrypoints {
		return Descriptor{}, descriptorErr("too many entrypoints")
	}
	if len(d.Entrypoints) == 0 && d.InstallScript != "" {
		return Descriptor{}, descriptorErr("an install_script needs at least one entrypoint")
	}
	for _, e := range d.Entrypoints {
		if !validDescriptorPath(e) {
			return Descriptor{}, descriptorErr("entrypoint is not a valid relative path")
		}
	}
	return d, nil
}

// ValidDescriptorPath reports whether p is acceptable as a descriptor's
// install_script or entry point: a clean archive entry name without a
// backslash (the WSL helper re-checks its --script and --entrypoint values
// with it).
func ValidDescriptorPath(p string) bool { return validDescriptorPath(p) }

// validDescriptorPath applies the archive name rules plus: relative, already
// clean (no empty or dot segment, no trailing slash), no backslash.
func validDescriptorPath(p string) bool {
	if p == "" || strings.ContainsRune(p, '\\') {
		return false
	}
	c, err := cleanName(p)
	return err == nil && c == p
}

// CheckAgainst checks the descriptor against the archive's entries: the
// install script must be a regular file; without a script every entry point
// must be an executable file (for windows, a .exe file counts as executable).
func (d Descriptor) CheckAgainst(entries []Entry) error {
	byPath := make(map[string]Entry, len(entries))
	for _, e := range entries {
		byPath[e.Path] = e
	}
	if d.InstallScript != "" {
		if e, ok := byPath[d.InstallScript]; !ok || e.Dir {
			return descriptorErr("install_script is not a file of the archive")
		}
		return nil
	}
	for _, p := range d.Entrypoints {
		if e, ok := byPath[p]; !ok || e.Dir || !(e.Executable || (d.Platform == PlatformWindowsX8664 && HasExeSuffix(e.Path))) {
			return descriptorErr("entrypoint is not an executable file of the archive")
		}
	}
	return nil
}

// HostPlatform maps GOOS/GOARCH to a descriptor platform, "" when unknown.
func HostPlatform(goos, goarch string) string {
	switch goos + "/" + goarch {
	case "linux/amd64":
		return PlatformLinuxX8664
	case "linux/arm64":
		return PlatformLinuxAarch64
	case "darwin/arm64":
		return PlatformDarwinArm64
	case "windows/amd64":
		return PlatformWindowsX8664
	}
	return ""
}

// capBuffer keeps at most max bytes and silently drops the rest.
type capBuffer struct {
	b   []byte
	max int
}

func (c *capBuffer) Write(p []byte) (int, error) {
	if room := c.max - len(c.b); room > 0 {
		c.b = append(c.b, p[:min(room, len(p))]...)
	}
	return len(p), nil
}
