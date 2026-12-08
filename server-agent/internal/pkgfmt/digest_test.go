// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package pkgfmt

import "testing"

// PackageDigestVector is the fixed test vector for PackageDigest. The gateway
// (Phase 4) must compute the same value from its catalog for the same two
// files: bin/a.txt = sha256("alpha"), lib/b.so = sha256("beta").
const (
	vectorShaAlpha      = "8ed3f6ad685b959ead7022518e1af76cd816f8e8ec7ccdda1ed4018e8f2223f8"
	vectorShaBeta       = "f44e64e75f3948e9f73f8dfa94721c4ce8cbb4f265c4790c702b2d41cfbf2753"
	PackageDigestVector = "d196e6830ffe1ee3f345922f282311cd5e61819891f00f6be3cb250fd29feab4"
)

func TestPackageDigestVector(t *testing.T) {
	files := []FileDigest{
		{RelPath: "lib/b.so", SHA256: vectorShaBeta},
		{RelPath: "bin/a.txt", SHA256: vectorShaAlpha},
	}
	if got := PackageDigest(files); got != PackageDigestVector {
		t.Fatalf("PackageDigest = %s, want %s", got, PackageDigestVector)
	}
	if files[0].RelPath != "lib/b.so" {
		t.Error("PackageDigest reordered its input")
	}
	if PackageDigest(nil) == PackageDigestVector {
		t.Error("empty digest equals the vector")
	}
}
