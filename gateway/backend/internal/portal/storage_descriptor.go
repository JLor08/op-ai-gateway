// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"path"
	"slices"
	"strings"
)

// The gateway cannot import the agent module, so it keeps its own mirror of
// the agent's op-package.json shape rules (server-agent/internal/pkgfmt,
// ParseDescriptor). Both are pinned by the same test vectors. The archive
// dependent rules (script is a file, entry points are executable) stay with
// the agent, which sees the archive.

const (
	maxDescriptorBytes       = 64 << 10
	maxDescriptorEntrypoints = 16
	maxDescriptorPathLen     = 4096
	maxDescriptorPathDepth   = 64
	descriptorPlatformWin    = "windows-x86_64"
)

var descriptorPlatforms = []string{"linux-x86_64", "linux-aarch64", "darwin-arm64", descriptorPlatformWin}

// storageDescriptor is the content of op-package.json as the catalog keeps it.
type storageDescriptor struct {
	Platform      string   `json:"platform"`
	InstallScript string   `json:"install_script,omitempty"`
	Entrypoints   []string `json:"entrypoints,omitempty"`
	Network       bool     `json:"network,omitempty"`
}

var errDescriptorInvalid = errors.New("storage: descriptor is invalid")

// parseStorageDescriptor decodes and checks the shape of a descriptor.
func parseStorageDescriptor(b []byte) (storageDescriptor, error) {
	if len(b) > maxDescriptorBytes {
		return storageDescriptor{}, errDescriptorInvalid
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var d storageDescriptor
	if err := dec.Decode(&d); err != nil {
		return storageDescriptor{}, errDescriptorInvalid
	}
	if _, err := dec.Token(); err != io.EOF {
		return storageDescriptor{}, errDescriptorInvalid
	}
	if !slices.Contains(descriptorPlatforms, d.Platform) {
		return storageDescriptor{}, errDescriptorInvalid
	}
	if d.InstallScript != "" {
		if d.Platform == descriptorPlatformWin || !validDescriptorPath(d.InstallScript) {
			return storageDescriptor{}, errDescriptorInvalid
		}
		if len(d.Entrypoints) == 0 {
			return storageDescriptor{}, errDescriptorInvalid
		}
	}
	if len(d.Entrypoints) > maxDescriptorEntrypoints {
		return storageDescriptor{}, errDescriptorInvalid
	}
	for _, e := range d.Entrypoints {
		if !validDescriptorPath(e) {
			return storageDescriptor{}, errDescriptorInvalid
		}
	}
	return d, nil
}

// validDescriptorPath mirrors pkgfmt's archive name rules plus: relative,
// already clean, no backslash.
func validDescriptorPath(p string) bool {
	if p == "" || len(p) > maxDescriptorPathLen || strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") {
		return false
	}
	for i := 0; i < len(p); i++ {
		if c := p[i]; c < 0x20 || c == 0x7f || c >= 0x80 {
			return false
		}
	}
	if strings.ContainsAny(p, "\\:<>\"|?*") {
		return false
	}
	segs := strings.Split(p, "/")
	if len(segs) > maxDescriptorPathDepth || slices.Contains(segs, "..") || path.Clean(p) != p {
		return false
	}
	for _, seg := range segs {
		if strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " ") || descriptorReservedName(strings.ToUpper(strings.SplitN(seg, ".", 2)[0])) {
			return false
		}
	}
	return true
}

// descriptorReservedName reports a Windows reserved device name.
func descriptorReservedName(base string) bool {
	switch base {
	case "CON", "PRN", "AUX", "NUL":
		return true
	}
	if len(base) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) {
		return base[3] >= '1' && base[3] <= '9'
	}
	return false
}
