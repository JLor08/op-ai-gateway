// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package claudedesktop

import (
	"op-ai-gateway-connect/internal/fsx"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

const fakeSecret = "synthetic-test-credential-never-use"

// syncRig mirrors the reference's ApplySyncTests fixture.
type syncRig struct {
	root, configPath, manifestPath, backupRoot string
	expected                                   []byte
	oldConfig, newConfig, manifest             map[string]any
}

const oldConfigDoc = `{
  "apiKey": "` + fakeSecret + `",
  "unrelated": {"nested": [true, "keep"]},
  "inferenceModels": [{"name": "claude-obsolete"}]
}
`

func newSyncRig(t *testing.T) *syncRig {
	t.Helper()
	root := filepath.Join(t.TempDir(), "claude-model-sync-test ü")
	r := &syncRig{
		root:         root,
		configPath:   filepath.Join(root, "config.json"),
		manifestPath: filepath.Join(root, "manifest.json"),
		backupRoot:   filepath.Join(root, "backups"),
		expected:     []byte(oldConfigDoc),
	}
	writeFile(t, r.configPath, oldConfigDoc)
	r.oldConfig = mustObject(t, r.expected)
	r.newConfig = mustObject(t, r.expected)
	r.newConfig["inferenceModels"] = []any{map[string]any{"name": aliasA, "labelOverride": "Qwen"}}
	r.manifest = map[string]any{
		"gateway": "https://gateway.example",
		"models": []any{map[string]any{
			"id": aliasA, "target": "qwen-local", "label": "Qwen", "context_length": nil,
		}},
	}
	return r
}

func mustObject(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	v, err := readJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("not an object: %s", raw)
	}
	return m
}

func (r *syncRig) apply(t *testing.T, newConfig map[string]any, dryRun bool) (syncResult, error) {
	t.Helper()
	if newConfig == nil {
		newConfig = r.newConfig
	}
	return applySync(r.configPath, r.expected, newConfig, r.manifestPath, r.manifest,
		fsx.ApplyOptions{BackupRoot: r.backupRoot, DryRun: dryRun})
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// tree lists every path below root (files and directories).
func tree(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	_ = filepath.Walk(root, func(p string, _ os.FileInfo, err error) error {
		if err == nil {
			out = append(out, p)
		}
		return nil
	})
	return out
}

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

func TestDryRunReportsChangesWithoutWritesOrBackups(t *testing.T) {
	r := newSyncRig(t)
	before := tree(t, r.root)
	res, err := r.apply(t, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if !res.ConfigChanged || !res.ManifestChanged || res.Apply.BackupDir != "" {
		t.Fatalf("result %+v", res)
	}
	if string(readFile(t, r.configPath)) != oldConfigDoc {
		t.Fatal("config changed")
	}
	if got := tree(t, r.root); !reflect.DeepEqual(got, before) {
		t.Fatalf("tree changed: %v -> %v", before, got)
	}
}

func TestNoopPreservesBytesAndDoesNotCreateBackups(t *testing.T) {
	r := newSyncRig(t)
	manifestBytes := `{"gateway":"https://gateway.example","models":[{"id":"` + aliasA +
		`","target":"qwen-local","label":"Qwen","context_length":null}]}`
	writeFile(t, r.manifestPath, manifestBytes)
	ino := inode(t, r.configPath)
	res, err := r.apply(t, mustObject(t, r.expected), false)
	if err != nil {
		t.Fatal(err)
	}
	if res.ConfigChanged || res.ManifestChanged || res.Apply.BackupDir != "" {
		t.Fatalf("result %+v", res)
	}
	if exists(r.backupRoot) {
		t.Fatal("backup root created")
	}
	if string(readFile(t, r.configPath)) != oldConfigDoc || string(readFile(t, r.manifestPath)) != manifestBytes {
		t.Fatal("bytes changed")
	}
	if inode(t, r.configPath) != ino {
		t.Fatal("config replaced")
	}
}

func TestConcurrentConfigEditFailsWithoutOverwritingOrBackingUp(t *testing.T) {
	r := newSyncRig(t)
	intervening := "{\"edited_elsewhere\":true}\n"
	writeFile(t, r.configPath, intervening)
	if _, err := r.apply(t, nil, false); err == nil {
		t.Fatal("want error")
	}
	if string(readFile(t, r.configPath)) != intervening {
		t.Fatal("config overwritten")
	}
	if exists(r.manifestPath) || exists(r.backupRoot) {
		t.Fatal("manifest or backup written")
	}
}

func TestWritePreservesConfigFieldsAndKeepsManifestCredentialFree(t *testing.T) {
	r := newSyncRig(t)
	res, err := r.apply(t, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if !res.ConfigChanged || !res.ManifestChanged {
		t.Fatalf("result %+v", res)
	}
	written := mustObject(t, readFile(t, r.configPath))
	if !sameValue(written, r.newConfig) {
		t.Fatalf("written %v, want %v", written, r.newConfig)
	}
	if written["apiKey"] != fakeSecret {
		t.Fatal("apiKey lost")
	}
	if !sameValue(written["unrelated"], map[string]any{"nested": []any{true, "keep"}}) {
		t.Fatalf("unrelated %v", written["unrelated"])
	}
	manifest := readFile(t, r.manifestPath)
	if !sameValue(mustObject(t, manifest), r.manifest) {
		t.Fatalf("manifest %s", manifest)
	}
	if strings.Contains(string(manifest), fakeSecret) {
		t.Fatal("manifest contains credential")
	}
}

func TestChangedFilesArePrivateAndConfigIsAtomicallyReplaced(t *testing.T) {
	r := newSyncRig(t)
	if err := os.Chmod(r.configPath, 0o644); err != nil {
		t.Fatal(err)
	}
	ino := inode(t, r.configPath)
	if _, err := r.apply(t, nil, false); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if mode(t, r.configPath) != 0o600 || mode(t, r.manifestPath) != 0o600 {
			t.Fatalf("modes %v %v", mode(t, r.configPath), mode(t, r.manifestPath))
		}
		if inode(t, r.configPath) == ino {
			t.Fatal("config not atomically replaced")
		}
	}
	if !sameValue(mustObject(t, readFile(t, r.configPath)), r.newConfig) {
		t.Fatal("config content")
	}
}

func TestBackupContainsExactPreviousConfigWithPrivateMode(t *testing.T) {
	r := newSyncRig(t)
	res, err := r.apply(t, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	backup := res.Apply.BackupDir
	if backup == "" || !exists(backup) {
		t.Fatalf("backup %q", backup)
	}
	entries, err := os.ReadDir(backup)
	if err != nil || len(entries) == 0 {
		t.Fatalf("entries %v %v", entries, err)
	}
	found := false
	for _, e := range entries {
		p := filepath.Join(backup, e.Name())
		if string(readFile(t, p)) == oldConfigDoc {
			found = true
		}
		if runtime.GOOS != "windows" && mode(t, p) != 0o600 {
			t.Fatalf("%s mode %v", e.Name(), mode(t, p))
		}
	}
	if !found {
		t.Fatal("previous config bytes not in backup")
	}
	if !strings.HasPrefix(filepath.Base(backup), "desktop-gateway-sync-") || !exists(filepath.Join(backup, "state.json")) {
		t.Fatalf("backup layout %q", backup)
	}
}

func TestManifestOnlyChangePreservesConfigBytes(t *testing.T) {
	r := newSyncRig(t)
	res, err := r.apply(t, mustObject(t, r.expected), false)
	if err != nil {
		t.Fatal(err)
	}
	if res.ConfigChanged || !res.ManifestChanged {
		t.Fatalf("result %+v", res)
	}
	if string(readFile(t, r.configPath)) != oldConfigDoc {
		t.Fatal("config bytes changed")
	}
	if !sameValue(mustObject(t, readFile(t, r.manifestPath)), r.manifest) {
		t.Fatal("manifest content")
	}
}

func TestApplySyncRejectsSameFileAndSymlinks(t *testing.T) {
	r := newSyncRig(t)
	if _, err := applySync(r.configPath, r.expected, r.newConfig, r.configPath, r.manifest,
		fsx.ApplyOptions{BackupRoot: r.backupRoot}); err == nil {
		t.Fatal("same file accepted")
	}
	if runtime.GOOS == "windows" {
		return
	}
	link := filepath.Join(r.root, "link.json")
	if err := os.Symlink(r.configPath, link); err != nil {
		t.Fatal(err)
	}
	if _, err := applySync(link, r.expected, r.newConfig, r.manifestPath, r.manifest,
		fsx.ApplyOptions{BackupRoot: r.backupRoot}); err == nil {
		t.Fatal("symlink accepted")
	}
	if exists(r.manifestPath) || exists(r.backupRoot) {
		t.Fatal("written")
	}
}

func TestReadJSONRejectsBOMTrailingDataInvalidUTF8AndNonFinite(t *testing.T) {
	for _, raw := range []string{
		"\xef\xbb\xbf{}", `{} trailing`, `{} {}`, "{\"a\":\"\xff\"}", `{"a": NaN}`, `{"a": Infinity}`, ``, `// c` + "\n{}",
	} {
		if _, err := readJSON([]byte(raw)); err == nil {
			t.Fatalf("accepted %q", raw)
		} else if !strings.Contains(err.Error(), "Ungültiges JSON") {
			t.Fatalf("message %q", err)
		}
	}
	v, err := readJSON([]byte(" {\"n\": 1.50, \"big\": 12345678901234567890} \n"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := encodeJSON(v)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "{\n  \"big\": 12345678901234567890,\n  \"n\": 1.50\n}\n" {
		t.Fatalf("numbers not preserved: %s", out)
	}
}

func TestEncodeJSONMatchesReferenceFormatting(t *testing.T) {
	out, err := encodeJSON(map[string]any{
		"a": []any{}, "b": map[string]any{}, "c": "ä<&>", "d": []any{map[string]any{"x": true}, nil},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := "{\n  \"a\": [],\n  \"b\": {},\n  \"c\": \"ä<&>\",\n  \"d\": [\n    {\n      \"x\": true\n    },\n    null\n  ]\n}\n"
	if string(out) != want {
		t.Fatalf("got %q\nwant %q", out, want)
	}
}
