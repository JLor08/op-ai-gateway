// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package installhelper

import (
	"encoding/json"
	"io"
	"op-ai-server-agent/internal/install"
	"op-ai-server-agent/internal/mirror/clientcfg"
	"os"
	"os/user"
	"path/filepath"
)

// setupStatePath is the state file mirror-setup writes (in a WSL distro, the
// distro's own /etc); a package var so a test can point it elsewhere.
var setupStatePath = "/etc/op-ai-mirror/state.json"

// maxSetupStateBytes bounds the setup state mirror-config passes on; a larger
// file is reported as null (the whole answer must stay within the agent's
// install.WSLAnswerMax).
const maxSetupStateBytes = 64 << 10

// maxClientConfigBytes bounds each file mirror-config writes.
const maxClientConfigBytes = 64 << 10

// cmdMirrorConfig: header {"pip_conf":"...","uv_toml":"..."} or
// {"remove":true}. Writes $HOME/.config/pip/pip.conf and
// $HOME/.config/uv/uv.toml of the running user with clientcfg.WriteManaged
// (each content must be clientcfg.Managed, so the agent keeps owning what it
// writes), or removes them with clientcfg.RemoveManaged. A file the user
// owns is never touched. It takes no --root and ignores the one
// WSLTarget.Call adds.
//
// Answers {"files":[{"name":"pip.conf","state"},{"name":"uv.toml","state"}],
// "setup":<the setup state, or null>}: the state file of mirror-setup
// verbatim when it is valid JSON, else null. Each file is attempted on its
// own; when one fails the answer is copy.io_failed carrying "files" (the
// states of the files that succeeded), "failed" (the names of those that did
// not) and "setup". The file states stay written, unchanged, user_owned and
// removed.
func cmdMirrorConfig(_ *opts, stdin io.Reader) (answer, error) {
	var h mirrorConfigHeader
	if err := readHeader(stdin, &h); err != nil {
		return nil, err
	}
	if err := checkMirrorConfig(h); err != nil {
		return nil, err
	}
	home, err := userHome()
	if err != nil {
		return nil, err
	}
	targets := []struct {
		name, path string
		content    string
	}{
		{"pip.conf", filepath.Join(home, ".config", "pip", "pip.conf"), h.PipConf},
		{"uv.toml", filepath.Join(home, ".config", "uv", "uv.toml"), h.UVToml},
	}
	files := make([]clientcfg.FileStatus, 0, len(targets))
	var failed []string
	for _, f := range targets {
		var st clientcfg.FileState
		var err error
		if h.Remove {
			st, err = clientcfg.RemoveManaged(f.path)
		} else {
			st, err = clientcfg.WriteManaged(f.path, []byte(f.content))
		}
		if err != nil {
			failed = append(failed, f.name)
			continue
		}
		files = append(files, clientcfg.FileStatus{Name: f.name, State: st})
	}
	ans := answer{"files": files, "setup": readSetupState()}
	if len(failed) > 0 {
		ans["failed"] = failed
		return nil, &failure{code: install.CodeIOFailed, extra: ans}
	}
	return ans, nil
}

// checkMirrorConfig requires either remove alone or both contents, each
// clientcfg.Managed and at most maxClientConfigBytes long.
func checkMirrorConfig(h mirrorConfigHeader) error {
	if h.Remove {
		if h.PipConf != "" || h.UVToml != "" {
			return fail(CodeBadArgs)
		}
		return nil
	}
	for _, c := range []string{h.PipConf, h.UVToml} {
		if !clientcfg.Managed([]byte(c)) || len(c) > maxClientConfigBytes {
			return fail(CodeBadArgs)
		}
	}
	return nil
}

// userHome is the running user's home: $HOME, else the account's. It must
// be an absolute path other than /, or nothing is written.
func userHome() (string, error) {
	home := os.Getenv("HOME")
	if home == "" {
		if u, err := user.Current(); err == nil {
			home = u.HomeDir
		}
	}
	if !filepath.IsAbs(home) || filepath.Clean(home) == "/" {
		return "", fail(install.CodeIOFailed)
	}
	return home, nil
}

// readSetupState is the setup state for mirror-config's answer: the file's
// JSON verbatim, nil (null) when it is absent, unreadable, too large or not
// valid JSON. Its schema is mirror-setup's, not read here.
func readSetupState() json.RawMessage {
	f, err := os.Open(setupStatePath)
	if err != nil {
		return nil
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxSetupStateBytes+1))
	if err != nil || len(raw) > maxSetupStateBytes || !json.Valid(raw) {
		return nil
	}
	return json.RawMessage(raw)
}
