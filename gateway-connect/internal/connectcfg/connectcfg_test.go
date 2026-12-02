// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package connectcfg

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLocateExplicitMissingIsError(t *testing.T) {
	p := filepath.Join(t.TempDir(), "nope.json")
	_, found, err := Locate(p, "", "")
	if err == nil || found {
		t.Fatalf("want error, got found=%v err=%v", found, err)
	}
	if want := "Konfigurationsdatei nicht gefunden: " + p; err.Error() != want {
		t.Fatalf("got %q want %q", err.Error(), want)
	}
}

func TestLocateExplicitExists(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.json")
	writeFile(t, p, "{}")
	got, found, err := Locate(p, "", "")
	if err != nil || !found || got != p {
		t.Fatalf("got %q %v %v", got, found, err)
	}
}

func TestLocatePrefersExecutableDirOverCwd(t *testing.T) {
	exeDir, cwd := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(exeDir, FileName), "{}")
	writeFile(t, filepath.Join(cwd, FileName), "{}")
	exe := filepath.Join(exeDir, "gateway-connect")
	writeFile(t, exe, "x")
	got, found, err := Locate("", exe, cwd)
	if err != nil || !found {
		t.Fatalf("found=%v err=%v", found, err)
	}
	realDir, _ := filepath.EvalSymlinks(exeDir)
	if want := filepath.Join(realDir, FileName); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestLocateFollowsExecutableSymlink(t *testing.T) {
	dirA, dirB, cwd := t.TempDir(), t.TempDir(), t.TempDir()
	bin := filepath.Join(dirB, "gateway-connect")
	writeFile(t, bin, "x")
	writeFile(t, filepath.Join(dirB, FileName), "{}")
	link := filepath.Join(dirA, "gc")
	if err := os.Symlink(bin, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	got, found, err := Locate("", link, cwd)
	if err != nil || !found {
		t.Fatalf("found=%v err=%v", found, err)
	}
	wantDir, _ := filepath.EvalSymlinks(dirB)
	if want := filepath.Join(wantDir, FileName); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestLocateFallsBackToCwd(t *testing.T) {
	exeDir, cwd := t.TempDir(), t.TempDir()
	exe := filepath.Join(exeDir, "gateway-connect")
	writeFile(t, exe, "x")
	writeFile(t, filepath.Join(cwd, FileName), "{}")
	got, found, err := Locate("", exe, cwd)
	if err != nil || !found || got != filepath.Join(cwd, FileName) {
		t.Fatalf("got %q %v %v", got, found, err)
	}
}

func TestLocateNotFound(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "gateway-connect")
	writeFile(t, exe, "x")
	got, found, err := Locate("", exe, t.TempDir())
	if err != nil || found || got != "" {
		t.Fatalf("got %q %v %v", got, found, err)
	}
}

func loadString(t *testing.T, content string) (File, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), FileName)
	writeFile(t, p, content)
	return Load(p)
}

func TestLoadDefaultsAuthSchemeToBearer(t *testing.T) {
	f, err := loadString(t, `{"schema":1,"gateway_url":"https://gw.example","extra":true}`)
	if err != nil {
		t.Fatal(err)
	}
	if f.AuthScheme != "bearer" || f.GatewayURL != "https://gw.example" || f.Schema != 1 {
		t.Fatalf("got %+v", f)
	}
	f, err = loadString(t, `{"schema":1,"gateway_url":"https://gw.example","auth_scheme":"x-api-key"}`)
	if err != nil || f.AuthScheme != "x-api-key" {
		t.Fatalf("got %+v %v", f, err)
	}
}

func TestLoadRejectsUnknownSchemaEmptyURLAndBadScheme(t *testing.T) {
	cases := map[string]string{
		"schema 2":     `{"schema":2,"gateway_url":"https://gw.example"}`,
		"no schema":    `{"gateway_url":"https://gw.example"}`,
		"empty url":    `{"schema":1,"gateway_url":"  "}`,
		"bad scheme":   `{"schema":1,"gateway_url":"https://gw.example","auth_scheme":"basic"}`,
		"invalid json": `{`,
		"not object":   `[1]`,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := loadString(t, content); err == nil {
				t.Fatal("want error")
			}
		})
	}
}

func TestLoadRejectsOversizedAndMissingFile(t *testing.T) {
	big := `{"schema":1,"gateway_url":"https://gw.example","pad":"` + strings.Repeat("a", 64*1024) + `"}`
	if _, err := loadString(t, big); err == nil {
		t.Fatal("want size error")
	}
	if _, err := Load(filepath.Join(t.TempDir(), "missing.json")); err == nil {
		t.Fatal("want error")
	}
}

func TestResolveURLPrecedence(t *testing.T) {
	calls := 0
	ask := func() (string, error) { calls++; return " https://asked.example ", nil }
	f := &File{GatewayURL: "https://file.example"}

	if got, err := ResolveURL(" https://flag.example ", f, ask); err != nil || got != "https://flag.example" {
		t.Fatalf("flag: %q %v", got, err)
	}
	if got, err := ResolveURL("", f, ask); err != nil || got != "https://file.example" {
		t.Fatalf("file: %q %v", got, err)
	}
	if calls != 0 {
		t.Fatalf("ask called %d times too early", calls)
	}
	if got, err := ResolveURL("", nil, ask); err != nil || got != "https://asked.example" || calls != 1 {
		t.Fatalf("ask: %q %v calls=%d", got, err, calls)
	}
	boom := errors.New("abort")
	if _, err := ResolveURL("", &File{}, func() (string, error) { return "", boom }); !errors.Is(err, boom) {
		t.Fatalf("want ask error, got %v", err)
	}
}
