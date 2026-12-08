// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"strings"
	"testing"
)

// The vector tables below are the cross-module contract with the server
// agent's own validators (storage names, versions and relative paths are
// validated at the gateway AND in the agent). Copy the BEGIN/END blocks
// verbatim into the agent's tests; do not edit one side alone.

func TestValidStorageSegmentVectors(t *testing.T) {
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
		if got := ValidStorageSegment(v.in); got != v.want {
			t.Errorf("ValidStorageSegment(%q) = %v, want %v", v.in, got, v.want)
		}
	}
}

func TestValidStorageRelPathVectors(t *testing.T) {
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
		// A binary's archive file name <version><ext> is one segment of at
		// most 128 bytes (the version cap leaves room for the suffix).
		{strings.Repeat("v", 124) + ".zip", true},
		{strings.Repeat("v", 125) + ".zip", false},
		{strings.Repeat("v", 121) + ".tar.gz", true},
		{strings.Repeat("v", 122) + ".tar.gz", false},
	}
	// END STORAGE RELPATH VECTORS
	for _, v := range vectors {
		if got := ValidStorageRelPath(v.in); got != v.want {
			t.Errorf("ValidStorageRelPath(%q) = %v, want %v", v.in, got, v.want)
		}
	}
	if n := len(strings.Repeat(strings.Repeat("a", 100)+"/", 5) + strings.Repeat("a", 8)); n != 513 {
		t.Fatalf("over-long vector is %d bytes, want 513", n)
	}
}

func TestValidStorageCategory(t *testing.T) {
	for _, c := range []string{"chat", "embedding", "reranker", "image", "asr", "tts", "other"} {
		if !ValidStorageCategory(c) {
			t.Errorf("category %q refused", c)
		}
	}
	for _, c := range []string{"", "Chat", "video", "chat/x", " chat"} {
		if ValidStorageCategory(c) {
			t.Errorf("category %q accepted", c)
		}
	}
}

// TestStorageModelCategoriesMirrorModelRole keeps the catalog categories and
// routing.ModelRole in step.
func TestStorageModelCategoriesMirrorModelRole(t *testing.T) {
	roles := []ModelRole{RoleChat, RoleEmbedding, RoleReranker, RoleImage, RoleASR, RoleTTS, RoleOther}
	if len(roles) != len(StorageModelCategories) {
		t.Fatalf("categories = %v, roles = %v", StorageModelCategories, roles)
	}
	for _, r := range roles {
		if !ValidStorageCategory(string(r)) {
			t.Errorf("role %q is not a storage category", r)
		}
	}
}
