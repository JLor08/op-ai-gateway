// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package fsx

import (
	"context"
	"encoding/csv"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Error is a user-facing failure (German message).
type Error struct{ Msg string }

func (e *Error) Error() string { return e.Msg }

const toolTimeout = 15 * time.Second

var sidPattern = regexp.MustCompile(`^S-1-[0-9-]+$`)

// runCommand runs an executable by absolute path and returns its stdout.
// stderr is discarded. Tests replace it.
var runCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).Output()
}

// icaclsArgs builds the icacls arguments granting full control to the user SID
// and SYSTEM (S-1-5-18) only, with inheritance removed.
func icaclsArgs(path, sid string, dir bool) []string {
	perm := "F"
	if dir {
		perm = "(OI)(CI)F"
	}
	return []string{path, "/inheritance:r", "/grant:r", "*" + sid + ":" + perm, "*S-1-5-18:" + perm}
}

// parseSID extracts the SID from "whoami /user /fo csv /nh" output.
func parseSID(out []byte) (string, error) {
	rows, err := csv.NewReader(strings.NewReader(strings.ReplaceAll(string(out), "\r\n", "\n"))).ReadAll()
	if err == nil && len(rows) > 0 && len(rows[0]) > 0 {
		if sid := rows[0][len(rows[0])-1]; sidPattern.MatchString(sid) {
			return sid, nil
		}
	}
	return "", &Error{Msg: "Windows-Benutzerrechte konnten nicht sicher ermittelt werden."}
}

// secureWithICACLS resolves the tools inside systemDir (never via PATH).
func secureWithICACLS(path string, dir bool, systemDir string) error {
	ctx, cancel := context.WithTimeout(context.Background(), toolTimeout)
	defer cancel()
	out, err := runCommand(ctx, filepath.Join(systemDir, "whoami.exe"), "/user", "/fo", "csv", "/nh")
	if err != nil {
		return &Error{Msg: "Windows-Benutzerrechte konnten nicht sicher ermittelt werden."}
	}
	sid, err := parseSID(out)
	if err != nil {
		return err
	}
	if _, err := runCommand(ctx, filepath.Join(systemDir, "icacls.exe"), icaclsArgs(path, sid, dir)...); err != nil {
		return &Error{Msg: "Private Windows-Dateirechte konnten nicht gesetzt werden."}
	}
	return nil
}
