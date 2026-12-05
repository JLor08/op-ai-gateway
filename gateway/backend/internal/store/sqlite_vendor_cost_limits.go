// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"fmt"
	"op-ai-gateway/internal/routing"
	"time"
)

// VendorAccountCostLimits lists accountID's cost limits (migration 123): 0..2
// rows, per_user before total. Always non-nil.
func (s *SQLStore) VendorAccountCostLimits(ctx context.Context, accountID string) ([]routing.VendorAccountCostLimit, error) {
	rows, err := s.query(ctx, `
		select account_id, scope, amount, currency, period, tolerance_pct, updated_at
		from vendor_account_cost_limits where account_id = ?
		order by case scope when 'per_user' then 0 else 1 end`, accountID)
	if err != nil {
		return nil, fmt.Errorf("vendor account cost limits: %w", err)
	}
	defer rows.Close()
	out := make([]routing.VendorAccountCostLimit, 0, 2)
	for rows.Next() {
		var l routing.VendorAccountCostLimit
		var scope string
		if err := rows.Scan(&l.AccountID, &scope, &l.Amount, &l.Currency, &l.Period, &l.TolerancePct, &l.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan vendor account cost limit: %w", err)
		}
		l.Scope = routing.VendorCostLimitScope(scope)
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate vendor account cost limits: %w", err)
	}
	return out, nil
}

// SetVendorAccountCostLimit upserts the limit on (account_id, scope) and stamps
// updated_at. An unknown account is ErrNotFound (the FK).
func (s *SQLStore) SetVendorAccountCostLimit(ctx context.Context, l routing.VendorAccountCostLimit) error {
	_, err := s.exec(ctx, `
		insert into vendor_account_cost_limits
			(account_id, scope, amount, currency, period, tolerance_pct, updated_at)
		values (?, ?, ?, ?, ?, ?, ?)
		on conflict(account_id, scope) do update set
			amount = excluded.amount,
			currency = excluded.currency,
			period = excluded.period,
			tolerance_pct = excluded.tolerance_pct,
			updated_at = excluded.updated_at`,
		l.AccountID, string(l.Scope), l.Amount, l.Currency, l.Period, l.TolerancePct, time.Now().UTC())
	if err != nil {
		if s.dl.isForeignKeyViolation(err) {
			return ErrNotFound
		}
		return fmt.Errorf("set vendor account cost limit: %w", err)
	}
	return nil
}

// DeleteVendorAccountCostLimit removes one scope's limit; a missing row is nil.
func (s *SQLStore) DeleteVendorAccountCostLimit(ctx context.Context, accountID string, scope routing.VendorCostLimitScope) error {
	_, err := s.exec(ctx, `delete from vendor_account_cost_limits where account_id = ? and scope = ?`,
		accountID, string(scope))
	if err != nil {
		return fmt.Errorf("delete vendor account cost limit: %w", err)
	}
	return nil
}
