// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"cmp"
	"context"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Mirror read keys (issue and rotation) and the one-time setup commands an
// AI server's admin runs (service_mirror.go holds sources and profiles,
// service_mirror_storage.go settings and assignments).

const (
	// mirrorKeyBytes is the random length of a read key (64 hex chars).
	mirrorKeyBytes = 32
	// The forwarder's port range (mirror_client_port).
	minMirrorClientPort = 1024
	maxMirrorClientPort = 65535
)

var mirrorShellSafeRE = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// newMirrorKey returns a fresh read key, sealed. A disk store without a
// cipher is ErrMirrorSecretKeyRequired.
func (s *Service) newMirrorKey() (string, error) {
	plain, err := compactRandomHexWithError(mirrorKeyBytes)
	if err != nil {
		return "", err
	}
	sealed, err := s.sealSecret(plain)
	if errors.Is(err, ErrSMTPKeyRequired) {
		return "", ErrMirrorSecretKeyRequired
	}
	return sealed, err
}

// RotateServerMirrorKey replaces every mirror key the server holds, its ai
// read key and its storage peer key alike (system scope only). A server
// holding none is ErrMirrorNotFound.
func (s *Service) RotateServerMirrorKey(ctx context.Context, p auth.Token, serverID string) error {
	if !isSystem(p) {
		return ErrPrincipalForbidden
	}
	return s.mirrorWrite(ctx, func(st mirrorState) ([]string, error) {
		srv, err := s.mirrorServer(ctx, serverID)
		if err != nil {
			return nil, err
		}
		rotated, err := s.rotatedMirrorIdentities(st, srv.ID)
		if err != nil {
			return nil, err
		}
		if len(rotated) == 0 {
			return nil, ErrMirrorNotFound
		}
		return s.putRotatedMirrorIdentities(ctx, srv.ID, rotated)
	})
}

// putRotatedMirrorIdentities stores the rotated identities and returns the
// server to publish. A failure after the first store is a partial write.
func (s *Service) putRotatedMirrorIdentities(ctx context.Context, serverID string, rotated []routing.MirrorIdentity) ([]string, error) {
	for i, id := range rotated {
		if err := s.routes.PutMirrorIdentity(ctx, id); err != nil {
			err = mirrorStoreErr(err)
			if i > 0 {
				// An earlier key is already rotated.
				return []string{serverID}, partialMirrorWrite(err)
			}
			return nil, err
		}
	}
	return []string{serverID}, nil
}

// rotatedMirrorIdentities returns the identities of server serverID, each
// with a fresh sealed key.
func (s *Service) rotatedMirrorIdentities(st mirrorState, serverID string) ([]routing.MirrorIdentity, error) {
	var rotated []routing.MirrorIdentity
	now := s.clock().UTC()
	for _, id := range st.identities {
		if id.ServerID != serverID {
			continue
		}
		sealed, err := s.newMirrorKey()
		if err != nil {
			return nil, err
		}
		id.KeySealed, id.KeyCreatedAt, id.UpdatedAt = sealed, now, now
		rotated = append(rotated, id)
	}
	return rotated, nil
}

// Optional mirror-setup flags a target's binary reports (MirrorSetupStatus
// Flags): --hf, and --no-pypi for a profile without a pypi source (a binary
// without it applies its --pypi default).
const (
	mirrorSetupFlagHF     = "hf"
	mirrorSetupFlagNoPypi = "no-pypi"
)

// mirrorSetupCommands builds the one-time system setup command of each
// target the client reports a setup binary for: native or wsl:<distro>, in
// the agent's order; a target without a binary, or whose binary is not an
// absolute path (a leading dash would read as a sudo option), is skipped.
// The binary is single-quoted against every shell metacharacter
// (shellQuote). The flags come from the profile (mirrorPrimarySources) and
// what the target's binary supports (mirrorSetupArgs); a target that cannot
// express the profile, a client that never reported, or a port outside the
// forwarder's range yields none.
func mirrorSetupCommands(prof routing.MirrorProfile, sources map[string]routing.MirrorSource, client *MirrorClientCaps, containers bool) []MirrorSetupCommandDTO {
	out := []MirrorSetupCommandDTO{}
	if client == nil || client.Port < minMirrorClientPort || client.Port > maxMirrorClientPort {
		return out
	}
	p := mirrorSetupProfile{port: client.Port, containers: containers}
	p.pypi, p.extras, p.hf = mirrorPrimarySources(prof, sources)
	if p.pypi == "" && p.hf == "" {
		return out
	}
	seen := map[string]bool{}
	for _, set := range client.Setup {
		native := set.Target == routing.StorageInstallTargetNative
		wsl := strings.HasPrefix(set.Target, "wsl:") && len(set.Target) > len("wsl:")
		if !strings.HasPrefix(set.Binary, "/") || (!native && !wsl) || seen[set.Target] {
			continue
		}
		seen[set.Target] = true
		if args, ok := p.args(set.Flags); ok {
			out = append(out, MirrorSetupCommandDTO{Target: set.Target, Command: "sudo " + shellQuote(set.Binary) + " " + args})
		}
	}
	return out
}

// mirrorSetupProfile is what a setup command expresses of a profile.
type mirrorSetupProfile struct {
	port       int
	pypi       string   // the primary pypi source, "" for none
	extras     []string // the other pypi sources, in profile order
	hf         string   // the primary huggingface source, "" for none
	containers bool
}

// args are the mirror-setup arguments for a binary supporting flags: --pypi
// with the extras when the profile has pypi, else --no-pypi (none when the
// binary lacks it); --hf when the profile has a huggingface source and the
// binary supports it. ok is false when nothing of the profile can be set up.
func (p mirrorSetupProfile) args(flags []string) (string, bool) {
	hf := p.hf != "" && slices.Contains(flags, mirrorSetupFlagHF)
	if p.pypi == "" && !hf {
		return "", false
	}
	args := "mirror-setup --port " + strconv.Itoa(p.port) + " --system-tools"
	switch {
	case p.pypi != "":
		args += " --pypi " + p.pypi
		if len(p.extras) > 0 {
			args += " --pypi-extra " + strings.Join(p.extras, ",")
		}
	case slices.Contains(flags, mirrorSetupFlagNoPypi):
		args += " --no-pypi"
	default:
		// The binary would apply its --pypi default.
		return "", false
	}
	if hf {
		args += " --hf " + p.hf
	}
	if p.containers {
		args += " --containers"
	}
	return args, true
}

// mirrorPrimarySources are the names of prof's sources a setup command
// points at: its pypi primary ("" for none) with the other pypi sources in
// profile order, and its huggingface primary, else its first huggingface
// source ("" for none; the forwarder's choice, so a recorded setup and the
// routes agree).
func mirrorPrimarySources(prof routing.MirrorProfile, sources map[string]routing.MirrorSource) (pypi string, extras []string, hf string) {
	var firstHF string
	for _, ps := range prof.Sources {
		src, ok := sources[ps.SourceID]
		switch {
		case !ok:
		case src.Type == mirrorPrefillUVType && ps.Primary:
			pypi = src.Name
		case src.Type == mirrorPrefillUVType:
			extras = append(extras, src.Name)
		case src.Type == mirrorHFType && ps.Primary:
			hf = src.Name
		case src.Type == mirrorHFType && firstHF == "":
			firstHF = src.Name
		}
	}
	return pypi, extras, cmp.Or(hf, firstHF)
}

// shellQuote quotes s for a POSIX shell unless it is plainly safe: in single
// quotes, which nothing but a quote ends, with each embedded quote closed,
// escaped and reopened:
//
//	'\''
func shellQuote(s string) string {
	if mirrorShellSafeRE.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
