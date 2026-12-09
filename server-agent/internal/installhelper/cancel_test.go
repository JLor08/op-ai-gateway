// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build unix

package installhelper

import (
	"op-ai-server-agent/internal/install"
	"os"
	"path/filepath"
	"testing"
)

// scriptArgs is a run-script of setup.sh in <root>/binaries/tool/1.0 for job.
func scriptArgs(root, job, script string) []string {
	return []string{
		"run-script", "--root", root, "--rel", "binaries/tool/1.0", "--job", job, "--script", script, "--timeout", "1m",
		"--env", "OP_PACKAGE_NAME=tool", "--env", "OP_PACKAGE_VERSION=1.0", "--env", "OP_PLATFORM=" + install.NativePlatform(),
	}
}

// TestHelperCancelNothingRecorded: cancel is idempotent and answers {} when
// nothing runs: no staging directory at all (nothing is created), or a
// staging without a record (the mark is left, and a run-script of that job
// then never starts its shell).
func TestHelperCancelNothingRecorded(t *testing.T) {
	skipAsRoot(t)
	root := t.TempDir()
	wantOK(t, call(t, nil, "cancel", "--root", root, "--job", "nojob"))
	if _, err := os.Lstat(filepath.Join(root, ".staging")); err == nil {
		t.Fatal("cancel of a job without staging created one")
	}
	installedTree(t, root)
	final := filepath.Join(root, "binaries", "tool", "1.0")
	if err := os.WriteFile(filepath.Join(final, "setup.sh"), []byte("echo ran > ran.txt\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	wantOK(t, call(t, nil, "cancel", "--root", root, "--job", "j1"))
	wantOK(t, call(t, nil, "cancel", "--root", root, "--job", "j1")) // idempotent
	if _, err := os.Lstat(filepath.Join(root, ".staging", "j1", scriptCancelName)); err != nil {
		t.Fatalf("no cancel mark: %v", err)
	}
	r := call(t, nil, scriptArgs(root, "j1", "setup.sh")...)
	wantCode(t, r, CodeCancelled)
	if r.Exit == nil || *r.Exit != -1 {
		t.Fatalf("exit %v, want -1", r.Exit)
	}
	if _, err := os.Lstat(filepath.Join(final, "ran.txt")); err == nil {
		t.Fatal("run-script started a script whose cancel came first")
	}
}

// TestHelperRunScriptStaging: run-script needs the job's staging as a real
// directory and removes its record when it returns.
func TestHelperRunScriptStaging(t *testing.T) {
	skipAsRoot(t)
	root := t.TempDir()
	installedTree(t, root)
	final := filepath.Join(root, "binaries", "tool", "1.0")
	if err := os.WriteFile(filepath.Join(final, "setup.sh"), []byte("echo ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	wantCode(t, call(t, nil, scriptArgs(root, "other", "setup.sh")...), install.CodeIOFailed)
	if err := os.Symlink(t.TempDir(), filepath.Join(root, ".staging", "linked")); err != nil {
		t.Fatal(err)
	}
	wantCode(t, call(t, nil, scriptArgs(root, "linked", "setup.sh")...), CodeBadPath)
	wantCode(t, call(t, nil, "cancel", "--root", root, "--job", "linked"), CodeBadPath)
	wantOK(t, call(t, nil, scriptArgs(root, "j1", "setup.sh")...))
	for _, n := range []string{scriptRecordName, scriptRecordTemp} {
		if _, err := os.Lstat(filepath.Join(root, ".staging", "j1", n)); err == nil {
			t.Fatalf("%s left after a normal exit", n)
		}
	}
}
