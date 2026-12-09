// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"archive/zip"
	"bytes"
	"fmt"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// windowsZip is a binary package the way Windows tools (7-Zip,
// Compress-Archive, tar.exe -a) write it: creator NTFS, no Unix mode bits,
// so the archive listing marks no entry executable.
func windowsZip(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range []struct{ name, body string }{
		{"llama-server.exe", "MZ llama-server"},
		{"ggml.dll", "MZ ggml"},
		{"README.txt", "readme"},
	} {
		h := &zip.FileHeader{Name: f.name, Method: zip.Deflate, CreatorVersion: 11<<8 | 20, ExternalAttrs: 0x20}
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(f.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestRecordFilesWindowsExeByName pins the install record's executable flag:
// the archive's verdict everywhere, and on a Windows host also every file
// whose name ends in ".exe" (Windows runs a file by its name; a Windows-made
// ZIP carries no mode bits at all). DLLs need no flag: they are verified as
// listed files of the package.
func TestRecordFilesWindowsExeByName(t *testing.T) {
	entries := []pkgfmt.Entry{
		{Path: "bin", Dir: true},
		{Path: "bin/llama-server.exe", Size: 1, SHA256: "a"},         // Windows-made: no exec bit
		{Path: "bin/LLAMA-BENCH.EXE", Size: 1, SHA256: "b"},          // case-insensitive
		{Path: "bin/ggml.dll", Size: 1, SHA256: "c"},                 // a library, never flagged by name
		{Path: "bin/run.bat", Size: 1, SHA256: "d"},                  // not an .exe
		{Path: "bin/server", Size: 1, SHA256: "e", Executable: true}, // Unix 0755 stays
	}
	for goos, want := range map[string]string{
		"windows": "bin/llama-server.exe=true bin/LLAMA-BENCH.EXE=true bin/ggml.dll=false bin/run.bat=false bin/server=true",
		"linux":   "bin/llama-server.exe=false bin/LLAMA-BENCH.EXE=false bin/ggml.dll=false bin/run.bat=false bin/server=true",
		"darwin":  "bin/llama-server.exe=false bin/LLAMA-BENCH.EXE=false bin/ggml.dll=false bin/run.bat=false bin/server=true",
	} {
		var got []string
		for _, f := range recordFiles(entries, goos) {
			got = append(got, fmt.Sprintf("%s=%v", f.RelPath, f.Executable))
		}
		if strings.Join(got, " ") != want {
			t.Errorf("%s: %s, want %s", goos, strings.Join(got, " "), want)
		}
	}
}

// TestWindowsZipInstallsRunnableExe runs a Windows-made ZIP through the real
// installer and ledger: on a Windows host the .exe is a ledger executable
// that verifies (what LocalPolicy.Permit asks under
// runtime_allow_installed_binaries and the binary inventory lists); elsewhere
// the record keeps the archive's verdict, so nothing is executable.
func TestWindowsZipInstallsRunnableExe(t *testing.T) {
	archive := windowsZip(t)
	for _, goos := range []string{"windows", "linux"} {
		t.Run(goos, func(t *testing.T) {
			src, srv := newFakeSource(t)
			src.set("job-w", archive)
			e := newLedgerEnv(t)
			led := e.open(t)
			in := ledgerInstaller(t, e, led, nil)
			in.goos = goos
			in.Apply(docOf(binaryCopyOf(t, srv, "job-w", archive, pkgfmt.FormatZip)))
			waitPhase(t, in, "job-w", transfer.PhaseDone)

			final := filepath.Join(e.bins, "llama.cpp", "b6100")
			exe := filepath.Join(final, "llama-server.exe")
			if _, err := os.Stat(exe); err != nil {
				t.Fatal(err)
			}
			paths := led.ExecutablePaths()
			if goos != "windows" {
				if len(paths) != 0 {
					t.Fatalf("executable paths = %v, want none", paths)
				}
				if inst, _ := led.VerifyInstalledBinary(exe); inst {
					t.Fatal("non-executable record file answered as an installed binary")
				}
				return
			}
			if len(paths) != 1 || paths[0] != exe {
				t.Fatalf("executable paths = %v, want [%s]", paths, exe)
			}
			if inst, err := led.VerifyInstalledBinary(exe); !inst || err != nil {
				t.Fatalf("VerifyInstalledBinary = %v, %v", inst, err)
			}
			rec, ok := led.Committed("job-w")
			if !ok || len(rec.Files) != 3 {
				t.Fatalf("record = %+v", rec)
			}
		})
	}
}
