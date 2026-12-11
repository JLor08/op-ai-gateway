// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"time"
)

// encodeMirrorJSON marshals a slice or map column value; a nil one is stored
// as its empty JSON form so every driver reads it back non-nil.
func encodeMirrorJSON(v any, empty string) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	if string(b) == "null" {
		return empty, nil
	}
	return string(b), nil
}

func decodeMirrorStrings(raw, column string) ([]string, error) {
	out := []string{}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, fmt.Errorf("decode %s: %w", column, err)
	}
	if out == nil {
		out = []string{}
	}
	return out, nil
}

// inMirrorTx runs fn in one transaction and commits it when fn succeeds.
func (s *SQLStore) inMirrorTx(ctx context.Context, what string, fn func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin %s: %w", what, err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit %s: %w", what, err)
	}
	return nil
}

// mirrorServerExists checks the server foreign key inside tx, so an unknown
// server is ErrNotFound before any write (a failed statement would abort a
// postgres transaction).
func (s *SQLStore) mirrorServerExists(ctx context.Context, tx *sql.Tx, serverID string) error {
	var n int
	if err := tx.QueryRowContext(ctx, s.dl.rebind(`select count(*) from ai_servers where id = ?`), serverID).Scan(&n); err != nil {
		return fmt.Errorf("check server: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// byteOrder is col compared in byte order: postgres sorts text by the
// database collation, so it gets collate "C"; sqlite's default is binary.
func (s *SQLStore) byteOrder(col string) string {
	if s.dl.name() == "postgres" {
		return col + ` collate "C"`
	}
	return col
}

// --- sources

func (s *SQLStore) MirrorSources(ctx context.Context) ([]routing.MirrorSource, error) {
	rows, err := s.query(ctx, `select id, name, type, config_json, redirect_hosts_json, variant_group, sync, created_at, updated_at
		from mirror_sources`)
	if err != nil {
		return nil, fmt.Errorf("list mirror sources: %w", err)
	}
	defer rows.Close()
	out := []routing.MirrorSource{}
	for rows.Next() {
		var (
			src       routing.MirrorSource
			redirects string
			sync      int64
		)
		if err := rows.Scan(&src.ID, &src.Name, &src.Type, &src.ConfigJSON, &redirects, &src.VariantGroup, &sync,
			&src.CreatedAt, &src.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan mirror source: %w", err)
		}
		if src.RedirectHosts, err = decodeMirrorStrings(redirects, "mirror_sources.redirect_hosts_json"); err != nil {
			return nil, err
		}
		src.Sync = sync != 0
		src.CreatedAt, src.UpdatedAt = src.CreatedAt.UTC(), src.UpdatedAt.UTC()
		out = append(out, src)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	routing.SortMirrorSources(out)
	return out, nil
}

// CreateMirrorSource inserts src; a taken name or id is ErrMirrorNameTaken.
func (s *SQLStore) CreateMirrorSource(ctx context.Context, src routing.MirrorSource) error {
	redirects, err := encodeMirrorJSON(src.RedirectHosts, "[]")
	if err != nil {
		return fmt.Errorf("encode redirect hosts: %w", err)
	}
	if _, err := s.exec(ctx, `insert into mirror_sources
		(id, name, type, config_json, redirect_hosts_json, variant_group, sync, created_at, updated_at)
		values (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		src.ID, src.Name, src.Type, src.ConfigJSON, redirects, src.VariantGroup, src.Sync, src.CreatedAt, src.UpdatedAt); err != nil {
		if s.dl.isUniqueViolation(err) {
			return routing.ErrMirrorNameTaken
		}
		return fmt.Errorf("insert mirror source: %w", err)
	}
	return nil
}

// UpdateMirrorSource rewrites every field of src but created_at.
func (s *SQLStore) UpdateMirrorSource(ctx context.Context, src routing.MirrorSource) error {
	redirects, err := encodeMirrorJSON(src.RedirectHosts, "[]")
	if err != nil {
		return fmt.Errorf("encode redirect hosts: %w", err)
	}
	res, err := s.exec(ctx, `update mirror_sources set name = ?, type = ?, config_json = ?, redirect_hosts_json = ?,
		variant_group = ?, sync = ?, updated_at = ? where id = ?`,
		src.Name, src.Type, src.ConfigJSON, redirects, src.VariantGroup, src.Sync, src.UpdatedAt, src.ID)
	if err != nil {
		if s.dl.isUniqueViolation(err) {
			return routing.ErrMirrorNameTaken
		}
		return fmt.Errorf("update mirror source: %w", err)
	}
	return mirrorRequireAffected(res)
}

func (s *SQLStore) DeleteMirrorSource(ctx context.Context, id string) error {
	res, err := s.exec(ctx, `delete from mirror_sources where id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete mirror source: %w", err)
	}
	return mirrorRequireAffected(res)
}

// mirrorRequireAffected maps a write that touched no row to
// ErrMirrorNotFound.
func mirrorRequireAffected(res sql.Result) error {
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("rows affected: %w", err)
	}
	if n == 0 {
		return routing.ErrMirrorNotFound
	}
	return nil
}

// --- profiles

func (s *SQLStore) MirrorProfiles(ctx context.Context) ([]routing.MirrorProfile, error) {
	rows, err := s.query(ctx, `select id, name, target_json, created_at, updated_at from mirror_profiles`)
	if err != nil {
		return nil, fmt.Errorf("list mirror profiles: %w", err)
	}
	out := []routing.MirrorProfile{}
	byID := map[string]int{}
	for rows.Next() {
		var (
			p      routing.MirrorProfile
			target string
		)
		if err := rows.Scan(&p.ID, &p.Name, &target, &p.CreatedAt, &p.UpdatedAt); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan mirror profile: %w", err)
		}
		p.Target = map[string]string{}
		if err := json.Unmarshal([]byte(target), &p.Target); err != nil {
			rows.Close()
			return nil, fmt.Errorf("decode mirror_profiles.target_json: %w", err)
		}
		if p.Target == nil {
			p.Target = map[string]string{}
		}
		p.Sources, p.Prefill = []routing.MirrorProfileSource{}, []routing.MirrorPrefillEntry{}
		p.CreatedAt, p.UpdatedAt = p.CreatedAt.UTC(), p.UpdatedAt.UTC()
		byID[p.ID] = len(out)
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if err := s.loadMirrorProfileSources(ctx, out, byID); err != nil {
		return nil, err
	}
	if err := s.loadMirrorPrefillEntries(ctx, out, byID); err != nil {
		return nil, err
	}
	routing.SortMirrorProfiles(out)
	return out, nil
}

func (s *SQLStore) loadMirrorProfileSources(ctx context.Context, out []routing.MirrorProfile, byID map[string]int) error {
	rows, err := s.query(ctx, `select profile_id, source_id, primary_source, port_offset from mirror_profile_sources order by profile_id, position`)
	if err != nil {
		return fmt.Errorf("list mirror profile sources: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			profileID string
			ps        routing.MirrorProfileSource
			primary   int64
			offset    int64
		)
		if err := rows.Scan(&profileID, &ps.SourceID, &primary, &offset); err != nil {
			return fmt.Errorf("scan mirror profile source: %w", err)
		}
		ps.Primary = primary != 0
		ps.PortOffset = int(offset)
		if i, ok := byID[profileID]; ok {
			out[i].Sources = append(out[i].Sources, ps)
		}
	}
	return rows.Err()
}

func (s *SQLStore) loadMirrorPrefillEntries(ctx context.Context, out []routing.MirrorProfile, byID map[string]int) error {
	rows, err := s.query(ctx, `select profile_id, type, spec from mirror_prefill_entries order by profile_id, position`)
	if err != nil {
		return fmt.Errorf("list mirror prefill entries: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			profileID string
			e         routing.MirrorPrefillEntry
		)
		if err := rows.Scan(&profileID, &e.Type, &e.Spec); err != nil {
			return fmt.Errorf("scan mirror prefill entry: %w", err)
		}
		if i, ok := byID[profileID]; ok {
			out[i].Prefill = append(out[i].Prefill, e)
		}
	}
	return rows.Err()
}

// insertMirrorProfileParts writes p's sources and entries, positions from
// their order; a source listed twice is ErrConflict.
func (s *SQLStore) insertMirrorProfileParts(ctx context.Context, tx *sql.Tx, p routing.MirrorProfile) error {
	for i, ps := range p.Sources {
		if _, err := s.execOn(ctx, tx, `insert into mirror_profile_sources (profile_id, source_id, position, primary_source, port_offset)
			values (?, ?, ?, ?, ?)`, p.ID, ps.SourceID, i, ps.Primary, ps.PortOffset); err != nil {
			if s.dl.isUniqueViolation(err) {
				return ErrConflict
			}
			return fmt.Errorf("insert mirror profile source: %w", err)
		}
	}
	for i, e := range p.Prefill {
		if _, err := s.execOn(ctx, tx, `insert into mirror_prefill_entries (profile_id, position, type, spec)
			values (?, ?, ?, ?)`, p.ID, i, e.Type, e.Spec); err != nil {
			return fmt.Errorf("insert mirror prefill entry: %w", err)
		}
	}
	return nil
}

// CreateMirrorProfile inserts p with its sources and entries in one
// transaction.
func (s *SQLStore) CreateMirrorProfile(ctx context.Context, p routing.MirrorProfile) error {
	target, err := encodeMirrorJSON(p.Target, "{}")
	if err != nil {
		return fmt.Errorf("encode profile target: %w", err)
	}
	return s.inMirrorTx(ctx, "create mirror profile", func(tx *sql.Tx) error {
		if _, err := s.execOn(ctx, tx, `insert into mirror_profiles (id, name, target_json, created_at, updated_at)
			values (?, ?, ?, ?, ?)`, p.ID, p.Name, target, p.CreatedAt, p.UpdatedAt); err != nil {
			if s.dl.isUniqueViolation(err) {
				return routing.ErrMirrorNameTaken
			}
			return fmt.Errorf("insert mirror profile: %w", err)
		}
		return s.insertMirrorProfileParts(ctx, tx, p)
	})
}

// UpdateMirrorProfile rewrites name, target and updated_at and replaces the
// sources and entries, in one transaction.
func (s *SQLStore) UpdateMirrorProfile(ctx context.Context, p routing.MirrorProfile) error {
	target, err := encodeMirrorJSON(p.Target, "{}")
	if err != nil {
		return fmt.Errorf("encode profile target: %w", err)
	}
	return s.inMirrorTx(ctx, "update mirror profile", func(tx *sql.Tx) error {
		res, err := s.execOn(ctx, tx, `update mirror_profiles set name = ?, target_json = ?, updated_at = ? where id = ?`,
			p.Name, target, p.UpdatedAt, p.ID)
		if err != nil {
			if s.dl.isUniqueViolation(err) {
				return routing.ErrMirrorNameTaken
			}
			return fmt.Errorf("update mirror profile: %w", err)
		}
		if err := mirrorRequireAffected(res); err != nil {
			return err
		}
		for _, q := range []string{
			`delete from mirror_profile_sources where profile_id = ?`,
			`delete from mirror_prefill_entries where profile_id = ?`,
		} {
			if _, err := s.execOn(ctx, tx, q, p.ID); err != nil {
				return fmt.Errorf("clear mirror profile parts: %w", err)
			}
		}
		return s.insertMirrorProfileParts(ctx, tx, p)
	})
}

// DeleteMirrorProfile removes the profile; its sources and entries cascade.
func (s *SQLStore) DeleteMirrorProfile(ctx context.Context, id string) error {
	res, err := s.exec(ctx, `delete from mirror_profiles where id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete mirror profile: %w", err)
	}
	return mirrorRequireAffected(res)
}

// --- storage server settings

func (s *SQLStore) StorageMirrorSettingsAll(ctx context.Context) ([]routing.StorageMirrorSettings, error) {
	rows, err := s.query(ctx, `select server_id, internet, retention, max_bytes, updated_at from storage_mirror_settings`)
	if err != nil {
		return nil, fmt.Errorf("list storage mirror settings: %w", err)
	}
	out := []routing.StorageMirrorSettings{}
	byID := map[string]int{}
	for rows.Next() {
		var (
			st       routing.StorageMirrorSettings
			internet int64
		)
		if err := rows.Scan(&st.ServerID, &internet, &st.Retention, &st.MaxBytes, &st.UpdatedAt); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan storage mirror settings: %w", err)
		}
		st.Internet = internet != 0
		st.UpdatedAt = st.UpdatedAt.UTC()
		st.Sources = []routing.StorageMirrorSource{}
		byID[st.ServerID] = len(out)
		out = append(out, st)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	srcRows, err := s.query(ctx, `select server_id, source_id, priority, credential_env from storage_mirror_sources`)
	if err != nil {
		return nil, fmt.Errorf("list storage mirror sources: %w", err)
	}
	defer srcRows.Close()
	for srcRows.Next() {
		var (
			serverID string
			src      routing.StorageMirrorSource
		)
		if err := srcRows.Scan(&serverID, &src.SourceID, &src.Priority, &src.CredentialEnv); err != nil {
			return nil, fmt.Errorf("scan storage mirror source: %w", err)
		}
		if i, ok := byID[serverID]; ok {
			out[i].Sources = append(out[i].Sources, src)
		}
	}
	if err := srcRows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		routing.SortStorageMirrorSources(out[i].Sources)
	}
	routing.SortStorageMirrorSettings(out)
	return out, nil
}

// PutStorageMirrorSettings upserts st and replaces its served sources in one
// transaction. An unknown server is ErrNotFound; a source listed twice is
// ErrConflict.
func (s *SQLStore) PutStorageMirrorSettings(ctx context.Context, st routing.StorageMirrorSettings) error {
	return s.inMirrorTx(ctx, "put storage mirror settings", func(tx *sql.Tx) error {
		if err := s.mirrorServerExists(ctx, tx, st.ServerID); err != nil {
			return err
		}
		if _, err := s.execOn(ctx, tx, `insert into storage_mirror_settings (server_id, internet, retention, max_bytes, updated_at)
			values (?, ?, ?, ?, ?)
			on conflict (server_id) do update set internet = excluded.internet, retention = excluded.retention,
				max_bytes = excluded.max_bytes, updated_at = excluded.updated_at`,
			st.ServerID, st.Internet, st.Retention, st.MaxBytes, st.UpdatedAt); err != nil {
			return fmt.Errorf("upsert storage mirror settings: %w", err)
		}
		if _, err := s.execOn(ctx, tx, `delete from storage_mirror_sources where server_id = ?`, st.ServerID); err != nil {
			return fmt.Errorf("clear storage mirror sources: %w", err)
		}
		for _, src := range st.Sources {
			if _, err := s.execOn(ctx, tx, `insert into storage_mirror_sources (server_id, source_id, priority, credential_env)
				values (?, ?, ?, ?)`, st.ServerID, src.SourceID, src.Priority, src.CredentialEnv); err != nil {
				if s.dl.isUniqueViolation(err) {
					return ErrConflict
				}
				return fmt.Errorf("insert storage mirror source: %w", err)
			}
		}
		return nil
	})
}

// --- identities

func (s *SQLStore) MirrorIdentities(ctx context.Context) ([]routing.MirrorIdentity, error) {
	rows, err := s.query(ctx, `select server_id, kind, profile_id, container_access, key_sealed, key_created_at, updated_at
		from mirror_identities`)
	if err != nil {
		return nil, fmt.Errorf("list mirror identities: %w", err)
	}
	defer rows.Close()
	out := []routing.MirrorIdentity{}
	for rows.Next() {
		var (
			id        routing.MirrorIdentity
			profileID sql.NullString
			container int64
		)
		if err := rows.Scan(&id.ServerID, &id.Kind, &profileID, &container, &id.KeySealed, &id.KeyCreatedAt, &id.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan mirror identity: %w", err)
		}
		id.ProfileID = profileID.String
		id.ContainerAccess = container != 0
		id.KeyCreatedAt, id.UpdatedAt = id.KeyCreatedAt.UTC(), id.UpdatedAt.UTC()
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	routing.SortMirrorIdentities(out)
	return out, nil
}

// PutMirrorIdentity upserts the identity of (server, kind); an empty
// ProfileID is stored as NULL. An unknown server is ErrNotFound.
func (s *SQLStore) PutMirrorIdentity(ctx context.Context, id routing.MirrorIdentity) error {
	if _, err := s.exec(ctx, `insert into mirror_identities
		(server_id, kind, profile_id, container_access, key_sealed, key_created_at, updated_at)
		values (?, ?, ?, ?, ?, ?, ?)
		on conflict (server_id, kind) do update set profile_id = excluded.profile_id,
			container_access = excluded.container_access, key_sealed = excluded.key_sealed,
			key_created_at = excluded.key_created_at, updated_at = excluded.updated_at`,
		id.ServerID, id.Kind, nullableString(id.ProfileID), id.ContainerAccess, id.KeySealed, id.KeyCreatedAt, id.UpdatedAt); err != nil {
		if s.dl.isForeignKeyViolation(err) {
			return ErrNotFound
		}
		return fmt.Errorf("upsert mirror identity: %w", err)
	}
	return nil
}

// DeleteMirrorIdentity removes the server's identity of kind only.
func (s *SQLStore) DeleteMirrorIdentity(ctx context.Context, serverID, kind string) error {
	res, err := s.exec(ctx, `delete from mirror_identities where server_id = ? and kind = ?`, serverID, kind)
	if err != nil {
		return fmt.Errorf("delete mirror identity: %w", err)
	}
	return mirrorRequireAffected(res)
}

// --- prefill runs

const mirrorPrefillRunColumns = `id, profile_id, resolver_server_id, state, code, trigger_kind, entries_json, created_at, started_at, finished_at, progress_at`

// mirrorPrefillEntryJSON is one entry of mirror_prefill_runs.entries_json.
type mirrorPrefillEntryJSON struct {
	Type string `json:"type"`
	Spec string `json:"spec"`
}

func encodeMirrorPrefillEntries(entries []routing.MirrorPrefillEntry) (string, error) {
	out := make([]mirrorPrefillEntryJSON, 0, len(entries))
	for _, e := range entries {
		out = append(out, mirrorPrefillEntryJSON{Type: e.Type, Spec: e.Spec})
	}
	return encodeMirrorJSON(out, "[]")
}

func decodeMirrorPrefillEntries(raw string) ([]routing.MirrorPrefillEntry, error) {
	var in []mirrorPrefillEntryJSON
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		return nil, fmt.Errorf("decode mirror_prefill_runs.entries_json: %w", err)
	}
	out := make([]routing.MirrorPrefillEntry, 0, len(in))
	for _, e := range in {
		out = append(out, routing.MirrorPrefillEntry{Type: e.Type, Spec: e.Spec})
	}
	return out, nil
}

func (s *SQLStore) listMirrorPrefillRuns(ctx context.Context, q string, args ...any) ([]routing.MirrorPrefillRun, error) {
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list mirror prefill runs: %w", err)
	}
	out := []routing.MirrorPrefillRun{}
	for rows.Next() {
		var (
			r                           routing.MirrorPrefillRun
			entries                     string
			started, finished, progress sql.NullTime
		)
		if err := rows.Scan(&r.ID, &r.ProfileID, &r.ResolverServerID, &r.State, &r.Code, &r.TriggerKind, &entries, &r.CreatedAt,
			&started, &finished, &progress); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan mirror prefill run: %w", err)
		}
		var err error
		if r.Entries, err = decodeMirrorPrefillEntries(entries); err != nil {
			rows.Close()
			return nil, err
		}
		r.CreatedAt = r.CreatedAt.UTC()
		if started.Valid {
			at := started.Time.UTC()
			r.StartedAt = &at
		}
		r.FinishedAt, r.ProgressAt = mirrorNullTime(finished), mirrorNullTime(progress)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if err := s.loadMirrorPrefillRunParts(ctx, out); err != nil {
		return nil, err
	}
	return out, nil
}

// mirrorPrefillRunChunk bounds the run ids bound into one "in (...)" list,
// far below either driver's placeholder limit.
const mirrorPrefillRunChunk = 500

// loadMirrorPrefillRunParts reads the results (by position) and fills (by
// server id, then source name) of runs: one query per child table and chunk
// of run ids, grouped in Go.
func (s *SQLStore) loadMirrorPrefillRunParts(ctx context.Context, runs []routing.MirrorPrefillRun) error {
	byID := make(map[string]int, len(runs))
	for i := range runs {
		runs[i].Results, runs[i].Fills = []routing.MirrorPrefillResult{}, []routing.MirrorPrefillFill{}
		byID[runs[i].ID] = i
	}
	for start := 0; start < len(runs); start += mirrorPrefillRunChunk {
		chunk := runs[start:min(start+mirrorPrefillRunChunk, len(runs))]
		in := strings.TrimSuffix(strings.Repeat("?, ", len(chunk)), ", ")
		ids := make([]any, 0, len(chunk))
		for _, r := range chunk {
			ids = append(ids, r.ID)
		}
		if err := s.loadMirrorPrefillResults(ctx, runs, byID, in, ids); err != nil {
			return err
		}
		if err := s.loadMirrorPrefillFills(ctx, runs, byID, in, ids); err != nil {
			return err
		}
	}
	for i := range runs {
		slices.SortFunc(runs[i].Results, func(a, b routing.MirrorPrefillResult) int { return cmp.Compare(a.Position, b.Position) })
		routing.SortMirrorPrefillFills(runs[i].Fills)
	}
	return nil
}

func (s *SQLStore) loadMirrorPrefillResults(ctx context.Context, runs []routing.MirrorPrefillRun, byID map[string]int, in string, ids []any) error {
	rows, err := s.query(ctx, `select run_id, position, type, spec, state, code, message from mirror_prefill_results
		where run_id in (`+in+`)`, ids...)
	if err != nil {
		return fmt.Errorf("list mirror prefill results: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			runID string
			res   routing.MirrorPrefillResult
		)
		if err := rows.Scan(&runID, &res.Position, &res.Type, &res.Spec, &res.State, &res.Code, &res.Message); err != nil {
			return fmt.Errorf("scan mirror prefill result: %w", err)
		}
		if i, ok := byID[runID]; ok {
			runs[i].Results = append(runs[i].Results, res)
		}
	}
	return rows.Err()
}

func (s *SQLStore) loadMirrorPrefillFills(ctx context.Context, runs []routing.MirrorPrefillRun, byID map[string]int, in string, ids []any) error {
	rows, err := s.query(ctx, `select run_id, server_id, source_name, holder_server_id, paths_json, state, done, failed, code,
		progress_at from mirror_prefill_fills where run_id in (`+in+`)`, ids...)
	if err != nil {
		return fmt.Errorf("list mirror prefill fills: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			runID    string
			f        routing.MirrorPrefillFill
			paths    string
			progress sql.NullTime
		)
		if err := rows.Scan(&runID, &f.ServerID, &f.SourceName, &f.HolderServerID, &paths, &f.State, &f.Done, &f.Failed, &f.Code, &progress); err != nil {
			return fmt.Errorf("scan mirror prefill fill: %w", err)
		}
		f.ProgressAt = mirrorNullTime(progress)
		if f.Paths, err = decodeMirrorStrings(paths, "mirror_prefill_fills.paths_json"); err != nil {
			return err
		}
		if i, ok := byID[runID]; ok {
			runs[i].Fills = append(runs[i].Fills, f)
		}
	}
	return rows.Err()
}

func (s *SQLStore) insertMirrorPrefillResults(ctx context.Context, tx *sql.Tx, runID string, results []routing.MirrorPrefillResult) error {
	for _, res := range results {
		if _, err := s.execOn(ctx, tx, `insert into mirror_prefill_results (run_id, position, type, spec, state, code, message)
			values (?, ?, ?, ?, ?, ?, ?)`, runID, res.Position, res.Type, res.Spec, res.State, res.Code, res.Message); err != nil {
			if s.dl.isUniqueViolation(err) {
				return ErrConflict
			}
			return fmt.Errorf("insert mirror prefill result: %w", err)
		}
	}
	return nil
}

// upsertMirrorPrefillFill writes one fill of runID keyed by (server, source).
func (s *SQLStore) upsertMirrorPrefillFill(ctx context.Context, ex execer, runID string, f routing.MirrorPrefillFill) error {
	paths, err := encodeMirrorJSON(f.Paths, "[]")
	if err != nil {
		return fmt.Errorf("encode fill paths: %w", err)
	}
	if _, err := s.execOn(ctx, ex, `insert into mirror_prefill_fills
		(run_id, server_id, source_name, holder_server_id, paths_json, state, done, failed, code, progress_at)
		values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		on conflict (run_id, server_id, source_name) do update set holder_server_id = excluded.holder_server_id,
			paths_json = excluded.paths_json, state = excluded.state, done = excluded.done,
			failed = excluded.failed, code = excluded.code, progress_at = excluded.progress_at`,
		runID, f.ServerID, f.SourceName, f.HolderServerID, paths, f.State, f.Done, f.Failed, f.Code, f.ProgressAt); err != nil {
		if s.dl.isForeignKeyViolation(err) {
			return routing.ErrMirrorNotFound
		}
		return fmt.Errorf("upsert mirror prefill fill: %w", err)
	}
	return nil
}

// CreateMirrorPrefillRun inserts run with any results and fills it carries in
// one transaction; a taken id (or a duplicate result position or fill key) is
// ErrConflict.
func (s *SQLStore) CreateMirrorPrefillRun(ctx context.Context, run routing.MirrorPrefillRun) error {
	entries, err := encodeMirrorPrefillEntries(run.Entries)
	if err != nil {
		return fmt.Errorf("encode prefill entries: %w", err)
	}
	return s.inMirrorTx(ctx, "create mirror prefill run", func(tx *sql.Tx) error {
		if _, err := s.execOn(ctx, tx, `insert into mirror_prefill_runs (`+mirrorPrefillRunColumns+`)
			values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			run.ID, run.ProfileID, run.ResolverServerID, run.State, run.Code, run.TriggerKind, entries, run.CreatedAt,
			run.StartedAt, run.FinishedAt, run.ProgressAt); err != nil {
			if s.dl.isUniqueViolation(err) {
				return ErrConflict
			}
			return fmt.Errorf("insert mirror prefill run: %w", err)
		}
		if err := s.insertMirrorPrefillResults(ctx, tx, run.ID, run.Results); err != nil {
			return err
		}
		return s.insertMirrorPrefillFills(ctx, tx, run.ID, run.Fills)
	})
}

// insertMirrorPrefillFills writes the fills of a new run; a duplicate
// (server, source) key is ErrConflict.
func (s *SQLStore) insertMirrorPrefillFills(ctx context.Context, tx *sql.Tx, runID string, fills []routing.MirrorPrefillFill) error {
	seen := make(map[[2]string]bool, len(fills))
	for _, f := range fills {
		k := [2]string{f.ServerID, f.SourceName}
		if seen[k] {
			return ErrConflict
		}
		seen[k] = true
		if err := s.upsertMirrorPrefillFill(ctx, tx, runID, f); err != nil {
			return err
		}
	}
	return nil
}

// UpdateMirrorPrefillRun writes the run's resolver, state, code and times.
func (s *SQLStore) UpdateMirrorPrefillRun(ctx context.Context, run routing.MirrorPrefillRun) error {
	res, err := s.exec(ctx, `update mirror_prefill_runs set resolver_server_id = ?, state = ?, code = ?,
		started_at = ?, finished_at = ?, progress_at = ? where id = ?`,
		run.ResolverServerID, run.State, run.Code, run.StartedAt, run.FinishedAt, run.ProgressAt, run.ID)
	if err != nil {
		return fmt.Errorf("update mirror prefill run: %w", err)
	}
	return mirrorRequireAffected(res)
}

// MirrorPrefillRuns lists profileID's runs newest first; a non-positive
// limit means no limit.
func (s *SQLStore) MirrorPrefillRuns(ctx context.Context, profileID string, limit int) ([]routing.MirrorPrefillRun, error) {
	// The id tie-break must be byte order, as routing.SortMirrorPrefillRunsNewestFirst
	// is, or a limit could cut a created_at tie at a different run than the
	// memory store under a non-C collation.
	q := `select ` + mirrorPrefillRunColumns + ` from mirror_prefill_runs where profile_id = ?
		order by created_at desc, ` + s.byteOrder("id") + ` desc`
	args := []any{profileID}
	if limit > 0 {
		q += ` limit ?`
		args = append(args, limit)
	}
	out, err := s.listMirrorPrefillRuns(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	routing.SortMirrorPrefillRunsNewestFirst(out)
	return out, nil
}

// ActiveMirrorPrefillRuns lists every queued, resolving or filling run,
// oldest first.
func (s *SQLStore) ActiveMirrorPrefillRuns(ctx context.Context) ([]routing.MirrorPrefillRun, error) {
	out, err := s.listMirrorPrefillRuns(ctx, `select `+mirrorPrefillRunColumns+` from mirror_prefill_runs
		where state in (?, ?, ?)`, routing.MirrorPrefillQueued, routing.MirrorPrefillResolving, routing.MirrorPrefillFilling)
	if err != nil {
		return nil, err
	}
	routing.SortMirrorPrefillRunsOldestFirst(out)
	return out, nil
}

// mirrorPrefillRunExists checks the run inside tx, so an unknown run is
// ErrMirrorNotFound before any write.
func (s *SQLStore) mirrorPrefillRunExists(ctx context.Context, tx *sql.Tx, runID string) error {
	var n int
	if err := tx.QueryRowContext(ctx, s.dl.rebind(`select count(*) from mirror_prefill_runs where id = ?`), runID).Scan(&n); err != nil {
		return fmt.Errorf("check mirror prefill run: %w", err)
	}
	if n == 0 {
		return routing.ErrMirrorNotFound
	}
	return nil
}

// PutMirrorPrefillResults replaces the run's results in one transaction.
func (s *SQLStore) PutMirrorPrefillResults(ctx context.Context, runID string, results []routing.MirrorPrefillResult) error {
	return s.inMirrorTx(ctx, "put mirror prefill results", func(tx *sql.Tx) error {
		if err := s.mirrorPrefillRunExists(ctx, tx, runID); err != nil {
			return err
		}
		if _, err := s.execOn(ctx, tx, `delete from mirror_prefill_results where run_id = ?`, runID); err != nil {
			return fmt.Errorf("clear mirror prefill results: %w", err)
		}
		return s.insertMirrorPrefillResults(ctx, tx, runID, results)
	})
}

// PutMirrorPrefillFill upserts one fill of the run by (server, source).
func (s *SQLStore) PutMirrorPrefillFill(ctx context.Context, runID string, fill routing.MirrorPrefillFill) error {
	return s.inMirrorTx(ctx, "put mirror prefill fill", func(tx *sql.Tx) error {
		if err := s.mirrorPrefillRunExists(ctx, tx, runID); err != nil {
			return err
		}
		return s.upsertMirrorPrefillFill(ctx, tx, runID, fill)
	})
}

// --- cache deletes

// CreateMirrorCacheDelete inserts d; an unknown server is ErrNotFound (checked
// first, so it wins over a taken id, as in the memory store) and a taken id
// ErrConflict.
func (s *SQLStore) CreateMirrorCacheDelete(ctx context.Context, d routing.MirrorCacheDelete) error {
	return s.inMirrorTx(ctx, "create mirror cache delete", func(tx *sql.Tx) error {
		if err := s.mirrorServerExists(ctx, tx, d.ServerID); err != nil {
			return err
		}
		if _, err := s.execOn(ctx, tx, `insert into mirror_cache_deletes
			(id, server_id, source_name, prefix, exact, state, code, entries, bytes, created_at, finished_at, progress_at)
			values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			d.ID, d.ServerID, d.SourceName, d.Prefix, d.Exact, d.State, d.Code, d.Entries, d.Bytes, d.CreatedAt, d.FinishedAt, d.ProgressAt); err != nil {
			if s.dl.isUniqueViolation(err) {
				return ErrConflict
			}
			return fmt.Errorf("insert mirror cache delete: %w", err)
		}
		return nil
	})
}

// FinishMirrorCacheDelete gives the delete a terminal state, its code, its
// counts and its finish time.
func (s *SQLStore) FinishMirrorCacheDelete(ctx context.Context, id, state, code string, entries, bytes int64, at time.Time) error {
	if !routing.IsTerminalMirrorCacheDeleteState(state) {
		return fmt.Errorf("finish mirror cache delete: %q is not a terminal state", state)
	}
	res, err := s.exec(ctx, `update mirror_cache_deletes set state = ?, code = ?, entries = ?, bytes = ?, finished_at = ? where id = ?`,
		state, code, entries, bytes, at, id)
	if err != nil {
		return fmt.Errorf("finish mirror cache delete: %w", err)
	}
	return mirrorRequireAffected(res)
}

// MarkMirrorCacheDeleteProgress sets an unfinished delete's progress time.
func (s *SQLStore) MarkMirrorCacheDeleteProgress(ctx context.Context, id string, at time.Time) error {
	res, err := s.exec(ctx, `update mirror_cache_deletes set progress_at = ? where id = ? and finished_at is null`, at, id)
	if err != nil {
		return fmt.Errorf("mark mirror cache delete progress: %w", err)
	}
	return mirrorRequireAffected(res)
}

// ActiveMirrorCacheDeletes lists every unfinished delete, oldest first.
func (s *SQLStore) ActiveMirrorCacheDeletes(ctx context.Context) ([]routing.MirrorCacheDelete, error) {
	rows, err := s.query(ctx, `select id, server_id, source_name, prefix, exact, state, code, entries, bytes, created_at, finished_at, progress_at
		from mirror_cache_deletes where finished_at is null`)
	if err != nil {
		return nil, fmt.Errorf("list mirror cache deletes: %w", err)
	}
	defer rows.Close()
	out := []routing.MirrorCacheDelete{}
	for rows.Next() {
		var (
			d                  routing.MirrorCacheDelete
			exact              int64
			finished, progress sql.NullTime
		)
		if err := rows.Scan(&d.ID, &d.ServerID, &d.SourceName, &d.Prefix, &exact, &d.State, &d.Code, &d.Entries, &d.Bytes, &d.CreatedAt, &finished, &progress); err != nil {
			return nil, fmt.Errorf("scan mirror cache delete: %w", err)
		}
		d.Exact = exact != 0
		d.CreatedAt = d.CreatedAt.UTC()
		d.FinishedAt, d.ProgressAt = mirrorNullTime(finished), mirrorNullTime(progress)
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	routing.SortMirrorCacheDeletesOldestFirst(out)
	return out, nil
}

// mirrorNullTime is a nullable timestamp as a UTC pointer (nil when NULL).
func mirrorNullTime(t sql.NullTime) *time.Time {
	if !t.Valid {
		return nil
	}
	at := t.Time.UTC()
	return &at
}
