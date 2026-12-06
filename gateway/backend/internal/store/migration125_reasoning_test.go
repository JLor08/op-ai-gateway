// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"op-ai-gateway/internal/routing"
	"reflect"
	"testing"
	"time"
)

// TestMigration125CreatesReasoningTable runs migration 125 on a genuine
// version-124 database that already holds a mapping: the table appears empty
// (no row = automatic), a row round-trips, and re-running the migration is a
// no-op. The cascade on a mapping delete is the conformance suite's
// TestReasoningCascadesOnMappingDelete, on every driver.
func TestMigration125CreatesReasoningTable(t *testing.T) {
	forEachDialectMigratedTo(t, 124, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
		seedMigration78Mappings(ctx, t, s, now, "m125")

		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate to head: %v", err)
		}
		if _, ok, err := s.MappingReasoning(ctx, "m125"); err != nil || ok {
			t.Fatalf("fresh table: ok=%v err=%v, want no row", ok, err)
		}
		want := routing.ReasoningSetting{
			Levels: []string{"off", "low", "high"}, Default: "low",
			Source: routing.CapabilitySourceLlamaCppProps, CheckedAt: now,
		}
		if err := s.UpsertMappingReasoning(ctx, "m125", want); err != nil {
			t.Fatalf("upsert: %v", err)
		}
		got, ok, err := s.MappingReasoning(ctx, "m125")
		if err != nil || !ok {
			t.Fatalf("read: ok=%v err=%v", ok, err)
		}
		if !reflect.DeepEqual(got.Levels, want.Levels) || got.Default != want.Default || got.Source != want.Source || !got.CheckedAt.Equal(now) {
			t.Fatalf("round trip = %+v, want %+v", got, want)
		}
		// Re-running the migration is a no-op (if not exists).
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := migration125Up(ctx, tx, s.dl); err != nil {
			_ = tx.Rollback()
			t.Fatalf("re-run: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	})
}
