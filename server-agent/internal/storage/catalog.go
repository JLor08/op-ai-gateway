// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"op-ai-server-agent/internal/pkgfmt"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
)

// catalogEntry is the local manifest of one installed package, stored at
// .catalog/<id>.json inside its storage root. Files' rel_paths are relative to
// the package directory (see packageDir). Size and MTimeNS are recorded at
// finalize so a later phase can serve without re-hashing while both match.
type catalogEntry struct {
	ID            string          `json:"id"`
	Kind          string          `json:"kind"`
	Category      string          `json:"category,omitempty"`
	Name          string          `json:"name"`
	Version       string          `json:"version"`
	ArchiveFormat string          `json:"archive_format,omitempty"`
	Files         []catalogFile   `json:"files"`
	Entries       json.RawMessage `json:"entries,omitempty"`
	UnpackedBytes int64           `json:"unpacked_bytes,omitempty"`
}

type catalogFile struct {
	RelPath string `json:"rel_path"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256"`
	MTimeNS int64  `json:"mtime_ns"`
}

// catalogPath is the manifest path for a package id inside its root. The id is
// validated as a safe file name first.
func catalogPath(id string) (string, error) {
	if !validID(id) {
		return "", errors.New("storage: invalid package id")
	}
	return catalogDirName + "/" + id + ".json", nil
}

// writeCatalogEntry atomically writes the manifest of e into root (a temp file
// in .catalog renamed into place).
func writeCatalogEntry(root *os.Root, e catalogEntry) error {
	p, err := catalogPath(e.ID)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(e)
	if err != nil {
		return err
	}
	var rnd [6]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s/.%s.tmp-%s", catalogDirName, e.ID, hex.EncodeToString(rnd[:]))
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		_ = root.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = root.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = root.Remove(tmp)
		return err
	}
	if err := root.Rename(tmp, p); err != nil {
		_ = root.Remove(tmp)
		return err
	}
	// Make the rename durable. Directories cannot be fsynced on Windows;
	// there this is best effort.
	if d, err := root.Open(catalogDirName); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// readCatalogEntry reads one manifest; ok is false when it is absent.
func readCatalogEntry(root *os.Root, id string) (e catalogEntry, ok bool, err error) {
	p, err := catalogPath(id)
	if err != nil {
		return catalogEntry{}, false, err
	}
	raw, err := root.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return catalogEntry{}, false, nil
	}
	if err != nil {
		return catalogEntry{}, false, err
	}
	if err := json.Unmarshal(raw, &e); err != nil {
		return catalogEntry{}, false, err
	}
	if e.ID != id {
		return catalogEntry{}, false, errors.New("storage: manifest id mismatch")
	}
	return e, true, nil
}

// listCatalog returns every readable manifest of root, ordered by id.
// Unreadable or mismatching manifests are skipped.
func listCatalog(root *os.Root) []catalogEntry {
	d, err := root.Open(catalogDirName)
	if err != nil {
		return nil
	}
	names, _ := d.Readdirnames(-1)
	_ = d.Close()
	sort.Strings(names)
	var out []catalogEntry
	for _, n := range names {
		id, found := strings.CutSuffix(n, ".json")
		if !found {
			continue
		}
		e, ok, err := readCatalogEntry(root, id)
		if err != nil {
			warnBadManifest(id, err)
			continue
		}
		clearBadManifest(id)
		if !ok {
			continue
		}
		out = append(out, e)
	}
	return out
}

var (
	badManifestMu   sync.Mutex
	badManifestSeen = map[string]struct{}{}
)

// warnBadManifest logs an unreadable manifest once per id and process, so the
// periodic rescan does not repeat it.
func warnBadManifest(id string, err error) {
	badManifestMu.Lock()
	_, seen := badManifestSeen[id]
	badManifestSeen[id] = struct{}{}
	badManifestMu.Unlock()
	if !seen {
		slog.Warn("storage: skipping unreadable package manifest", "package", id, "error", err)
	}
}

// clearBadManifest forgets an id once its manifest reads again (or is gone),
// so a later breakage is logged again and the memory stays bounded.
func clearBadManifest(id string) {
	badManifestMu.Lock()
	delete(badManifestSeen, id)
	badManifestMu.Unlock()
}

// fileRels returns the root-relative path of every manifest file, or false
// when the package coordinates or any rel_path fail validation.
func (e catalogEntry) fileRels() (dir string, rels []string, ok bool) {
	_, dir, err := packageDir(e.Kind, e.Category, e.Name, e.Version)
	if err != nil {
		return "", nil, false
	}
	for _, f := range e.Files {
		if !pkgfmt.ValidRelPath(f.RelPath) {
			return "", nil, false
		}
		rels = append(rels, path.Join(dir, f.RelPath))
	}
	return dir, rels, true
}
