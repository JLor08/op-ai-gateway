// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"slices"
	"strings"
	"time"
)

// InstalledPackage is one package the agent of an AI server installed from a
// copy job and reports in its inventory (the sample's installed_packages).
// InstallJobID is the copy job that installed it and the key per server;
// PackageID is the storage catalog package it came from (informational: the
// catalog row may be gone). Digest is the package digest (hex SHA-256 over the
// sorted file list, see the portal's catalogPackageDigest). Path is the
// absolute install directory on the agent's host.
type InstalledPackage struct {
	ServerID, InstallJobID, PackageID string
	Kind, Category, Name, Version     string
	Digest, Path                      string
	Files                             int
	Bytes                             int64
	InstalledAt                       time.Time
}

// InstalledPackageStore persists the installed-package inventory of AI servers.
type InstalledPackageStore interface {
	// ReplaceInstalledPackages makes pkgs the complete inventory of serverID
	// in one transaction (rows' ServerID is forced to serverID). An unknown
	// serverID is ErrNotFound.
	ReplaceInstalledPackages(ctx context.Context, serverID string, pkgs []InstalledPackage) error
	// InstalledPackages lists serverID's inventory ordered by kind, category,
	// name, version, install job id (byte order); always non-nil.
	InstalledPackages(ctx context.Context, serverID string) ([]InstalledPackage, error)
}

// SortInstalledPackages orders packages by kind, category, name, version and
// install job id in byte order; every driver sorts with it so a database
// collation cannot reorder them.
func SortInstalledPackages(pkgs []InstalledPackage) {
	slices.SortFunc(pkgs, func(a, b InstalledPackage) int {
		return strings.Compare(
			strings.Join([]string{a.Kind, a.Category, a.Name, a.Version, a.InstallJobID}, "\x00"),
			strings.Join([]string{b.Kind, b.Category, b.Name, b.Version, b.InstallJobID}, "\x00"))
	})
}
