// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package claudedesktop

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"op-ai-gateway-connect/internal/fsx"
	"op-ai-gateway-connect/internal/gwurl"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

// userError is a user-facing (German) failure; the type avoids ST1005 on
// capitalised errors.New messages.
type userError struct{ msg string }

func (e *userError) Error() string { return e.msg }

func fail(msg string) error { return &userError{msg} }

const (
	msgNotObject    = "Eine vorhandene Konfigurationsdatei ist kein JSON-Objekt; nichts geändert."
	msgSetupChanged = "Claude-Dateien wurden parallel geändert; Einrichtung erneut starten."
	stateName       = "state.json"
)

// German user-facing messages containing "Konfiguration", which misspell
// mistakes for a misspelt English word.
//
//nolint:misspell // German text
const (
	msgInvalidJSON      = "Ungültiges JSON; keine Konfiguration geändert."
	msgDistinct         = "Konfiguration, Metadaten und Manifest müssen verschiedene Dateien sein."
	msgSyncDistinct     = "Konfiguration und Manifest müssen verschiedene Dateien sein."
	msgSyncSymlink      = "Konfiguration und Manifest dürfen keine symbolischen Links sein."
	msgSyncConfigEdited = "Die Desktop-Konfiguration wurde parallel geändert. Abgleich erneut starten."
	msgSyncEdited       = "Konfiguration oder Manifest wurde parallel geändert; nichts ersetzt."
	msgSetupFailed      = "Einrichtung fehlgeschlagen; lokale Dateien, URL und Konfiguration prüfen."
	msgUpdateFailed     = "Abgleich konnte nicht abgeschlossen werden; lokale Dateien und Konfiguration prüfen."
	msgNoStaticToken    = "Unterstützt wird ein vorhandener statischer Gateway-Token in der Desktop-Konfiguration."
	msgConfigMissing    = "Die Desktop-Konfiguration wurde nicht gefunden: "
)

// profileID is the shape of Desktop-created profile IDs (UUIDs).
var profileID = regexp.MustCompile(`^[a-f0-9-]{36}$`)

var utf8BOM = []byte{0xef, 0xbb, 0xbf}

// readJSON decodes exactly one JSON document. A byte order mark, invalid
// UTF-8, comments, trailing data and non-finite numbers are rejected rather
// than silently repaired, so nothing is rewritten in a lossy way. Numbers
// stay json.Number to round-trip unchanged.
func readJSON(raw []byte) (any, error) {
	if bytes.HasPrefix(raw, utf8BOM) || !utf8.Valid(raw) {
		return nil, fail(msgInvalidJSON)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fail(msgInvalidJSON)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fail(msgInvalidJSON)
	}
	return v, nil
}

// encodeJSON formats like the reference's encode_json: two-space indent,
// raw UTF-8 (ensure_ascii=False), trailing newline. Map keys are sorted.
func encodeJSON(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// sameValue reports whether two JSON values are equal, independent of key
// order and formatting.
func sameValue(a, b any) bool {
	x, errA := encodeJSON(a)
	y, errB := encodeJSON(b)
	return errA == nil && errB == nil && bytes.Equal(x, y)
}

// truthy mirrors Python truthiness for decoded JSON values.
func truthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	case json.Number:
		return strings.Trim(t.String(), "0.-+eE") != ""
	case map[string]any:
		return len(t) > 0
	case []any:
		return len(t) > 0
	}
	return true
}

// deepCopy copies the JSON-shaped value v.
func deepCopy(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[k] = deepCopy(e)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = deepCopy(e)
		}
		return out
	}
	return v
}

func isSymlink(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.Mode()&os.ModeSymlink != 0
}

// snapshot reads a target file, refusing symbolic links.
func snapshot(path string) (fsx.Snapshot, error) {
	if isSymlink(path) {
		return fsx.Snapshot{}, fail("Zieldateien dürfen keine symbolischen Links sein.")
	}
	return fsx.Read(path)
}

// objectOf decodes a snapshot that must hold a JSON object; a missing file
// is an empty object.
func objectOf(s fsx.Snapshot) (map[string]any, error) {
	if !s.Exists {
		return map[string]any{}, nil
	}
	v, err := readJSON(s.Data)
	if err != nil {
		return nil, err
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fail(msgNotObject)
	}
	return m, nil
}

// snapshots is the ordered set of files a run based its decisions on.
type snapshots []fsx.Snapshot

func (s snapshots) find(path string) (fsx.Snapshot, bool) {
	for _, snap := range s {
		if snap.Path == path {
			return snap, true
		}
	}
	return fsx.Snapshot{Path: path}, false
}

// check fails if any file changed since it was read.
func (s snapshots) check() error {
	for _, snap := range s {
		if err := snap.Check(); err != nil {
			if errors.Is(err, fsx.ErrConcurrentEdit) {
				return fail(msgSetupChanged)
			}
			return err
		}
	}
	return nil
}

// bootstrapActive reports an organisation-managed (bootstrap) profile.
func bootstrapActive(config map[string]any) bool {
	return config["bootstrapEnabled"] == true ||
		truthy(config["bootstrapUrl"]) && config["bootstrapEnabled"] != false
}

// library is the parsed state of a Desktop profile library.
type library struct {
	dir      string
	expected snapshots
	meta     map[string]any
	// configPath is the profile to write ("" when inspecting without an
	// applied profile); config is its content.
	configPath string
	config     map[string]any
	created    bool
}

func (l *library) metaPath() string { return filepath.Join(l.dir, "_meta.json") }

func hasJSONFiles(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") {
			return true
		}
	}
	return false
}

// readMeta validates the Desktop 2.37337.1 metadata format:
// appliedId + entries[{id, name}].
func readMeta(snap fsx.Snapshot, dir string) (map[string]any, error) {
	if !snap.Exists {
		// An orphaned library needs an explicit repair, not new metadata.
		if hasJSONFiles(dir) {
			return nil, fail("Profildateien ohne _meta.json gefunden; Bibliothek zuerst prüfen.")
		}
		return map[string]any{"appliedId": "", "entries": []any{}}, nil
	}
	meta, err := objectOf(snap)
	if err != nil {
		return nil, err
	}
	entries, okEntries := meta["entries"].([]any)
	active, okActive := meta["appliedId"].(string)
	if !okEntries || !okActive {
		return nil, fail("Die Claude-Profilbibliothek hat kein gültiges Metadatenformat.")
	}
	ids := map[string]bool{}
	for _, e := range entries {
		entry, ok := e.(map[string]any)
		id, okID := entry["id"].(string)
		_, okName := entry["name"].(string)
		if !ok || !okID || !profileID.MatchString(id) || !okName || ids[id] {
			return nil, fail("Die Claude-Profilbibliothek enthält ungültige Profileinträge.")
		}
		ids[id] = true
	}
	if !ids[active] && (active != "" || len(entries) > 0) {
		return nil, fail("Das aktive Claude-Profil fehlt in der Profilbibliothek.")
	}
	return meta, nil
}

// readLibrary returns the library with a local gateway profile to reuse or
// newly create. Profile creation uses UUIDs; activation removes the hybrid
// bootstrap pointer. With activate=false the applied profile is only
// inspected (configPath may be "") and nothing is created.
func readLibrary(dir string, activate bool) (*library, error) {
	if isSymlink(dir) {
		return nil, fail("Die Konfigurationsbibliothek darf kein symbolischer Link sein.")
	}
	l := &library{dir: dir, config: map[string]any{}}
	metaSnap, err := snapshot(l.metaPath())
	if err != nil {
		return nil, err
	}
	l.expected = append(l.expected, metaSnap)
	if l.meta, err = readMeta(metaSnap, dir); err != nil {
		return nil, err
	}
	selected := ""
	if applied := l.meta["appliedId"].(string); applied != "" {
		activePath := filepath.Join(dir, applied+".json")
		activeSnap, err := snapshot(activePath)
		if err != nil {
			return nil, err
		}
		if !activeSnap.Exists {
			return nil, fail("Die aktive Claude-Profildatei fehlt; Bibliothek zuerst prüfen.")
		}
		l.expected = append(l.expected, activeSnap)
		active, err := objectOf(activeSnap)
		if err != nil {
			return nil, err
		}
		if !activate {
			l.configPath, l.config = activePath, active
			return l, nil
		}
		if active["inferenceProvider"] == "gateway" && !bootstrapActive(active) {
			l.config, selected = active, applied
		}
	}
	if !activate {
		return l, nil
	}
	if selected == "" {
		l.created = true
		if selected, err = newProfileID(); err != nil {
			return nil, err
		}
		l.meta["entries"] = append(l.meta["entries"].([]any), map[string]any{"id": selected, "name": "Gateway"})
	}
	l.configPath = filepath.Join(dir, selected+".json")
	if _, seen := l.expected.find(l.configPath); !seen {
		snap, err := snapshot(l.configPath)
		if err != nil {
			return nil, err
		}
		if snap.Exists {
			return nil, fail("Neue Profil-ID ist bereits vorhanden; Einrichtung erneut starten.")
		}
		l.expected = append(l.expected, snap)
	}
	l.meta["appliedId"] = selected
	delete(l.meta, "hybridPointer")
	return l, nil
}

// nameGateway names the profile after the gateway domain, both in the
// profile and in its metadata entry.
func nameGateway(meta, config map[string]any, id, root string) string {
	name := gwurl.ClaudeDisplayName(root)
	config["deploymentDisplayName"] = name
	entries, _ := meta["entries"].([]any)
	for _, e := range entries {
		if entry, ok := e.(map[string]any); ok && entry["id"] == id {
			entry["name"] = name
			break
		}
	}
	return name
}

func newProfileID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40 // version 4
	b[8] = b[8]&0x3f | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:]), nil
}

// desiredFile is the intended content of one JSON file.
type desiredFile struct {
	path  string
	value map[string]any
}

// applySetup writes the desired files whose content differs (as JSON, not
// as bytes) from what was read, in order, with a private backup and
// rollback. Every file the run read must still be unchanged.
func applySetup(expected snapshots, want []desiredFile, o fsx.ApplyOptions) (fsx.ApplyResult, error) {
	keys := map[string]bool{}
	for _, s := range expected {
		k := sameFileKey(s.Path)
		if keys[k] {
			return fsx.ApplyResult{}, fail(msgDistinct)
		}
		keys[k] = true
	}
	if err := expected.check(); err != nil {
		return fsx.ApplyResult{}, err
	}
	var changes []fsx.Change
	for _, d := range want {
		snap, _ := expected.find(d.path)
		if snap.Exists {
			if old, err := readJSON(snap.Data); err == nil && sameValue(old, d.value) {
				continue
			}
		}
		raw, err := encodeJSON(d.value)
		if err != nil {
			return fsx.ApplyResult{}, err
		}
		changes = append(changes, fsx.Change{Expected: snap, Data: raw})
	}
	if len(changes) == 0 {
		return fsx.ApplyResult{}, nil
	}
	o.StateName = stateName
	return fsx.Apply(changes, o)
}

// syncResult reports what applySync found and did.
type syncResult struct {
	ConfigChanged, ManifestChanged bool
	Apply                          fsx.ApplyResult
}

// applySync replaces an explicit profile and the manifest (port of the
// reference's apply_sync): expected is the profile content the new config
// was derived from.
func applySync(configPath string, expected []byte, newConfig map[string]any,
	manifestPath string, manifest map[string]any, o fsx.ApplyOptions,
) (syncResult, error) {
	if sameFileKey(configPath) == sameFileKey(manifestPath) {
		return syncResult{}, fail(msgSyncDistinct)
	}
	if isSymlink(configPath) || isSymlink(manifestPath) {
		return syncResult{}, fail(msgSyncSymlink)
	}
	cfg, err := fsx.Read(configPath)
	if err != nil {
		return syncResult{}, err
	}
	if !cfg.Exists || !bytes.Equal(cfg.Data, expected) {
		return syncResult{}, fail(msgSyncConfigEdited)
	}
	oldConfig, err := readJSON(expected)
	if err != nil {
		return syncResult{}, err
	}
	man, err := fsx.Read(manifestPath)
	if err != nil {
		return syncResult{}, err
	}
	var oldManifest any
	if man.Exists {
		if oldManifest, err = readJSON(man.Data); err != nil {
			return syncResult{}, err
		}
	}
	res := syncResult{
		ConfigChanged:   !sameValue(oldConfig, newConfig),
		ManifestChanged: !man.Exists || !sameValue(oldManifest, manifest),
	}
	var changes []fsx.Change
	for _, c := range []struct {
		changed bool
		snap    fsx.Snapshot
		value   map[string]any
	}{{res.ConfigChanged, cfg, newConfig}, {res.ManifestChanged, man, manifest}} {
		if !c.changed {
			continue
		}
		raw, err := encodeJSON(c.value)
		if err != nil {
			return syncResult{}, err
		}
		changes = append(changes, fsx.Change{Expected: c.snap, Data: raw})
	}
	if len(changes) == 0 {
		return res, nil
	}
	o.Prefix, o.StateName = prefixSync, stateName
	res.Apply, err = fsx.Apply(changes, o)
	if errors.Is(err, fsx.ErrConcurrentEdit) {
		err = fail(msgSyncEdited)
	}
	return res, err
}
