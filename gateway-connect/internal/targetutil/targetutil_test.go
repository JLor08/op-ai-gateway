// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package targetutil

import (
	"encoding/json"
	"errors"
	"io/fs"
	"op-ai-gateway-connect/internal/jsonobj"
	"op-ai-gateway-connect/internal/target"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestTruthyMirrorsPython(t *testing.T) {
	for _, c := range []struct {
		v    any
		want bool
	}{
		{nil, false},
		{false, false},
		{true, true},
		{"", false},
		{"0", true},
		{json.Number("0"), false},
		{json.Number("0.0"), false},
		{json.Number("-0"), false},
		{json.Number("0e5"), false},
		{json.Number("0.0e10"), false},
		{json.Number("-0.0E-3"), false},
		{json.Number("1e-400"), true},
		{json.Number("1"), true},
		{json.Number("-2.5"), true},
		{&jsonobj.Object{}, false},
		{map[string]any{}, false},
		{map[string]any{"a": nil}, true},
		{[]any{}, false},
		{[]any{nil}, true},
	} {
		if got := Truthy(c.v); got != c.want {
			t.Errorf("Truthy(%#v) = %v, want %v", c.v, got, c.want)
		}
	}
	o := &jsonobj.Object{}
	o.Set("k", nil)
	if !Truthy(o) {
		t.Error("non-empty object is falsy")
	}
}

func TestExpandUserAndAbsolute(t *testing.T) {
	home := filepath.Join(t.TempDir(), "Other User ü")
	env := target.Env{Home: home, GOOS: "linux"}
	for in, want := range map[string]string{
		"~":       home,
		"~/a b/c": filepath.Join(home, "a b", "c"),
		"~other":  "~other",
		"/abs":    "/abs",
	} {
		if got := ExpandUser(env, in); got != want {
			t.Errorf("ExpandUser(%q) = %q, want %q", in, got, want)
		}
	}
	if got := ExpandUser(env, `~\x`); got != `~\x` {
		t.Errorf("backslash expanded off Windows: %q", got)
	}
	env.GOOS = "windows"
	if got := ExpandUser(env, `~\x`); got != filepath.Join(home, "x") {
		t.Errorf("Windows backslash: %q", got)
	}
	if got := Absolute(env, "rel"); !filepath.IsAbs(got) || filepath.Base(got) != "rel" {
		t.Errorf("Absolute(rel) = %q", got)
	}
	if got := Absolute(env, "~/x"); got != filepath.Join(home, "x") {
		t.Errorf("Absolute(~/x) = %q", got)
	}
}

func TestGetenvToleratesMissingFunction(t *testing.T) {
	if Getenv(target.Env{}, "X") != "" {
		t.Fatal("nil Getenv")
	}
	if Getenv(target.Env{Getenv: func(k string) string { return k + "!" }}, "X") != "X!" {
		t.Fatal("Getenv not used")
	}
}

func TestSnapshotRefusesSymlinksAndObjectOfIsStrict(t *testing.T) {
	dir := t.TempDir()
	missing, err := Snapshot(filepath.Join(dir, "missing.json"))
	if err != nil || missing.Exists {
		t.Fatalf("missing: %+v %v", missing, err)
	}
	if o, err := ObjectOf(missing); err != nil || o.Len() != 0 {
		t.Fatalf("missing file is not an empty object: %v", err)
	}
	for content, want := range map[string]string{
		"\xef\xbb\xbf{}": "Ungültiges JSON", "[1]": "kein JSON-Objekt", "{} x": "Ungültiges JSON",
	} {
		p := filepath.Join(dir, "f.json")
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		s, err := Snapshot(p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ObjectOf(s); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err %v want %q", content, err, want)
		}
	}
	if runtime.GOOS == "windows" {
		return
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(filepath.Join(dir, "f.json"), link); err != nil {
		t.Fatal(err)
	}
	if !IsSymlink(link) {
		t.Fatal("IsSymlink")
	}
	if _, err := Snapshot(link); err == nil || !strings.Contains(err.Error(), "symbolischen Links") {
		t.Fatalf("symlink: %v", err)
	}
}

func TestTranslateMapsOnlyFileSystemErrors(t *testing.T) {
	denied := &fs.PathError{Op: "open", Path: "/secret/path", Err: fs.ErrPermission}
	other := &os.LinkError{Op: "rename", Old: "/a", New: "/b", Err: errors.New("busy")}
	plain := Fail("Eigene Meldung.")
	if err := Translate(denied, "P", "G"); err.Error() != "P" || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("permission: %v", err)
	}
	if err := Translate(other, "P", "G"); err.Error() != "G" || !errors.As(err, new(*os.LinkError)) {
		t.Fatalf("generic: %v", err)
	}
	if err := Translate(&os.SyscallError{Syscall: "fsync", Err: errors.New("x")}, "P", "G"); err.Error() != "G" {
		t.Fatalf("syscall: %v", err)
	}
	if Translate(plain, "P", "G") != plain || Translate(nil, "P", "G") != nil {
		t.Fatal("non-fs errors must pass through")
	}
}

func TestGet(t *testing.T) {
	o := &jsonobj.Object{}
	o.Set("a", "b")
	if Get(o, "a") != "b" || Get(o, "x") != nil {
		t.Fatal("Get")
	}
}

func TestJoinDetail(t *testing.T) {
	for want, parts := range map[string][]string{
		"":                    nil,
		"a":                   {"a", ""},
		"b":                   {"", "b"},
		"gw, Codex-CLI 1.2.3": {"gw", "Codex-CLI 1.2.3"},
	} {
		if got := JoinDetail(parts...); got != want {
			t.Errorf("JoinDetail(%q) = %q, want %q", parts, got, want)
		}
	}
}
