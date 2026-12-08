// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"os"
	"testing"
)

func TestCatalogRoundTripAndIDValidation(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := root.Mkdir(catalogDirName, 0o700); err != nil {
		t.Fatal(err)
	}
	e := catalogEntry{ID: "pkg-1", Kind: "model", Category: "chat", Name: "q", Files: []catalogFile{{RelPath: "a.gguf", Size: 3, SHA256: "x", MTimeNS: 7}}}
	if err := writeCatalogEntry(root, e); err != nil {
		t.Fatal(err)
	}
	got, ok, err := readCatalogEntry(root, "pkg-1")
	if err != nil || !ok || got.Files[0].MTimeNS != 7 {
		t.Fatalf("read: %+v %v %v", got, ok, err)
	}
	if _, ok, _ := readCatalogEntry(root, "nope"); ok {
		t.Fatal("unknown id found")
	}
	for _, id := range []string{"../x", "a/b", "A", "", ".."} {
		if _, _, err := readCatalogEntry(root, id); err == nil {
			t.Errorf("id %q accepted", id)
		}
		if err := writeCatalogEntry(root, catalogEntry{ID: id}); err == nil {
			t.Errorf("write id %q accepted", id)
		}
	}
	// no temp files left behind
	d, _ := root.Open(catalogDirName)
	names, _ := d.Readdirnames(-1)
	d.Close()
	if len(names) != 1 {
		t.Fatalf("catalog dir: %v", names)
	}
}

func TestUnreadableManifestWarnMemoryClearsOnRecovery(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := root.Mkdir(catalogDirName, 0o700); err != nil {
		t.Fatal(err)
	}
	seen := func(id string) bool {
		badManifestMu.Lock()
		defer badManifestMu.Unlock()
		_, ok := badManifestSeen[id]
		return ok
	}
	if err := root.WriteFile(catalogDirName+"/bad-1.json", []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	listCatalog(root)
	if !seen("bad-1") {
		t.Fatal("unreadable manifest not remembered")
	}
	if err := writeCatalogEntry(root, catalogEntry{ID: "bad-1", Kind: "model", Category: "chat", Name: "q"}); err != nil {
		t.Fatal(err)
	}
	if got := listCatalog(root); len(got) != 1 || seen("bad-1") {
		t.Fatalf("recovered manifest still remembered (list %d)", len(got))
	}
}
