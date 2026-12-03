// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package targetutil holds the small helpers every client target needs:
// German user-facing errors, home-relative paths, symlink-refusing reads of
// JSON object files and Python-compatible truthiness.
package targetutil

import (
	"encoding/json"
	"errors"
	"io/fs"
	"math/big"
	"op-ai-gateway-connect/internal/fsx"
	"op-ai-gateway-connect/internal/jsonobj"
	"op-ai-gateway-connect/internal/target"
	"os"
	"path/filepath"
	"strings"
)

// UserError is a user-facing (German) failure; the type avoids ST1005 on
// capitalised errors.New messages.
type UserError struct{ Msg string }

func (e *UserError) Error() string { return e.Msg }

// Fail returns a UserError with msg.
func Fail(msg string) error { return &UserError{msg} }

// WrappedError gives an OS error a German, credential-free message while
// keeping the cause for errors.Is.
type WrappedError struct {
	Msg string
	Err error
}

func (e *WrappedError) Error() string { return e.Msg }

func (e *WrappedError) Unwrap() error { return e.Err }

// Translate replaces raw file-system errors (English, path-laden) with a
// German message: permission for access denied, generic otherwise. All
// other errors pass through unchanged.
func Translate(err error, permission, generic string) error {
	var pathErr *fs.PathError
	var linkErr *os.LinkError
	var sysErr *os.SyscallError
	if err == nil || !errors.As(err, &pathErr) && !errors.As(err, &linkErr) && !errors.As(err, &sysErr) {
		return err
	}
	if errors.Is(err, fs.ErrPermission) {
		return &WrappedError{permission, err}
	}
	return &WrappedError{generic, err}
}

// JoinDetail joins the non-empty parts of a status detail with ", ".
func JoinDetail(parts ...string) string {
	kept := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, ", ")
}

// Getenv reads key from env ("" when env has no Getenv).
func Getenv(env target.Env, key string) string {
	if env.Getenv == nil {
		return ""
	}
	return env.Getenv(key)
}

// ExpandUser replaces a leading "~" with the user's home directory.
func ExpandUser(env target.Env, p string) string {
	if p == "~" {
		return env.Home
	}
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		return filepath.Join(env.Home, rest)
	}
	if rest, ok := strings.CutPrefix(p, `~\`); ok && env.GOOS == "windows" {
		return filepath.Join(env.Home, rest)
	}
	return p
}

// Absolute expands "~" and makes p absolute without resolving symlinks.
func Absolute(env target.Env, p string) string {
	p = ExpandUser(env, p)
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

// IsSymlink reports whether p itself is a symbolic link.
func IsSymlink(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.Mode()&os.ModeSymlink != 0
}

// Snapshot reads a target file, refusing symbolic links.
func Snapshot(path string) (fsx.Snapshot, error) {
	if IsSymlink(path) {
		return fsx.Snapshot{}, Fail("Zieldateien dürfen keine symbolischen Links sein.")
	}
	return fsx.Read(path)
}

// ObjectOf decodes a snapshot that must hold a JSON object (key order
// kept); a missing file is an empty object.
func ObjectOf(s fsx.Snapshot) (*jsonobj.Object, error) {
	if !s.Exists {
		return &jsonobj.Object{}, nil
	}
	return jsonobj.DecodeObject(s.Data)
}

// Get returns obj[key], nil when absent.
func Get(obj *jsonobj.Object, key string) any {
	v, _ := obj.Get(key)
	return v
}

// Truthy mirrors Python truthiness for decoded JSON values: numbers are
// false only when their value is zero, whatever the literal.
func Truthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	case json.Number:
		f, ok := new(big.Float).SetString(t.String())
		return !ok || f.Sign() != 0
	case *jsonobj.Object:
		return t.Len() > 0
	case map[string]any:
		return len(t) > 0
	case []any:
		return len(t) > 0
	}
	return true
}
