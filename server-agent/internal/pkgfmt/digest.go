// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package pkgfmt

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
)

// FileDigest names one package file by its slash-separated path relative to
// the package root and the hex SHA-256 of its content.
type FileDigest struct {
	RelPath string
	SHA256  string
}

// PackageDigest is the hex SHA-256 over rel_path + "\x00" + sha256 + "\n" for
// every file, sorted by rel_path. The gateway computes the identical value
// from its catalog, so both sides agree on what a package contains. Duplicate
// rel paths are not expected; ties are ordered by SHA-256 so the result is
// still deterministic.
func PackageDigest(files []FileDigest) string {
	sorted := append([]FileDigest(nil), files...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].RelPath != sorted[j].RelPath {
			return sorted[i].RelPath < sorted[j].RelPath
		}
		return sorted[i].SHA256 < sorted[j].SHA256
	})
	h := sha256.New()
	for _, f := range sorted {
		h.Write([]byte(f.RelPath + "\x00" + f.SHA256 + "\n"))
	}
	return hex.EncodeToString(h.Sum(nil))
}
