// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build unix

package install

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestNewWarnsAboutInstallDirsWritableByOthers: an install dir that other
// accounts can write to undermines the verification of installed binaries
// (a local writer can swap verified bytes), so New warns once per such dir.
// The warning names the setting, never the path.
func TestNewWarnsAboutInstallDirsWritableByOthers(t *testing.T) {
	base := t.TempDir()
	bins, models := filepath.Join(base, "bins"), filepath.Join(base, "models")
	for _, d := range []string{bins, models} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var warned []string
	prev := warnf
	warnf = func(msg string, args ...any) { warned = append(warned, fmt.Sprint(append([]any{msg}, args...)...)) }
	t.Cleanup(func() { warnf = prev })
	open := func() {
		t.Helper()
		warned = nil
		in, err := New(Options{BinariesDir: bins, ModelsDir: models, Ledger: newFakeLedger()})
		if err != nil {
			t.Fatal(err)
		}
		in.Close()
	}

	open()
	if len(warned) != 0 {
		t.Fatalf("0755 dirs warned: %q", warned)
	}
	for mode, want := range map[os.FileMode][]string{
		0o775: {"install_binaries_dir"},
		0o757: {"install_binaries_dir"},
		0o777: {"install_binaries_dir"},
	} {
		if err := os.Chmod(bins, mode); err != nil {
			t.Fatal(err)
		}
		open()
		if len(warned) != len(want) || !strings.Contains(warned[0], want[0]) {
			t.Errorf("mode %o: warned %q, want one naming %s", mode, warned, want[0])
		}
		for _, w := range warned {
			if strings.Contains(w, base) {
				t.Errorf("mode %o: the warning names the path: %q", mode, w)
			}
		}
	}
	if err := os.Chmod(bins, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(models, 0o770); err != nil {
		t.Fatal(err)
	}
	open()
	if len(warned) != 1 || !strings.Contains(warned[0], "install_models_dir") {
		t.Fatalf("group-writable models dir: warned %q", warned)
	}
}
