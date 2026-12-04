// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// PriceList is the admin-loaded vendor price list. It replaces the embedded
// price snapshot while stored. Source is "url" or "upload"; SourceRef is the
// URL or the uploaded file name; Body is the filtered snapshot JSON.
type PriceList struct {
	Source     string
	SourceRef  string
	LoadedAt   time.Time
	ModelCount int
	Body       string
}

// ActivePriceList returns the stored admin price list, or false when none is
// stored (the embedded snapshot applies).
func (s *SQLStore) ActivePriceList(ctx context.Context) (PriceList, bool, error) {
	var pl PriceList
	err := s.queryRow(ctx,
		`select source, source_ref, loaded_at, model_count, body from pricing_price_list where id = 1`).
		Scan(&pl.Source, &pl.SourceRef, &pl.LoadedAt, &pl.ModelCount, &pl.Body)
	if errors.Is(err, sql.ErrNoRows) {
		return PriceList{}, false, nil
	}
	if err != nil {
		return PriceList{}, false, err
	}
	pl.LoadedAt = pl.LoadedAt.UTC()
	return pl, true, nil
}

// SetActivePriceList stores pl as the one admin price list, replacing any
// earlier one.
func (s *SQLStore) SetActivePriceList(ctx context.Context, pl PriceList) error {
	_, err := s.exec(ctx,
		`insert into pricing_price_list (id, source, source_ref, loaded_at, model_count, body)
		 values (1, ?, ?, ?, ?, ?)
		 on conflict(id) do update set source = excluded.source, source_ref = excluded.source_ref,
		   loaded_at = excluded.loaded_at, model_count = excluded.model_count, body = excluded.body`,
		pl.Source, pl.SourceRef, pl.LoadedAt.UTC(), pl.ModelCount, pl.Body)
	return err
}

// ClearActivePriceList removes the admin price list; the embedded snapshot
// applies again. Clearing when none is stored is not an error.
func (s *SQLStore) ClearActivePriceList(ctx context.Context) error {
	_, err := s.exec(ctx, `delete from pricing_price_list where id = 1`)
	return err
}
