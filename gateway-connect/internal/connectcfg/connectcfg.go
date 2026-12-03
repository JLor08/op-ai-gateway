// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package connectcfg locates and reads the gateway-connect.json file that the
// portal hands out next to the binary, and applies the gateway URL precedence.
package connectcfg

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// FileName is the name of the config file looked up next to the executable.
const FileName = "gateway-connect.json"

// userError is a German, user-facing message; it is built by a helper so the
// capitalised first word (a German noun) does not trip the error-string lint.
type userError struct {
	msg   string
	cause error
}

func (e *userError) Error() string { return e.msg }
func (e *userError) Unwrap() error { return e.cause }

func userErrorf(cause error, format string, args ...any) error {
	return &userError{msg: fmt.Sprintf(format, args...), cause: cause}
}

const maxFileSize = 64 * 1024

// File is the content of gateway-connect.json. Unknown fields are ignored.
type File struct {
	Schema     int    `json:"schema"`
	GatewayURL string `json:"gateway_url"`
	AuthScheme string `json:"auth_scheme"`
}

// Locate finds the config file: an explicit path (which must exist), then the
// directory of the real executable (symlinks resolved), then the current
// directory. found is false without error when nothing was located.
func Locate(explicit, exePath, cwd string) (path string, found bool, err error) {
	if explicit != "" {
		if !isFile(explicit) {
			return "", false, userErrorf(nil, "Konfigurationsdatei nicht gefunden: %s", explicit)
		}
		return explicit, true, nil
	}
	if exePath != "" {
		resolvedExe := exePath
		if resolved, rerr := filepath.EvalSymlinks(exePath); rerr == nil {
			resolvedExe = resolved
		}
		if p := filepath.Join(filepath.Dir(resolvedExe), FileName); isFile(p) {
			return p, true, nil
		}
	}
	if cwd != "" {
		if p := filepath.Join(cwd, FileName); isFile(p) {
			return p, true, nil
		}
	}
	return "", false, nil
}

func isFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

// Load reads and validates the config file at path.
func Load(path string) (File, error) {
	fh, err := os.Open(path)
	if err != nil {
		return File{}, userErrorf(err, "Konfigurationsdatei nicht lesbar: %s: %v", path, err)
	}
	defer fh.Close()
	data, err := io.ReadAll(io.LimitReader(fh, maxFileSize+1))
	if err != nil {
		return File{}, userErrorf(err, "Konfigurationsdatei nicht lesbar: %s: %v", path, err)
	}
	if len(data) > maxFileSize {
		return File{}, userErrorf(nil, "Konfigurationsdatei ist zu groß (maximal 64 KiB): %s", path)
	}
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	var f File
	if err := json.Unmarshal(data, &f); err != nil {
		return File{}, userErrorf(nil, "Konfigurationsdatei ist kein gültiges JSON-Objekt: %s", path)
	}
	if f.Schema != 1 {
		return File{}, userErrorf(nil, "Konfigurationsdatei: nicht unterstütztes Schema %d (erwartet: 1)", f.Schema)
	}
	f.GatewayURL = strings.TrimSpace(f.GatewayURL)
	if f.GatewayURL == "" {
		return File{}, userErrorf(nil, "Konfigurationsdatei: gateway_url fehlt oder ist leer")
	}
	switch f.AuthScheme {
	case "":
		f.AuthScheme = "bearer"
	case "bearer", "x-api-key":
	default:
		return File{}, userErrorf(nil, "Konfigurationsdatei: unbekanntes auth_scheme %q (erlaubt: bearer, x-api-key)", f.AuthScheme)
	}
	return f, nil
}

// ResolveURL applies the precedence flag, config file, interactive prompt and
// returns the raw (whitespace-trimmed) URL. Normalisation is up to the caller.
func ResolveURL(flagURL string, f *File, ask func() (string, error)) (string, error) {
	if v := strings.TrimSpace(flagURL); v != "" {
		return v, nil
	}
	if f != nil {
		if v := strings.TrimSpace(f.GatewayURL); v != "" {
			return v, nil
		}
	}
	v, err := ask()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(v), nil
}
