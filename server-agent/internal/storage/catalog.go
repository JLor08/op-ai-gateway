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
	// Descriptor is the archive's op-package.json, when it has one.
	Descriptor *pkgfmt.Descriptor `json:"descriptor,omitempty"`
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

// writeCatalogEntry atomically writes the manifest of e into root.
func writeCatalogEntry(root *os.Root, e catalogEntry) error {
	p, err := catalogPath(e.ID)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(e)
	if err != nil {
		return err
	}
	return writeFileAtomic(root, catalogDirName, path.Base(p), raw)
}

// writeFileAtomic writes raw to dir/name inside root through a dot-temp file
// in dir that is fsynced and renamed into place, then fsyncs dir (best effort:
// directories cannot be fsynced on Windows).
func writeFileAtomic(root *os.Root, dir, name string, raw []byte) error {
	var rnd [6]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s/.%s.tmp-%s", dir, name, hex.EncodeToString(rnd[:]))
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
	if err := root.Rename(tmp, dir+"/"+name); err != nil {
		_ = root.Remove(tmp)
		return err
	}
	if d, err := root.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

var errManifestIDMismatch = errors.New("storage: manifest id mismatch")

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
		return catalogEntry{}, false, errManifestIDMismatch
	}
	return e, true, nil
}

// listCatalog returns every readable manifest of root, ordered by id.
// Unreadable or mismatching manifests are skipped (and logged once while they
// stay unreadable).
func listCatalog(root *os.Root) []catalogEntry {
	d, err := root.Open(catalogDirName)
	if err != nil {
		return nil
	}
	names, _ := d.Readdirnames(-1)
	_ = d.Close()
	sort.Strings(names)
	var out []catalogEntry
	bad := map[string]error{}
	for _, n := range names {
		id, found := strings.CutSuffix(n, ".json")
		if !found {
			continue
		}
		e, ok, err := readCatalogEntry(root, id)
		if err != nil {
			bad[id] = err
			continue
		}
		if !ok {
			continue
		}
		out = append(out, e)
	}
	noteBadManifests(root.Name(), bad)
	return out
}

var (
	badManifestMu sync.Mutex
	// badManifestSeen holds, per storage root, the ids whose manifest was
	// unreadable at the last listing. Each listing replaces its root's set,
	// so an id that reads again or whose manifest is gone is forgotten.
	badManifestSeen = map[string]map[string]struct{}{}
)

// noteBadManifests logs each newly unreadable manifest once, so the periodic
// rescan does not repeat it, and forgets every id not unreadable now.
func noteBadManifests(rootKey string, bad map[string]error) {
	now := make(map[string]struct{}, len(bad))
	for id := range bad {
		now[id] = struct{}{}
	}
	badManifestMu.Lock()
	before := badManifestSeen[rootKey]
	if len(now) == 0 {
		delete(badManifestSeen, rootKey)
	} else {
		badManifestSeen[rootKey] = now
	}
	badManifestMu.Unlock()
	ids := make([]string, 0, len(bad))
	for id := range bad {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if _, seen := before[id]; !seen {
			slog.Warn("storage: skipping unreadable package manifest", "package", id, "error", bad[id])
		}
	}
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
