// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"op-ai-server-agent/internal/pkgfmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	// snapshotDirName is the directory beside the ledger file that holds one
	// snapshot file per scripted install. Snapshots live beside the ledger,
	// not in it: every ledger change rewrites the ledger whole, and a
	// snapshot can hold up to MaxSnapshotEntries entries.
	snapshotDirName = "server-agent-install-snapshots"
	snapshotDirMode = 0o700
	// snapshotDocVersion is the version of a snapshot file.
	snapshotDocVersion = 1
	// maxSnapshotFileBytes bounds a snapshot file read at open: generous for
	// MaxSnapshotEntries entries with long paths and links.
	maxSnapshotFileBytes = 256 << 20
)

// errSnapshotFile: a snapshot file is missing, unreadable, malformed, belongs
// to another job, or does not match the record's SnapshotDigest. Path-free.
var errSnapshotFile = errors.New("install snapshot file is not usable")

// snapshotDoc is the persisted form of one install's snapshot.
type snapshotDoc struct {
	Version int             `json:"version"`
	JobID   string          `json:"job_id"`
	Entries []SnapshotEntry `json:"entries"`
}

// snapshotStore keeps the snapshot files of scripted installs in
// <ledger dir>/server-agent-install-snapshots/<job_id>.json. Its methods do
// file I/O and are never called while the ledger lock is held.
type snapshotStore struct{ dir string }

func newSnapshotStore(ledgerPath string) snapshotStore {
	return snapshotStore{dir: filepath.Join(filepath.Dir(ledgerPath), snapshotDirName)}
}

// validSnapshotJobID reports whether id can name a snapshot file: a safe
// segment (the same rule the installer applies to job ids before it names a
// staging directory after one).
func validSnapshotJobID(id string) bool { return pkgfmt.ValidSegment(id) }

func (s snapshotStore) path(jobID string) string { return filepath.Join(s.dir, jobID+".json") }

// write stores entries as jobID's snapshot, 0600 with an atomic replace, in a
// directory created 0700.
func (s snapshotStore) write(jobID string, entries []SnapshotEntry) error {
	if !validSnapshotJobID(jobID) {
		return ErrLedgerRecordInvalid
	}
	if err := s.ensureDir(); err != nil {
		return err
	}
	data, err := json.Marshal(snapshotDoc{Version: snapshotDocVersion, JobID: jobID, Entries: entries})
	if err != nil {
		return err
	}
	return writeLedgerAtomic(s.path(jobID), data)
}

// ensureDir creates the snapshot directory 0700, or tightens an existing one
// to 0700 (MkdirAll leaves an existing directory's mode as it is). A path
// that is not a real directory (a symlink, a file) is refused.
func (s snapshotStore) ensureDir() error {
	if err := os.MkdirAll(s.dir, snapshotDirMode); err != nil {
		return err
	}
	fi, err := os.Lstat(s.dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return errors.New("the install snapshot directory is not a real directory")
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != snapshotDirMode {
		return os.Chmod(s.dir, snapshotDirMode)
	}
	return nil
}

// read loads jobID's snapshot and requires it to be well-formed and to match
// digest (SnapshotDigest). Any failure is errSnapshotFile.
func (s snapshotStore) read(jobID, digest string) ([]SnapshotEntry, error) {
	if !validSnapshotJobID(jobID) {
		return nil, errSnapshotFile
	}
	f, err := os.Open(s.path(jobID))
	if err != nil {
		return nil, errSnapshotFile
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxSnapshotFileBytes+1))
	if err != nil || len(raw) > maxSnapshotFileBytes {
		return nil, errSnapshotFile
	}
	var doc snapshotDoc
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil || dec.More() {
		return nil, errSnapshotFile
	}
	if doc.Version != snapshotDocVersion || doc.JobID != jobID || !ValidSnapshotEntries(doc.Entries) ||
		SnapshotDigest(doc.Entries) != digest {
		return nil, errSnapshotFile
	}
	return doc.Entries, nil
}

// remove deletes jobID's snapshot file; absent is not an error.
func (s snapshotStore) remove(jobID string) error {
	if !validSnapshotJobID(jobID) {
		return nil
	}
	if err := os.Remove(s.path(jobID)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// cleanup removes, best effort, the temp files a crashed write left and every
// snapshot file whose job is not in keep (a record that was dropped before
// its file could be removed, or a SetSnapshot that wrote the file and then
// lost its record). Other names are left alone.
func (s snapshotStore) cleanup(keep map[string]struct{}, logf func(string, ...any)) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if !e.Type().IsRegular() {
			continue
		}
		var stale bool
		if strings.HasPrefix(name, ".") && strings.Contains(name, ".json.tmp-") {
			stale = true
		} else if id, ok := strings.CutSuffix(name, ".json"); ok && validSnapshotJobID(id) {
			_, kept := keep[id]
			stale = !kept
		}
		if !stale {
			continue
		}
		if err := os.Remove(filepath.Join(s.dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			logf("install ledger: a stale snapshot file could not be removed: %v", err)
		}
	}
}

// ValidSnapshotEntries checks the shape of snapshot entries read from disk or
// handed to SetSnapshot: at most MaxSnapshotEntries, each a clean, local,
// slash-separated path (no duplicates) of a known type with the fields that
// type needs.
func ValidSnapshotEntries(entries []SnapshotEntry) bool {
	if len(entries) > maxSnapshotEntries {
		return false
	}
	seen := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		if !validSnapshotPath(e) {
			return false
		}
		if _, dup := seen[e.Path]; dup {
			return false
		}
		seen[e.Path] = struct{}{}
		if !validSnapshotTypeFields(e) {
			return false
		}
	}
	return true
}

// validSnapshotPath checks that e's path is a clean, local, slash-separated
// path and that its mode holds permission bits only.
func validSnapshotPath(e SnapshotEntry) bool {
	return e.Path != "" && e.Path != "." && !strings.ContainsRune(e.Path, '\\') && path.Clean(e.Path) == e.Path &&
		filepath.IsLocal(filepath.FromSlash(e.Path)) && e.Mode&^0o777 == 0
}

// validSnapshotTypeFields checks that e is of a known type with exactly the
// fields that type needs.
func validSnapshotTypeFields(e SnapshotEntry) bool {
	switch e.Type {
	case EntryDir:
		return e.Size == 0 && e.SHA256 == "" && e.Link == ""
	case EntryFile:
		return e.Size >= 0 && pkgfmt.ValidSHA256(e.SHA256) && e.Link == ""
	case EntrySymlink:
		return e.Link != "" && e.Size == 0 && e.SHA256 == ""
	default:
		return false
	}
}

// snapshotEntryPoint returns the RecordFile form of the snapshot entry at rel
// when it is a regular file with an execute bit (the only kind of entry
// point a snapshot record indexes).
func snapshotEntryPoint(entries []SnapshotEntry, rel string) (RecordFile, bool) {
	for _, e := range entries {
		if e.Path == rel {
			if e.Type != EntryFile || e.Mode&0o111 == 0 {
				return RecordFile{}, false
			}
			return RecordFile{RelPath: rel, Size: e.Size, SHA256: e.SHA256, Executable: true}, true
		}
	}
	return RecordFile{}, false
}

func snapshotWriteErr(err error) error {
	if errors.Is(err, ErrLedgerRecordInvalid) {
		return err
	}
	return fmt.Errorf("install snapshot could not be written: %w", err)
}
