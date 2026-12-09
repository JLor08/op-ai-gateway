// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func sampleSnapshot() []SnapshotEntry {
	return []SnapshotEntry{
		{Path: "bin", Type: EntryDir, Mode: 0o555},
		{Path: "bin/python", Type: EntrySymlink, Mode: 0o777, Link: "/usr/bin/python3"},
		{Path: "bin/run", Type: EntryFile, Mode: 0o555, Size: 3, SHA256: strings.Repeat("a", 64)},
	}
}

func TestSnapshotStoreRoundTrip(t *testing.T) {
	ledgerPath := filepath.Join(t.TempDir(), "state", "ledger.json")
	s := newSnapshotStore(ledgerPath)
	if want := filepath.Join(filepath.Dir(ledgerPath), "server-agent-install-snapshots"); s.dir != want {
		t.Fatalf("dir %s, want %s", s.dir, want)
	}
	snap := sampleSnapshot()
	must(t, s.write("job-1", snap))
	got, err := s.read("job-1", SnapshotDigest(snap))
	must(t, err)
	if SnapshotDigest(got) != SnapshotDigest(snap) || len(got) != len(snap) {
		t.Fatalf("read %+v", got)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(s.path("job-1"))
		must(t, err)
		di, err := os.Stat(s.dir)
		must(t, err)
		if fi.Mode().Perm() != 0o600 || di.Mode().Perm() != 0o700 {
			t.Fatalf("file %v dir %v", fi.Mode().Perm(), di.Mode().Perm())
		}
	}
	if _, err := s.read("job-1", strings.Repeat("0", 64)); err == nil {
		t.Fatal("a digest mismatch must refuse")
	}
	// Overwrite is atomic and leaves no temp behind.
	must(t, s.write("job-1", snap[:2]))
	ents, err := os.ReadDir(s.dir)
	must(t, err)
	if len(ents) != 1 {
		t.Fatalf("dir holds %d entries", len(ents))
	}
	must(t, s.remove("job-1"))
	must(t, s.remove("job-1")) // absent is not an error
}

func TestSnapshotStoreRefusesUnsafeJobIDs(t *testing.T) {
	s := newSnapshotStore(filepath.Join(t.TempDir(), "ledger.json"))
	for _, id := range []string{"", ".", "..", "../x", "a/b", `a\b`, ".hidden", "CON"} {
		if err := s.write(id, sampleSnapshot()); err == nil {
			t.Errorf("wrote snapshot for job id %q", id)
		}
	}
}

func TestSnapshotStoreRefusesMalformedFiles(t *testing.T) {
	s := newSnapshotStore(filepath.Join(t.TempDir(), "ledger.json"))
	must(t, os.MkdirAll(s.dir, 0o700))
	valid := sampleSnapshot()
	enc := func(doc any) []byte {
		raw, err := json.Marshal(doc)
		must(t, err)
		return raw
	}
	withEntries := func(es []SnapshotEntry) []byte {
		return enc(snapshotDoc{Version: 1, JobID: "j", Entries: es})
	}
	cases := map[string]struct {
		raw []byte
		es  []SnapshotEntry
	}{
		"other job":     {enc(snapshotDoc{Version: 1, JobID: "k", Entries: valid}), valid},
		"version 2":     {enc(snapshotDoc{Version: 2, JobID: "j", Entries: valid}), valid},
		"unknown field": {[]byte(`{"version":1,"job_id":"j","entries":[],"x":1}`), nil},
		"trailing data": {append(withEntries(valid), []byte(" {}")...), valid},
		"escaping path": {nil, []SnapshotEntry{{Path: "../x", Type: EntryDir, Mode: 0o555}}},
		"absolute path": {nil, []SnapshotEntry{{Path: "/x", Type: EntryDir, Mode: 0o555}}},
		"unclean path":  {nil, []SnapshotEntry{{Path: "a//b", Type: EntryDir, Mode: 0o555}}},
		"unknown type":  {nil, []SnapshotEntry{{Path: "a", Type: "fifo", Mode: 0o555}}},
		"bad sha":       {nil, []SnapshotEntry{{Path: "a", Type: EntryFile, Mode: 0o555, SHA256: "x"}}},
		"duplicate":     {nil, []SnapshotEntry{{Path: "a", Type: EntryDir, Mode: 0o555}, {Path: "a", Type: EntryDir, Mode: 0o555}}},
		"empty link":    {nil, []SnapshotEntry{{Path: "a", Type: EntrySymlink, Mode: 0o777}}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			raw := c.raw
			if raw == nil {
				raw = withEntries(c.es)
			}
			must(t, os.WriteFile(s.path("j"), raw, 0o600))
			if _, err := s.read("j", SnapshotDigest(c.es)); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestSnapshotStoreCleanup(t *testing.T) {
	s := newSnapshotStore(filepath.Join(t.TempDir(), "ledger.json"))
	must(t, s.write("keep", sampleSnapshot()))
	must(t, s.write("orphan", sampleSnapshot()))
	temp := filepath.Join(s.dir, ".keep.json.tmp-123")
	must(t, os.WriteFile(temp, []byte("x"), 0o600))
	foreign := filepath.Join(s.dir, "notes.txt")
	must(t, os.WriteFile(foreign, []byte("x"), 0o600))
	s.cleanup(map[string]struct{}{"keep": {}}, t.Logf)
	for p, want := range map[string]bool{s.path("keep"): true, s.path("orphan"): false, temp: false, foreign: true} {
		if _, err := os.Stat(p); (err == nil) != want {
			t.Errorf("%s: exists=%v, want %v", filepath.Base(p), err == nil, want)
		}
	}
}

func TestSnapshotStoreTightensLooseDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits")
	}
	s := newSnapshotStore(filepath.Join(t.TempDir(), "ledger.json"))
	must(t, os.MkdirAll(s.dir, 0o755))
	must(t, os.Chmod(s.dir, 0o777))
	must(t, s.write("job-1", sampleSnapshot()))
	di, err := os.Stat(s.dir)
	must(t, err)
	if di.Mode().Perm() != 0o700 {
		t.Fatalf("dir %v, want 0700", di.Mode().Perm())
	}
}

func TestSnapshotStoreRefusesSymlinkedDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	root := t.TempDir()
	s := newSnapshotStore(filepath.Join(root, "ledger.json"))
	elsewhere := filepath.Join(root, "elsewhere")
	must(t, os.MkdirAll(elsewhere, 0o755))
	must(t, os.Symlink(elsewhere, s.dir))
	if err := s.write("job-1", sampleSnapshot()); err == nil {
		t.Fatal("wrote through a symlinked snapshot dir")
	}
}
