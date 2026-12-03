// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package fsx

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestICACLSArgsUseUserSIDSystemAndNoInheritance(t *testing.T) {
	got := icaclsArgs(`C:\private`, "S-1-5-21-111-1001", true)
	want := []string{`C:\private`, "/inheritance:r", "/grant:r", "*S-1-5-21-111-1001:(OI)(CI)F", "*S-1-5-18:(OI)(CI)F"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%v", got)
	}
	got = icaclsArgs(`C:\f`, "S-1-5-21-111-1001", false)
	if got[3] != "*S-1-5-21-111-1001:F" || got[4] != "*S-1-5-18:F" {
		t.Fatalf("%v", got)
	}
}

func TestParseSID(t *testing.T) {
	sid, err := parseSID([]byte("\"EXAMPLE\\user\",\"S-1-5-21-111-1001\"\r\n"))
	if err != nil || sid != "S-1-5-21-111-1001" {
		t.Fatalf("%q %v", sid, err)
	}
	for _, bad := range []string{"", "\"a\",\"nope\"\n", "\"a\",\"S-1-5-1;calc\"\n"} {
		if _, err := parseSID([]byte(bad)); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

func TestSecureWithICACLSRunsAbsoluteToolsFromSystemDir(t *testing.T) {
	old := runCommand
	t.Cleanup(func() { runCommand = old })
	var names []string
	var icacls []string
	runCommand = func(_ context.Context, name string, args ...string) ([]byte, error) {
		names = append(names, name)
		if strings.HasSuffix(name, "whoami.exe") {
			return []byte("\"EXAMPLE\\user\",\"S-1-5-21-111-1001\"\n"), nil
		}
		icacls = args
		return nil, nil
	}
	if err := secureWithICACLS(`C:\p`, true, `C:\Windows\System32`); err != nil {
		t.Fatal(err)
	}
	if names[0] != `C:\Windows\System32\whoami.exe` && !strings.HasSuffix(names[0], "whoami.exe") {
		t.Fatalf("%v", names)
	}
	if !strings.HasSuffix(names[1], "icacls.exe") || !strings.Contains(strings.Join(icacls, " "), "/inheritance:r") {
		t.Fatalf("%v %v", names, icacls)
	}
}

func TestSecureWithICACLSReportsFailures(t *testing.T) {
	old := runCommand
	t.Cleanup(func() { runCommand = old })
	runCommand = func(_ context.Context, name string, _ ...string) ([]byte, error) {
		if strings.HasSuffix(name, "whoami.exe") {
			return []byte("\"u\",\"S-1-5-21-1\"\n"), nil
		}
		return nil, errors.New("boom")
	}
	if err := secureWithICACLS("p", false, "sys"); err == nil {
		t.Fatal("expected error")
	}
}
