// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"log/slog"
	"math"
	"op-ai-gateway/internal/routing"
	"strings"
	"time"
)

// Bounds of the installed-package delta one sample may carry.
const (
	maxInstalledPackagesPerSample = 4096
	maxInstalledPathBytes         = 4096
	installedDigestHexLen         = 64
)

// agentInstalledPackage is one entry of the telemetry sample's
// installed_packages field (mirrors the agent's sample.InstalledPackage; the
// gateway does not import the agent module). JobID is the copy job that
// installed the package, the ledger key.
type agentInstalledPackage struct {
	JobID       string    `json:"job_id"`
	PackageID   string    `json:"package_id"`
	Kind        string    `json:"kind"`
	Category    string    `json:"category"`
	Name        string    `json:"name"`
	Version     string    `json:"version"`
	Digest      string    `json:"digest"`
	Path        string    `json:"path"`
	Files       int       `json:"files"`
	Bytes       int64     `json:"bytes"`
	InstalledAt time.Time `json:"installed_at"`
}

// sanitizeInstalledPackages turns the reported entries into inventory rows. A
// list longer than maxInstalledPackagesPerSample is rejected as a whole (nil,
// false). An entry is dropped when its job id, package id, name, version or
// category is not a safe segment (as in the storage catalog), its kind is
// neither binary nor model, its digest is not 64 lowercase hex characters, its
// path is not absolute (POSIX, drive letter or UNC) or too long, or its job id
// repeats an earlier one (the stores themselves keep the last row of a
// repeated id; ingest never relies on that). A negative count or size becomes
// 0, a file count above int32 (the column is integer on Postgres) is clamped,
// a missing install time becomes the sample's.
func sanitizeInstalledPackages(in []agentInstalledPackage, serverID string, now time.Time) ([]routing.InstalledPackage, bool) {
	if len(in) > maxInstalledPackagesPerSample {
		return nil, false
	}
	out := make([]routing.InstalledPackage, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, p := range in {
		if !validInstalledPackage(p) {
			continue
		}
		if _, dup := seen[p.JobID]; dup {
			continue
		}
		seen[p.JobID] = struct{}{}
		at := p.InstalledAt.UTC()
		if p.InstalledAt.IsZero() {
			at = now.UTC()
		}
		out = append(out, routing.InstalledPackage{
			ServerID: serverID, InstallJobID: p.JobID, PackageID: p.PackageID, Kind: p.Kind, Category: p.Category,
			Name: p.Name, Version: p.Version, Digest: p.Digest, Path: p.Path,
			Files: min(max(p.Files, 0), math.MaxInt32), Bytes: max(p.Bytes, 0), InstalledAt: at,
		})
	}
	return out, true
}

func validInstalledPackage(p agentInstalledPackage) bool {
	if !routing.ValidStorageSegment(p.JobID) || !routing.ValidStorageSegment(p.Name) {
		return false
	}
	if p.PackageID != "" && !routing.ValidStorageSegment(p.PackageID) {
		return false
	}
	if p.Version != "" && !routing.ValidStorageSegment(p.Version) {
		return false
	}
	if p.Category != "" && !routing.ValidStorageCategory(p.Category) {
		return false
	}
	if p.Kind != routing.StorageKindBinary && p.Kind != routing.StorageKindModel {
		return false
	}
	if len(p.Digest) != installedDigestHexLen || strings.Trim(p.Digest, "0123456789abcdef") != "" {
		return false
	}
	return absoluteReportedPath(p.Path)
}

// absoluteReportedPath reports whether p is an absolute path of the agent's
// host: POSIX ("/..."), a drive letter ("C:\..." or "C:/...") or UNC
// ("\\host\..."), without NUL and at most maxInstalledPathBytes.
func absoluteReportedPath(p string) bool {
	if p == "" || len(p) > maxInstalledPathBytes || strings.ContainsRune(p, 0) {
		return false
	}
	switch {
	case p[0] == '/':
		return true
	case strings.HasPrefix(p, `\\`):
		return len(p) > 2
	case len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/'):
		c := p[0] | 0x20
		return c >= 'a' && c <= 'z'
	}
	return false
}

// writeBackInstalledPackages replaces the server's installed-package inventory
// with the sample's list. Same three states as the binaries delta: absent keeps
// the stored inventory, an empty array records "none installed". Best-effort: a
// store failure or an oversized list is logged and never rejects the sample.
func (s *Server) writeBackInstalledPackages(ctx context.Context, serverID string, reported *[]agentInstalledPackage, now time.Time) {
	if reported == nil || s.Routes == nil {
		return
	}
	rows, ok := sanitizeInstalledPackages(*reported, serverID, now)
	if !ok {
		slog.Debug("agent telemetry: oversized installed packages list ignored", "server_id", serverID)
		return
	}
	if err := s.Routes.ReplaceInstalledPackages(ctx, serverID, rows); err != nil {
		slog.Warn("agent installed packages write failed", "server_id", serverID, "err", err)
	}
}
