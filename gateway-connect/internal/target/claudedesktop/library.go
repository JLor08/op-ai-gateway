// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package claudedesktop

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"op-ai-gateway-connect/internal/fsx"
	"op-ai-gateway-connect/internal/gwurl"
	"op-ai-gateway-connect/internal/jsonobj"
	"op-ai-gateway-connect/internal/targetutil"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	msgSetupChanged = "Claude-Dateien wurden parallel geändert; Einrichtung erneut starten."
	stateName       = "state.json"
)

// German user-facing messages containing "Konfiguration", which misspell
// mistakes for a misspelt English word.
//
//nolint:misspell // German text
const (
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
				return targetutil.Fail(msgSetupChanged)
			}
			return err
		}
	}
	return nil
}

// bootstrapActive reports an organisation-managed (bootstrap) profile.
func bootstrapActive(config *jsonobj.Object) bool {
	enabled := targetutil.Get(config, "bootstrapEnabled")
	return enabled == true || targetutil.Truthy(targetutil.Get(config, "bootstrapUrl")) && enabled != false
}

// library is the parsed state of a Desktop profile library.
type library struct {
	dir      string
	expected snapshots
	meta     *jsonobj.Object
	// configPath is the profile to write ("" when inspecting without an
	// applied profile); config is its content.
	configPath string
	config     *jsonobj.Object
	created    bool
}

func (l *library) metaPath() string { return filepath.Join(l.dir, "_meta.json") }

func (l *library) appliedID() string {
	id, _ := targetutil.Get(l.meta, "appliedId").(string)
	return id
}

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
func readMeta(snap fsx.Snapshot, dir string) (*jsonobj.Object, error) {
	if !snap.Exists {
		// An orphaned library needs an explicit repair, not new metadata.
		if hasJSONFiles(dir) {
			return nil, targetutil.Fail("Profildateien ohne _meta.json gefunden; Bibliothek zuerst prüfen.")
		}
		meta := &jsonobj.Object{}
		meta.Set("appliedId", "")
		meta.Set("entries", []any{})
		return meta, nil
	}
	meta, err := targetutil.ObjectOf(snap)
	if err != nil {
		return nil, err
	}
	entries, okEntries := targetutil.Get(meta, "entries").([]any)
	active, okActive := targetutil.Get(meta, "appliedId").(string)
	if !okEntries || !okActive {
		return nil, targetutil.Fail("Die Claude-Profilbibliothek hat kein gültiges Metadatenformat.")
	}
	ids := map[string]bool{}
	for _, e := range entries {
		entry, ok := e.(*jsonobj.Object)
		if !ok {
			return nil, targetutil.Fail("Die Claude-Profilbibliothek enthält ungültige Profileinträge.")
		}
		id, okID := targetutil.Get(entry, "id").(string)
		_, okName := targetutil.Get(entry, "name").(string)
		if !okID || !profileID.MatchString(id) || !okName || ids[id] {
			return nil, targetutil.Fail("Die Claude-Profilbibliothek enthält ungültige Profileinträge.")
		}
		ids[id] = true
	}
	if !ids[active] && (active != "" || len(entries) > 0) {
		return nil, targetutil.Fail("Das aktive Claude-Profil fehlt in der Profilbibliothek.")
	}
	return meta, nil
}

// readLibrary returns the library with a local gateway profile to reuse or
// newly create. Profile creation uses UUIDs; activation removes the hybrid
// bootstrap pointer. With activate=false the applied profile is only
// inspected (configPath may be "") and nothing is created.
func readLibrary(dir string, activate bool) (*library, error) {
	if targetutil.IsSymlink(dir) {
		return nil, targetutil.Fail("Die Konfigurationsbibliothek darf kein symbolischer Link sein.")
	}
	l := &library{dir: dir, config: &jsonobj.Object{}}
	metaSnap, err := targetutil.Snapshot(l.metaPath())
	if err != nil {
		return nil, err
	}
	l.expected = append(l.expected, metaSnap)
	if l.meta, err = readMeta(metaSnap, dir); err != nil {
		return nil, err
	}
	active, activePath, err := l.readApplied()
	if err != nil {
		return nil, err
	}
	if !activate {
		if active != nil {
			l.configPath, l.config = activePath, active
		}
		return l, nil
	}
	selected := ""
	if active != nil && targetutil.Get(active, "inferenceProvider") == "gateway" && !bootstrapActive(active) {
		l.config, selected = active, l.appliedID()
	}
	if err := l.activate(selected); err != nil {
		return nil, err
	}
	return l, nil
}

// readApplied reads the applied profile and its path; nil when no profile
// is applied.
func (l *library) readApplied() (*jsonobj.Object, string, error) {
	applied := l.appliedID()
	if applied == "" {
		return nil, "", nil
	}
	activePath := filepath.Join(l.dir, applied+".json")
	activeSnap, err := targetutil.Snapshot(activePath)
	if err != nil {
		return nil, "", err
	}
	if !activeSnap.Exists {
		return nil, "", targetutil.Fail("Die aktive Claude-Profildatei fehlt; Bibliothek zuerst prüfen.")
	}
	l.expected = append(l.expected, activeSnap)
	active, err := targetutil.ObjectOf(activeSnap)
	if err != nil {
		return nil, "", err
	}
	return active, activePath, nil
}

// activate makes selected (or, when "", a newly created profile) the
// applied gateway profile.
func (l *library) activate(selected string) error {
	if selected == "" {
		id, err := l.addProfile()
		if err != nil {
			return err
		}
		selected = id
	}
	l.configPath = filepath.Join(l.dir, selected+".json")
	if _, seen := l.expected.find(l.configPath); !seen {
		snap, err := targetutil.Snapshot(l.configPath)
		if err != nil {
			return err
		}
		if snap.Exists {
			return targetutil.Fail("Neue Profil-ID ist bereits vorhanden; Einrichtung erneut starten.")
		}
		l.expected = append(l.expected, snap)
	}
	l.meta.Set("appliedId", selected)
	l.meta.Delete("hybridPointer")
	return nil
}

// addProfile adds a metadata entry for a new gateway profile.
func (l *library) addProfile() (string, error) {
	l.created = true
	id, err := newProfileID()
	if err != nil {
		return "", err
	}
	entry := &jsonobj.Object{}
	entry.Set("id", id)
	entry.Set("name", "Gateway")
	l.meta.Set("entries", append(targetutil.Get(l.meta, "entries").([]any), entry))
	return id, nil
}

// nameGateway names the profile after the gateway domain, both in the
// profile and in its metadata entry.
func nameGateway(meta, config *jsonobj.Object, id, root string) string {
	name := gwurl.ClaudeDisplayName(root)
	config.Set("deploymentDisplayName", name)
	entries, _ := targetutil.Get(meta, "entries").([]any)
	for _, e := range entries {
		if entry, ok := e.(*jsonobj.Object); ok && targetutil.Get(entry, "id") == id {
			entry.Set("name", name)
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
	value any
}

// unchanged reports whether snap already holds value as JSON (Python ==:
// key order and formatting do not count).
func unchanged(snap fsx.Snapshot, value any) bool {
	if !snap.Exists {
		return false
	}
	old, err := jsonobj.Decode(snap.Data)
	return err == nil && jsonobj.Equal(old, value)
}

// applySetup writes the desired files whose content differs (as JSON, not
// as bytes) from what was read, in order, with a private backup and
// rollback. Every file the run read must still be unchanged.
func applySetup(expected snapshots, want []desiredFile, o fsx.ApplyOptions) (fsx.ApplyResult, error) {
	keys := map[string]bool{}
	for _, s := range expected {
		k := sameFileKey(s.Path)
		if keys[k] {
			return fsx.ApplyResult{}, targetutil.Fail(msgDistinct)
		}
		keys[k] = true
	}
	if err := expected.check(); err != nil {
		return fsx.ApplyResult{}, err
	}
	var changes []fsx.Change
	for _, d := range want {
		snap, _ := expected.find(d.path)
		if unchanged(snap, d.value) {
			continue
		}
		raw, err := jsonobj.Encode(d.value)
		if err != nil {
			return fsx.ApplyResult{}, err
		}
		changes = append(changes, fsx.Change{Expected: snap, Data: raw})
	}
	if len(changes) == 0 {
		return fsx.ApplyResult{}, nil
	}
	o.StateName = stateName
	res, err := fsx.Apply(changes, o)
	if errors.Is(err, fsx.ErrConcurrentEdit) {
		err = targetutil.Fail(msgSetupChanged)
	}
	return res, err
}

// syncResult reports what applySync found and did.
type syncResult struct {
	ConfigChanged, ManifestChanged bool
	Apply                          fsx.ApplyResult
}

// applySync replaces an explicit profile and the manifest (port of the
// reference's apply_sync): expected is the profile content the new config
// was derived from.
func applySync(configPath string, expected []byte, newConfig any,
	manifestPath string, manifest any, o fsx.ApplyOptions,
) (syncResult, error) {
	cfg, man, err := readSyncFiles(configPath, expected, manifestPath)
	if err != nil {
		return syncResult{}, err
	}
	res := syncResult{ConfigChanged: !unchanged(cfg, newConfig), ManifestChanged: !unchanged(man, manifest)}
	var changes []fsx.Change
	for _, c := range []struct {
		changed bool
		snap    fsx.Snapshot
		value   any
	}{{res.ConfigChanged, cfg, newConfig}, {res.ManifestChanged, man, manifest}} {
		if !c.changed {
			continue
		}
		raw, err := jsonobj.Encode(c.value)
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
		err = targetutil.Fail(msgSyncEdited)
	}
	return res, err
}

// readSyncFiles checks that profile and manifest are distinct regular
// files, that the profile still holds expected, and that both are JSON.
func readSyncFiles(configPath string, expected []byte, manifestPath string) (cfg, man fsx.Snapshot, err error) {
	if sameFileKey(configPath) == sameFileKey(manifestPath) {
		return cfg, man, targetutil.Fail(msgSyncDistinct)
	}
	if targetutil.IsSymlink(configPath) || targetutil.IsSymlink(manifestPath) {
		return cfg, man, targetutil.Fail(msgSyncSymlink)
	}
	if cfg, err = fsx.Read(configPath); err != nil {
		return cfg, man, err
	}
	if !cfg.Exists || !bytes.Equal(cfg.Data, expected) {
		return cfg, man, targetutil.Fail(msgSyncConfigEdited)
	}
	if _, err = jsonobj.Decode(expected); err != nil {
		return cfg, man, err
	}
	if man, err = fsx.Read(manifestPath); err != nil {
		return cfg, man, err
	}
	if man.Exists {
		if _, err = jsonobj.Decode(man.Data); err != nil {
			return cfg, man, err
		}
	}
	return cfg, man, nil
}
