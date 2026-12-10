// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"regexp"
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

// mirrorSetupCommands builds the one-time system setup command of each
// target the client reports a setup binary for: native or wsl:<distro>, in
// the agent's order; a target without a binary, or whose binary is not an
// absolute path (a leading dash would read as a sudo option), is skipped.
// The binary is single-quoted against every shell metacharacter
// (shellQuote). The pypi flags
// come from the profile (the primary, then the others in profile order); a
// profile without a pypi source, a client that never reported, or a port
// outside the forwarder's range yields none.
func mirrorSetupCommands(prof routing.MirrorProfile, sources map[string]routing.MirrorSource, client *MirrorClientCaps, containers bool) []MirrorSetupCommandDTO {
	out := []MirrorSetupCommandDTO{}
	if client == nil || client.Port < minMirrorClientPort || client.Port > maxMirrorClientPort {
		return out
	}
	primary, extras := mirrorPypiSources(prof, sources)
	if primary == "" {
		return out
	}
	args := "mirror-setup --port " + strconv.Itoa(client.Port) + " --system-tools --pypi " + primary
	if len(extras) > 0 {
		args += " --pypi-extra " + strings.Join(extras, ",")
	}
	if containers {
		args += " --containers"
	}
	seen := map[string]bool{}
	for _, set := range client.Setup {
		native := set.Target == routing.StorageInstallTargetNative
		wsl := strings.HasPrefix(set.Target, "wsl:") && len(set.Target) > len("wsl:")
		if !strings.HasPrefix(set.Binary, "/") || (!native && !wsl) || seen[set.Target] {
			continue
		}
		seen[set.Target] = true
		out = append(out, MirrorSetupCommandDTO{Target: set.Target, Command: "sudo " + shellQuote(set.Binary) + " " + args})
	}
	return out
}

// mirrorPypiSources are the names of prof's pypi sources: the primary ("" for
// none) and the others in profile order.
func mirrorPypiSources(prof routing.MirrorProfile, sources map[string]routing.MirrorSource) (primary string, extras []string) {
	for _, ps := range prof.Sources {
		src, ok := sources[ps.SourceID]
		if !ok || src.Type != mirrorPrimaryType {
			continue
		}
		if ps.Primary {
			primary = src.Name
		} else {
			extras = append(extras, src.Name)
		}
	}
	return primary, extras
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
