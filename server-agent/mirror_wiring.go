// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package main

import (
	"context"
	"encoding/json"
	"maps"
	"op-ai-server-agent/internal/config"
	"op-ai-server-agent/internal/install"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/apt"
	"op-ai-server-agent/internal/mirror/clientcfg"
	"op-ai-server-agent/internal/mirror/files"
	"op-ai-server-agent/internal/mirror/forward"
	"op-ai-server-agent/internal/mirror/huggingface"
	"op-ai-server-agent/internal/mirror/oci"
	"op-ai-server-agent/internal/mirror/prefill"
	"op-ai-server-agent/internal/mirror/pypi"
	"op-ai-server-agent/internal/mirror/serve"
	"op-ai-server-agent/internal/sample"
	"op-ai-server-agent/internal/storage"
	"op-ai-server-agent/internal/trust"
	"os"
	"os/user"
	"path/filepath"
	"slices"
)

// mirrorSetupStatePath is mirror-setup's state file (internal/mirrorsetup),
// which the mirror client reads for the native setup status.
const mirrorSetupStatePath = "/etc/op-ai-mirror/state.json"

// newMirrorService builds the storage-side mirror (mirror_dir): the pypi,
// files, huggingface, apt and oci adapters, the prefill runner with the
// operator's uv and apt-get (apt-get counts only on a Debian-family host,
// both sides asking the one os-release check), and peer TLS that verifies another storage listener against the
// agent's live trust roots (the service keeps one config per server name,
// so it must follow a CA rotation by itself). The effective internet switch
// is combined with the document's flag inside the service.
func newMirrorService(cfg config.Config, roots *trust.Store) (*serve.Service, error) {
	return serve.New(serve.Options{
		Dir:           cfg.MirrorDir,
		AllowInternet: cfg.MirrorAllowInternet,
		LocalMax:      cfg.MirrorMaxBytes,
		ToolUV:        cfg.MirrorToolUV,
		ToolAptGet:    cfg.MirrorToolAptGet,
		DebianFamily:  mirror.DebianFamily,
		Adapters:      []mirror.Adapter{pypi.New(), files.New(), huggingface.New(), apt.New(), oci.New()},
		PeerTLS:       roots.LiveClientTLSConfig,
		Prefill: prefill.New(prefill.Options{
			UV:           cfg.MirrorToolUV,
			AptGet:       cfg.MirrorToolAptGet,
			DebianFamily: mirror.DebianFamily,
		}),
	})
}

// newMirrorClient builds the mirror client (mirror_client): the forwarder on
// mirror_client_port, verifying storage listeners against the live trust
// roots, the native user config below the agent user's home and the setup
// state of mirror-setup (both Linux only: on Windows pip and uv read
// %APPDATA%, and mirror-setup does not run there), and the WSL distros of
// the configured install roots through their helpers.
func newMirrorClient(cfg config.Config, goos string, roots *trust.Store, wsl map[string]*install.WSLTarget) *forward.Client {
	o := forward.Options{
		Port:        cfg.MirrorClientPort,
		OCIBasePort: cfg.MirrorClientOCIBasePort,
		TLS:         roots.LiveClientTLSConfig,
		WSL:         wslMirrorHelpers(wsl),
	}
	if goos != "windows" {
		o.Home = agentHome()
		o.SetupStatePath = mirrorSetupStatePath
	}
	if exe, err := os.Executable(); err == nil {
		o.Executable = exe
	}
	return forward.New(o)
}

// startMirrorClientCleanup starts, for an agent whose mirror_client is off,
// the removal of what an earlier client wrote (forward.Cleanup): the native
// user files (not on Windows, where the client writes none) and the WSL
// distros' files, by marker. It runs until done or ctx ends.
func startMirrorClientCleanup(ctx context.Context, goos string, wsl map[string]*install.WSLTarget) {
	home := ""
	if goos != "windows" {
		home = agentHome()
	}
	go forward.Cleanup(ctx, home, wslMirrorHelpers(wsl))
}

// agentHome is the agent user's home: $HOME, else the account's; "" (no
// native config) unless it is an absolute path other than /.
func agentHome() string {
	home := os.Getenv("HOME")
	if home == "" {
		if u, err := user.Current(); err == nil {
			home = u.HomeDir
		}
	}
	if !filepath.IsAbs(home) || filepath.Clean(home) == "/" {
		return ""
	}
	return home
}

// wslMirrorHelpers are the mirror client's view of the WSL install targets'
// helpers, in distro order.
func wslMirrorHelpers(targets map[string]*install.WSLTarget) []forward.HelperCaller {
	if len(targets) == 0 {
		return nil
	}
	out := make([]forward.HelperCaller, 0, len(targets))
	for _, d := range slices.Sorted(maps.Keys(targets)) {
		out = append(out, wslMirrorHelper{t: targets[d]})
	}
	return out
}

// wslMirrorHelper adapts an install.WSLTarget to forward.HelperCaller (see
// its contract): the same helper client the installer uses.
type wslMirrorHelper struct{ t *install.WSLTarget }

var _ forward.HelperCaller = wslMirrorHelper{}

func (h wslMirrorHelper) Distro() string                   { return h.t.Distro }
func (h wslMirrorHelper) HelperPath() string               { return h.t.Helper }
func (h wslMirrorHelper) Running(ctx context.Context) bool { return h.t.Running(ctx) }

func (h wslMirrorHelper) Features(ctx context.Context) ([]string, error) {
	return h.t.Features(ctx)
}

// MirrorConfig returns the answer's files and setup with the error, also for
// a copy.io_failed answer (files then are the files that succeeded).
func (h wslMirrorHelper) MirrorConfig(ctx context.Context, header any) ([]clientcfg.FileStatus, json.RawMessage, error) {
	ans, err := h.t.MirrorConfig(ctx, header)
	return ans.Files, ans.Setup, err
}

// mirrorCaps is the agent's mirror hook (agent.Deps.Mirror): the serving
// capabilities with the storage listener's state, and the client's. Each
// part is nil while its role does not run.
type mirrorCaps struct {
	serve   *serve.Service
	storage *storage.Server
	client  *forward.Client
}

func (m mirrorCaps) MirrorCaps() *sample.MirrorCaps {
	if m.serve == nil || m.storage == nil {
		return nil
	}
	c := m.serve.Caps()
	// The listener serving the handler is the storage server's.
	c.Listening = m.storage.Caps().Listening
	return c
}

func (m mirrorCaps) MirrorClientCaps() *sample.MirrorClientCaps {
	if m.client == nil {
		return nil
	}
	return m.client.Caps()
}

// mirrorEnvHook is the installer's and the runtime's MirrorEnv: the client's
// EnvFor, or nil (no mirror) without a client -- never a method value of a
// nil client.
func mirrorEnvHook(c *forward.Client) func(target string) []string {
	if c == nil {
		return nil
	}
	return c.EnvFor
}
