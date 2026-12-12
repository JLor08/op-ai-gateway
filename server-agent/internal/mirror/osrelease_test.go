// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mirror

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDebianFamilyOSRelease(t *testing.T) {
	for _, c := range []struct {
		name, text string
		want       bool
	}{
		{"debian", "PRETTY_NAME=\"Debian GNU/Linux 12 (bookworm)\"\nID=debian\nVERSION_CODENAME=bookworm\n", true},
		{"ubuntu", "NAME=\"Ubuntu\"\nID=ubuntu\nID_LIKE=debian\n", true},
		{"quoted list", "ID=pop\nID_LIKE=\"ubuntu debian\"\n", true},
		{"single quotes", "ID='linuxmint'\nID_LIKE='ubuntu debian'\n", true},
		{"fedora", "ID=fedora\nVERSION_ID=41\n", false},
		{"rhel family", "ID=\"rocky\"\nID_LIKE=\"rhel centos fedora\"\n", false},
		{"substring is no token", "ID=debianish\nID_LIKE=\"notdebian\"\n", false},
		{"other key", "VARIANT=debian\nID=arch\n", false},
		{"comment", "# ID=debian\nID=alpine\n", false},
		{"empty", "", false},
	} {
		if got := debianFamilyOSRelease(strings.NewReader(c.text)); got != c.want {
			t.Errorf("%s: debianFamilyOSRelease = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestDebianFamilyFromFiles(t *testing.T) {
	dir := t.TempDir()
	etc, usr := filepath.Join(dir, "etc-os-release"), filepath.Join(dir, "usr-os-release")
	if debianFamilyFrom(etc, usr) {
		t.Fatal("no file: Debian family")
	}
	if err := os.WriteFile(usr, []byte("ID=debian\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !debianFamilyFrom(etc, usr) {
		t.Fatal("the fallback file is not read")
	}
	if err := os.WriteFile(etc, []byte("ID=fedora\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if debianFamilyFrom(etc, usr) {
		t.Fatal("the first file does not win")
	}
}
