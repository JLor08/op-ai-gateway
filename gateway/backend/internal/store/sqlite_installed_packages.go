// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"database/sql"
	"fmt"
	"op-ai-gateway/internal/routing"
	"time"
)

// ReplaceInstalledPackages makes pkgs the complete installed-package
// inventory of serverID in one transaction: the server's rows are deleted and
// pkgs inserted (a repeated install job id keeps the last row; an empty
// target is stored as native). An unknown server is ErrNotFound.
func (s *SQLStore) ReplaceInstalledPackages(ctx context.Context, serverID string, pkgs []routing.InstalledPackage) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin replace installed packages: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var exists int
	if err := tx.QueryRowContext(ctx, s.dl.rebind(`select count(*) from ai_servers where id = ?`), serverID).Scan(&exists); err != nil {
		return fmt.Errorf("check server: %w", err)
	}
	if exists == 0 {
		return ErrNotFound
	}
	if _, err := s.execOn(ctx, tx, `delete from server_installed_packages where server_id = ?`, serverID); err != nil {
		return fmt.Errorf("clear installed packages: %w", err)
	}
	seen := make(map[string]int, len(pkgs))
	rows := make([]routing.InstalledPackage, 0, len(pkgs))
	for _, p := range pkgs {
		if i, dup := seen[p.InstallJobID]; dup {
			rows[i] = p
			continue
		}
		seen[p.InstallJobID] = len(rows)
		rows = append(rows, p)
	}
	for _, p := range rows {
		var verifiedAt *time.Time
		if p.VerifiedAt != nil {
			at := p.VerifiedAt.UTC()
			verifiedAt = &at
		}
		if _, err := s.execOn(ctx, tx, `insert into server_installed_packages
			(server_id, install_job_id, package_id, kind, category, name, version, digest, path, files, bytes, installed_at,
			target, snapshot_digest, verification_state, verification_class, verified_at)
			values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			serverID, p.InstallJobID, p.PackageID, p.Kind, p.Category, p.Name, p.Version, p.Digest, p.Path,
			p.Files, p.Bytes, p.InstalledAt.UTC(), routing.StorageJobInstallTarget(p.Target), p.SnapshotDigest,
			p.VerificationState, p.VerificationClass, verifiedAt); err != nil {
			return fmt.Errorf("insert installed package: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit installed packages: %w", err)
	}
	return nil
}

// InstalledPackages lists serverID's inventory in routing.SortInstalledPackages
// order; it is never nil.
func (s *SQLStore) InstalledPackages(ctx context.Context, serverID string) ([]routing.InstalledPackage, error) {
	rows, err := s.query(ctx, `select server_id, install_job_id, package_id, kind, category, name, version, digest, path, files, bytes, installed_at,
		target, snapshot_digest, verification_state, verification_class, verified_at
		from server_installed_packages where server_id = ?`, serverID)
	if err != nil {
		return nil, fmt.Errorf("list installed packages: %w", err)
	}
	defer rows.Close()
	out := []routing.InstalledPackage{}
	for rows.Next() {
		var (
			p          routing.InstalledPackage
			verifiedAt sql.NullTime
		)
		if err := rows.Scan(&p.ServerID, &p.InstallJobID, &p.PackageID, &p.Kind, &p.Category, &p.Name, &p.Version,
			&p.Digest, &p.Path, &p.Files, &p.Bytes, &p.InstalledAt,
			&p.Target, &p.SnapshotDigest, &p.VerificationState, &p.VerificationClass, &verifiedAt); err != nil {
			return nil, fmt.Errorf("scan installed package: %w", err)
		}
		p.InstalledAt = p.InstalledAt.UTC()
		p.Target = routing.StorageJobInstallTarget(p.Target)
		if verifiedAt.Valid {
			at := verifiedAt.Time.UTC()
			p.VerifiedAt = &at
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	routing.SortInstalledPackages(out)
	return out, nil
}
