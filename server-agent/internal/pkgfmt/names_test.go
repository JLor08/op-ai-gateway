// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package pkgfmt

import (
	"strings"
	"testing"
)

// The vector tables below are the cross-module contract with the gateway's
// validators (routing.ValidStorageSegment / ValidStorageRelPath). They are
// copied verbatim from gateway/backend/internal/routing/storage_catalog_test.go;
// keep the BEGIN/END markers so a later diff can compare them.
func TestSegmentVectorsMatchGateway(t *testing.T) {
	// BEGIN STORAGE SEGMENT VECTORS
	vectors := []struct {
		in   string
		want bool
	}{
		{"llama.cpp", true},
		{"b6100-cuda", true},
		{"Q4_K_M", true},
		{strings.Repeat("a", 128), true},
		{"", false},
		{".", false},
		{"..", false},
		{".hidden", false},
		{"a/b", false},
		{`a\b`, false},
		{"con", false},
		{"NUL.txt", false},
		{"com7", false},
		{"trailing.", false},
		{strings.Repeat("a", 129), false},
		{"ä", false},
		{"aux.log", false},
		{"COM0", true},
		{"COM10", true},
		{"...", false},
		{"a b", false},
		{"Con", false},
	}
	// END STORAGE SEGMENT VECTORS
	for _, v := range vectors {
		if got := ValidSegment(v.in); got != v.want {
			t.Errorf("ValidSegment(%q) = %v, want %v", v.in, got, v.want)
		}
	}
}

func TestRelPathVectorsMatchGateway(t *testing.T) {
	// BEGIN STORAGE RELPATH VECTORS
	vectors := []struct {
		in   string
		want bool
	}{
		{"a/b/c.gguf", true},
		{"model.gguf", true},
		{"a/b/c/d/e/f/g/h", true},
		{strings.Repeat(strings.Repeat("a", 100)+"/", 5) + strings.Repeat("a", 7), true}, // 512 bytes
		{"", false},
		{"a//b", false},
		{"/a", false},
		{"a/", false},
		{"a/../b", false},
		{"a/b/c/d/e/f/g/h/i", false},
		{strings.Repeat(strings.Repeat("a", 100)+"/", 5) + strings.Repeat("a", 8), false}, // 513 bytes, length asserted below
		{"a/CON/b", false},
		{"a/b.", false},
	}
	// END STORAGE RELPATH VECTORS
	for _, v := range vectors {
		if got := ValidRelPath(v.in); got != v.want {
			t.Errorf("ValidRelPath(%q) = %v, want %v", v.in, got, v.want)
		}
	}
	if n := len(strings.Repeat(strings.Repeat("a", 100)+"/", 5) + strings.Repeat("a", 8)); n != 513 {
		t.Fatalf("over-long vector is %d bytes, want 513", n)
	}
}

func TestValidCategory(t *testing.T) {
	for _, c := range []string{"chat", "embedding", "reranker", "image", "asr", "tts", "other"} {
		if !ValidCategory(c) {
			t.Errorf("ValidCategory(%q) = false", c)
		}
	}
	for _, c := range []string{"", "Chat", "video", "chat/x", "other "} {
		if ValidCategory(c) {
			t.Errorf("ValidCategory(%q) = true", c)
		}
	}
}

func TestValidPackageID(t *testing.T) {
	vectors := []struct {
		in   string
		want bool
	}{
		{"abc-123", true},
		{"a", true},
		{strings.Repeat("a", 64), true},
		{strings.Repeat("a", 65), false},
		{"", false},
		{"ABC", false},
		{"a_b", false},
		{"a.b", false},
		{"a/b", false},
		{"a b", false},
		{"ä", false},
	}
	for _, v := range vectors {
		if got := ValidPackageID(v.in); got != v.want {
			t.Errorf("ValidPackageID(%q) = %v, want %v", v.in, got, v.want)
		}
	}
}

func TestArchiveExt(t *testing.T) {
	for in, want := range map[string]string{
		FormatZip: ".zip", FormatTarGz: ".tar.gz", "": "", "tar": "", "rar": "", "ZIP": "",
	} {
		if got := ArchiveExt(in); got != want {
			t.Errorf("ArchiveExt(%q) = %q, want %q", in, got, want)
		}
	}
}
