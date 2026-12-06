// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"op-ai-gateway/internal/routing"
	"strings"
	"time"
)

// decodeReasoning rebuilds a ReasoningSetting from a row's columns. levels is
// a JSON array; the result's Levels is never nil.
func decodeReasoning(levelsJSON, defaultLevel, source string, checkedAt time.Time) (routing.ReasoningSetting, error) {
	levels := []string{}
	if err := json.Unmarshal([]byte(levelsJSON), &levels); err != nil {
		return routing.ReasoningSetting{}, fmt.Errorf("decode reasoning levels: %w", err)
	}
	if levels == nil {
		levels = []string{}
	}
	return routing.ReasoningSetting{Levels: levels, Default: defaultLevel, Source: source, CheckedAt: checkedAt}, nil
}

// MappingReasoning reads one mapping's reasoning row; ok is false when there
// is none.
func (s *SQLiteStore) MappingReasoning(ctx context.Context, mappingID string) (routing.ReasoningSetting, bool, error) {
	var levels, def, source string
	var checkedAt time.Time
	err := s.queryRow(ctx, `
		select levels, default_level, source, checked_at
		from model_mapping_reasoning where mapping_id = ?`, mappingID).Scan(&levels, &def, &source, &checkedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return routing.ReasoningSetting{}, false, nil
	}
	if err != nil {
		return routing.ReasoningSetting{}, false, fmt.Errorf("read mapping reasoning: %w", err)
	}
	rs, err := decodeReasoning(levels, def, source, checkedAt)
	if err != nil {
		return routing.ReasoningSetting{}, false, err
	}
	return rs, true, nil
}

// MappingReasoningForMappings is the bulk reader: one query per chunk of
// DISTINCT ids (capabilityBatchChunk bounds the parameter list). A mapping
// without a row contributes no key.
func (s *SQLiteStore) MappingReasoningForMappings(ctx context.Context, mappingIDs []string) (map[string]routing.ReasoningSetting, error) {
	ids := make([]string, 0, len(mappingIDs))
	seen := make(map[string]struct{}, len(mappingIDs))
	for _, id := range mappingIDs {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	out := make(map[string]routing.ReasoningSetting, len(ids))
	for start := 0; start < len(ids); start += capabilityBatchChunk {
		end := min(start+capabilityBatchChunk, len(ids))
		chunk := ids[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			placeholders[i] = "?"
			args[i] = id
		}
		rows, err := s.query(ctx,
			"select mapping_id, levels, default_level, source, checked_at "+
				"from model_mapping_reasoning where mapping_id in ("+
				strings.Join(placeholders, ",")+")", args...)
		if err != nil {
			return nil, fmt.Errorf("list reasoning for mappings: %w", err)
		}
		if err := scanReasoningRowsInto(rows, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// scanReasoningRowsInto drains one chunk's rows into out; split out so each
// result set is closed on every exit path.
func scanReasoningRowsInto(rows *sql.Rows, out map[string]routing.ReasoningSetting) error {
	defer rows.Close()
	for rows.Next() {
		var id, levels, def, source string
		var checkedAt time.Time
		if err := rows.Scan(&id, &levels, &def, &source, &checkedAt); err != nil {
			return fmt.Errorf("scan reasoning for mappings: %w", err)
		}
		rs, err := decodeReasoning(levels, def, source, checkedAt)
		if err != nil {
			return err
		}
		out[id] = rs
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate reasoning for mappings: %w", err)
	}
	return nil
}

// UpsertMappingReasoning validates rs and its source
// (routing.ValidateReasoningSource) and writes it, replacing the mapping's
// row only when the incoming source's rank is at least the stored one's
// (capabilityRankCase, the same backstop as UpsertMappingCapabilities), so a
// probe never overwrites a manual row. A refused write is a silent no-op. An
// unknown mappingID fails with the FK violation (model_mapping_reasoning
// references model_mappings), mirroring MemoryStore's ErrNotFound.
func (s *SQLiteStore) UpsertMappingReasoning(ctx context.Context, mappingID string, rs routing.ReasoningSetting) error {
	if err := routing.ValidateReasoningSetting(rs); err != nil {
		return err
	}
	if err := routing.ValidateReasoningSource(rs.Source); err != nil {
		return err
	}
	levels, err := json.Marshal(append([]string{}, rs.Levels...))
	if err != nil {
		return fmt.Errorf("encode reasoning levels: %w", err)
	}
	if _, err := s.exec(ctx, `
		insert into model_mapping_reasoning (mapping_id, levels, default_level, source, checked_at)
		values (?, ?, ?, ?, ?)
		on conflict(mapping_id) do update set
			levels = excluded.levels,
			default_level = excluded.default_level,
			source = excluded.source,
			checked_at = excluded.checked_at
		where `+capabilityRankCase("excluded.source")+` >= `+capabilityRankCase("model_mapping_reasoning.source"),
		mappingID, string(levels), rs.Default, rs.Source, rs.CheckedAt); err != nil {
		return fmt.Errorf("upsert mapping reasoning: %w", err)
	}
	return nil
}

// DeleteMappingReasoning removes the row ("automatisch"). An absent row is a
// benign no-op.
func (s *SQLiteStore) DeleteMappingReasoning(ctx context.Context, mappingID string) error {
	if _, err := s.exec(ctx, `delete from model_mapping_reasoning where mapping_id = ?`, mappingID); err != nil {
		return fmt.Errorf("delete mapping reasoning: %w", err)
	}
	return nil
}
