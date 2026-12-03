// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package fsx

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

type env struct {
	root, backups string
}

func newEnv(t *testing.T) env {
	t.Helper()
	root := t.TempDir()
	return env{root: root, backups: filepath.Join(root, "backups")}
}

func (e env) opts() ApplyOptions {
	return ApplyOptions{
		BackupRoot: e.backups, Prefix: "gw-", StateName: "restore-info.json",
		Now: func() time.Time { return time.Date(2026, 12, 2, 10, 11, 12, 0, time.UTC) },
	}
}

func (e env) file(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(e.root, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func change(t *testing.T, p string, data string) Change {
	t.Helper()
	s, err := Read(p)
	if err != nil {
		t.Fatal(err)
	}
	return Change{Expected: s, Data: []byte(data)}
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

func TestApplyNoopCreatesNoBackup(t *testing.T) {
	e := newEnv(t)
	p := e.file(t, "a", "same")
	res, err := Apply([]Change{change(t, p, "same")}, e.opts())
	if err != nil || len(res.Changed) != 0 || res.BackupDir != "" {
		t.Fatalf("%+v %v", res, err)
	}
	if exists(e.backups) {
		t.Fatal("backup root created")
	}
}

func TestApplyDryRunWritesNothing(t *testing.T) {
	e := newEnv(t)
	p := e.file(t, "a", "old")
	o := e.opts()
	o.DryRun = true
	res, err := Apply([]Change{change(t, p, "new")}, o)
	if err != nil || len(res.Changed) != 1 || res.Changed[0] != p || res.BackupDir != "" {
		t.Fatalf("%+v %v", res, err)
	}
	if read(t, p) != "old" || exists(e.backups) {
		t.Fatal("dry run wrote")
	}
}

func TestApplyConcurrentEditAbortsBeforeAnyWrite(t *testing.T) {
	e := newEnv(t)
	a := e.file(t, "a", "a0")
	b := e.file(t, "b", "b0")
	ca, cb := change(t, a, "a1"), change(t, b, "b1")
	_ = os.WriteFile(b, []byte("foreign"), 0o600)
	_, err := Apply([]Change{ca, cb}, e.opts())
	if !errors.Is(err, ErrConcurrentEdit) {
		t.Fatalf("%v", err)
	}
	if read(t, a) != "a0" || read(t, b) != "foreign" || exists(e.backups) {
		t.Fatal("something was written")
	}
}

func TestApplyBackupContainsExactPreviousBytesPrivate(t *testing.T) {
	e := newEnv(t)
	a := e.file(t, "a", "a0\x00\xff")
	n := filepath.Join(e.root, "new")
	res, err := Apply([]Change{change(t, a, "a1"), change(t, n, "n1")}, e.opts())
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(e.backups, "gw-20261202-101112")
	if res.BackupDir != want || len(res.Changed) != 2 {
		t.Fatalf("%+v", res)
	}
	if read(t, filepath.Join(want, "a")) != "a0\x00\xff" || read(t, a) != "a1" || read(t, n) != "n1" {
		t.Fatal("contents")
	}
	if runtime.GOOS != "windows" {
		for _, p := range []string{want, filepath.Join(want, "a"), filepath.Join(want, "restore-info.json")} {
			st, _ := os.Stat(p)
			wantMode := os.FileMode(0o600)
			if st.IsDir() {
				wantMode = 0o700
			}
			if st.Mode().Perm() != wantMode {
				t.Fatalf("%s mode %v", p, st.Mode())
			}
		}
	}
	var state struct {
		CreatedAt string `json:"created_at"`
		Files     []struct {
			Path, Backup string
			Existed      bool
		}
	}
	raw := read(t, filepath.Join(want, "restore-info.json"))
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		t.Fatal(err)
	}
	if state.CreatedAt == "" || len(state.Files) != 2 || state.Files[0].Path != a || state.Files[0].Backup != "a" ||
		!state.Files[0].Existed || state.Files[1].Path != n || state.Files[1].Backup != "" || state.Files[1].Existed {
		t.Fatalf("%s", raw)
	}
	if !strings.Contains(raw, "\"path\"") || !strings.Contains(raw, "\"backup\"") || !strings.Contains(raw, "\"existed\"") {
		t.Fatalf("json keys: %s", raw)
	}
}

func TestApplyBackupDirSuffixWhenTaken(t *testing.T) {
	e := newEnv(t)
	a := e.file(t, "a", "0")
	if _, err := Apply([]Change{change(t, a, "1")}, e.opts()); err != nil {
		t.Fatal(err)
	}
	res, err := Apply([]Change{change(t, a, "2")}, e.opts())
	if err != nil || !strings.HasSuffix(res.BackupDir, "gw-20261202-101112-2") {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestApplyRollsBackOnPartialWriteFailure(t *testing.T) {
	e := newEnv(t)
	a := e.file(t, "a", "a0")
	b := e.file(t, "b", "b0")
	ca, cb := change(t, a, "a1"), change(t, b, "b1")
	beforeWrite = func(i int) {
		if i == 1 { // second target becomes a directory: the write fails
			_ = os.Remove(b)
			_ = os.Mkdir(b, 0o700)
		}
	}
	t.Cleanup(func() { beforeWrite = nil })
	res, err := Apply([]Change{ca, cb}, e.opts())
	if err == nil || res.RollbackIncomplete {
		t.Fatalf("%+v %v", res, err)
	}
	if read(t, a) != "a0" {
		t.Fatalf("not restored: %q", read(t, a))
	}
	if entries, _ := os.ReadDir(e.root); len(entries) != 3 { // a, b(dir), backups
		t.Fatalf("stray files: %v", entries)
	}
}

func TestApplyRollbackKeepsForeignChange(t *testing.T) {
	e := newEnv(t)
	a := e.file(t, "a", "a0")
	b := e.file(t, "b", "b0")
	beforeWrite = func(i int) {
		if i == 1 {
			_ = os.WriteFile(a, []byte("foreign"), 0o600)
			_ = os.Remove(b)
			_ = os.Mkdir(b, 0o700)
		}
	}
	t.Cleanup(func() { beforeWrite = nil })
	// i==1 hook makes the second write fail (target is now a directory)
	res, err := Apply([]Change{change(t, a, "a1"), change(t, b, "b1")}, e.opts())
	if err == nil || !res.RollbackIncomplete {
		t.Fatalf("%+v %v", res, err)
	}
	if read(t, a) != "foreign" {
		t.Fatalf("foreign change overwritten: %q", read(t, a))
	}
	if !strings.Contains(err.Error(), res.BackupDir) || res.BackupDir == "" {
		t.Fatalf("error must name backup dir: %v", err)
	}
}

func TestApplyFreshSetupFailureRemovesNewFiles(t *testing.T) {
	e := newEnv(t)
	n1 := filepath.Join(e.root, "n1")
	n2 := filepath.Join(e.root, "n2")
	c1, c2 := change(t, n1, "1"), change(t, n2, "2")
	beforeWrite = func(i int) {
		if i == 1 {
			_ = os.Mkdir(n2, 0o700)
		}
	}
	t.Cleanup(func() { beforeWrite = nil })
	res, err := Apply([]Change{c1, c2}, e.opts())
	if err == nil || res.RollbackIncomplete {
		t.Fatalf("%+v %v", res, err)
	}
	if exists(n1) {
		t.Fatal("new file not removed")
	}
}

func TestApplyRemoveIsBackedUpAndRolledBack(t *testing.T) {
	e := newEnv(t)
	a := e.file(t, "a", "keep me")
	n2 := filepath.Join(e.root, "n2")
	rm := Change{Remove: true, Expected: mustRead(t, a)}
	c2 := change(t, n2, "2")
	res, err := Apply([]Change{rm}, e.opts())
	if err != nil || exists(a) || len(res.Changed) != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	if read(t, filepath.Join(res.BackupDir, "a")) != "keep me" {
		t.Fatal("backup missing")
	}
	// rollback: restore the file, then fail on the second change
	_ = os.WriteFile(a, []byte("keep me"), 0o600)
	rm = Change{Remove: true, Expected: mustRead(t, a)}
	beforeWrite = func(i int) {
		if i == 1 {
			_ = os.Mkdir(n2, 0o700)
		}
	}
	t.Cleanup(func() { beforeWrite = nil })
	_, err = Apply([]Change{rm, c2}, e.opts())
	if err == nil {
		t.Fatal("expected failure")
	}
	if read(t, a) != "keep me" {
		t.Fatal("removed file not recreated")
	}
}

func TestApplyRemoveOfMissingFileIsNoop(t *testing.T) {
	e := newEnv(t)
	p := filepath.Join(e.root, "gone")
	res, err := Apply([]Change{{Remove: true, Expected: mustRead(t, p)}}, e.opts())
	if err != nil || len(res.Changed) != 0 || exists(e.backups) {
		t.Fatalf("%+v %v", res, err)
	}
}

func mustRead(t *testing.T, p string) Snapshot {
	t.Helper()
	s, err := Read(p)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestApplyRollsBackWriteThatFailsAfterRename(t *testing.T) {
	e := newEnv(t)
	a := e.file(t, "a", "a0")
	b := e.file(t, "b", "b0")
	afterRename = func(p string) error {
		if p == b {
			afterRename = nil // fail only once; rollback rewrites b
			return errors.New("injected")
		}
		return nil
	}
	t.Cleanup(func() { afterRename = nil })
	res, err := Apply([]Change{change(t, a, "a1"), change(t, b, "b1")}, e.opts())
	if err == nil || res.RollbackIncomplete {
		t.Fatalf("%+v %v", res, err)
	}
	if read(t, a) != "a0" || read(t, b) != "b0" {
		t.Fatalf("not restored: %q %q", read(t, a), read(t, b))
	}
}

func TestApplyForeignEditToPendingTargetAbortsAndIsKept(t *testing.T) {
	e := newEnv(t)
	a := e.file(t, "a", "a0")
	b := e.file(t, "b", "b0")
	c := e.file(t, "c", "c0")
	beforeWrite = func(i int) {
		if i == 0 {
			// runs before the first write; the check before write 1 sees it
			_ = os.WriteFile(b, []byte("foreign"), 0o600)
		}
	}
	t.Cleanup(func() { beforeWrite = nil })
	res, err := Apply([]Change{change(t, a, "a1"), change(t, b, "b1"), change(t, c, "c1")}, e.opts())
	if !errors.Is(err, ErrConcurrentEdit) || res.RollbackIncomplete {
		t.Fatalf("%+v %v", res, err)
	}
	if read(t, a) != "a0" || read(t, b) != "foreign" || read(t, c) != "c0" {
		t.Fatalf("%q %q %q", read(t, a), read(t, b), read(t, c))
	}
}

func TestApplyDetectsForeignEditAfterLastWrite(t *testing.T) {
	e := newEnv(t)
	a := e.file(t, "a", "a0")
	b := e.file(t, "b", "b0")
	afterRename = func(p string) error {
		if p == b {
			_ = os.WriteFile(a, []byte("foreign"), 0o600)
		}
		return nil
	}
	t.Cleanup(func() { afterRename = nil })
	res, err := Apply([]Change{change(t, a, "a1"), change(t, b, "b1")}, e.opts())
	if err == nil || !res.RollbackIncomplete {
		t.Fatalf("%+v %v", res, err)
	}
	if read(t, a) != "foreign" || read(t, b) != "b0" {
		t.Fatalf("%q %q", read(t, a), read(t, b))
	}
}

func TestApplyBeforeWriteSeesOrderAndItsErrorRollsBack(t *testing.T) {
	e := newEnv(t)
	a := e.file(t, "a", "a0")
	b := e.file(t, "b", "b0")
	o := e.opts()
	var seen []string
	o.BeforeWrite = func(p string) error {
		seen = append(seen, filepath.Base(p))
		if p == b {
			return errors.New("simulated")
		}
		return nil
	}
	res, err := Apply([]Change{change(t, a, "a1"), change(t, b, "b1")}, o)
	if err == nil || err.Error() != "simulated" || res.RollbackIncomplete {
		t.Fatalf("%+v %v", res, err)
	}
	if strings.Join(seen, ",") != "a,b" || read(t, a) != "a0" || read(t, b) != "b0" {
		t.Fatalf("seen %v a %q b %q", seen, read(t, a), read(t, b))
	}
}
