// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"op-ai-gateway/internal/routing"
	"strings"
	"time"
)

// SetResourceGroupStorageProvisions atomically REPLACES the storage-access set
// of rgID (delete-then-insert in one transaction), exactly like
// SetResourceGroupProvisions but over resource_group_storage_provisions. An
// unknown rgID is ErrNotFound, a duplicate pair collapses.
func (s *SQLiteStore) SetResourceGroupStorageProvisions(ctx context.Context, rgID string, provisions []routing.ResourceGroupProvision) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("set resource group storage provisions tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var existing string
	err = tx.QueryRowContext(ctx, s.dl.rebind(`select id from resource_groups where id = ?`), rgID).Scan(&existing)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("check resource group: %w", err)
	}
	if _, err := tx.ExecContext(ctx, s.dl.rebind(`delete from resource_group_storage_provisions where resource_group_id = ?`), rgID); err != nil {
		return fmt.Errorf("clear resource group storage provisions: %w", err)
	}
	now := time.Now().UTC()
	for _, p := range provisions {
		if _, err := tx.ExecContext(ctx, s.dl.rebind(`
			insert into resource_group_storage_provisions (resource_group_id, target_kind, target_id, created_at)
			values (?, ?, ?, ?) on conflict (resource_group_id, target_kind, target_id) do nothing`),
			rgID, p.Kind, p.TargetID, now); err != nil {
			return fmt.Errorf("insert resource group storage provision: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit resource group storage provisions: %w", err)
	}
	return nil
}

// ResourceGroupStorageProvisions lists rgID's storage-access pairs ordered by
// target_kind then target_id. Always non-nil, empty when none.
func (s *SQLiteStore) ResourceGroupStorageProvisions(ctx context.Context, rgID string) ([]routing.ResourceGroupProvision, error) {
	rows, err := s.query(ctx, `select target_kind, target_id from resource_group_storage_provisions
		where resource_group_id = ? order by target_kind, target_id`, rgID)
	if err != nil {
		return nil, fmt.Errorf("list resource group storage provisions: %w", err)
	}
	defer rows.Close()
	out := make([]routing.ResourceGroupProvision, 0)
	for rows.Next() {
		var p routing.ResourceGroupProvision
		if err := rows.Scan(&p.Kind, &p.TargetID); err != nil {
			return nil, fmt.Errorf("scan resource group storage provision: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ResourceGroupIDsByStorageProvisionTargets returns the ids of every resource
// group with a storage-access provision for ANY of targetIDs under kind. An
// empty targetIDs returns (nil, nil) without a query.
func (s *SQLiteStore) ResourceGroupIDsByStorageProvisionTargets(ctx context.Context, kind string, targetIDs []string) ([]string, error) {
	if len(targetIDs) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(targetIDs))
	args := make([]any, 0, len(targetIDs)+1)
	args = append(args, kind)
	for i, id := range targetIDs {
		placeholders[i] = "?"
		args = append(args, id)
	}
	rows, err := s.query(ctx, `
		select distinct resource_group_id from resource_group_storage_provisions
		where target_kind = ? and target_id in (`+strings.Join(placeholders, ",")+`)
		order by resource_group_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("resource group ids by storage provision targets: %w", err)
	}
	defer rows.Close()
	out := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan resource group id: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
