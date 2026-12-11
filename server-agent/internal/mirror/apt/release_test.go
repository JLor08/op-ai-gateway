// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package apt

import (
	"maps"
	"strings"
	"testing"
)

func TestParseReleaseClearsigned(t *testing.T) {
	fx := buildFixture(t, true)
	want := map[string]string{
		binDir + "/Packages.xz":       sha(fx.xz),
		binDir + "/Packages.gz":       sha(fx.gz),
		"main/i18n/Translation-en.gz": sha(fx.trans),
	}
	signed, err := parseRelease(fx.inRelease)
	if err != nil {
		t.Fatal(err)
	}
	if !signed.AcquireByHash {
		t.Error("AcquireByHash = false")
	}
	if !maps.Equal(signed.SHA256, want) {
		t.Errorf("SHA256 = %v, want %v", signed.SHA256, want)
	}
	plain, err := parseRelease(fx.release)
	if err != nil {
		t.Fatal(err)
	}
	if !plain.AcquireByHash || !maps.Equal(plain.SHA256, want) {
		t.Errorf("plain Release parses to %+v", plain)
	}
	unhashed, err := parseRelease(buildFixture(t, false).release)
	if err != nil || unhashed.AcquireByHash {
		t.Errorf("Release without Acquire-By-Hash: %+v, %v", unhashed, err)
	}
	if path, ok := signed.listedIn(binDir, sha(fx.xz)); !ok || path != binDir+"/Packages.xz" {
		t.Errorf("listedIn = %q, %v", path, ok)
	}
	if g := signed.groups; len(g) != 1 || g[0].dir != binDir || len(g[0].variants) != 2 || g[0].variants[0].name != "Packages.xz" {
		t.Errorf("Packages groups %+v", g)
	}
}

func TestStripClearsign(t *testing.T) {
	text, err := stripClearsign(clearsign([]byte("Origin: x\n-----x\n- y\nSHA256:\n")))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(text); got != "Origin: x\n-----x\n- y\nSHA256:\n" {
		t.Errorf("stripped %q", got)
	}
	if _, err := stripClearsign([]byte("-----BEGIN PGP SIGNED MESSAGE-----\nHash: SHA512\n\nOrigin: x\n")); err == nil {
		t.Error("a message without its signature parsed")
	}
	if _, err := parseRelease([]byte("Origin: x\n" + strings.Repeat("a", 1<<20+1) + "\n")); err == nil {
		t.Error("a line over 1 MiB parsed")
	}
}

func TestPackagesGroups(t *testing.T) {
	rel, err := parseRelease([]byte("SHA256:\n" +
		" " + strings.Repeat("1", 64) + " 1 main/binary-amd64/Packages\n" +
		" " + strings.Repeat("2", 64) + " 1 main/binary-amd64/Packages.bz2\n" +
		" " + strings.Repeat("3", 64) + " 1 main/binary-amd64/Packages.gz\n" +
		" " + strings.Repeat("4", 64) + " 1 main/debian-installer/binary-amd64/Packages.xz\n" +
		" " + strings.Repeat("5", 64) + " 1 main/binary-amd64/Release\n" +
		" " + strings.Repeat("6", 64) + " 1 main/source/Sources.xz\n" +
		" " + strings.Repeat("7", 64) + " 1 main/binary-amd64/Packages.zst\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(rel.groups) != 2 {
		t.Fatalf("groups %+v", rel.groups)
	}
	var names []string
	for _, v := range rel.groups[0].variants {
		names = append(names, v.name)
	}
	if rel.groups[0].dir != "main/binary-amd64" || strings.Join(names, ",") != "Packages.gz,Packages,Packages.bz2" {
		t.Errorf("group 0 %s %v", rel.groups[0].dir, names)
	}
	if rel.groups[1].dir != "main/debian-installer/binary-amd64" {
		t.Errorf("group 1 %s", rel.groups[1].dir)
	}
}
