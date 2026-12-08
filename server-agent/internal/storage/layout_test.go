// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import "testing"

func TestPackageDirRefusesUnsafeSegments(t *testing.T) {
	bad := []struct{ kind, cat, name, ver string }{
		{"binary", "", "..", "v1"},
		{"binary", "", "a/b", "v1"},
		{"binary", "", "llama", "../x"},
		{"binary", "", "llama", ""},
		{"binary", "", "CON", "v1"},
		{"binary", "", ".hidden", "v1"},
		{"model", "bogus", "qwen3", ""},
		{"model", "chat", "a\\b", ""},
		{"model", "chat", "", ""},
		{"other", "chat", "x", "v1"},
	}
	for _, c := range bad {
		if _, _, err := packageDir(c.kind, c.cat, c.name, c.ver); err == nil {
			t.Errorf("packageDir(%q,%q,%q,%q) accepted", c.kind, c.cat, c.name, c.ver)
		}
	}
}

func TestPackageDirLayout(t *testing.T) {
	root, rel, err := packageDir("binary", "", "llama.cpp", "b6100")
	if err != nil || root != "binaries" || rel != "llama.cpp" {
		t.Fatalf("binary: %q %q %v", root, rel, err)
	}
	f, err := archiveFileName("b6100", "zip")
	if err != nil || rel+"/"+f != "llama.cpp/b6100.zip" {
		t.Fatalf("archive: %q %v", f, err)
	}
	if f, _ := archiveFileName("b6100", "tar.gz"); f != "b6100.tar.gz" {
		t.Fatalf("tar.gz: %q", f)
	}
	if _, err := archiveFileName("b6100", "rar"); err == nil {
		t.Fatal("unknown format accepted")
	}
	root, rel, err = packageDir("model", "chat", "qwen3", "")
	if err != nil || root != "models" || rel != "chat/qwen3" {
		t.Fatalf("model: %q %q %v", root, rel, err)
	}
}
