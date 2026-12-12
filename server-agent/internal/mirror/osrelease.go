// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mirror

import (
	"bufio"
	"io"
	"os"
	"strings"
)

// osReleasePaths are the os-release files in the order os-release(5) reads
// them: the first that exists is the host's.
var osReleasePaths = []string{"/etc/os-release", "/usr/lib/os-release"}

// DebianFamily reports whether this host is a Debian-family system (apt
// prefill runs only there): the ID or ID_LIKE of its os-release file names
// debian. A host without the file (Windows, macOS) is not.
func DebianFamily() bool { return debianFamilyFrom(osReleasePaths...) }

// debianFamilyFrom reads the first of paths that opens.
func debianFamilyFrom(paths ...string) bool {
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		debian := debianFamilyOSRelease(f)
		_ = f.Close()
		return debian
	}
	return false
}

// debianFamilyOSRelease reports whether the os-release text r has an ID or
// ID_LIKE value (quotes stripped, space-separated tokens) with the token
// debian.
func debianFamilyOSRelease(r io.Reader) bool {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		key, value, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		if !ok || (key != "ID" && key != "ID_LIKE") {
			continue
		}
		value = strings.Trim(strings.TrimSpace(value), `"'`)
		for _, tok := range strings.Fields(value) {
			if tok == "debian" {
				return true
			}
		}
	}
	return false
}
