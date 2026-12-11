// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

type migration struct {
	version int
	name    string
	up      func(ctx context.Context, tx *sql.Tx, dl dialect) error
	// rawUp, when set, is used INSTEAD of up. It exists for a migration that
	// needs connection-level control a shared *sql.Tx cannot provide — e.g.
	// migration40Up's SQLite table rebuild must toggle the foreign_keys pragma
	// OUTSIDE any transaction (SQLite documents the toggle as a silent no-op
	// once BEGIN has run), on the SAME physical connection that then runs the
	// rebuild, so the pragma actually takes effect for it. rawUp manages its
	// own transaction and must record its own schema_migrations row (inside
	// that same transaction, so the DDL and the bookkeeping commit atomically —
	// mirroring the up-wrapped path below) rather than relying on the runner.
	rawUp func(ctx context.Context, s *SQLStore, version int, name string) error
}

// migrations is the ordered, forward-only migration list. Append new entries with
// the next version number; NEVER edit or reorder an already-shipped migration.
var migrations = []migration{
	{version: 1, name: "baseline", up: baselineUp},
	{version: 2, name: "user_totp", up: migration2Up},
	{version: 3, name: "server_telemetry_samples", up: migration3Up},
	{version: 4, name: "server_telemetry_bigint_bytes", up: migration4Up},
	{version: 5, name: "application_native_passthrough", up: migration5Up},
	{version: 6, name: "usage_provider_path", up: migration6Up},
	{version: 7, name: "token_model_override_map", up: migration7Up},
	{version: 8, name: "application_loaded_models", up: migration8Up},
	{version: 9, name: "model_mapping_metrics", up: migration9Up},
	{version: 10, name: "application_context_probe", up: migration10Up},
	{version: 11, name: "model_mapping_benchmarks", up: migration11Up},
	{version: 12, name: "application_benchmark_modes", up: migration12Up},
	{version: 13, name: "mapping_concurrency_capacity", up: migration13Up},
	{version: 14, name: "application_capacity_probe", up: migration14Up},
	{version: 15, name: "model_mapping_benchmarks_capacity", up: migration15Up},
	{version: 16, name: "application_admission_queue_timeout", up: migration16Up},
	{version: 17, name: "server_app_path_and_upstream_token", up: migration17Up},
	{version: 18, name: "server_netbird", up: migration18Up},
	{version: 19, name: "server_netbird_groups", up: migration19Up},
	{version: 20, name: "server_netbird_peer_managed", up: migration20Up},
	{version: 21, name: "server_netbird_policy_override", up: migration21Up},
	{version: 22, name: "model_groups", up: migration22Up},
	{version: 23, name: "server_availability_samples", up: migration23Up},
	{version: 24, name: "server_netbird_allow_ping", up: migration24Up},
	{version: 25, name: "server_netbird_ping_exclude", up: migration25Up},
	{version: 26, name: "model_group_traversal", up: migration26Up},
	{version: 27, name: "server_availability_netbird_connected", up: migration27Up},
	{version: 28, name: "server_telemetry_samples_power", up: migration28Up},
	{version: 29, name: "server_hardware", up: migration29Up},
	{version: 30, name: "server_telemetry_samples_cpu_temp", up: migration30Up},
	{version: 31, name: "server_agent_presence_timeout", up: migration31Up},
	{version: 32, name: "model_mappings_vision_capable", up: migration32Up},
	{version: 33, name: "model_mapping_benchmarks_vision_capable", up: migration33Up},
	{version: 34, name: "usage_events_energy", up: migration34Up},
	{version: 35, name: "ai_servers_energy_config", up: migration35Up},
	{version: 36, name: "model_mappings_energy_wh_per_token", up: migration36Up},
	{version: 37, name: "ai_servers_price_unit", up: migration37Up},
	{version: 38, name: "usage_events_cache_write_tokens", up: migration38Up},
	{version: 39, name: "usage_events_session_source_agent", up: migration39Up},
	{version: 40, name: "service_accounts", rawUp: migration40RawUp},
	{version: 41, name: "principal_limits", up: migration41Up},
	{version: 42, name: "route_affinity_user_id_nullable", up: migration42Up},
	{version: 43, name: "float_columns_double_precision", up: migration43Up},
	{version: 44, name: "user_groups", up: migration44Up},
	{version: 45, name: "projects", up: migration45Up},
	{version: 46, name: "projects_coupled_group", up: migration46Up},
	{version: 47, name: "session_elevation", up: migration47Up},
	{version: 48, name: "user_group_managers_permissions", up: migration48Up},
	{version: 49, name: "user_group_managers_can_manage_servers", up: migration49Up},
	{version: 50, name: "server_admin_groups", up: migration50Up},
	{version: 51, name: "user_group_managers_can_manage_services", up: migration51Up},
	{version: 52, name: "service_admin_groups", up: migration52Up},
	{version: 53, name: "user_group_managers_can_manage_resources", up: migration53Up},
	{version: 54, name: "resource_groups", up: migration54Up},
	{version: 55, name: "resource_group_provisions", up: migration55Up},
	{version: 56, name: "api_tokens_server_override", up: migration56Up},
	{version: 57, name: "certificates", up: migration57Up},
	{version: 58, name: "server_certificate_override", up: migration58Up},
	{version: 59, name: "application_proxy_listen_port", up: migration59Up},
	{version: 60, name: "server_https_switch_override", up: migration60Up},
	{version: 61, name: "usage_requested_model", up: migration61Up},
	{version: 62, name: "model_group_selection_settings", up: migration62Up},
	{version: 63, name: "token_unknown_model_redirect", up: migration63Up},
	{version: 64, name: "model_group_min_tps_double_precision", up: migration64Up},
	{version: 65, name: "agent_runtime_manager", up: migration65Up},
	{version: 66, name: "server_runtime_limits", up: migration66Up},
	{version: 67, name: "server_runtime_reports", up: migration67Up},
	{version: 68, name: "application_single_server_agent", up: migration68Up},
	{version: 69, name: "runtime_spec_set_visible_devices", up: migration69Up},
	{version: 70, name: "application_proxy_excluded", up: migration70Up},
	{version: 71, name: "model_mapping_benchmarks_vram_json", up: migration71Up},
	{version: 72, name: "application_endpoint_modes", up: migration72Up},
	{version: 73, name: "runtime_spec_gpu_position_and_visible_devices_mode", up: migration73Up},
	{version: 74, name: "runtime_spec_api_token", up: migration74Up},
	{version: 75, name: "runtime_spec_type_probe", up: migration75Up},
	{version: 76, name: "model_mappings_live_progress_support", up: migration76Up},
	{version: 77, name: "model_mappings_capabilities", up: migration77Up},
	{version: 78, name: "model_mapping_capabilities_table", up: migration78Up},
	{version: 79, name: "model_mappings_drop_capability_columns", up: migration79Up},
	{version: 80, name: "application_responses_live_timings", up: migration80Up},
	{version: 81, name: "usage_events_billing_unit", up: migration81Up},
	{version: 82, name: "vendor_accounts", up: migration82Up},
	{version: 83, name: "vendor_account_model_discovery", up: migration83Up},
	{version: 84, name: "vendor_account_usage_spend_control", up: migration84Up},
	{version: 85, name: "api_token_vendor_provider_access", up: migration85Up},
	{version: 86, name: "vendor_account_base_url", up: migration86Up},
	{version: 87, name: "chat_blobs", up: migration87Up},
	{version: 88, name: "token_claude_model_aliases", up: migration88Up},
	{version: 89, name: "token_claude_effort_compatibility", up: migration89Up},
	{version: 90, name: "user_group_managers_can_manage_vendor_accounts", up: migration90Up},
	{version: 91, name: "vendor_account_admin_groups", up: migration91Up},
	{version: 92, name: "resource_group_vendor_accounts", up: migration92Up},
	{version: 93, name: "runtime_spec_config_files", up: migration93Up},
	{version: 94, name: "model_mapping_cache", up: migration94Up},
	{version: 95, name: "model_mapping_benchmarks_audio_perf", up: migration95Up},
	{version: 96, name: "runtime_spec_ram", up: migration96Up},
	{version: 97, name: "drop_vram_locked", up: migration97Up},
	{version: 98, name: "coresidency_rule_verdict", up: migration98Up},
	{version: 99, name: "application_coresidency_mode", up: migration99Up},
	{version: 100, name: "runtime_spec_instances", up: migration100Up},
	{version: 101, name: "model_mapping_audio_metrics", up: migration101Up},
	{version: 102, name: "route_affinity_instance", up: migration102Up},
	{version: 103, name: "rpc_cluster_columns", up: migration103Up},
	{version: 104, name: "rpc_cluster_tables", up: migration104Up},
	{version: 105, name: "usage_event_hosts", up: migration105Up},
	{version: 106, name: "rpc_member_port_unique", up: migration106Up},
	{version: 107, name: "application_decision_modes", up: migration107Up},
	{version: 108, name: "token_decisions_confidence_normalize", up: migration108Up},
	{version: 109, name: "runtime_spec_execution_mode", up: migration109Up},
	{version: 110, name: "vendor_account_share_usage", up: migration110Up},
	{version: 111, name: "token_claude_code_usage_display", up: migration111Up},
	{version: 112, name: "token_usage_limit_switches", up: migration112Up},
	{version: 113, name: "runtime_spec_process_tree", up: migration113Up},
	{version: 114, name: "vendor_account_groups", up: migration114Up},
	{version: 115, name: "user_chat_vendor_access", up: migration115Up},
	{version: 116, name: "server_lan_interfaces", up: migration116Up},
	{version: 117, name: "server_binaries_rpc_protocol", up: migration117Up},
	{version: 118, name: "runtime_spec_log_files", up: migration118Up},
	{version: 119, name: "gpu_vendor_keys", rawUp: migration119RawUp},
	{version: 120, name: "decision_emulation", up: migration120Up},
	{version: 121, name: "pricing_price_list", up: migration121Up},
	{version: 122, name: "vendor_cost", up: migration122Up},
	{version: 123, name: "vendor_cost_limits", up: migration123Up},
	{version: 124, name: "usage_events_session_index", up: migration124Up},
	{version: 125, name: "model_mapping_reasoning", up: migration125Up},
	{version: 126, name: "storage_servers_foundation", up: migration126Up},
	{version: 127, name: "server_telemetry_samples_disks", up: migration127Up},
	{version: 128, name: "storage_catalog", up: migration128Up},
	{version: 129, name: "server_installed_packages", up: migration129Up},
	{version: 130, name: "storage_package_descriptor", up: migration130Up},
	{version: 131, name: "storage_job_install_target", up: migration131Up},
	{version: 132, name: "installed_package_witness", up: migration132Up},
	{version: 133, name: "storage_mirror", up: migration133Up},
	{version: 134, name: "mirror_cache_delete_exact", up: migration134Up},
	{version: 135, name: "mirror_profile_source_port_offset", up: migration135Up},
}

// Migrate creates the schema_migrations tracking table then applies, in a
// transaction each, every migration whose version has not been recorded yet.
func (s *SQLStore) Migrate(ctx context.Context) error {
	return s.migrateTo(ctx, math.MaxInt)
}

// migrateTo is Migrate bounded above: it applies every not-yet-recorded
// migration whose version is <= maxVersion. Migrate passes math.MaxInt, so
// the production path is "apply everything" and there is exactly one
// implementation of the runner.
//
// The bound exists so a test can build a database at a HISTORICAL schema
// version and then exercise a migration against it for real, instead of
// reconstructing the old shape by hand on top of the current one. Migration
// 79 made that necessary: it drops the columns migration 78 backfills from,
// so migration 78's tests can only seed those columns on a database stopped
// before 79 (see forEachDialectMigratedTo).
func (s *SQLStore) migrateTo(ctx context.Context, maxVersion int) error {
	if _, err := s.exec(ctx, `create table if not exists schema_migrations (
		version integer primary key,
		name text not null,
		applied_at `+s.dl.timestampType()+` not null
	)`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}
	applied, err := s.appliedMigrationVersions(ctx)
	if err != nil {
		return err
	}

	ordered := append([]migration(nil), migrations...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].version < ordered[j].version })

	for _, m := range ordered {
		if m.version > maxVersion {
			break // ordered ascending, so nothing further qualifies either
		}
		if applied[m.version] {
			continue
		}
		if err := s.applyMigration(ctx, m); err != nil {
			return err
		}
	}
	return nil
}

// appliedMigrationVersions reads the ledger: the set of versions
// schema_migrations already records. A missing version is simply absent, so
// migrateTo's `applied[m.version]` is the whole "has this one run" question.
//
// Its caller creates the table first, so an empty result here means a fresh
// database rather than a missing ledger.
func (s *SQLStore) appliedMigrationVersions(ctx context.Context) (map[int]bool, error) {
	rows, err := s.query(ctx, `select version from schema_migrations`)
	if err != nil {
		return nil, fmt.Errorf("read schema_migrations: %w", err)
	}
	defer rows.Close()
	applied := map[int]bool{}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			return nil, fmt.Errorf("scan schema_migrations: %w", err)
		}
		applied[v] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return applied, nil
}

// applyMigration runs ONE not-yet-recorded migration and records it, in
// whichever of the two shapes the ledger entry declares:
//
//   - rawUp owns its own transactions (the documented escape hatch for a
//     migration that cannot run inside one, e.g. sqlite's table rebuilds)
//     and therefore records ITSELF -- nothing is stamped here for it.
//   - up runs inside one transaction together with its schema_migrations
//     insert, so a failure anywhere leaves neither the change nor the stamp:
//     a half-applied migration that claims to be applied is the one outcome
//     a replayable ledger must never produce.
//
// Every error names the version and the migration, because the version alone
// is not enough to find it in a file of eighty entries.
func (s *SQLStore) applyMigration(ctx context.Context, m migration) error {
	if m.rawUp != nil {
		if err := m.rawUp(ctx, s, m.version, m.name); err != nil {
			return fmt.Errorf("migration %d (%s): %w", m.version, m.name, err)
		}
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migration %d: %w", m.version, err)
	}
	if err := m.up(ctx, tx, s.dl); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("migration %d (%s): %w", m.version, m.name, err)
	}
	if _, err := tx.ExecContext(ctx, s.dl.rebind(
		`insert into schema_migrations (version, name, applied_at) values (?, ?, ?)`),
		m.version, m.name, time.Now().UTC()); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("record migration %d: %w", m.version, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration %d: %w", m.version, err)
	}
	return nil
}

// execTx runs a statement inside a migration tx, rebinding placeholders.
func execTx(ctx context.Context, tx *sql.Tx, dl dialect, q string) error {
	_, err := tx.ExecContext(ctx, dl.rebind(q))
	return err
}

// addColumnIfMissing runs `alter table <table> add column <colDef>` tolerantly
// of the column already existing, using the same duplicate-tolerant pattern
// every migrationNUp in this file has copy-pasted individually (~36 call
// sites as of v60; see e.g. migration5Up, migration58Up, migration60Up):
// on postgres it rewrites the FIRST "add column " to "add column if not
// exists " (postgres supports the clause directly); on sqlite, which has no
// such clause, it runs the statement as-is and swallows the "duplicate
// column name" error sqlite returns when the column is already there (e.g.
// because a fresh DB's baseline already created it). colDef is everything
// after "add column ", e.g. `https_switch_override text not null default` plus
// an empty-string default clause (see migration60Up for the inlined version).
//
// migration61Up (usage_requested_model) is the first and only caller — every
// migrationNUp up to v60 keeps its own inlined copy of this block, and per the
// forward-only migration-ledger rule (see the `migrations` var doc comment,
// "NEVER edit or reorder an already-shipped migration") none of them are
// rewritten to call this helper retroactively; rewriting a shipped
// migration's body is exactly the kind of change that rule exists to
// prevent, even when the resulting SQL would be byte-identical. It exists so
// a NEW migration can call addColumnIfMissing(ctx, tx, dl, "table", "col
// def") instead of copy-pasting the block a 37th time. See
// TestAddColumnIfMissingSQLite for coverage.
func addColumnIfMissing(ctx context.Context, tx *sql.Tx, dl dialect, table, colDef string) error {
	stmt := "alter table " + table + " add column " + colDef
	if dl.name() == "postgres" {
		return execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1))
	}
	if _, err := tx.ExecContext(ctx, stmt); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return nil
		}
		return err
	}
	return nil
}

// dropColumnIfPresent runs `alter table <table> drop column <column>`
// tolerantly of the column already being gone -- addColumnIfMissing's
// mirror image, in the same shape and for the same reason: a migration must
// be replayable, and both dialects reach the identical end state by
// different syntax. Postgres has the clause (`drop column if exists`);
// sqlite has none, so the statement runs as-is and the "no such column"
// error it returns for an absent column is swallowed.
//
// column is a BARE identifier, never a list: one call per column, so a
// failure names the column it was on. It is deliberately scoped by
// (table, column) rather than by column name alone -- migration79Up drops
// model_mappings.vision_capable while model_mapping_benchmarks.vision_capable,
// a benchmark run's recorded history, must survive.
//
// The two things that make this safe on sqlite, which rebuilds the table
// under the covers: sqlite REFUSES to drop a column that an index, view,
// trigger, generated column or PRIMARY KEY/UNIQUE constraint mentions
// (returning an error rather than silently reshaping the schema), and it
// does not support dropping the last remaining column. A caller must
// therefore check its columns against the table's indexes before using
// this; migration79Up's are checked against the one index on model_mappings
// (idx_model_mappings_application on application_id).
//
// That refusal is only a safety net if it can actually be SEEN, which is
// what makes the swallow's precision load-bearing rather than cosmetic: a
// swallow matching "no such column" anywhere in the message would hide
// exactly the error the paragraph above relies on -- a blocked drop reported
// as "the column is already gone", leaving sqlite with the column and
// postgres (`drop column if exists`) without it, the migration recorded as
// applied, and no diagnostic anywhere.
//
// So the swallow matches the absent-column error and nothing else, and the
// DOUBLE QUOTES are the half that does the discriminating: sqlite's plain
// absent-column error is the only message here that quotes the column
// (`no such column: "note"`), and every refusal names it bare. The
// `after drop column` clause is a SECOND, INDEPENDENT guard rather than an
// equivalent one. It does hold for the refusals the drop itself provokes --
// `error in index t2y after drop column: no such column: y`, and the same
// shape for a rebuilt `table`, a `view`, or a `trigger` (the last naming
// `new.<col>`) -- but it is NOT a property of every error a drop returns:
//
//   - sqlite re-validates the WHOLE schema around the edit, so a view or
//     trigger that ALREADY did not parse aborts the drop as well, even a
//     drop on an unrelated table. That error carries no clause and names
//     whatever was already unresolvable rather than the dropped column:
//     `error in view v1: no such column: d`. A view or trigger that
//     references the dropped column AND something stale lands in this shape
//     too (`error in trigger tr: no such column: new.z`).
//   - `cannot drop UNIQUE column: "code"` does quote the column and carries
//     no clause; it is harmless only because it never says "no such column".
//
// Matching on the clause ALONE would therefore swallow that first group and
// restore the exact trap. Both halves are checked so that a future sqlite
// rewording which started quoting the column in a refusal would not
// silently restore it from the other direction.
//
// migration79Up is the first caller and migration97Up the second. See
// TestDropColumnIfPresentSQLite for the present, the already-absent, the
// nonexistent-table and four BLOCKED cases (index, view, trigger, and a
// clause-less refusal).
func dropColumnIfPresent(ctx context.Context, tx *sql.Tx, dl dialect, table, column string) error {
	if dl.name() == "postgres" {
		return execTx(ctx, tx, dl, "alter table "+table+" drop column if exists "+column)
	}
	if _, err := tx.ExecContext(ctx, "alter table "+table+" drop column "+column); err != nil {
		msg := strings.ToLower(err.Error())
		absent := strings.Contains(msg, `no such column: "`+strings.ToLower(column)+`"`)
		if absent && !strings.Contains(msg, "after drop column") {
			return nil
		}
		return err
	}
	return nil
}

// baselineUp builds the current schema. On sqlite it reproduces the historical
// three-phase migration (legacy renames + CREATE IF NOT EXISTS + additive ALTERs,
// swallowing the same benign errors) so existing dev DBs upgrade and get stamped
// v1. On postgres (always fresh) it runs CREATE TABLE/INDEX only, with bytea +
// timestamptz types — no renames, no additive ALTERs.
func baselineUp(ctx context.Context, tx *sql.Tx, dl dialect) error {
	if dl.name() == "sqlite" {
		// Phase 1: legacy renames (swallow benign errors). SQLite does NOT abort a
		// transaction on a statement error, so continuing after a swallow is safe.
		for _, stmt := range []string{
			`alter table model_hosts rename to ai_servers`,
			`alter table ai_servers add column domain text not null default ''`,
			`alter table host_telemetry rename to server_telemetry`,
			`alter table server_telemetry rename column host_id to server_id`,
			`drop table if exists route_affinity`,
			`drop table if exists model_routes`,
		} {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				msg := strings.ToLower(err.Error())
				if strings.Contains(msg, "no such table") || strings.Contains(msg, "no such column") ||
					strings.Contains(msg, "duplicate column name") || strings.Contains(msg, "already exists") ||
					strings.Contains(msg, "there is already") {
					continue
				}
				return err
			}
		}
	}
	// Phase 2: CREATE TABLE / INDEX (both dialects; dialect types for blob + timestamp).
	for _, stmt := range baselineCreateStatements(dl) {
		if err := execTx(ctx, tx, dl, stmt); err != nil {
			return err
		}
	}
	if dl.name() == "sqlite" {
		// Phase 3: additive ALTERs for old sqlite DBs (swallow "duplicate column name").
		for _, stmt := range baselineSqliteAlters() {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
					continue
				}
				return err
			}
		}
	}
	return nil
}

// baselineCreateStatements returns the CREATE TABLE / CREATE INDEX statements
// that build the current schema, dialect-aware. This is copied verbatim from the
// pre-migrate-runner sqlite.go:Migrate "statements" block, with exactly two
// mechanical substitutions: every `timestamp`-typed column uses dl.timestampType()
// and the two `blob blob not null` columns (captures.blob, chats.blob) use
// dl.blobType(). All other column types (text/integer/real/default/references/
// unique/primary key) are identical across dialects and are left untouched.
//
// FROZEN as of migration v60 (server_https_switch_override): this function is
// a point-in-time snapshot of the schema as it stood through v60, not a
// rolling mirror of "the current schema". Earlier migrations (see migration50Up,
// migration52Up, and migration54Up's doc comments) back-ported a handful of
// columns into this function so a fresh install would have them without
// waiting on the later migration that also duplicate-tolerantly ADDs them —
// that "double-write" convention is RETIRED as of v60. Going forward, a new
// migration that adds a column must NOT also add it here, no matter how
// tempting "fresh installs get it for free" looks: a fresh install already
// gets it for free by replaying the full, duplicate-tolerant migration chain
// (v1 baseline, then v2..vN in order) — see addColumnIfMissing and Migrate's
// loop above. Back-porting into a frozen baseline only risks the baseline and
// the migration drifting out of sync with no test catching it.
func baselineCreateStatements(dl dialect) []string {
	blob := dl.blobType()
	ts := dl.timestampType()
	return []string{
		`create table if not exists users (
			id text primary key,
			email text not null unique,
			display_name text not null,
			role text not null,
			status text not null,
			preferred_language text not null,
			chat_log_communication integer not null default 0,
			chat_secret integer not null default 0,
			totp_secret text not null default '',
			totp_pending_secret text not null default '',
			totp_enabled integer not null default 0,
			totp_confirmed_at ` + ts + `,
			password_hash text not null default '',
			password_set_at ` + ts + `,
			created_at ` + ts + ` not null,
			updated_at ` + ts + ` not null
		)`,
		// Services (Phase 1 service accounts, migration v40) must be created
		// BEFORE api_tokens (below), which references services(id) — postgres
		// requires the target of a REFERENCES clause to already exist (sqlite is
		// lenient about forward references, but the statement list is shared).
		`create table if not exists services (
			id text primary key,
			name text not null,
			description text not null default '',
			status text not null default 'active',
			created_at ` + ts + ` not null,
			updated_at ` + ts + ` not null,
			system_group_id text not null default ''
		)`,
		`create table if not exists service_delegates (
			service_id text not null references services(id) on delete cascade,
			user_id text not null references users(id) on delete cascade,
			can_manage_settings integer not null default 0,
			primary key (service_id, user_id)
		)`,
		`create table if not exists service_allowed_models (
			service_id text not null references services(id) on delete cascade,
			gateway_model_name text not null,
			primary key (service_id, gateway_model_name)
		)`,
		// api_tokens.user_id is nullable (a service token has no user; migration
		// v40 dropped the original NOT NULL) and gained service_id + kind. A
		// fresh install gets this shape straight from baselineUp; migration40Up
		// upgrades a pre-v40 database (a full SQLite table rebuild, since SQLite
		// has no ALTER COLUMN DROP NOT NULL — see migration40Up's doc comment).
		`create table if not exists api_tokens (
			id text primary key,
			user_id text references users(id) on delete cascade,
			name text not null,
			secret_hash text not null unique,
			secret_prefix text not null,
			status text not null,
			scopes text not null,
			expires_at ` + ts + `,
			last_used_at ` + ts + `,
			created_at ` + ts + ` not null,
			updated_at ` + ts + ` not null,
			model_override text not null default '',
			model_override_map text not null default '',
			log_communication integer not null default 0,
			secret integer not null default 0,
			service_id text references services(id) on delete cascade,
			kind text not null default 'user',
			server_override text not null default '',
			server_override_force_unreachable integer not null default 0
		)`,
		`create table if not exists usage_events (
			id text primary key,
			request_id text not null,
			user_id text not null,
			token_id text not null,
			session_id text not null,
			session_source text not null default '',
			agent_id text not null default '',
			api_flavor text not null,
			model text not null,
			route_id text not null default '',
			provider text not null,
			host text not null,
			status text not null,
			error_code text not null,
			input_tokens integer not null,
			output_tokens integer not null,
			total_tokens integer not null,
			latency_ms integer not null,
			cached_tokens integer not null default 0,
			cache_write_tokens integer not null default 0,
			prompt_per_second double precision not null default 0,
			tokens_per_second double precision not null default 0,
			http_status integer not null default 0,
			content_type text not null default '',
			req_path text not null default '',
			provider_path text not null default '',
			provider_model text not null default '',
			stream integer not null default 0,
			token_name text not null default '',
			server_name text not null default '',
			service_id text not null default '',
			service_name text not null default '',
			energy_wh double precision not null default 0,
			energy_marginal_wh double precision not null default 0,
			energy_source text not null default '',
			created_at ` + ts + ` not null
		)`,
		`create table if not exists captures (
			usage_event_id text primary key references usage_events(id) on delete cascade,
			key_version integer not null,
			blob ` + blob + ` not null,
			created_at ` + ts + ` not null,
			secret integer not null default 0
		)`,
		`create table if not exists chats (
			id text primary key,
			user_id text not null references users(id) on delete cascade,
			title text not null,
			key_version integer not null,
			blob ` + blob + ` not null,
			created_at ` + ts + ` not null,
			updated_at ` + ts + ` not null
		)`,
		`create table if not exists ai_servers (
			id text primary key,
			name text not null,
			domain text not null default '',
			server_path_suffix text not null default '',
			provider text not null,
			endpoint text not null,
			status text not null,
			health_status text not null,
			last_seen_at ` + ts + `,
			created_at ` + ts + ` not null,
			updated_at ` + ts + ` not null,
			netbird_enabled integer not null default 0,
			netbird_setup_key_id text not null default '',
			netbird_group_id text not null default '',
			netbird_peer_id text not null default '',
			netbird_connected integer not null default 0,
			netbird_group_ids text not null default '',
			netbird_peer_managed integer not null default 0,
			netbird_policy_override text not null default '',
			netbird_allow_ping integer not null default 0,
			netbird_ping_exclude integer not null default 0,
			agent_presence_timeout_seconds integer not null default 0,
			estimated_watts double precision not null default 0,
			idle_watts double precision not null default 0,
			price_per_kwh double precision not null default 0,
			pue double precision not null default 0,
			price_unit text not null default 'eur_cent',
			system_group_id text not null default '',
			certificate_override text not null default '',
			https_switch_override text not null default ''
		)`,
		`create table if not exists server_telemetry (
			server_id text primary key references ai_servers(id) on delete cascade,
			reported_at ` + ts + ` not null,
			agent_version text not null,
			os text not null,
			arch text not null,
			cpu_load double precision not null,
			ram_used_bytes bigint not null,
			ram_total_bytes bigint not null,
			gpu_count integer not null,
			vram_used_bytes bigint not null,
			vram_total_bytes bigint not null,
			active_requests integer not null,
			queue_depth integer not null,
			latency_ms integer not null,
			error_rate double precision not null,
			provider_health text not null,
			capabilities text not null,
			raw_summary text not null,
			updated_at ` + ts + ` not null
		)`,
		`create table if not exists server_hardware (
			server_id text primary key references ai_servers(id) on delete cascade,
			collected_at ` + ts + ` not null,
			report_json text not null default '',
			updated_at ` + ts + ` not null
		)`,
		`create table if not exists server_telemetry_samples (
			id text primary key,
			server_id text not null references ai_servers(id) on delete cascade,
			reported_at ` + ts + ` not null,
			cpu_util_pct double precision not null default 0,
			mem_used_bytes bigint not null default 0,
			mem_total_bytes bigint not null default 0,
			swap_used_bytes bigint not null default 0,
			swap_total_bytes bigint not null default 0,
			load1 double precision not null default 0,
			load5 double precision not null default 0,
			load15 double precision not null default 0,
			active_requests integer not null default 0,
			queue_depth integer not null default 0,
			gpus_json text not null default '[]',
			net_json text not null default '[]',
			cpu_power_w double precision,
			system_power_w double precision,
			cpu_temp_c double precision
		)`,
		`create table if not exists server_availability_samples (
			id text primary key,
			server_id text not null references ai_servers(id) on delete cascade,
			reported_at ` + ts + ` not null,
			health text not null default '',
			reachable_count integer not null default 0,
			active_count integer not null default 0,
			agent_reporting integer not null default 0,
			netbird_connected integer not null default 0
		)`,
		`create table if not exists server_owners (
			server_id text not null references ai_servers(id) on delete cascade,
			user_id text not null references users(id) on delete cascade,
			primary key (server_id, user_id)
		)`,
		`create table if not exists sessions (
			id text primary key,
			user_id text not null references users(id) on delete cascade,
			secret_hash text not null unique,
			created_at ` + ts + ` not null,
			expires_at ` + ts + ` not null,
			last_seen_at ` + ts + ` not null,
			elevated_until ` + ts + `
		)`,
		`create table if not exists set_password_tokens (
			id text primary key,
			user_id text not null references users(id) on delete cascade,
			secret_hash text not null unique,
			expires_at ` + ts + ` not null,
			used_at ` + ts + `,
			created_at ` + ts + ` not null
		)`,
		`create table if not exists applications (
			id text primary key,
			server_id text not null references ai_servers(id) on delete cascade,
			type text not null, port integer not null, scheme text not null,
			api_flavors text not null, priority integer not null, weight integer not null,
			timeout_ms integer not null, affinity_ttl_seconds integer not null,
			status text not null,
			always_reachable integer not null default 0,
			health_check_path text not null default '/v1/health',
			health_check_mode text not null default '',
			health_check_interval_seconds integer not null default 0,
			native_responses integer not null default 0,
			native_messages integer not null default 0,
			loaded_models_path text not null default '',
			loaded_models_format text not null default '',
			context_probe_path text not null default '',
			capacity_probe_path text not null default '',
			app_path_suffix text not null default '',
			api_token text not null default '',
			api_token_header text not null default '',
			benchmark_schedule_enabled integer not null default 0,
			benchmark_schedule_interval_seconds integer not null default 0,
			opportunistic_metrics_enabled integer not null default 0,
			proxy_listen_port integer not null default 0,
			created_at ` + ts + ` not null, updated_at ` + ts + ` not null,
			unique(server_id, port)
		)`,
		`create table if not exists model_mappings (
			id text primary key,
			application_id text not null references applications(id) on delete cascade,
			gateway_model_name text not null, app_model_name text not null, status text not null,
			gen_tokens_per_second double precision not null default 0,
			prompt_tokens_per_second double precision not null default 0,
			load_time_ms integer not null default 0,
			context_size integer not null default 0,
			is_mtp integer not null default 0,
			vision_capable integer not null default 0,
			energy_wh_per_token double precision not null default 0,
			metrics_locked integer not null default 0,
			metrics_updated_at ` + ts + `,
			metrics_source text not null default '',
			max_concurrency integer not null default 0,
			recommended_concurrency integer not null default 0,
			gen_tokens_per_second_at_capacity double precision not null default 0,
			created_at ` + ts + ` not null, updated_at ` + ts + ` not null
		)`,
		`create table if not exists model_mapping_benchmarks (
			id text primary key,
			mapping_id text not null references model_mappings(id) on delete cascade,
			server_id text not null,
			created_at ` + ts + ` not null,
			gen_tokens_per_second double precision not null default 0,
			prompt_tokens_per_second double precision not null default 0,
			load_time_ms integer not null default 0,
			context_size integer not null default 0,
			error text not null default '',
			vision_capable integer not null default 0
		)`,
		`create table if not exists agent_tokens (
			id text primary key,
			server_id text not null unique references ai_servers(id) on delete cascade,
			secret_hash text not null unique,
			secret_prefix text not null,
			last_used_at ` + ts + `,
			created_at ` + ts + ` not null,
			updated_at ` + ts + ` not null
		)`,
		`create table if not exists route_affinity (
			id text primary key,
			api_token_id text not null references api_tokens(id) on delete cascade,
			user_id text references users(id) on delete cascade,
			model text not null,
			api_flavor text not null,
			session_id text not null,
			application_id text not null references applications(id) on delete cascade,
			server_id text not null references ai_servers(id) on delete cascade,
			expires_at ` + ts + ` not null,
			last_used_at ` + ts + ` not null,
			created_at ` + ts + ` not null,
			updated_at ` + ts + ` not null,
			resolved_model text not null default '',
			unique(api_token_id, model, api_flavor, session_id)
		)`,
		`create table if not exists model_groups (
			id text primary key,
			gateway_model_name text not null,
			display_name text not null,
			status text not null,
			failover_mode text not null default 'sticky',
			traversal text not null default 'round_robin',
			created_at ` + ts + ` not null, updated_at ` + ts + ` not null
		)`,
		`create table if not exists model_group_members (
			id text primary key,
			group_id text not null references model_groups(id) on delete cascade,
			member_gateway_name text not null,
			priority integer not null default 0,
			created_at ` + ts + ` not null,
			unique(group_id, member_gateway_name)
		)`,
		`create table if not exists model_settings (
			gateway_model_name text primary key,
			visibility text not null default 'shown',
			created_at ` + ts + ` not null, updated_at ` + ts + ` not null
		)`,
		`create table if not exists principal_limits (
			principal_type text not null,
			principal_id text not null,
			rate_limit_requests integer not null default 0,
			rate_limit_window_seconds integer not null default 0,
			request_quota_requests integer not null default 0,
			request_quota_period text not null default '',
			token_quota_tokens bigint not null default 0,
			token_quota_period text not null default '',
			cost_budget_amount double precision not null default 0,
			cost_budget_period text not null default '',
			updated_at ` + ts + ` not null,
			primary key (principal_type, principal_id)
		)`,
		`create table if not exists system_settings (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL,
			updated_at ` + ts + ` NOT NULL
		)`,
		`create table if not exists user_ui_preferences (
			user_id text not null references users(id) on delete cascade,
			key text not null,
			value_json text not null,
			updated_at ` + ts + ` not null,
			primary key (user_id, key)
		)`,
		`create index if not exists idx_usage_events_user_created on usage_events(user_id, created_at)`,
		`create index if not exists idx_usage_events_created on usage_events(created_at)`,
		`create index if not exists idx_captures_created on captures(created_at)`,
		`create index if not exists idx_chats_user on chats(user_id, updated_at)`,
		`create index if not exists idx_api_tokens_hash on api_tokens(secret_hash)`,
		`create index if not exists idx_route_affinity_lookup on route_affinity(api_token_id, model, api_flavor, session_id, expires_at)`,
		`create index if not exists idx_sessions_user on sessions(user_id)`,
		`create index if not exists idx_set_password_tokens_user on set_password_tokens(user_id)`,
		`create index if not exists idx_server_owners_user on server_owners(user_id)`,
		`create index if not exists idx_model_mappings_application on model_mappings(application_id)`,
		`create index if not exists idx_agent_tokens_secret_hash on agent_tokens(secret_hash)`,
		`create index if not exists idx_server_telemetry_samples_server_reported on server_telemetry_samples(server_id, reported_at desc)`,
		`create index if not exists idx_server_availability_samples_server_reported on server_availability_samples(server_id, reported_at desc)`,
		`create index if not exists idx_model_mapping_benchmarks_mapping_created on model_mapping_benchmarks(mapping_id, created_at desc)`,
		`create index if not exists idx_model_group_members_group on model_group_members(group_id, priority, id)`,
		`create index if not exists idx_service_delegates_user on service_delegates(user_id)`,
	}
}

// baselineSqliteAlters returns the additive ALTER TABLE statements that upgrade
// pre-existing sqlite databases created before a given column existed. Copied
// verbatim from the pre-migrate-runner sqlite.go:Migrate "alters" block. These
// run sqlite-only: postgres databases are always created fresh by
// baselineCreateStatements, which already includes every one of these columns.
func baselineSqliteAlters() []string {
	return []string{
		`alter table users add column password_hash text not null default ''`,
		`alter table users add column password_set_at timestamp`,
		`alter table users add column chat_log_communication integer not null default 0`,
		`alter table users add column chat_secret integer not null default 0`,
		`alter table api_tokens add column model_override text not null default ''`,
		`alter table api_tokens add column log_communication integer not null default 0`,
		`alter table api_tokens add column secret integer not null default 0`,
		`alter table usage_events add column cached_tokens integer not null default 0`,
		`alter table usage_events add column prompt_per_second real not null default 0`,
		`alter table usage_events add column tokens_per_second real not null default 0`,
		`alter table usage_events add column http_status integer not null default 0`,
		`alter table usage_events add column content_type text not null default ''`,
		`alter table usage_events add column req_path text not null default ''`,
		`alter table usage_events add column provider_model text not null default ''`,
		`alter table usage_events add column stream integer not null default 0`,
		`alter table usage_events add column token_name text not null default ''`,
		`alter table usage_events add column server_name text not null default ''`,
		`alter table captures add column secret integer not null default 0`,
		`alter table applications add column always_reachable integer not null default 0`,
		`alter table applications add column health_check_path text not null default '/v1/health'`,
		`alter table applications add column health_check_mode text not null default ''`,
		`alter table applications add column health_check_interval_seconds integer not null default 0`,
	}
}

// migration2Up adds the TOTP columns to users. On a fresh DB the baseline
// (migration 1) already creates them, so this is a no-op there; it only does
// real work upgrading a pre-existing DB.
func migration2Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	stmts := []string{
		`alter table users add column totp_secret text not null default ''`,
		`alter table users add column totp_pending_secret text not null default ''`,
		`alter table users add column totp_enabled integer not null default 0`,
		`alter table users add column totp_confirmed_at ` + dl.timestampType(),
	}
	for _, stmt := range stmts {
		if dl.name() == "postgres" {
			// postgres supports IF NOT EXISTS; makes a fresh DB (baseline already
			// has the columns) a no-op while upgrading any pre-existing DB.
			if err := execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1)); err != nil {
				return err
			}
			continue
		}
		// sqlite: no IF NOT EXISTS on ADD COLUMN — swallow "duplicate column name"
		// so a fresh DB (baseline already has them) is a no-op.
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
				continue
			}
			return err
		}
	}
	return nil
}

// migration3Up adds server_telemetry_samples. On a fresh DB the baseline
// (migration 1) already creates it, so `create table/index if not exists`
// make this a no-op there; it only does real work upgrading a pre-existing DB.
func migration3Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	ts := dl.timestampType()
	stmts := []string{
		`create table if not exists server_telemetry_samples (
			id text primary key,
			server_id text not null references ai_servers(id) on delete cascade,
			reported_at ` + ts + ` not null,
			cpu_util_pct real not null default 0,
			mem_used_bytes bigint not null default 0,
			mem_total_bytes bigint not null default 0,
			swap_used_bytes bigint not null default 0,
			swap_total_bytes bigint not null default 0,
			load1 real not null default 0,
			load5 real not null default 0,
			load15 real not null default 0,
			active_requests integer not null default 0,
			queue_depth integer not null default 0,
			gpus_json text not null default '[]',
			net_json text not null default '[]'
		)`,
		`create index if not exists idx_server_telemetry_samples_server_reported on server_telemetry_samples(server_id, reported_at desc)`,
	}
	for _, stmt := range stmts {
		if err := execTx(ctx, tx, dl, stmt); err != nil {
			return err
		}
	}
	return nil
}

// migration4Up widens the server_telemetry byte columns from int4 to bigint on
// postgres. The v1 baseline originally declared ram_used_bytes / ram_total_bytes /
// vram_used_bytes / vram_total_bytes as `integer` (int4, max ~2.1e9), which
// overflows for a host with >2 GB RAM/VRAM — pgx then fails to encode the int64
// value ("greater than maximum value for int4") and every agent telemetry POST
// 500s. SQLite's INTEGER is already 64-bit (and does not support ALTER COLUMN
// TYPE), so this is a no-op there; fresh DBs get bigint directly from the
// corrected baseline.
func migration4Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	if dl.name() != "postgres" {
		return nil
	}
	for _, col := range []string{"ram_used_bytes", "ram_total_bytes", "vram_used_bytes", "vram_total_bytes"} {
		if err := execTx(ctx, tx, dl, "alter table server_telemetry alter column "+col+" type bigint"); err != nil {
			return err
		}
	}
	return nil
}

// migration5Up adds the per-application native-passthrough flags
// (native_responses = Codex /v1/responses, native_messages = Claude Code /v1/messages).
// When set, the gateway proxies the raw client body straight to the upstream's
// native endpoint instead of translating through the internal representation. On a
// fresh DB the baseline (migration 1) already creates the columns, so this is a
// no-op there (same duplicate-tolerant pattern as migration2Up); it only does real
// work upgrading a pre-existing DB.
func migration5Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	for _, col := range []string{"native_responses", "native_messages"} {
		stmt := "alter table applications add column " + col + " integer not null default 0"
		if dl.name() == "postgres" {
			if err := execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1)); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
				continue
			}
			return err
		}
	}
	return nil
}

// migration6Up adds usage_events.provider_path — the upstream endpoint path the
// gateway called (the built-in translation's chat-completions path, or the native
// passthrough path). On a fresh DB the baseline (migration 1) already creates it,
// so this is a no-op there (same duplicate-tolerant pattern as migration5Up); it
// only does real work upgrading a pre-existing DB.
func migration6Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	stmt := "alter table usage_events add column provider_path text not null default ''"
	if dl.name() == "postgres" {
		return execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1))
	}
	if _, err := tx.ExecContext(ctx, stmt); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return nil
		}
		return err
	}
	return nil
}

// migration7Up adds api_tokens.model_override_map — the per-requested-model
// override map (JSON object string; model_override stays the catch-all). On a
// fresh DB the baseline (migration 1) already creates it, so this is a no-op there
// (same duplicate-tolerant pattern as migration6Up); it only does real work
// upgrading a pre-existing DB.
func migration7Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	stmt := "alter table api_tokens add column model_override_map text not null default ''"
	if dl.name() == "postgres" {
		return execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1))
	}
	if _, err := tx.ExecContext(ctx, stmt); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return nil
		}
		return err
	}
	return nil
}

// migration8Up adds applications.loaded_models_path + loaded_models_format — the
// optional per-application endpoint (path + response-parser hint) the gateway polls
// to learn which model(s) are currently loaded. On a fresh DB the baseline already
// creates them, so this is a no-op there (same duplicate-tolerant pattern as
// migration5Up); it only does real work upgrading a pre-existing DB.
func migration8Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	for _, col := range []string{"loaded_models_path", "loaded_models_format"} {
		stmt := "alter table applications add column " + col + " text not null default ''"
		if dl.name() == "postgres" {
			if err := execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1)); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
				continue
			}
			return err
		}
	}
	return nil
}

// migration9Up adds the per-model-mapping performance-metric columns. On a fresh
// DB the baseline (migration 1) already creates them, so this is a no-op there
// (same duplicate-tolerant pattern as migration8Up); it only does real work
// upgrading a pre-existing DB. metrics_updated_at is nullable (dl.timestampType,
// no default); every other metric column defaults to a zero "unknown" value.
func migration9Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	cols := []string{
		"gen_tokens_per_second real not null default 0",
		"prompt_tokens_per_second real not null default 0",
		"load_time_ms integer not null default 0",
		"context_size integer not null default 0",
		"is_mtp integer not null default 0",
		"metrics_locked integer not null default 0",
		"metrics_updated_at " + dl.timestampType(),
		"metrics_source text not null default ''",
	}
	for _, col := range cols {
		stmt := "alter table model_mappings add column " + col
		if dl.name() == "postgres" {
			if err := execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1)); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
				continue
			}
			return err
		}
	}
	return nil
}

// migration10Up adds applications.context_probe_path — the optional per-application
// upstream path the gateway GETs (llama.cpp /props-style) to learn the model's
// context size. On a fresh DB the baseline already creates it, so this is a no-op
// there (same duplicate-tolerant pattern as migration8Up); it only does real work
// upgrading a pre-existing DB.
func migration10Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	stmt := "alter table applications add column context_probe_path text not null default ''"
	if dl.name() == "postgres" {
		return execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1))
	}
	if _, err := tx.ExecContext(ctx, stmt); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return nil
		}
		return err
	}
	return nil
}

// migration11Up adds the model_mapping_benchmarks history table (one row per
// benchmarked mapping per run) + its lookup index. On a fresh DB the baseline
// (migration 1) already creates them, so `create table/index if not exists`
// make this a no-op there; it only does real work upgrading a pre-existing DB.
// Mirrors migration3Up (server_telemetry_samples). server_id has no FK on
// purpose (a run survives server churn); the mapping FK cascade is enough.
func migration11Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	ts := dl.timestampType()
	stmts := []string{
		`create table if not exists model_mapping_benchmarks (
			id text primary key,
			mapping_id text not null references model_mappings(id) on delete cascade,
			server_id text not null,
			created_at ` + ts + ` not null,
			gen_tokens_per_second real not null default 0,
			prompt_tokens_per_second real not null default 0,
			load_time_ms integer not null default 0,
			context_size integer not null default 0,
			error text not null default ''
		)`,
		`create index if not exists idx_model_mapping_benchmarks_mapping_created on model_mapping_benchmarks(mapping_id, created_at desc)`,
	}
	for _, stmt := range stmts {
		if err := execTx(ctx, tx, dl, stmt); err != nil {
			return err
		}
	}
	return nil
}

// migration12Up adds the per-application P5 benchmark-mode columns
// (benchmark_schedule_enabled + benchmark_schedule_interval_seconds = scheduled
// benchmark mode; opportunistic_metrics_enabled = opportunistic EWMA mode). On a
// fresh DB the baseline (migration 1) already creates them, so this is a no-op
// there (same duplicate-tolerant pattern as migration8Up); it only does real work
// upgrading a pre-existing DB. All three default to 0 (feature OFF).
func migration12Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	for _, col := range []string{"benchmark_schedule_enabled", "benchmark_schedule_interval_seconds", "opportunistic_metrics_enabled"} {
		stmt := "alter table applications add column " + col + " integer not null default 0"
		if dl.name() == "postgres" {
			if err := execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1)); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
				continue
			}
			return err
		}
	}
	return nil
}

// migration13Up adds the per-model-mapping concurrency-capacity metric columns
// (max_concurrency + recommended_concurrency = concurrency capacity;
// gen_tokens_per_second_at_capacity = aggregate generation throughput at capacity).
// On a fresh DB the baseline (migration 1) already creates them, so this is a no-op
// there (same duplicate-tolerant pattern as migration9Up); it only does real work
// upgrading a pre-existing DB. All three default to 0 (unknown).
func migration13Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	cols := []struct{ name, typ string }{
		{"max_concurrency", "integer not null default 0"},
		{"recommended_concurrency", "integer not null default 0"},
		{"gen_tokens_per_second_at_capacity", "real not null default 0"},
	}
	for _, c := range cols {
		stmt := "alter table model_mappings add column " + c.name + " " + c.typ
		if dl.name() == "postgres" {
			if err := execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1)); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
				continue
			}
			return err
		}
	}
	return nil
}

// migration14Up adds applications.capacity_probe_path — the optional per-application
// upstream path the gateway GETs to learn the saturation signal used by the capacity
// benchmark (llama.cpp /metrics Prometheus, or /props|/slots JSON). On a fresh DB the
// baseline already creates it, so this is a no-op there (same duplicate-tolerant
// pattern as migration10Up); it only does real work upgrading a pre-existing DB.
func migration14Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	stmt := "alter table applications add column capacity_probe_path text not null default ''"
	if dl.name() == "postgres" {
		return execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1))
	}
	if _, err := tx.ExecContext(ctx, stmt); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return nil
		}
		return err
	}
	return nil
}

// migration15Up adds the capacity-curve columns to model_mapping_benchmarks: a
// kind discriminator ("speed" default | "capacity") and an opaque capacity_curve
// JSON string (a serialized routing.CapacityReport for a capacity row, "" for a
// speed row). The v11 baseline creates the table without these columns, so this
// ALTER does real work on both fresh and pre-existing DBs (same duplicate-tolerant
// per-column pattern as migration13Up).
func migration15Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	cols := []struct{ name, typ string }{
		{"kind", "text not null default 'speed'"},
		{"capacity_curve", "text not null default ''"},
	}
	for _, c := range cols {
		stmt := "alter table model_mapping_benchmarks add column " + c.name + " " + c.typ
		if dl.name() == "postgres" {
			if err := execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1)); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
				continue
			}
			return err
		}
	}
	return nil
}

// migration16Up adds applications.admission_queue_timeout_seconds — how long an
// unpinned request waits in the CP4 admission queue for a free concurrency slot
// (0 = wait until the client aborts). The v1 baseline creates the applications
// table without this column, so this ALTER does real work on both fresh and
// pre-existing DBs (same duplicate-tolerant single-column pattern as migration14Up).
func migration16Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	stmt := "alter table applications add column admission_queue_timeout_seconds integer not null default 0"
	if dl.name() == "postgres" {
		return execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1))
	}
	if _, err := tx.ExecContext(ctx, stmt); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return nil
		}
		return err
	}
	return nil
}

// migration17Up adds the URL-path-suffix + per-application upstream-token columns:
// ai_servers.server_path_suffix and applications.app_path_suffix (both appended to
// the upstream origin), plus applications.api_token (a SEALED enc:/plain: upstream
// credential) and applications.api_token_header (an optional custom header name).
// On a fresh DB the baseline (migration 1) already creates them, so this is a no-op
// there (same duplicate-tolerant multi-column pattern as migration15Up); it only
// does real work upgrading a pre-existing DB. All four default to ” (feature OFF).
func migration17Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	cols := []struct{ table, name string }{
		{"ai_servers", "server_path_suffix"},
		{"applications", "app_path_suffix"},
		{"applications", "api_token"},
		{"applications", "api_token_header"},
	}
	for _, c := range cols {
		stmt := "alter table " + c.table + " add column " + c.name + " text not null default ''"
		if dl.name() == "postgres" {
			if err := execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1)); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
				continue
			}
			return err
		}
	}
	return nil
}

// migration18Up adds the NetBird integration columns to ai_servers:
// netbird_enabled (marks the server as a NetBird peer), netbird_setup_key_id +
// netbird_group_id (so the setup key can be regenerated and the peer correlated
// via the per-server tracking group), and the synced netbird_peer_id +
// netbird_connected state. On a fresh DB the baseline (migration 1) already
// creates them, so this is a no-op there (same duplicate-tolerant per-column
// pattern as migration17Up); it only does real work upgrading a pre-existing DB.
// The two bool columns stay integer, per the dialect convention.
func migration18Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	cols := []string{
		"netbird_enabled integer not null default 0",
		"netbird_setup_key_id text not null default ''",
		"netbird_group_id text not null default ''",
		"netbird_peer_id text not null default ''",
		"netbird_connected integer not null default 0",
	}
	for _, col := range cols {
		stmt := "alter table ai_servers add column " + col
		if dl.name() == "postgres" {
			if err := execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1)); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
				continue
			}
			return err
		}
	}
	return nil
}

// migration19Up adds ai_servers.netbird_group_ids — an OPAQUE JSON string
// ([{"id","name"}]) mirroring the peer's NetBird policy groups (excluding the
// per-server tracking group). The store treats it as a dumb string (like
// capacity_curve). On a fresh DB the baseline (migration 1) already creates it,
// so this is a no-op there (same duplicate-tolerant pattern as migration18Up);
// it only does real work upgrading a pre-existing DB. Default ” (no groups yet).
func migration19Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	stmt := "alter table ai_servers add column netbird_group_ids text not null default ''"
	if dl.name() == "postgres" {
		return execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1))
	}
	if _, err := tx.ExecContext(ctx, stmt); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return nil
		}
		return err
	}
	return nil
}

// migration20Up adds ai_servers.netbird_peer_managed — a provenance flag marking a
// server whose NetBird peer + setup key originated from a gateway-generated setup
// key (create hook / enroll / regenerate), so the delete-peer checkbox can be
// pre-checked; a peer linked manually via the system-admin editor stays 0. On a
// fresh DB the baseline (migration 1) already creates the column, so the ADD COLUMN
// is a no-op there (same duplicate-tolerant single-column pattern as migration19Up).
// After the column exists it runs a one-time backfill marking every already
// gateway-enrolled server (a non-empty netbird_setup_key_id) as managed, so existing
// rows are correctly pre-checked; on a fresh 0-row DB the backfill is a no-op. The
// backfill runs after a successful (or duplicate-tolerated) ADD COLUMN. The bool
// column stays integer, per the dialect convention.
func migration20Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	stmt := "alter table ai_servers add column netbird_peer_managed integer not null default 0"
	if dl.name() == "postgres" {
		if err := execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1)); err != nil {
			return err
		}
	} else {
		// sqlite: no IF NOT EXISTS on ADD COLUMN — swallow "duplicate column name"
		// so a fresh DB (baseline already has it) is a no-op. SQLite does NOT abort
		// the tx on a statement error, so the backfill below still runs.
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			if !strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
				return err
			}
		}
	}
	// Backfill: an existing gateway-enrolled server (a setup key was generated) is
	// managed. A fresh 0-row DB makes this a no-op.
	return execTx(ctx, tx, dl, "update ai_servers set netbird_peer_managed = 1 where netbird_setup_key_id <> ''")
}

// migration21Up adds ai_servers.netbird_policy_override — the per-server policy
// opt-in/opt-out override ("" default / "include" / "exclude"). On a fresh DB the
// baseline (migration 1) already creates the column, so the ADD COLUMN is a no-op
// there (same duplicate-tolerant single-column pattern as migration19Up). NO
// backfill: unlike migration20Up's provenance flag, there is no prior state to
// derive a sensible non-default value from, so every existing row keeps the
// default "" (no override) until an operator sets one explicitly.
func migration21Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	stmt := "alter table ai_servers add column netbird_policy_override text not null default ''"
	if dl.name() == "postgres" {
		return execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1))
	}
	if _, err := tx.ExecContext(ctx, stmt); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return nil
		}
		return err
	}
	return nil
}

// migration22Up creates the model-group tables (model_groups + the ordered
// model_group_members + per-model model_settings) and adds route_affinity.resolved_model.
// On a fresh DB the baseline (migration 1) already creates the tables + column, so the
// `create table/index if not exists` blocks and the duplicate-tolerant ADD COLUMN make
// this a no-op there; it only does real work upgrading a pre-existing DB. model_group_members
// FK-cascades on model_groups; a member references a gateway model NAME (loose, no FK).
func migration22Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	ts := dl.timestampType()
	stmts := []string{
		`create table if not exists model_groups (
			id text primary key,
			gateway_model_name text not null,
			display_name text not null,
			status text not null,
			failover_mode text not null default 'sticky',
			created_at ` + ts + ` not null, updated_at ` + ts + ` not null
		)`,
		`create table if not exists model_group_members (
			id text primary key,
			group_id text not null references model_groups(id) on delete cascade,
			member_gateway_name text not null,
			priority integer not null default 0,
			created_at ` + ts + ` not null,
			unique(group_id, member_gateway_name)
		)`,
		`create index if not exists idx_model_group_members_group on model_group_members(group_id, priority, id)`,
		`create table if not exists model_settings (
			gateway_model_name text primary key,
			visibility text not null default 'shown',
			created_at ` + ts + ` not null, updated_at ` + ts + ` not null
		)`,
	}
	for _, stmt := range stmts {
		if err := execTx(ctx, tx, dl, stmt); err != nil {
			return err
		}
	}
	// route_affinity.resolved_model (duplicate-tolerant, both dialects).
	col := "alter table route_affinity add column resolved_model text not null default ''"
	if dl.name() == "postgres" {
		return execTx(ctx, tx, dl, strings.Replace(col, "add column ", "add column if not exists ", 1))
	}
	if _, err := tx.ExecContext(ctx, col); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return nil
		}
		return err
	}
	return nil
}

// migration23Up adds server_availability_samples. On a fresh DB the baseline
// already creates it, so create-if-not-exists makes this a no-op there; it only
// does real work upgrading a pre-existing DB.
func migration23Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	ts := dl.timestampType()
	stmts := []string{
		`create table if not exists server_availability_samples (
			id text primary key,
			server_id text not null references ai_servers(id) on delete cascade,
			reported_at ` + ts + ` not null,
			health text not null default '',
			reachable_count integer not null default 0,
			active_count integer not null default 0,
			agent_reporting integer not null default 0
		)`,
		`create index if not exists idx_server_availability_samples_server_reported on server_availability_samples(server_id, reported_at desc)`,
	}
	for _, stmt := range stmts {
		if err := execTx(ctx, tx, dl, stmt); err != nil {
			return err
		}
	}
	return nil
}

// migration24Up adds ai_servers.netbird_allow_ping — the per-server flag letting
// the gateway ICMP-ping this server (managed policy op-gw-ping-servers). On a fresh
// DB the baseline (migration 1) already creates the column, so the ADD COLUMN is a
// no-op there (same duplicate-tolerant single-column pattern as migration21Up). NO
// backfill: every existing row keeps the default 0 (not pingable) until an operator
// opts in. The bool column stays integer, per the dialect convention. Routing never
// reads it (absent from the candidate join).
func migration24Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	stmt := "alter table ai_servers add column netbird_allow_ping integer not null default 0"
	if dl.name() == "postgres" {
		return execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1))
	}
	if _, err := tx.ExecContext(ctx, stmt); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return nil
		}
		return err
	}
	return nil
}

// migration25Up adds ai_servers.netbird_ping_exclude — the per-server flag opting a
// server OUT of ping when the account-wide "all servers pingable" switch is on. On a
// fresh DB the baseline (migration 1) already creates the column, so the ADD COLUMN is
// a no-op there (same duplicate-tolerant single-column pattern as migration24Up). NO
// backfill: every existing row keeps the default 0 (not excluded). The bool column
// stays integer, per the dialect convention. Routing never reads it (absent from the
// candidate join).
func migration25Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	stmt := "alter table ai_servers add column netbird_ping_exclude integer not null default 0"
	if dl.name() == "postgres" {
		return execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1))
	}
	if _, err := tx.ExecContext(ctx, stmt); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return nil
		}
		return err
	}
	return nil
}

// migration26Up adds model_groups.traversal — the per-group subgroup-traversal
// strategy ("depth" | "breadth" | "round_robin") used to flatten a nested group tree
// into the failover candidate order. On a fresh DB the baseline (migration 1) already
// creates the column, so the ADD COLUMN is a no-op there (same duplicate-tolerant
// single-column pattern as migration25Up). NO backfill: every existing row (which has
// no subgroups yet) keeps the default 'round_robin' — inert until nesting is used.
func migration26Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	stmt := "alter table model_groups add column traversal text not null default 'round_robin'"
	if dl.name() == "postgres" {
		return execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1))
	}
	if _, err := tx.ExecContext(ctx, stmt); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return nil
		}
		return err
	}
	return nil
}

// migration27Up adds server_availability_samples.netbird_connected — the third
// tracked availability dimension (NetBird peer connectivity over time), folded into
// the event-sourced sample by the health loop. On a fresh DB the baseline (migration
// 1) already creates the column, so the ADD COLUMN is a no-op there (same
// duplicate-tolerant single-column pattern as migration26Up). NO backfill: every
// existing sample reads back 0 ("was not connected then"); NetBird history starts at
// deploy. The bool column stays integer, per the dialect convention.
func migration27Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	stmt := "alter table server_availability_samples add column netbird_connected integer not null default 0"
	if dl.name() == "postgres" {
		return execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1))
	}
	if _, err := tx.ExecContext(ctx, stmt); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return nil
		}
		return err
	}
	return nil
}

// migration28Up adds the two nullable power columns to server_telemetry_samples:
// cpu_power_w (CPU package watts) and system_power_w (total system watts). Both are
// nullable `real` (NULL = "not measured", distinct from 0 W). On a fresh DB the
// baseline (migration 1) already creates them, so this is a no-op there (same
// duplicate-tolerant per-column pattern as migration12Up); it only does real work
// upgrading a pre-existing DB.
func migration28Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	for _, col := range []string{"cpu_power_w", "system_power_w"} {
		stmt := "alter table server_telemetry_samples add column " + col + " real"
		if dl.name() == "postgres" {
			if err := execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1)); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
				continue
			}
			return err
		}
	}
	return nil
}

// migration29Up creates the server_hardware table — the 1:1 latest hardware
// inventory per server (PK server_id, upsert-overwrite), mirroring server_telemetry.
// On a fresh DB the baseline (migration 1) already creates it, so this is a no-op
// there (create table if not exists); it only does real work upgrading a
// pre-existing DB. No serials/UUIDs/MACs are ever stored (the report JSON schema
// has no such fields). No index needed (PK lookup).
func migration29Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	ts := dl.timestampType()
	stmt := `create table if not exists server_hardware (
		server_id    text primary key references ai_servers(id) on delete cascade,
		collected_at ` + ts + ` not null,
		report_json  text not null default '',
		updated_at   ` + ts + ` not null
	)`
	return execTx(ctx, tx, dl, stmt)
}

// migration30Up adds the nullable cpu_temp_c (CPU package °C) column to
// server_telemetry_samples. Both dialects, duplicate-tolerant (mirrors v28 power).
// On a fresh DB the baseline (migration 1) already creates it, so this is a no-op
// there; it only does real work upgrading a pre-existing DB.
func migration30Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	stmt := "alter table server_telemetry_samples add column cpu_temp_c real"
	if dl.name() == "postgres" {
		return execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1))
	}
	if _, err := tx.ExecContext(ctx, stmt); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return nil
		}
		return err
	}
	return nil
}

// migration31Up adds ai_servers.agent_presence_timeout_seconds — the per-server
// override for the ServerAgent-presence window (0 = follow the system-wide
// agent_presence_timeout_seconds setting). On a fresh DB the baseline
// (migration 1) already creates the column, so the ADD COLUMN is a no-op there
// (same duplicate-tolerant single-column pattern as migration30Up). NO
// backfill: every existing row keeps the default 0 (follow system). Routing
// never reads it (absent from the candidate join).
func migration31Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	stmt := "alter table ai_servers add column agent_presence_timeout_seconds integer not null default 0"
	if dl.name() == "postgres" {
		return execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1))
	}
	if _, err := tx.ExecContext(ctx, stmt); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return nil
		}
		return err
	}
	return nil
}

// migration32Up adds model_mappings.vision_capable — whether the mapping's model
// accepts image inputs (default false = unknown/no). On a fresh DB the baseline
// (migration 1) already creates the column, so the ADD COLUMN is a no-op there
// (same duplicate-tolerant single-column pattern as migration30Up/31Up). NO
// backfill: every existing row keeps the default 0.
func migration32Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	stmt := "alter table model_mappings add column vision_capable integer not null default 0"
	if dl.name() == "postgres" {
		return execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1))
	}
	if _, err := tx.ExecContext(ctx, stmt); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return nil
		}
		return err
	}
	return nil
}

// migration33Up adds model_mapping_benchmarks.vision_capable — the definitive
// vision-acceptance verdict recorded by a kind=="vision" benchmark history row
// (default false = unused/inconclusive for any other row). On a fresh DB the
// baseline (migration 1) already creates the column, so the ADD COLUMN is a
// no-op there (same duplicate-tolerant single-column pattern as migration32Up);
// it only does real work upgrading a pre-existing DB. NO backfill: every
// existing row keeps the default 0.
func migration33Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	stmt := "alter table model_mapping_benchmarks add column vision_capable integer not null default 0"
	if dl.name() == "postgres" {
		return execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1))
	}
	if _, err := tx.ExecContext(ctx, stmt); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return nil
		}
		return err
	}
	return nil
}

// migration34Up adds the P1 energy-attribution columns to usage_events:
// energy_wh (attributed energy for the request, watt-hours), energy_marginal_wh
// (marginal energy vs. an idle baseline, watt-hours), and energy_source (how the
// value was derived, e.g. "measured"/"estimated"; ” = unknown). This is purely
// additive storage — no computation engine exists yet, so recordUsage leaves all
// three at their zero values (no-op invariant); a later phase populates them. On
// a fresh DB the baseline (migration 1) already creates the columns, so the ADD
// COLUMN is a no-op there (same duplicate-tolerant multi-column pattern as
// migration17Up/migration18Up); it only does real work upgrading a pre-existing
// DB. NO backfill: every existing row keeps the defaults 0/0/”.
func migration34Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	cols := []string{
		"energy_wh real not null default 0",
		"energy_marginal_wh real not null default 0",
		"energy_source text not null default ''",
	}
	for _, col := range cols {
		stmt := "alter table usage_events add column " + col
		if dl.name() == "postgres" {
			if err := execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1)); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
				continue
			}
			return err
		}
	}
	return nil
}

// migration35Up adds the four P1 energy-attribution columns to ai_servers:
// estimated_watts (operator estimate of typical draw), idle_watts (operator
// estimate of idle draw), price_per_kwh (electricity price used to cost
// energy use), and pue (datacenter Power Usage Effectiveness multiplier). All
// are `real not null default 0` ("unset / use default"). This is purely
// additive storage — no engine consumes these yet, so every existing row
// keeps the defaults (no-op invariant); a later phase populates + reads them.
// On a fresh DB the baseline (migration 1) already creates the columns, so
// the ADD COLUMN is a no-op there (same duplicate-tolerant multi-column
// pattern as migration34Up/migration17Up); it only does real work upgrading
// a pre-existing DB. NO backfill: every existing row keeps the defaults
// 0/0/0/0. Routing never reads these (absent from the ActiveMappingsForModel
// candidate join).
func migration35Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	cols := []string{
		"estimated_watts real not null default 0",
		"idle_watts real not null default 0",
		"price_per_kwh real not null default 0",
		"pue real not null default 0",
	}
	for _, col := range cols {
		stmt := "alter table ai_servers add column " + col
		if dl.name() == "postgres" {
			if err := execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1)); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
				continue
			}
			return err
		}
	}
	return nil
}

// migration36Up adds model_mappings.energy_wh_per_token — the manually-entered
// per-token energy coefficient (watt-hours per generated token) used (in a
// later phase) to attribute per-request energy for this mapping; default 0
// means "unknown". This is purely additive storage — no engine consumes it
// yet, so every existing row keeps the default (no-op invariant); a later
// phase auto-calibrates it via EWMA. On a fresh DB the baseline (migration 1)
// already creates the column, so the ADD COLUMN is a no-op there (same
// duplicate-tolerant single-column pattern as migration32Up/33Up); it only
// does real work upgrading a pre-existing DB. NO backfill: every existing row
// keeps the default 0.
func migration36Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	stmt := "alter table model_mappings add column energy_wh_per_token real not null default 0"
	if dl.name() == "postgres" {
		return execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1))
	}
	if _, err := tx.ExecContext(ctx, stmt); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return nil
		}
		return err
	}
	return nil
}

// migration37Up adds ai_servers.price_unit — additive DISPLAY metadata for the
// per-server electricity price (price_per_kwh, unchanged): the price VALUE stays
// canonical EUR/kWh; price_unit only tells the frontend which unit to show/enter
// it in (portal.NormalizePriceUnit governs valid values, default "eur_cent"). No
// engine/backend logic reads it yet. On a fresh DB the baseline (migration 1)
// already creates the column, so the ADD COLUMN is a no-op there (same
// duplicate-tolerant single-column pattern as migration32Up/33Up/36Up); it only
// does real work upgrading a pre-existing DB. NO backfill: every existing row
// keeps the default 'eur_cent'.
func migration37Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	stmt := "alter table ai_servers add column price_unit text not null default 'eur_cent'"
	if dl.name() == "postgres" {
		return execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1))
	}
	if _, err := tx.ExecContext(ctx, stmt); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return nil
		}
		return err
	}
	return nil
}

// migration38Up adds usage_events.cache_write_tokens — prompt tokens WRITTEN to the
// upstream's prompt cache this turn (Anthropic cache_creation_input_tokens; 0 for
// OpenAI/Responses, which have no cache-write count). It rounds out the read/write
// split alongside cached_tokens (cache READ) so Activity can compare against
// Anthropic-style cache pricing. On a fresh DB the baseline (migration 1) already
// creates the column, so this is a no-op there (same duplicate-tolerant pattern as
// migration6Up); it only does real work upgrading a pre-existing DB. NO backfill:
// every existing row keeps the default 0.
func migration38Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	stmt := "alter table usage_events add column cache_write_tokens integer not null default 0"
	if dl.name() == "postgres" {
		return execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1))
	}
	if _, err := tx.ExecContext(ctx, stmt); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return nil
		}
		return err
	}
	return nil
}

// migration39Up adds usage_events.session_source + agent_id — the protocol-aware
// session provenance + Claude Code subagent id surfaced in Activity. Additive,
// duplicate-tolerant (no-op on a fresh DB whose baseline already has them). NO
// backfill: existing rows keep the empty-string default.
func migration39Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	for _, stmt := range []string{
		"alter table usage_events add column session_source text not null default ''",
		"alter table usage_events add column agent_id text not null default ''",
	} {
		if dl.name() == "postgres" {
			if err := execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1)); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
				continue
			}
			return err
		}
	}
	return nil
}

// migration40RawUp adds the Phase-1 service-accounts schema: new services /
// service_delegates / service_allowed_models tables, api_tokens.service_id +
// .kind, api_tokens.user_id NOT NULL -> nullable (a service token has no
// user), and usage_events.service_id/.service_name for attribution.
//
// It uses rawUp (a dedicated connection) rather than the shared up(tx, dl)
// signature because making api_tokens.user_id nullable on SQLite requires a
// full table rebuild (SQLite has no ALTER COLUMN DROP NOT NULL), and that
// rebuild's DROP TABLE api_tokens is dangerous under SQLite's default
// foreign_keys=ON: route_affinity.api_token_id references api_tokens(id) on
// delete cascade, and SQLite fires that cascade — deleting every
// route_affinity row — as a side effect of DROPping the referenced table, not
// just of a DELETE. Disabling the pragma prevents that, but SQLite documents
// the toggle as a silent no-op once a transaction (BEGIN) is already open, so
// it must happen OUTSIDE any transaction, on the SAME physical connection the
// rebuild's transaction then runs on — which a shared *sql.Tx (already
// BEGINed by the runner, on a connection picked from the pool) cannot
// guarantee. rawUp instead checks out its own *sql.Conn, toggles the pragma
// on it, runs the rebuild in a transaction on that same Conn, and restores the
// pragma before returning the connection to the pool (a pooled connection
// left with foreign_keys=OFF would silently drop referential-integrity
// enforcement for every later use of that connection).
//
// Postgres needs neither the dedicated connection nor the rebuild: a single
// `alter column user_id drop not null` suffices (no DROP TABLE, no cascade
// risk), so it just runs on a normal transaction.
func migration40RawUp(ctx context.Context, s *SQLStore, version int, name string) error {
	if s.dl.name() != "sqlite" {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin migration %d: %w", version, err)
		}
		if err := migration40UpPostgres(ctx, tx, s.dl); err != nil {
			_ = tx.Rollback()
			return err
		}
		if _, err := tx.ExecContext(ctx, s.dl.rebind(
			`insert into schema_migrations (version, name, applied_at) values (?, ?, ?)`),
			version, name, time.Now().UTC()); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("record migration %d: %w", version, err)
		}
		return tx.Commit()
	}

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire connection for migration %d: %w", version, err)
	}
	defer func() { _ = conn.Close() }()

	// Disable FK enforcement OUTSIDE any transaction (see doc comment above),
	// and always restore it before releasing the connection back to the pool.
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
		return fmt.Errorf("disable foreign_keys for migration %d: %w", version, err)
	}
	// The restore must run even when ctx is already cancelled (a migration
	// aborted by a cancelled ctx): a pooled connection left with foreign keys
	// off would silently skip referential integrity for whoever gets it next.
	defer func() { _, _ = conn.ExecContext(context.WithoutCancel(ctx), "PRAGMA foreign_keys=ON") }()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migration %d: %w", version, err)
	}
	if err := migration40UpSQLite(ctx, tx, s.dl); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.ExecContext(ctx, s.dl.rebind(
		`insert into schema_migrations (version, name, applied_at) values (?, ?, ?)`),
		version, name, time.Now().UTC()); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("record migration %d: %w", version, err)
	}
	return tx.Commit()
}

// migration40UpPostgres runs the Phase-1 service-accounts schema change on
// postgres: purely additive CREATE TABLE/INDEX (both duplicate-tolerant via
// IF NOT EXISTS — a no-op when baselineUp already created them on a fresh
// install) plus two `add column if not exists` and one idempotent
// `drop not null` — no table rebuild, no cascade risk.
func migration40UpPostgres(ctx context.Context, tx *sql.Tx, dl dialect) error {
	ts := dl.timestampType()
	stmts := []string{
		`create table if not exists services (
			id text primary key,
			name text not null,
			description text not null default '',
			status text not null default 'active',
			created_at ` + ts + ` not null,
			updated_at ` + ts + ` not null
		)`,
		`create table if not exists service_delegates (
			service_id text not null references services(id) on delete cascade,
			user_id text not null references users(id) on delete cascade,
			can_manage_settings integer not null default 0,
			primary key (service_id, user_id)
		)`,
		`create index if not exists idx_service_delegates_user on service_delegates(user_id)`,
		`create table if not exists service_allowed_models (
			service_id text not null references services(id) on delete cascade,
			gateway_model_name text not null,
			primary key (service_id, gateway_model_name)
		)`,
		`alter table usage_events add column if not exists service_id text not null default ''`,
		`alter table usage_events add column if not exists service_name text not null default ''`,
		`alter table api_tokens add column if not exists service_id text references services(id) on delete cascade`,
		`alter table api_tokens add column if not exists kind text not null default 'user'`,
		`alter table api_tokens alter column user_id drop not null`,
	}
	for _, stmt := range stmts {
		if err := execTx(ctx, tx, dl, stmt); err != nil {
			return err
		}
	}
	return nil
}

// migration40UpSQLite runs the Phase-1 service-accounts schema change on
// SQLite. The new tables + usage_events columns are additive/duplicate-
// tolerant (a no-op when baselineUp already created them on a fresh install).
// The api_tokens change (user_id NOT NULL -> nullable, + service_id + kind)
// needs a full table rebuild (create new, insert...select, drop, rename,
// recreate the hash index) — SQLite has no ALTER COLUMN DROP NOT NULL — and
// that rebuild is SKIPPED when api_tokens already has the final shape (the
// `kind` column present), which is always true on a fresh install where
// baselineUp already built it and api_tokens is therefore guaranteed empty at
// this point in the bootstrap sequence (no HTTP endpoint has run yet), so
// re-running the rebuild there would be safe but pointlessly heavy DDL.
func migration40UpSQLite(ctx context.Context, tx *sql.Tx, dl dialect) error {
	ts := dl.timestampType()
	stmts := []string{
		`create table if not exists services (
			id text primary key,
			name text not null,
			description text not null default '',
			status text not null default 'active',
			created_at ` + ts + ` not null,
			updated_at ` + ts + ` not null
		)`,
		`create table if not exists service_delegates (
			service_id text not null references services(id) on delete cascade,
			user_id text not null references users(id) on delete cascade,
			can_manage_settings integer not null default 0,
			primary key (service_id, user_id)
		)`,
		`create index if not exists idx_service_delegates_user on service_delegates(user_id)`,
		`create table if not exists service_allowed_models (
			service_id text not null references services(id) on delete cascade,
			gateway_model_name text not null,
			primary key (service_id, gateway_model_name)
		)`,
	}
	for _, stmt := range stmts {
		if err := execTx(ctx, tx, dl, stmt); err != nil {
			return err
		}
	}

	for _, stmt := range []string{
		`alter table usage_events add column service_id text not null default ''`,
		`alter table usage_events add column service_name text not null default ''`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
				continue
			}
			return err
		}
	}

	var hasKind int
	if err := tx.QueryRowContext(ctx, `select count(*) from pragma_table_info('api_tokens') where name = 'kind'`).Scan(&hasKind); err != nil {
		return fmt.Errorf("inspect api_tokens columns: %w", err)
	}
	if hasKind > 0 {
		// baselineUp already built the final shape (fresh install) — api_tokens
		// is guaranteed empty at this point in the bootstrap sequence.
		return nil
	}

	rebuild := []string{
		`create table if not exists api_tokens_new (
			id text primary key,
			user_id text references users(id) on delete cascade,
			name text not null,
			secret_hash text not null unique,
			secret_prefix text not null,
			status text not null,
			scopes text not null,
			expires_at ` + ts + `,
			last_used_at ` + ts + `,
			created_at ` + ts + ` not null,
			updated_at ` + ts + ` not null,
			model_override text not null default '',
			model_override_map text not null default '',
			log_communication integer not null default 0,
			secret integer not null default 0,
			service_id text references services(id) on delete cascade,
			kind text not null default 'user'
		)`,
		`insert into api_tokens_new (
			id, user_id, name, secret_hash, secret_prefix, status, scopes,
			expires_at, last_used_at, created_at, updated_at, model_override,
			model_override_map, log_communication, secret, service_id, kind
		) select
			id, user_id, name, secret_hash, secret_prefix, status, scopes,
			expires_at, last_used_at, created_at, updated_at, model_override,
			model_override_map, log_communication, secret, NULL, 'user'
		from api_tokens`,
		`drop table api_tokens`,
		`alter table api_tokens_new rename to api_tokens`,
		`create index if not exists idx_api_tokens_hash on api_tokens(secret_hash)`,
	}
	for _, stmt := range rebuild {
		if err := execTx(ctx, tx, dl, stmt); err != nil {
			return err
		}
	}
	return nil
}

// migration41Up adds the principal_limits table — a generic per-principal
// (service or user) optional rate/quota/budget limits config (Phase 2 of the
// service-accounts work; principal_type/principal_id form the composite primary
// key, no FK since either target table may not exist for a given row). On a
// fresh DB the baseline (migration 1) already creates it, so this is a no-op
// there (same duplicate-tolerant "create table if not exists" pattern as
// migration11Up/migration23Up); it only does real work upgrading a
// pre-existing DB. token_quota_tokens is bigint (not integer/int4) because a
// monthly token-quota sum can exceed int4 (see the int4-overflow lesson from
// server_telemetry's byte columns, migration4Up).
func migration41Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	ts := dl.timestampType()
	stmt := `create table if not exists principal_limits (
		principal_type text not null,
		principal_id text not null,
		rate_limit_requests integer not null default 0,
		rate_limit_window_seconds integer not null default 0,
		request_quota_requests integer not null default 0,
		request_quota_period text not null default '',
		token_quota_tokens bigint not null default 0,
		token_quota_period text not null default '',
		cost_budget_amount real not null default 0,
		cost_budget_period text not null default '',
		updated_at ` + ts + ` not null,
		primary key (principal_type, principal_id)
	)`
	return execTx(ctx, tx, dl, stmt)
}

// migration42Up makes route_affinity.user_id nullable. A service token (Phase
// 1) has no user (auth.Token.UserID == "" for a service-kind token), but the
// resolver's affinity upsert (internal/routing/resolver.go) always sets
// RouteAffinity.UserID = token.UserID and the column carries `not null
// references users(id) on delete cascade`. Writing "" against a NOT NULL FK
// column is checked against the referenced table (unlike a genuine SQL
// NULL, which the FK constraint exempts) and users("") never exists, so
// every UpsertAffinity for a service-token request failed the FK check on
// both sqlite (foreign_keys=ON) and a real postgres deployment — a 502 on
// EVERY service-token inference call in production. Memory-store mode has no
// FK enforcement, so this was invisible there. The fix mirrors
// migration40Up's identical api_tokens.user_id nullable change: the FK stays
// (a real user_id must still reference an existing user), only the NOT NULL
// is dropped, and the write path switches to a genuine NULL for an empty
// UserID (nullableTokenRef, sqlite_routes.go) with a coalesce-to-empty-string
// on read so the Go-side field stays a plain string either way. The affinity
// LOOKUP key is unaffected: unique(api_token_id, model, api_flavor,
// session_id) never includes user_id, which is purely a denormalized
// attribute (+ its cascade-on-user-delete) on the row.
//
// Postgres: a single `alter column drop not null` suffices — no rebuild, no
// cascade risk, because (unlike api_tokens) NOTHING references route_affinity
// via FK (it is only ever the child/referencing side), so altering or even
// dropping it can never cascade into another table.
//
// SQLite has no `ALTER COLUMN DROP NOT NULL`, and — for the same
// nothing-references-route_affinity reason above — this does NOT need
// migration40Up's dedicated-connection foreign_keys=OFF dance (that dance
// exists solely to survive DROPping a table other tables reference; dropping
// route_affinity itself is safe under foreign_keys=ON regardless). route_
// affinity is also a pure, self-healing TTL cache: every row expires and is
// re-created on the next matching request, never authoritative data, so a
// plain drop+recreate (unlike a rebuild+backfill) is the simpler correct
// choice here — accepted, harmless cost: any in-flight affinity pin is lost
// across this one-time upgrade and re-pins on the next request. The unique
// constraint and its lookup index are recreated identically; idempotent on a
// fresh install too (baselineUp already creates the nullable shape, so this
// just drops and rebuilds the same empty table).
func migration42Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	if dl.name() != "sqlite" {
		return execTx(ctx, tx, dl, `alter table route_affinity alter column user_id drop not null`)
	}
	ts := dl.timestampType()
	stmts := []string{
		`drop table if exists route_affinity`,
		`create table route_affinity (
			id text primary key,
			api_token_id text not null references api_tokens(id) on delete cascade,
			user_id text references users(id) on delete cascade,
			model text not null,
			api_flavor text not null,
			session_id text not null,
			application_id text not null references applications(id) on delete cascade,
			server_id text not null references ai_servers(id) on delete cascade,
			expires_at ` + ts + ` not null,
			last_used_at ` + ts + ` not null,
			created_at ` + ts + ` not null,
			updated_at ` + ts + ` not null,
			resolved_model text not null default '',
			unique(api_token_id, model, api_flavor, session_id)
		)`,
		`create index if not exists idx_route_affinity_lookup on route_affinity(api_token_id, model, api_flavor, session_id, expires_at)`,
	}
	for _, stmt := range stmts {
		if err := execTx(ctx, tx, dl, stmt); err != nil {
			return err
		}
	}
	return nil
}

// migration43Up widens every float column from `real` (float32) to
// `double precision` (float64) on postgres. The v1 baseline originally declared
// these columns as `real`, which stores only ~7 significant digits — but the Go
// structs backing them are all `float64`. Writing a float64 into a `real` column
// silently rounds it, and a `sum(...)` aggregation (e.g. the /api/portal/usage/groups
// endpoint's SUM(energy_wh)) accumulates the ~1e-7 relative drift into a visibly
// wrong total (0.1 + 1.0 read back as 1.1000000014901161 instead of 1.1). SQLite's
// REAL is already 8-byte (and it does not support ALTER COLUMN TYPE), so this is a
// no-op there; fresh DBs get `double precision` directly from the corrected
// baseline. This mirrors migration4Up (the int4->bigint byte-column fix): the same
// class of postgres-only column-type latent bug, corrected in the baseline for
// fresh installs and ALTERed here for pre-existing deployments.
//
// Every one of these columns backs a Go float64 field (verified against the
// routing/usage structs); none is intentionally float32. Altering an
// already-`double precision` column (e.g. after a fresh baseline created it that
// way) is a harmless no-op, so this runs unconditionally on postgres regardless of
// which historical migration first created each column.
// migration43FloatColumns is the set of float64-backed columns that existed
// when migration43Up ran. It is a package-level var only so the conformance
// test can revert exactly these columns and prove v43 widens all of them —
// deriving that list from the live schema instead would demand that v43 also
// widen columns added by LATER migrations, which it cannot: a fresh install
// replays the chain in order, so v43 runs before those columns exist.
//
// A later migration that adds a float column is responsible for its own type
// (see migration64Up); the invariant that no `real` column survives a full
// migration is asserted separately.
var migration43FloatColumns = [][2]string{
	{"usage_events", "prompt_per_second"},
	{"usage_events", "tokens_per_second"},
	{"usage_events", "energy_wh"},
	{"usage_events", "energy_marginal_wh"},
	{"ai_servers", "estimated_watts"},
	{"ai_servers", "idle_watts"},
	{"ai_servers", "price_per_kwh"},
	{"ai_servers", "pue"},
	{"server_telemetry", "cpu_load"},
	{"server_telemetry", "error_rate"},
	{"server_telemetry_samples", "cpu_util_pct"},
	{"server_telemetry_samples", "load1"},
	{"server_telemetry_samples", "load5"},
	{"server_telemetry_samples", "load15"},
	{"server_telemetry_samples", "cpu_power_w"},
	{"server_telemetry_samples", "system_power_w"},
	{"server_telemetry_samples", "cpu_temp_c"},
	{"model_mappings", "gen_tokens_per_second"},
	{"model_mappings", "prompt_tokens_per_second"},
	{"model_mappings", "energy_wh_per_token"},
	{"model_mappings", "gen_tokens_per_second_at_capacity"},
	{"model_mapping_benchmarks", "gen_tokens_per_second"},
	{"model_mapping_benchmarks", "prompt_tokens_per_second"},
	{"principal_limits", "cost_budget_amount"},
}

func migration43Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	if dl.name() != "postgres" {
		return nil
	}
	// The column set lives in migration43FloatColumns; the order does not matter
	// (each ALTER is independent).
	for _, c := range migration43FloatColumns {
		stmt := "alter table " + c[0] + " alter column " + c[1] + " type double precision"
		if err := execTx(ctx, tx, dl, stmt); err != nil {
			return err
		}
	}
	return nil
}

// migration44Up creates the user-groups schema: a system→admin→user group tree
// (user_groups), content/peer membership rows (user_group_members), and
// promoted co-manager rows (user_group_managers) — modeled on the existing
// server_owners many-to-many pattern (mirrors migration22Up's table-create
// style). It then seeds two fixed-id default groups (system + admin, the admin
// group parented under the system group) and enrolls every EXISTING user (at
// the time this migration runs) as a member of both — so an upgrade never
// leaves a pre-existing user group-less, while a fresh install simply gets two
// empty default groups. The seed inserts are on-conflict-do-nothing so a
// re-run (or a store that somehow re-applies this migration) is safe.
func migration44Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	ts := dl.timestampType()
	stmts := []string{
		`create table if not exists user_groups (
			id text primary key,
			tier text not null,
			name text not null,
			parent_group_id text references user_groups(id) on delete cascade,
			owner_user_id text references users(id) on delete set null,
			created_at ` + ts + ` not null,
			updated_at ` + ts + ` not null
		)`,
		`create index if not exists idx_user_groups_parent on user_groups(parent_group_id)`,
		`create index if not exists idx_user_groups_owner on user_groups(owner_user_id)`,
		`create index if not exists idx_user_groups_tier on user_groups(tier)`,
		`create table if not exists user_group_members (
			group_id text not null references user_groups(id) on delete cascade,
			user_id text not null references users(id) on delete cascade,
			state text not null,
			invited_by text not null default '',
			created_at ` + ts + ` not null,
			primary key (group_id, user_id)
		)`,
		`create index if not exists idx_user_group_members_user on user_group_members(user_id)`,
		`create table if not exists user_group_managers (
			group_id text not null references user_groups(id) on delete cascade,
			user_id text not null references users(id) on delete cascade,
			created_at ` + ts + ` not null,
			primary key (group_id, user_id)
		)`,
		`create index if not exists idx_user_group_managers_user on user_group_managers(user_id)`,
	}
	for _, stmt := range stmts {
		if err := execTx(ctx, tx, dl, stmt); err != nil {
			return err
		}
	}
	now := time.Now().UTC()
	// Seed the two default groups (fixed ids -> idempotent; owner NULL).
	seed := []struct {
		id, tier, name, parent string
	}{
		{DefaultSystemGroupID, GroupTierSystem, "Standard", ""},
		{DefaultAdminGroupID, GroupTierAdmin, "Standard", DefaultSystemGroupID},
	}
	for _, g := range seed {
		var parent any
		if g.parent != "" {
			parent = g.parent
		} // else nil -> NULL
		if _, err := tx.ExecContext(ctx, dl.rebind(
			`insert into user_groups (id, tier, name, parent_group_id, owner_user_id, created_at, updated_at)
			 values (?, ?, ?, ?, NULL, ?, ?) on conflict (id) do nothing`),
			g.id, g.tier, g.name, parent, now, now); err != nil {
			return err
		}
	}
	// Seed all existing users into BOTH default groups as members. The
	// trailing "where 1=1" is load-bearing on sqlite: modernc.org/sqlite's
	// parser cannot disambiguate a bare "FROM users ON CONFLICT ..." (it
	// tries to read "on" as a join constraint on the FROM clause) unless a
	// WHERE clause intervenes between FROM and ON CONFLICT; postgres has no
	// such ambiguity and accepts it as a no-op predicate.
	for _, gid := range []string{DefaultSystemGroupID, DefaultAdminGroupID} {
		if _, err := tx.ExecContext(ctx, dl.rebind(
			`insert into user_group_members (group_id, user_id, state, invited_by, created_at)
			 select ?, id, 'member', '', ? from users where 1=1
			 on conflict (group_id, user_id) do nothing`),
			gid, now); err != nil {
			return err
		}
	}
	return nil
}

// migration45Up creates the projects schema: user-owned projects
// (projects), a project's member users (project_members), and a project's
// assigned user-groups (project_groups) — mirrors migration22Up's table-create
// style. It then additively adds `project_id` to api_tokens (nullable FK,
// ON DELETE SET NULL — a project delete detaches its tokens rather than
// deleting/disabling them) and `project_id`/`project_name` to usage_events
// (PLAIN text columns, deliberately NOT a foreign key: usage history must
// never be cascaded or nulled by a project delete — see the "CRITICAL" note
// in the design brief).
//
// None of this is duplicated into baselineCreateStatements — exactly like
// migration44Up's user_groups/user_group_members/user_group_managers, this
// migration is entirely self-sufficient and is the SOLE creator of all three
// tables on every database, fresh or upgrading. baselineCreateStatements is a
// frozen historical v1 snapshot, not a rolling mirror of the current schema;
// a fresh install runs v1..v44 first (so users AND user_groups already
// exist) and only then v45, which creates projects/project_members/
// project_groups and ALTERs api_tokens/usage_events — identical to what an
// upgrading pre-v45 database gets. The additive-column ALTERs mirror
// migration39Up's duplicate-tolerant pattern (both dialects).
func migration45Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	ts := dl.timestampType()
	stmts := []string{
		`create table if not exists projects (
			id text primary key,
			name text not null,
			description text not null default '',
			owner_user_id text references users(id) on delete set null,
			created_at ` + ts + ` not null,
			updated_at ` + ts + ` not null
		)`,
		`create index if not exists idx_projects_owner on projects(owner_user_id)`,
		`create table if not exists project_members (
			project_id text not null references projects(id) on delete cascade,
			user_id text not null references users(id) on delete cascade,
			created_at ` + ts + ` not null,
			primary key (project_id, user_id)
		)`,
		`create index if not exists idx_project_members_user on project_members(user_id)`,
		`create table if not exists project_groups (
			project_id text not null references projects(id) on delete cascade,
			group_id text not null references user_groups(id) on delete cascade,
			created_at ` + ts + ` not null,
			primary key (project_id, group_id)
		)`,
		`create index if not exists idx_project_groups_group on project_groups(group_id)`,
	}
	for _, s := range stmts {
		if err := execTx(ctx, tx, dl, s); err != nil {
			return err
		}
	}
	// Additive columns (duplicate-tolerant, both dialects) — mirror migration39Up.
	adds := []string{
		"alter table api_tokens add column project_id text references projects(id) on delete set null",
		"alter table usage_events add column project_id text not null default ''",
		"alter table usage_events add column project_name text not null default ''",
	}
	for _, col := range adds {
		if dl.name() == "postgres" {
			if err := execTx(ctx, tx, dl, strings.Replace(col, "add column ", "add column if not exists ", 1)); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, col); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
				continue
			}
			return err
		}
	}
	return nil
}

// migration46Up adds projects.coupled_group_id (the coupled-projects feature,
// spec 2026-08-09): a nullable FK -> user_groups(id) ON DELETE SET NULL, so
// deleting the coupled group turns the project into a normal (uncoupled) one.
// Additive, duplicate-tolerant, both dialects — mirrors migration45Up's
// api_tokens.project_id ADD COLUMN.
func migration46Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	col := "alter table projects add column coupled_group_id text references user_groups(id) on delete set null"
	if dl.name() == "postgres" {
		return execTx(ctx, tx, dl, strings.Replace(col, "add column ", "add column if not exists ", 1))
	}
	if _, err := tx.ExecContext(ctx, col); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return nil
		}
		return err
	}
	return nil
}

// migration47Up adds sessions.elevated_until (system-admin step-up mode,
// spec 2026-08-10): a nullable timestamp — when in the future the session's
// principal carries the `system` scope. Additive, duplicate-tolerant, both
// dialects — mirrors migration46Up.
func migration47Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	ts := "timestamp"
	if dl.name() == "postgres" {
		ts = "timestamptz"
	}
	col := "alter table sessions add column elevated_until " + ts
	if dl.name() == "postgres" {
		return execTx(ctx, tx, dl, strings.Replace(col, "add column ", "add column if not exists ", 1))
	}
	if _, err := tx.ExecContext(ctx, col); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return nil
		}
		return err
	}
	return nil
}

// migration48Up adds two per-co-manager permission flags to
// user_group_managers (per-Admin-Group co-manager permissions, spec
// 2026-08-10): can_manage_users / can_manage_group, both
// `integer not null default 1` — a co-manager row that predates this
// migration (and a brand-new row inserted by SetUserGroupManager, which does
// not name these columns) both pick up the default of "full co-manager
// rights", preserving today's behavior byte-for-byte until Phase B starts
// consuming the flags. user_group_managers itself is NOT part of
// baselineCreateStatements (that table is exclusively created by
// migration44Up, an already-shipped migration this change must not edit —
// see the "NEVER edit or reorder" rule on the migrations list above); a
// fresh install runs migration44Up then this ALTER in the same pass, so a
// fresh DB ends up with the columns exactly like an upgrading one. Additive,
// duplicate-tolerant, both dialects — mirrors migration45Up's multi-column
// ALTER loop.
func migration48Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	adds := []string{
		"alter table user_group_managers add column can_manage_users integer not null default 1",
		"alter table user_group_managers add column can_manage_group integer not null default 1",
	}
	for _, col := range adds {
		if dl.name() == "postgres" {
			if err := execTx(ctx, tx, dl, strings.Replace(col, "add column ", "add column if not exists ", 1)); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, col); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
				continue
			}
			return err
		}
	}
	return nil
}

// migration49Up adds a THIRD per-co-manager permission flag to
// user_group_managers (admin-group permissions Phase B, spec 2026-08-10):
// can_manage_servers, `integer not null default 1` — mirrors migration48Up
// exactly (same table, same default-1 rationale: a co-manager row that
// predates this migration, and a brand-new row inserted by
// SetUserGroupManager [which does not name this column either], both pick up
// the default of "full co-manager rights", so an existing co-manager keeps
// server-management capability byte-for-byte until Phase B's later tasks link
// servers to admin groups and start consuming the flag). Additive,
// duplicate-tolerant, both dialects.
func migration49Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	col := "alter table user_group_managers add column can_manage_servers integer not null default 1"
	if dl.name() == "postgres" {
		return execTx(ctx, tx, dl, strings.Replace(col, "add column ", "add column if not exists ", 1))
	}
	if _, err := tx.ExecContext(ctx, col); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return nil
		}
		return err
	}
	return nil
}

// migration50Up wires an ai-server to an admin group (admin-group permissions
// Phase B, spec 2026-08-10 — Task 2): a per-server system_group_id (the
// containment root — a denormalized pointer, NOT a foreign key, mirroring the
// "opaque string" treatment of the netbird_* columns; "" = an ungrouped
// legacy server) and a new server_admin_groups join table linking a server to
// the ONE OR MORE admin groups that may manage it (a co-manager with
// can_manage_servers, or the owner, of a linked admin group gets management
// rights over the server — consumed by a later task, Task 3/4; this task is
// store-layer only).
//
// ai_servers predates this table split (it is created by baselineUp, not a
// later migration), so system_group_id is threaded BOTH ways — appended to
// baselineCreateStatements' ai_servers CREATE (so a fresh DB already has the
// column) AND added here via a duplicate-tolerant ADD COLUMN (so an upgrading
// DB gets it too) — exactly like every other ai_servers column added after
// migration18Up (netbird_enabled, netbird_group_ids, ..., price_unit).
// RETIRED CONVENTION, kept here only as history: as of v60,
// baselineCreateStatements is frozen (see its doc comment) and no later
// migration back-ports a column into it this way — a fresh install instead
// gets the column by replaying the full migration chain.
//
// server_admin_groups itself is a BRAND NEW table, so — mirroring
// migration44Up's user_groups / migration45Up's project_groups — it is NOT
// duplicated into baselineCreateStatements: this migration is the SOLE
// creator of the table on every database, fresh or upgrading (a fresh
// install runs v1..v49 first, so ai_servers and user_groups already exist,
// then v50 creates server_admin_groups + adds the column — identical to what
// an upgrading pre-v50 database gets).
//
// group_id has a REAL foreign key -> user_groups(id) ON DELETE CASCADE (so
// deleting an admin group drops its server links) and server_id -> ai_servers(id)
// ON DELETE CASCADE (so deleting a server drops its group links) — both
// enforced by the SQL dialects; the routing.MemoryStore mirror (Task 2, same
// commit) can only cascade on server delete (ai_servers and server_admin_groups
// both live in routing.MemoryStore) — it has no visibility into a user-group
// delete (user_groups lives in the separate portal.MemoryDirectory), the same
// structural gap server_owners already has for a (hypothetical) user delete;
// accepted as a known, documented memory-mode limitation, consistent with the
// codebase's established "memory mode does not enforce cross-store FK cascades"
// pattern (only sqlite/postgres do).
func migration50Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	ts := dl.timestampType()
	col := "alter table ai_servers add column system_group_id text not null default ''"
	if dl.name() == "postgres" {
		if err := execTx(ctx, tx, dl, strings.Replace(col, "add column ", "add column if not exists ", 1)); err != nil {
			return err
		}
	} else if _, err := tx.ExecContext(ctx, col); err != nil {
		if !strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return err
		}
	}
	stmts := []string{
		`create table if not exists server_admin_groups (
			server_id text not null,
			group_id text not null,
			created_at ` + ts + ` not null,
			unique(server_id, group_id),
			foreign key(server_id) references ai_servers(id) on delete cascade,
			foreign key(group_id) references user_groups(id) on delete cascade
		)`,
		`create index if not exists idx_server_admin_groups_group on server_admin_groups(group_id)`,
	}
	for _, s := range stmts {
		if err := execTx(ctx, tx, dl, s); err != nil {
			return err
		}
	}
	return nil
}

// migration51Up adds a FOURTH per-co-manager permission flag to
// user_group_managers (admin-group permissions Phase C, spec 2026-08-10):
// can_manage_services, `integer not null default 1` — mirrors migration49Up
// exactly (same table, same default-1 rationale: a co-manager row that
// predates this migration, and a brand-new row inserted by
// SetUserGroupManager [which does not name this column either], both pick up
// the default of "full co-manager rights", so an existing co-manager keeps
// service-management capability byte-for-byte until Phase C's later tasks
// link services to admin groups and start consuming the flag). Additive,
// duplicate-tolerant, both dialects.
func migration51Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	col := "alter table user_group_managers add column can_manage_services integer not null default 1"
	if dl.name() == "postgres" {
		return execTx(ctx, tx, dl, strings.Replace(col, "add column ", "add column if not exists ", 1))
	}
	if _, err := tx.ExecContext(ctx, col); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return nil
		}
		return err
	}
	return nil
}

// migration52Up wires a service (service account) to an admin group
// (admin-group permissions Phase C, spec 2026-08-10 — Task 2): a per-service
// system_group_id (the containment root — a denormalized pointer, NOT a
// foreign key, mirroring migration50Up's ai_servers.system_group_id
// treatment; "" = an ungrouped legacy service) and a new
// service_admin_groups join table linking a service to the ONE OR MORE
// admin groups that may manage it (a co-manager with can_manage_services,
// or the owner, of a linked admin group gets management rights over the
// service — consumed by a later task; this task is store-layer only). This
// is the SERVICES analog of migration50Up's server_admin_groups.
//
// services predates this table split (it is created by baselineUp, not a
// later migration), so system_group_id is threaded BOTH ways — appended to
// baselineCreateStatements' services CREATE (so a fresh DB already has the
// column) AND added here via a duplicate-tolerant ADD COLUMN (so an
// upgrading DB gets it too) — exactly like ai_servers.system_group_id.
// RETIRED CONVENTION, kept here only as history: as of v60,
// baselineCreateStatements is frozen (see its doc comment) and no later
// migration back-ports a column into it this way.
//
// service_admin_groups itself is a BRAND NEW table, so it is NOT duplicated
// into baselineCreateStatements: this migration is the SOLE creator of the
// table on every database, fresh or upgrading (a fresh install runs v1..v51
// first, so services and user_groups already exist, then v52 creates
// service_admin_groups + adds the column — identical to what an upgrading
// pre-v52 database gets).
//
// group_id has a REAL foreign key -> user_groups(id) ON DELETE CASCADE (so
// deleting an admin group drops its service links) and service_id ->
// services(id) ON DELETE CASCADE (so deleting a service drops its group
// links) — both enforced by the SQL dialects; the routing.MemoryStore
// mirror (Task 2, same commit) can only cascade on service delete (services
// and service_admin_groups both live in routing.MemoryStore) — it has no
// visibility into a user-group delete (user_groups lives in the separate
// portal.MemoryDirectory), the same structural gap server_admin_groups
// already has; accepted as a known, documented memory-mode limitation.
func migration52Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	ts := dl.timestampType()
	col := "alter table services add column system_group_id text not null default ''"
	if dl.name() == "postgres" {
		if err := execTx(ctx, tx, dl, strings.Replace(col, "add column ", "add column if not exists ", 1)); err != nil {
			return err
		}
	} else if _, err := tx.ExecContext(ctx, col); err != nil {
		if !strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return err
		}
	}
	stmts := []string{
		`create table if not exists service_admin_groups (
			service_id text not null,
			group_id text not null,
			created_at ` + ts + ` not null,
			unique(service_id, group_id),
			foreign key(service_id) references services(id) on delete cascade,
			foreign key(group_id) references user_groups(id) on delete cascade
		)`,
		`create index if not exists idx_service_admin_groups_group on service_admin_groups(group_id)`,
	}
	for _, s := range stmts {
		if err := execTx(ctx, tx, dl, s); err != nil {
			return err
		}
	}
	return nil
}

// migration53Up adds user_group_managers.can_manage_resources (Resource
// Groups Phase 1, Task 1) — the FIFTH per-admin-group co-manager flag,
// `integer not null default 1` — mirrors migration51Up exactly (same table,
// same default-1 rationale: a co-manager row that predates this migration,
// and a brand-new row inserted by SetUserGroupManager [which does not name
// this column either], both pick up the default of "full co-manager
// rights", so an existing co-manager keeps resource-management capability
// byte-for-byte until a later Phase 1 task links resources to admin groups
// and starts consuming the flag). Additive, duplicate-tolerant, both
// dialects.
func migration53Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	col := "alter table user_group_managers add column can_manage_resources integer not null default 1"
	if dl.name() == "postgres" {
		return execTx(ctx, tx, dl, strings.Replace(col, "add column ", "add column if not exists ", 1))
	}
	if _, err := tx.ExecContext(ctx, col); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return nil
		}
		return err
	}
	return nil
}

// migration54Up creates the resource_groups management structure (Resource
// Groups Phase 1, spec 2026-08-11 — Task 2): a brand-new entity, `resource_groups`
// (id, name, a system_group_id containment root mirroring
// ai_servers/services.system_group_id, status), plus TWO n:m join tables —
// `resource_group_admin_groups` (which admin groups may MANAGE a resource
// group, the same shape as service_admin_groups/server_admin_groups) and
// `resource_group_servers` (which AI-servers are MEMBERS of a resource
// group — a distinct relationship: membership, not management). A later
// task consumes both; this migration is store-layer only, routing never
// reads any of the three tables.
//
// Unlike services (which predates its admin-group join and therefore needed
// system_group_id threaded into BOTH baselineCreateStatements AND a
// duplicate-tolerant ADD COLUMN — migration52Up), resource_groups itself has
// no baseline predecessor: it is a brand-new table, so — exactly like
// service_admin_groups/server_admin_groups — ALL THREE tables here are
// created SOLELY by this migration, on every database, fresh or upgrading
// (a fresh install runs v1..v53 first, so user_groups and ai_servers already
// exist, then v54 creates resource_groups + both join tables — identical to
// what an upgrading pre-v54 database gets). None of the three is duplicated
// into baselineCreateStatements.
//
// group_id has a REAL foreign key -> user_groups(id) ON DELETE CASCADE (an
// admin group's resource-group management links are dropped when it is
// deleted) and resource_group_id -> resource_groups(id) ON DELETE CASCADE on
// BOTH join tables (deleting a resource group drops its member-server and
// managing-admin-group links). server_id has a REAL foreign key ->
// ai_servers(id) ON DELETE CASCADE (a deleted server's resource-group
// membership links are dropped too). The routing.MemoryStore mirror can
// cascade a resource-group delete (both joins live in routing.MemoryStore
// alongside resource_groups) and an AI-server delete (ai_servers also lives
// there), but has no visibility into a user-group delete (user_groups lives
// in the separate portal.MemoryDirectory) — the same structural gap
// server_admin_groups/service_admin_groups already document as an accepted,
// known memory-mode limitation.
func migration54Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	ts := dl.timestampType()
	stmts := []string{
		`create table if not exists resource_groups (
			id text primary key,
			name text not null,
			system_group_id text not null default '',
			status text not null default 'active',
			created_at ` + ts + ` not null,
			updated_at ` + ts + ` not null
		)`,
		`create table if not exists resource_group_admin_groups (
			resource_group_id text not null,
			group_id text not null,
			created_at ` + ts + ` not null,
			unique(resource_group_id, group_id),
			foreign key(resource_group_id) references resource_groups(id) on delete cascade,
			foreign key(group_id) references user_groups(id) on delete cascade
		)`,
		`create index if not exists idx_resource_group_admin_groups_group on resource_group_admin_groups(group_id)`,
		`create table if not exists resource_group_servers (
			resource_group_id text not null,
			server_id text not null,
			created_at ` + ts + ` not null,
			unique(resource_group_id, server_id),
			foreign key(resource_group_id) references resource_groups(id) on delete cascade,
			foreign key(server_id) references ai_servers(id) on delete cascade
		)`,
		`create index if not exists idx_resource_group_servers_server on resource_group_servers(server_id)`,
	}
	for _, stmt := range stmts {
		if err := execTx(ctx, tx, dl, stmt); err != nil {
			return err
		}
	}
	return nil
}

// migration55Up creates resource_group_provisions (Resource Groups Phase 2
// provisioning, spec 2026-08-12 — Task 1): a polymorphic n:m join recording
// which principals a resource group's servers are "provisioned for" —
// target_kind identifies the principal TYPE (routing.ProvisionKind* — one of
// user_group/admin_group/user/service) and target_id its id. Unlike
// resource_group_admin_groups/resource_group_servers (both FK'd to a single,
// well-known table), target_id is deliberately NOT a foreign key: it points
// at whichever table target_kind names (user_groups, users, or the separate
// services table), and a store-layer FK cannot express a type-conditional
// reference. A dangling target (e.g. its user-group was deleted) simply never
// matches again — no cascade needed on that side. resource_group_id DOES
// carry a real foreign key -> resource_groups(id) ON DELETE CASCADE, so
// deleting a resource group drops every one of its provisioning rows (mirrors
// resource_group_servers/resource_group_admin_groups from migration54Up).
//
// Like resource_group_admin_groups/resource_group_servers, this table has no
// baseline predecessor — it is created SOLELY by this migration, on every
// database, fresh or upgrading (a fresh install runs v1..v54 first, so
// resource_groups already exists, then v55 creates this join table).
func migration55Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	ts := dl.timestampType()
	stmts := []string{
		`create table if not exists resource_group_provisions (
			resource_group_id text not null,
			target_kind text not null,
			target_id text not null,
			created_at ` + ts + ` not null,
			unique(resource_group_id, target_kind, target_id),
			foreign key(resource_group_id) references resource_groups(id) on delete cascade
		)`,
		`create index if not exists idx_rg_provisions_kind_target
			on resource_group_provisions(target_kind, target_id)`,
	}
	for _, stmt := range stmts {
		if err := execTx(ctx, tx, dl, stmt); err != nil {
			return err
		}
	}
	return nil
}

// migration56Up adds api_tokens.server_override + server_override_force_unreachable
// -- the per-token AI-server override (bypasses provisioning/affinity/maintenance
// exclusion) from the server-override design. On a fresh DB the baseline already
// creates both columns (see baselineCreateStatements' api_tokens block), so this
// is a no-op there (same duplicate-tolerant add-column pattern as migration8Up);
// it only does real work upgrading a pre-existing DB.
func migration56Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	for _, stmt := range []string{
		"alter table api_tokens add column server_override text not null default ''",
		"alter table api_tokens add column server_override_force_unreachable integer not null default 0",
	} {
		if dl.name() == "postgres" {
			if err := execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1)); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
				continue
			}
			return err
		}
	}
	return nil
}

// migration57Up creates the certificates table (ACME/Let's-Encrypt design). The
// domain is the natural primary key; server_id is a nullable FK so deleting a
// server takes its certificate row with it. Times are nullable: a skipped/errored
// row has no certificate yet.
func migration57Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	ts := dl.timestampType()
	stmts := []string{
		`create table if not exists certificates (
			domain text primary key,
			kind text not null,
			server_id text,
			fullchain_pem text not null default '',
			key_sealed text not null default '',
			fingerprint text not null default '',
			issuer_fingerprint text not null default '',
			not_before ` + ts + `,
			not_after ` + ts + `,
			issued_at ` + ts + `,
			status text not null default 'pending',
			last_error text not null default '',
			attempt_count integer not null default 0,
			next_attempt_at ` + ts + `,
			created_at ` + ts + ` not null,
			updated_at ` + ts + ` not null,
			foreign key(server_id) references ai_servers(id) on delete cascade
		)`,
		`create index if not exists idx_certificates_server on certificates(server_id)`,
	}
	for _, stmt := range stmts {
		if err := execTx(ctx, tx, dl, stmt); err != nil {
			return err
		}
	}
	return nil
}

// migration58Up adds ai_servers.certificate_override — the per-server ACME
// opt-in/opt-out whose MEANING depends on the system-wide cert_server_scope
// ("" = follow the scope, "include" = manage even under scope=selected,
// "exclude" = never manage under scope=all). One 3-state column (not two
// booleans) so flipping the scope can never resurrect a stale opposite flag.
// Routing never reads it. On a fresh DB the baseline already creates the column,
// so this only does real work upgrading an existing DB.
func migration58Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	stmt := "alter table ai_servers add column certificate_override text not null default ''"
	if dl.name() == "postgres" {
		return execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1))
	}
	if _, err := tx.ExecContext(ctx, stmt); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return nil
		}
		return err
	}
	return nil
}

// migration59Up adds applications.proxy_listen_port — the P4 gateway-assigned
// TLS port the agent's local proxy listens on for this application (0 = not
// yet assigned; see routing.AssignProxyListenPort). Byte-neutral: every
// existing row defaults to 0, unchanged behavior until a later task starts
// reading it. On a fresh DB the baseline already creates the column, so this
// only does real work upgrading an existing DB.
func migration59Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	stmt := "alter table applications add column proxy_listen_port integer not null default 0"
	if dl.name() == "postgres" {
		return execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1))
	}
	if _, err := tx.ExecContext(ctx, stmt); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return nil
		}
		return err
	}
	return nil
}

// migration60Up adds ai_servers.https_switch_override — P4's per-server
// https-auto-switch opt-in/opt-out whose MEANING depends on the system-wide
// cert_https_switch_mode ("" = follow the mode, "include"/"exclude" resolved
// by httpsSwitchInScope). One 3-state column (not two booleans), mirroring
// certificate_override/migration58Up exactly, so a mode flip can never
// resurrect a stale opposite flag. Routing never reads it. On a fresh DB the
// baseline already creates the column, so this only does real work upgrading
// an existing DB.
func migration60Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	stmt := "alter table ai_servers add column https_switch_override text not null default ''"
	if dl.name() == "postgres" {
		return execTx(ctx, tx, dl, strings.Replace(stmt, "add column ", "add column if not exists ", 1))
	}
	if _, err := tx.ExecContext(ctx, stmt); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return nil
		}
		return err
	}
	return nil
}

// migration61Up adds usage_events.requested_model — the model name exactly as
// the client sent it, BEFORE resolveModelOverride applied any token model
// override (issue #7). TEXT NOT NULL DEFAULT ” so pre-existing rows read
// back "" = "unknown" (whether an override fired historically is not
// recorded), mirroring certificate_override/migration58Up's empty-default
// convention. baselineCreateStatements is FROZEN as of v60 and deliberately
// does NOT carry this column (see its doc comment: back-porting a new column
// into the frozen baseline is exactly what that policy forbids) — a fresh DB
// gets requested_model from THIS migration too, by replaying the v1 baseline
// and then v2..vN in order. First migration to call addColumnIfMissing
// instead of inlining the duplicate-tolerant add-column block.
func migration61Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	return addColumnIfMissing(ctx, tx, dl, "usage_events", "requested_model text not null default ''")
}

// migration62Up adds the model-group selection settings: serve only loaded
// members, order by measured speed, a minimum-speed floor with its fallback,
// and the climb margin. Defaults reproduce the pre-feature behavior exactly.
//
// NOTE: `min_tokens_per_second real` is too narrow on PostgreSQL, where `real`
// is 4-byte float32 (see ADR-005 and migration43Up). It is left as written
// because migrations are append-only — migration64Up widens it instead, which
// also repairs a database that already ran this one. Do not "fix" it here.
func migration62Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	cols := []string{
		"loaded_only integer not null default 0",
		"member_order text not null default 'priority'",
		"climb_speed_margin_percent integer not null default 20",
		"min_tokens_per_second real not null default 0",
		"min_speed_fallback text not null default 'error'",
	}
	for _, col := range cols {
		if err := addColumnIfMissing(ctx, tx, dl, "model_groups", col); err != nil {
			return err
		}
	}
	return nil
}

// migration63Up adds the per-token unknown-model redirect settings and the
// last-used-model marker. Defaults reproduce the pre-feature behavior exactly:
// the redirect is off, so resolution is unchanged for every existing token.
// The model-override map needs NO migration — the column holds a JSON string
// and DecodeModelOverrideRules reads the legacy shape as rules with both
// listing switches false.
//
// ROLLBACK. Dropping back to a pre-v63 binary is safe for the four columns
// added here: they are append-only, and an older binary simply never selects
// them. api_tokens.model_override_map is the one place where a rollback can
// still lose data, and exactly one case does:
//
//   - A token whose override rows use NEITHER new listing switch loses nothing.
//     EncodeModelOverrideRules writes such rows in the legacy "name":"target"
//     string form on purpose (see its doc comment), which is byte-identical to
//     what the pre-branch encoder wrote, so the old decoder reads them back
//     unchanged. A deployment that never touches the switches is fully
//     downgradable.
//   - A token with AT LEAST ONE row using `offer` or `hide_target` loses its
//     ENTIRE override map. The pre-branch decoder unmarshals the column into
//     map[string]string and returns nil on the first object-valued row — for
//     the whole map, taking the untouched sibling rows with it — and the next
//     save under the old binary then writes "" over the column, making the loss
//     permanent. Nothing on this side can prevent that; the all-or-nothing
//     decoder lives in the binary being rolled back to.
//
// So the residual is opt-in and per token: only tokens an operator explicitly
// configured with the new switches are at risk, and the exposure is their
// per-model override rows (never the catch-all, which has its own column).
// Both cases are pinned by tests in token_override_test.go against a verbatim
// copy of the pre-branch decoder.
func migration63Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	cols := []string{
		"last_used_model text not null default ''",
		"unknown_model_redirect integer not null default 0",
		"unknown_model_redirect_blocked integer not null default 0",
		"unknown_model_fallback text not null default ''",
	}
	for _, col := range cols {
		if err := addColumnIfMissing(ctx, tx, dl, "api_tokens", col); err != nil {
			return err
		}
	}
	return nil
}

// migration64Up widens model_groups.min_tokens_per_second from `real` to
// `double precision` on PostgreSQL. migration62Up added it with the literal
// `real`, which on PostgreSQL is a 4-byte float32 and silently rounds the
// float64 the application stores — the narrow-type hazard ADR-005 exists for,
// and the one migration43Up already swept every other float column for.
//
// A forward migration rather than a correction of migration62Up: migrations are
// append-only, and editing v62 in place would fix only databases created after
// the edit, leaving any database that already ran v62 with a `real` column and
// the same schema_version — exactly the divergence the append-only rule
// prevents. This way a fresh install and an already-migrated one end up
// identical.
//
// SQLite needs nothing: its REAL is 8-byte, and it has no ALTER COLUMN TYPE.
func migration64Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	if dl.name() != "postgres" {
		return nil
	}
	return execTx(ctx, tx, dl,
		"alter table model_groups alter column min_tokens_per_second type double precision")
}

// migration65Up creates the agent-runtime-manager tables (T1): launch specs
// (1:1 per mapping), per-GPU VRAM demand rows, and the pairwise co-residency
// matrix (row present = pair allowed; mapping_a_id < mapping_b_id canonical).
// Defaults reproduce the pre-feature behavior exactly: no rows, nothing starts.
//
// agent_runtime_specs.binary_path (the RuntimeSpec.Binary field) is named
// binary_path, not binary: BINARY is a reserved PostgreSQL keyword and an
// unquoted `binary` column fails DDL with a syntax error on that dialect
// (caught by running the postgres leg of the conformance suite locally).
func migration65Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	ts := dl.timestampType()
	stmts := []string{
		`create table if not exists agent_runtime_specs (
			id text primary key,
			mapping_id text not null unique references model_mappings(id) on delete cascade,
			enabled integer not null default 0,
			binary_path text not null default '',
			args text not null default '[]',
			env text not null default '{}',
			work_dir text not null default '',
			listen_port integer not null default 0,
			health_path text not null default '',
			health_timeout_seconds integer not null default 0,
			startup_timeout_seconds integer not null default 0,
			idle_timeout_seconds integer not null default 0,
			admission_wait_timeout_seconds integer not null default 0,
			pinned integer not null default 0,
			admin_state text not null default '',
			vram_locked integer not null default 0,
			created_at ` + ts + ` not null, updated_at ` + ts + ` not null
		)`,
		`create table if not exists agent_runtime_spec_gpus (
			spec_id text not null references agent_runtime_specs(id) on delete cascade,
			gpu_index integer not null,
			vram_estimate_mb integer not null default 0,
			vram_measured_mb integer not null default 0,
			primary key (spec_id, gpu_index)
		)`,
		`create table if not exists agent_coresidency_rules (
			application_id text not null references applications(id) on delete cascade,
			mapping_a_id text not null references model_mappings(id) on delete cascade,
			mapping_b_id text not null references model_mappings(id) on delete cascade,
			created_at ` + ts + ` not null,
			primary key (application_id, mapping_a_id, mapping_b_id)
		)`,
	}
	for _, stmt := range stmts {
		if err := execTx(ctx, tx, dl, stmt); err != nil {
			return err
		}
	}
	return nil
}

// migration66Up creates the per-GPU VRAM budget table (Task 3), keyed by
// (server_id, gpu_index): how much VRAM (MB) the operator has allotted to
// agent-managed runtimes on that GPU for co-residency admission math. It also
// adds two additive ai_servers columns: runtime_max_processes (0 =
// unlimited) and managed_runtime_only (gates whether non-runtime
// applications may be created on the server, enforced in Task 6). VRAM is
// deliberately plain integer MB (ADR-005's wide-type rule applies to
// floats/64-bit ints, not this bounded value).
func migration66Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	ts := dl.timestampType()
	if err := execTx(ctx, tx, dl, `create table if not exists ai_server_gpu_budgets (
		server_id text not null references ai_servers(id) on delete cascade,
		gpu_index integer not null,
		budget_mb integer not null default 0,
		expected_uuid text not null default '',
		expected_name text not null default '',
		created_at `+ts+` not null, updated_at `+ts+` not null,
		primary key (server_id, gpu_index)
	)`); err != nil {
		return err
	}
	cols := []string{
		"runtime_max_processes integer not null default 0",
		"managed_runtime_only integer not null default 0",
	}
	for _, col := range cols {
		if err := addColumnIfMissing(ctx, tx, dl, "ai_servers", col); err != nil {
			return err
		}
	}
	return nil
}

// migration67Up creates the server_runtime_reports table (Task 4): the 1:1
// latest agent-managed runtime configuration report per server (PK
// server_id, upsert-overwrite), reported UPWARD by a server's ServerAgent
// when it is configured from a local file on the AI server instead of from
// the gateway. Deliberately shaped exactly like server_hardware (migration
// 29): report_json is a validated canonical JSON blob the store never
// parses (the gateway's ingest layer does the parsing, sanitizing, and
// environment-variable redaction before a report ever reaches here). No
// index needed (PK lookup).
func migration67Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	ts := dl.timestampType()
	stmt := `create table if not exists server_runtime_reports (
		server_id    text primary key references ai_servers(id) on delete cascade,
		collected_at ` + ts + ` not null,
		report_json  text not null default '',
		updated_at   ` + ts + ` not null
	)`
	return execTx(ctx, tx, dl, stmt)
}

// migration68Up adds the database-level guarantee behind the "at most one
// server_agent application per AI server" invariant: a PARTIAL unique index on
// applications(server_id) restricted to type = 'server_agent'. The
// authoritative enforcement is in the portal service
// (CreateApplication/UpdateApplication return
// portal.ErrServerAgentApplicationExists); this index is defence in depth for
// any future write path that forgets the gate. It matters because
// portal.AgentRuntimeConfig derives a server's entire agent runtime-config
// document from THE server_agent application — with two of them, whichever
// the store returns first wins and configuration edited under the other one
// persists but never reaches the agent.
//
// WHY IT CANNOT FAIL ON LIVE DATA. Two independent reasons:
//
//  1. 'server_agent' is not a value that any released deployment can hold.
//     The type is only writable through portal.normalizeApplicationType, and
//     that function first accepted "server_agent" in the same (unreleased)
//     feature branch as migrations 65–67. A database migrated from any
//     shipped version therefore has zero rows matching this index's WHERE
//     clause, so creating it is a no-op on real data.
//  2. Belt and braces for a pre-invariant DEVELOPMENT database of that same
//     branch, which could have collected two such rows before the service
//     gate existed: the duplicate pre-check below skips index creation
//     instead of aborting. A migration failure here would refuse to start
//     the gateway, and this index is a redundant guard, not the primary
//     enforcement — bricking startup over it would trade a silent
//     misconfiguration for a hard outage. The version is still recorded, so
//     the skip is not retried on the next boot; such a database keeps the
//     service-layer gate only, and the operator can delete the extra
//     application and re-create the index by hand.
//
// Both dialects support partial and IF NOT EXISTS indexes (SQLite ≥ 3.8.0,
// PostgreSQL ≥ 9.5), so no dialect branch is needed. The index name is
// lower-case and unquoted, so PostgreSQL's identifier folding is a non-issue.
//
// NOTE: when the index does fire, the SQL store can only surface the bare
// ErrConflict — this index and unique(server_id, port) are indistinguishable
// at that layer without parsing dialect-specific error text. The portal does
// not parse it: portal.classifyApplicationWriteConflict re-reads the server's
// applications and answers with the honest
// "application.server_agent_exists", not the misleading
// "application.port_conflict". See that function for why the port condition
// is checked first.
func migration68Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	row := tx.QueryRowContext(ctx, dl.rebind(`
		select count(*) from (
			select server_id from applications
			where type = 'server_agent'
			group by server_id
			having count(*) > 1
		) dup`))
	var offenders int
	if err := row.Scan(&offenders); err != nil {
		return fmt.Errorf("check duplicate server_agent applications: %w", err)
	}
	if offenders > 0 {
		// See reason 2 above: leave the index off rather than fail the boot.
		return nil
	}
	return execTx(ctx, tx, dl, `create unique index if not exists idx_applications_single_server_agent
		on applications(server_id) where type = 'server_agent'`)
}

// migration69Up adds agent_runtime_specs.set_visible_devices: the per-spec
// opt-in that turns the spec's GPU list from a DECLARATION into an
// ENFORCEMENT. With it on, the agent sets the vendor-appropriate visibility
// variable (CUDA_VISIBLE_DEVICES on NVIDIA, ROCR_VISIBLE_DEVICES on AMD) for
// that spec's child process from that spec's own GPU indices; with it off --
// the default, and every row that exists before this migration -- nothing
// about the launch changes.
//
// APPENDED rather than folded into migration65Up's create-table, even though
// both were written on the same unreleased feature branch. Migration 65 has
// already run against every developer database and both CI conformance legs,
// so editing it would leave those at schema_version 68 with no such column
// while a fresh install got one -- exactly the divergence the append-only
// rule exists to prevent (migration64Up records the same reasoning for the
// same reason).
//
// Plain integer boolean with a 0 default, matching the pinned/vram_locked
// columns beside it: ADR-005's wide-Postgres-type rule is about floats and
// 64-bit ints, not a flag.
func migration69Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	return addColumnIfMissing(ctx, tx, dl, "agent_runtime_specs",
		"set_visible_devices integer not null default 0")
}

// migration70Up adds applications.proxy_excluded (integer boolean, default 0):
// the operator's explicit opt-out from the gateway-guided TLS proxy, orthogonal
// to the scheme. It answers exactly one question -- "did the operator take this
// application out of the gateway's TLS proxy?" -- and it is the AUTHORITATIVE
// answer, which is what the backfill below establishes.
//
// THE BACKFILL, and why it is a rename rather than a behaviour change. Before
// this column the own-TLS state was encoded IMPLICITLY as
// (scheme = 'https' AND proxy_listen_port = 0): an application the operator had
// put on its own TLS, which portal.isProxySwitchCandidate skipped via its https
// arm. Those rows -- and only those -- become proxy_excluded = 1. They were
// skipped by the candidate predicate before this migration and are skipped by it
// after, from a different clause. Every other stored shape stays 0:
//
//	(http,  0)          -> 0. A candidate before, a candidate after.
//	(http,  port != 0)  -> 0. The resting state after a scope exit; still a candidate.
//	(https, port != 0)  -> 0. Actually proxied; the reconcile still owns its scheme.
//	(https, 0)          -> 1. Today's own-TLS set, and only that.
//
// Disabled rows are backfilled by the same predicate on purpose: they keep the
// participation they would have had if re-enabled. An EMPTY scheme is
// unreachable through the API (portal.normalizeApplicationScheme admits only
// http/https) and the predicate leaves such a row at 0, which is the right
// answer -- an empty scheme resolves to http, which is a participating shape.
//
// It ABORTS the boot on failure rather than skipping, unlike migration68Up. That
// migration's skip-rather-than-abort policy is scoped to a CONSTRAINT over
// possibly-dirty data that an enforcement layer already guards. This is a
// deterministic UPDATE with no pre-check to fail, and skipping it would leave the
// column and the retired implicit encoding disagreeing on every legacy row --
// exactly the two-representations defect the column exists to remove.
//
// It does NOT touch baselineCreateStatements, which is FROZEN as of v60: a fresh
// install gets the column by replaying this migration, and the backfill is a
// no-op there because the table is empty.
func migration70Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	if err := addColumnIfMissing(ctx, tx, dl, "applications",
		"proxy_excluded integer not null default 0"); err != nil {
		return err
	}
	return execTx(ctx, tx, dl, `update applications set proxy_excluded = 1
		where scheme = 'https' and proxy_listen_port = 0`)
}

// migration71Up adds model_mapping_benchmarks.vram_json -- the VRAM
// benchmark's per-GPU result for a kind=="vram" history row (empty for every
// other kind, and for a VRAM run that reached no result at all, whose row then
// carries only its `error`).
//
// It is its OWN column, following capacity_curve (migration 15) exactly: an
// opaque JSON string the store never parses, marshalled by the gateway and
// decoded in the portal DTO for one kind only. Reusing capacity_curve for a
// second payload would be a lie in a column name, and would make either
// reader's kind check the only thing standing between an operator and a
// capacity curve rendered as a VRAM measurement.
//
// `text` on both dialects (PostgreSQL text is unlimited, per ADR-005's
// wide-type rule): the payload grows with the number of GPUs watched and with
// the per-spec isolation evidence, so it has no small bound to declare.
//
// The v60-frozen baseline creates model_mapping_benchmarks WITHOUT this
// column, so this ALTER does real work on a fresh DB as well as an upgrade
// (same as migration15Up). The duplicate-column tolerance in
// addColumnIfMissing is what keeps it a no-op should the column ever arrive by
// another route.
func migration71Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	return addColumnIfMissing(ctx, tx, dl, "model_mapping_benchmarks",
		"vram_json text not null default ''")
}

// migration72Up replaces the two native-passthrough booleans with per-endpoint
// EndpointMode columns and snapshots them onto every existing runtime spec.
//
// applications: add responses_mode / messages_mode (text, not null, default
// the empty string, so an upgrade's existing rows are non-NULL immediately, matching every other
// text column here) and backfill from the inert native_responses /
// native_messages booleans -- 1 -> 'passthrough' (raw proxy, as native_*=true
// today), 0 -> 'translate' (compat path, as native_*=false today). No app
// becomes 'disabled' on upgrade, so behaviour is preserved. The old bool
// columns are left in place (append-only discipline, three drivers) and are no
// longer read or written by any code.
//
// agent_runtime_specs: add api_flavors / responses_mode / messages_mode and
// backfill each spec from its parent application (spec.mapping_id ->
// model_mappings.application_id -> applications), copying the app's api_flavors
// and its just-backfilled modes -- the "snapshot from app" decision. Existing
// specs become explicit and independent, and the upgrade changes no behaviour.
// Applications are backfilled FIRST so the spec join reads their set modes.
//
// It ABORTS the boot on failure (deterministic UPDATEs, no possibly-dirty
// pre-check), following migration70Up rather than migration68Up's skip policy.
// It does NOT touch baselineCreateStatements (frozen v60) or migration65Up's
// create-table (append-only): a fresh install gets the columns by replaying
// this migration, and every backfill is a no-op there because the tables are
// empty. All backfills are guarded on the column being blank so a re-run is idempotent.
func migration72Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	// applications: two mode columns.
	for _, col := range []string{
		"responses_mode text not null default ''",
		"messages_mode text not null default ''",
	} {
		if err := addColumnIfMissing(ctx, tx, dl, "applications", col); err != nil {
			return err
		}
	}
	if err := execTx(ctx, tx, dl, `update applications
		set responses_mode = case when native_responses <> 0 then 'passthrough' else 'translate' end
		where responses_mode = ''`); err != nil {
		return err
	}
	if err := execTx(ctx, tx, dl, `update applications
		set messages_mode = case when native_messages <> 0 then 'passthrough' else 'translate' end
		where messages_mode = ''`); err != nil {
		return err
	}
	// agent_runtime_specs: the trio. api_flavors defaults to a valid empty JSON
	// array so a transient pre-backfill read still decodes.
	for _, col := range []string{
		"api_flavors text not null default '[]'",
		"responses_mode text not null default ''",
		"messages_mode text not null default ''",
	} {
		if err := addColumnIfMissing(ctx, tx, dl, "agent_runtime_specs", col); err != nil {
			return err
		}
	}
	// Snapshot each spec from its parent application. Cross-driver: postgres
	// UPDATE ... FROM a multi-table join; sqlite correlated subqueries (modernc
	// sqlite supports UPDATE ... FROM only since 3.33 and not across this join
	// shape reliably -- correlated subqueries are universally supported and
	// identical semantics). Guarded on '' for idempotency.
	if dl.name() == "postgres" {
		return execTx(ctx, tx, dl, `update agent_runtime_specs s
			set api_flavors = a.api_flavors,
			    responses_mode = a.responses_mode,
			    messages_mode = a.messages_mode
			from model_mappings m
			join applications a on a.id = m.application_id
			where m.id = s.mapping_id
			  and (s.responses_mode = '' or s.messages_mode = '')`)
	}
	return execTx(ctx, tx, dl, `update agent_runtime_specs
		set api_flavors = coalesce((select a.api_flavors from model_mappings m
			join applications a on a.id = m.application_id
			where m.id = agent_runtime_specs.mapping_id), api_flavors),
		    responses_mode = coalesce((select a.responses_mode from model_mappings m
			join applications a on a.id = m.application_id
			where m.id = agent_runtime_specs.mapping_id), responses_mode),
		    messages_mode = coalesce((select a.messages_mode from model_mappings m
			join applications a on a.id = m.application_id
			where m.id = agent_runtime_specs.mapping_id), messages_mode)
		where responses_mode = '' or messages_mode = ''`)
}

// migration73Up adds two additive columns that ship together with the
// GPU-selection feature:
//   - agent_runtime_spec_gpus.position: the operator-chosen GPU order. Backfilled
//     to the ascending-gpu_index rank per spec, so NO existing spec's env var /
//     ${…} placeholder order changes on upgrade — the order only moves when an
//     operator actively reorders.
//   - agent_runtime_specs.visible_devices_mode: the env/args visibility
//     mechanism, default 'env' = today's behaviour.
//
// Append-only: it does NOT touch migration65Up's create-table or the v60-frozen
// baseline (a fresh install replays this; the backfill is a no-op on empty
// tables). It ABORTS the boot on failure (deterministic writes, no possibly-dirty
// pre-check), following migration70Up/72Up rather than migration68Up's skip.
//
// Backfill portability: `position = (count of same-spec rows with a smaller
// gpu_index)` is a correlated subquery identical on sqlite (modernc) and
// postgres, mirroring migration72Up's choice of correlated subqueries over
// UPDATE…FROM for cross-driver parity. It reads only gpu_index (never the column
// being written), so update order cannot perturb the counts.
func migration73Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	// --- GPU order (this area) ---
	if err := addColumnIfMissing(ctx, tx, dl, "agent_runtime_spec_gpus",
		"position integer not null default 0"); err != nil {
		return err
	}
	if err := execTx(ctx, tx, dl, `update agent_runtime_spec_gpus
		set position = (
			select count(*) from agent_runtime_spec_gpus g2
			where g2.spec_id = agent_runtime_spec_gpus.spec_id
			  and g2.gpu_index < agent_runtime_spec_gpus.gpu_index
		)`); err != nil {
		return err
	}

	// --- Visibility mechanism (AREA B — added by that task, shown for context) ---
	if err := addColumnIfMissing(ctx, tx, dl, "agent_runtime_specs",
		"visible_devices_mode text not null default 'env'"); err != nil {
		return err
	}
	return nil
}

// migration74Up adds the runtime-spec API-token columns (design 2026-09-04),
// additive + append-only like migration73Up. Defaults preserve behaviour:
// mode "app" keeps sending Application.APIToken (a default of "off" would
// silently disable upstream auth for every authenticated app on upgrade).
func migration74Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	if err := addColumnIfMissing(ctx, tx, dl, "agent_runtime_specs",
		"api_token_mode text not null default 'app'"); err != nil {
		return err
	}
	if err := addColumnIfMissing(ctx, tx, dl, "agent_runtime_specs",
		"api_token text not null default ''"); err != nil {
		return err
	}
	if err := addColumnIfMissing(ctx, tx, dl, "agent_runtime_specs",
		"api_token_header_source text not null default 'app'"); err != nil {
		return err
	}
	if err := addColumnIfMissing(ctx, tx, dl, "agent_runtime_specs",
		"api_token_header text not null default ''"); err != nil {
		return err
	}
	return nil
}

// migration75Up adds the runtime-spec type/metrics-path/context-probe-path
// columns (design 2026-09-07), additive + append-only like migration74Up.
// Type defaults to "" (auto-detect from the binary), preserving today's
// behaviour for every pre-feature row.
func migration75Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	if err := addColumnIfMissing(ctx, tx, dl, "agent_runtime_specs",
		"type text not null default ''"); err != nil {
		return err
	}
	if err := addColumnIfMissing(ctx, tx, dl, "agent_runtime_specs",
		"metrics_path text not null default ''"); err != nil {
		return err
	}
	if err := addColumnIfMissing(ctx, tx, dl, "agent_runtime_specs",
		"context_probe_path text not null default ''"); err != nil {
		return err
	}
	return nil
}

// migration76Up adds model_mappings.live_progress_support +
// live_progress_checked_at (live-progress capability detection, #51).
// live_progress_support defaults to "" (never determined), the same
// zero-value-means-unknown convention as vision_capable (migration32Up).
// live_progress_checked_at is nullable (dl.timestampType, no default),
// mirroring migration9Up's metrics_updated_at. Append-only like
// migration75Up.
//
// These two columns are deliberately NOT part of the metrics_locked group
// this table otherwise guards every automated writer with: see
// routing.MappingStore.UpsertMappingCapabilities for why -- a build
// capability is not a metric an operator pins numbers against. That is where
// the argument lives now that the verdict is a model_mapping_capabilities row
// (migration 78) rather than this column.
func migration76Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	if err := addColumnIfMissing(ctx, tx, dl, "model_mappings",
		"live_progress_support text not null default ''"); err != nil {
		return err
	}
	if err := addColumnIfMissing(ctx, tx, dl, "model_mappings",
		"live_progress_checked_at "+dl.timestampType()); err != nil {
		return err
	}
	return nil
}

// migration77Up adds the auto-detected capability columns (#49 sub-project
// 2): cap_vision/cap_video/cap_audio/cap_tools (each "" | "yes" | "no",
// zero-value-means-unknown like live_progress_support in migration76Up),
// cap_extra (a JSON array of capability names with no column of their own),
// capabilities_source (which probe produced them), and the nullable
// capabilities_checked_at. Append-only, no backfill.
//
// Like migration76Up's columns and for the same reason, these are NOT part of
// the metrics_locked group: see
// routing.MappingStore.UpsertMappingCapabilities, which carries the argument
// now that migration 78's per-capability rows -- not these columns -- are
// what the probes write.
func migration77Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	for _, col := range []string{
		"cap_vision text not null default ''",
		"cap_video text not null default ''",
		"cap_audio text not null default ''",
		"cap_tools text not null default ''",
		"cap_extra text not null default ''",
		"capabilities_source text not null default ''",
	} {
		if err := addColumnIfMissing(ctx, tx, dl, "model_mappings", col); err != nil {
			return err
		}
	}
	return addColumnIfMissing(ctx, tx, dl, "model_mappings",
		"capabilities_checked_at "+dl.timestampType())
}

// migration78Up creates model_mapping_capabilities — one row per (mapping,
// capability) carrying the verdict, its SOURCE and when it was established —
// and backfills it from the columns it supersedes.
//
// It deliberately does NOT drop those columns: that happens in a later
// migration once nothing reads or writes them, so this migration is safe to
// apply to a database an older binary still serves.
//
// Absence of a row means UNKNOWN. That is why two backfill cases write NO
// row: a vision_capable of 0 whose metrics_source proves no measurement
// happened (the column conflated "no" with "never probed"), and an is_mtp of
// 0 (the column is seeded from a NAME HEURISTIC, so its false means "the name
// did not match", not "measured no"). Writing those as "no" would enter a
// guess into the record as a measurement.
func migration78Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	if err := execTx(ctx, tx, dl, `
		create table if not exists model_mapping_capabilities (
			mapping_id text not null references model_mappings(id) on delete cascade,
			capability text not null,
			verdict text not null,
			source text not null,
			checked_at `+dl.timestampType()+` not null,
			primary key (mapping_id, capability)
		)`); err != nil {
		return err
	}
	// One timestamp for the whole backfill, so every row a mapping's columns
	// could not date shares the same "inherited at migration time" instant
	// rather than drifting by statement.
	now := time.Now().UTC()
	// Backfill. One INSERT … SELECT per source column keeps each rule
	// readable and independently reviewable; `on conflict do nothing` makes
	// the whole migration idempotent.
	//
	// The `where … <> '' ` clauses are the zero-value-means-unknown
	// convention (migration76Up/77Up) turned into row absence: a column that
	// determined nothing produces nothing.
	//
	// The cap_* statements are spelled out rather than generated from a
	// list of column names: a migration's SQL is read as the record of what
	// it did, and building it by string-concatenating identifiers hides that
	// record behind a loop. cap_vision is not here but in the vision block
	// below, where its RANK places it among the other three writers of the
	// same row.
	if _, err := tx.ExecContext(ctx, dl.rebind(`
		insert into model_mapping_capabilities (mapping_id, capability, verdict, source, checked_at)
		select m.id, 'video', m.cap_video, 'llama_cpp_props', coalesce(m.capabilities_checked_at, ?)
		from model_mappings m where m.cap_video <> ''
		on conflict (mapping_id, capability) do nothing`), now); err != nil {
		return fmt.Errorf("backfill cap_video: %w", err)
	}
	if _, err := tx.ExecContext(ctx, dl.rebind(`
		insert into model_mapping_capabilities (mapping_id, capability, verdict, source, checked_at)
		select m.id, 'audio', m.cap_audio, 'llama_cpp_props', coalesce(m.capabilities_checked_at, ?)
		from model_mappings m where m.cap_audio <> ''
		on conflict (mapping_id, capability) do nothing`), now); err != nil {
		return fmt.Errorf("backfill cap_audio: %w", err)
	}
	if _, err := tx.ExecContext(ctx, dl.rebind(`
		insert into model_mapping_capabilities (mapping_id, capability, verdict, source, checked_at)
		select m.id, 'tools', m.cap_tools, 'llama_cpp_props', coalesce(m.capabilities_checked_at, ?)
		from model_mappings m where m.cap_tools <> ''
		on conflict (mapping_id, capability) do nothing`), now); err != nil {
		return fmt.Errorf("backfill cap_tools: %w", err)
	}
	// live_progress_support's "supported"/"unsupported" vocabulary becomes the
	// table's yes/no. Its only writers are the two probe paths, hence
	// llama_cpp_props.
	if _, err := tx.ExecContext(ctx, dl.rebind(`
		insert into model_mapping_capabilities (mapping_id, capability, verdict, source, checked_at)
		select m.id, 'live_progress',
			case m.live_progress_support when 'supported' then 'yes' else 'no' end,
			'llama_cpp_props', coalesce(m.live_progress_checked_at, ?)
		from model_mappings m where m.live_progress_support <> ''
		on conflict (mapping_id, capability) do nothing`), now); err != nil {
		return fmt.Errorf("backfill live_progress_support: %w", err)
	}
	// vision is the one capability TWO dropped columns can both speak for:
	// cap_vision (migration 77, written only by the /props probe) and
	// vision_capable (migration 32, whose writer is recoverable only from the
	// mapping-wide metrics_source — 'vision' was the vision benchmark,
	// 'manual' an operator, and anything else cannot be attributed at all).
	//
	// So the four statements below run in RANK order, highest first, and
	// `on conflict do nothing` makes the first one to reach a mapping the one
	// that keeps it. That is the same total order every capability WRITER
	// obeys at runtime (routing.capabilitySourceRank: manual 3 >
	// vision_benchmark 2 > llama_cpp_props/legacy 1), applied here because a
	// backfill is a write like any other: ordering by column instead would
	// let a probe's rank-1 verdict displace the operator's rank-3 one, which
	// is precisely the inversion this table exists to make impossible — and
	// migration 79 drops the columns, so nothing could read them again to
	// repair it.
	//
	// Rank 1 against rank 1 (cap_vision before the legacy fallback) resolves
	// for the direct /props signal over a column whose real origin is
	// unknowable — the only pair for which "the newer verdict wins" was ever
	// the whole story.
	//
	// A verdict per statement rather than per column: within one rank band
	// vision_capable's 1 and 0 are the same evidence, so they share a
	// statement and a `case`. The `in (0, 1)` guard keeps a value neither
	// writer could have produced out of the table entirely, exactly as the
	// per-verdict statements it replaces did.
	if _, err := tx.ExecContext(ctx, dl.rebind(`
		insert into model_mapping_capabilities (mapping_id, capability, verdict, source, checked_at)
		select m.id, 'vision', case m.vision_capable when 1 then 'yes' else 'no' end,
			'manual', coalesce(m.metrics_updated_at, ?)
		from model_mappings m
		where m.metrics_source = 'manual' and m.vision_capable in (0, 1)
		on conflict (mapping_id, capability) do nothing`), now); err != nil {
		return fmt.Errorf("backfill vision_capable (manual): %w", err)
	}
	if _, err := tx.ExecContext(ctx, dl.rebind(`
		insert into model_mapping_capabilities (mapping_id, capability, verdict, source, checked_at)
		select m.id, 'vision', case m.vision_capable when 1 then 'yes' else 'no' end,
			'vision_benchmark', coalesce(m.metrics_updated_at, ?)
		from model_mappings m
		where m.metrics_source = 'vision' and m.vision_capable in (0, 1)
		on conflict (mapping_id, capability) do nothing`), now); err != nil {
		return fmt.Errorf("backfill vision_capable (vision_benchmark): %w", err)
	}
	if _, err := tx.ExecContext(ctx, dl.rebind(`
		insert into model_mapping_capabilities (mapping_id, capability, verdict, source, checked_at)
		select m.id, 'vision', m.cap_vision, 'llama_cpp_props', coalesce(m.capabilities_checked_at, ?)
		from model_mappings m where m.cap_vision <> ''
		on conflict (mapping_id, capability) do nothing`), now); err != nil {
		return fmt.Errorf("backfill cap_vision: %w", err)
	}
	// The legacy fallback, and the one place a vision_capable of 0 writes NO
	// row: without a metrics_source that proves a measurement happened, the 0
	// is the column's default and says nothing — and unknown is a row's
	// absence. A 1 is inherited as legacy (probe-overwritable, see
	// routing.CapabilitySourceLegacy) because a guess treated as
	// authoritative would be frozen in forever.
	if _, err := tx.ExecContext(ctx, dl.rebind(`
		insert into model_mapping_capabilities (mapping_id, capability, verdict, source, checked_at)
		select m.id, 'vision', 'yes', 'legacy', coalesce(m.metrics_updated_at, ?)
		from model_mappings m
		where m.vision_capable = 1 and m.metrics_source not in ('vision', 'manual')
		on conflict (mapping_id, capability) do nothing`), now); err != nil {
		return fmt.Errorf("backfill vision_capable (legacy): %w", err)
	}
	// is_mtp = 1 only. The column is seeded from a name heuristic at creation
	// and is also operator-settable, and the two are indistinguishable after
	// the fact — so a true is inherited as 'legacy' (probe-overwritable), and
	// a false, which only means "the name did not match", produces no row.
	if _, err := tx.ExecContext(ctx, dl.rebind(`
		insert into model_mapping_capabilities (mapping_id, capability, verdict, source, checked_at)
		select m.id, 'mtp', 'yes', 'legacy', coalesce(m.metrics_updated_at, ?)
		from model_mappings m where m.is_mtp = 1
		on conflict (mapping_id, capability) do nothing`), now); err != nil {
		return fmt.Errorf("backfill is_mtp: %w", err)
	}
	return migration78BackfillCapExtra(ctx, tx, dl, now)
}

// migration78BackfillCapExtra turns cap_extra — a JSON array of capability
// names with no column of their own — into one 'yes' row per name. A reported
// extra capability is a positive assertion, hence yes.
//
// This one case runs in Go because SQL cannot portably split a JSON array
// (SQLite's json_each and Postgres' jsonb_array_elements_text share no
// syntax). A malformed value is SKIPPED silently rather than failing the
// migration: the column is empty in practice today (llama.cpp never
// populates it), so an unparseable value is a curiosity, not a reason to
// block an upgrade.
func migration78BackfillCapExtra(ctx context.Context, tx *sql.Tx, dl dialect, now time.Time) error {
	// Read the whole column set FIRST and close the cursor before inserting:
	// a tx holds a single connection, so an insert issued while its own rows
	// cursor is still open would contend with it.
	pending, err := migration78ReadCapExtra(ctx, tx, dl)
	if err != nil {
		return err
	}
	for _, e := range pending {
		for _, name := range e.names {
			if name == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, dl.rebind(`
				insert into model_mapping_capabilities (mapping_id, capability, verdict, source, checked_at)
				select m.id, ?, 'yes', 'llama_cpp_props', coalesce(m.capabilities_checked_at, ?)
				from model_mappings m where m.id = ?
				on conflict (mapping_id, capability) do nothing`),
				name, now, e.mappingID); err != nil {
				return fmt.Errorf("backfill cap_extra %q: %w", name, err)
			}
		}
	}
	return nil
}

// capExtraNames is one mapping's decoded cap_extra array.
type capExtraNames struct {
	mappingID string
	names     []string
}

// migration78ReadCapExtra decodes every non-empty cap_extra. A value that is
// not a JSON array of strings is skipped: see migration78BackfillCapExtra.
func migration78ReadCapExtra(ctx context.Context, tx *sql.Tx, dl dialect) ([]capExtraNames, error) {
	rows, err := tx.QueryContext(ctx, dl.rebind(
		`select id, cap_extra from model_mappings where cap_extra <> '' and cap_extra <> '[]'`))
	if err != nil {
		return nil, fmt.Errorf("read cap_extra: %w", err)
	}
	defer rows.Close()
	out := make([]capExtraNames, 0)
	for rows.Next() {
		var mappingID, encoded string
		if err := rows.Scan(&mappingID, &encoded); err != nil {
			return nil, fmt.Errorf("scan cap_extra: %w", err)
		}
		var names []string
		if err := json.Unmarshal([]byte(encoded), &names); err != nil {
			continue // malformed: skip, never fail the migration
		}
		out = append(out, capExtraNames{mappingID: mappingID, names: names})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate cap_extra: %w", err)
	}
	return out, nil
}

// migration79Up drops the eleven model_mappings columns
// model_mapping_capabilities superseded, now that nothing reads or writes
// any of them: migration 77's cap_vision/cap_video/cap_audio/cap_tools/
// cap_extra/capabilities_source/capabilities_checked_at, migration 32's
// vision_capable, the baseline's is_mtp, and migration 76's
// live_progress_support/live_progress_checked_at.
//
// THE ORDER RELATIVE TO 78 IS LOAD-BEARING. Migration 78 READS these columns
// to backfill the table from them; this migration removes them. A fresh
// install replays both in this order against an empty table and an upgraded
// database replays them against real rows, and both must end on the same
// schema with the backfilled rows intact -- pinned by
// TestMigration79FreshInstallMatchesUpgradedSchema. Nothing may ever be
// inserted between the two.
//
// It also DEPARTS from this repository's practice of leaving a superseded
// column inert (the native_responses/native_messages booleans migration 72
// replaced are still there). ADR-039 records why the case differs rather
// than establishing a precedent: these eleven shipped days earlier and had
// no reader outside the feature being rewritten, where those booleans were
// long-established with consumers beyond their own. A column with outside
// readers still stays.
//
// model_mapping_benchmarks.vision_capable (migration 33) is NOT touched: it
// is a benchmark run's recorded result, one row per measurement, not a
// mapping's current verdict -- which is why dropColumnIfPresent is scoped by
// (table, column) and this loop names its table explicitly.
//
// Safe on sqlite, which rebuilds the table to drop a column and refuses to
// drop an INDEXED one: the only index on model_mappings is
// idx_model_mappings_application on (application_id), and none of the eleven
// appears in it or in any view, trigger or constraint.
func migration79Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	for _, column := range []string{
		"cap_vision",
		"cap_video",
		"cap_audio",
		"cap_tools",
		"cap_extra",
		"capabilities_source",
		"capabilities_checked_at",
		"vision_capable",
		"is_mtp",
		"live_progress_support",
		"live_progress_checked_at",
	} {
		if err := dropColumnIfPresent(ctx, tx, dl, "model_mappings", column); err != nil {
			return fmt.Errorf("drop model_mappings.%s: %w", column, err)
		}
	}
	return nil
}

// migration80Up adds applications.responses_live_timings_enabled and
// agent_runtime_specs.responses_live_timings_enabled -- the operator's
// per-endpoint opt-in to asking a capable upstream for mid-stream timings on
// a `passthrough` /v1/responses stream. It is ORTHOGONAL to responses_mode
// (it qualifies a passthrough stream, it is not a fourth value of the enum),
// exactly as proxy_excluded is orthogonal to scheme.
//
// The column lands on BOTH tables because for a server_agent mapping the
// resolved runtime spec -- not the parent application -- is the authority for
// the endpoint behaviour this flag qualifies, the same reason responses_mode
// and messages_mode live on both (migration72Up).
//
// The DDL default of 0 is the whole of the upgrade story (decision (d)): no
// running deployment's behaviour changes, because every existing row reads
// back off. The backfill below is therefore provably a NO-OP on any real
// upgrade -- BOTH columns are new, so there is no non-zero application value
// anywhere to copy -- and the same argument migration74Up makes about its
// defaults applies here. It exists so the spec column's provenance is
// identical to responses_mode's rather than an accident of ordering: the next
// column added to a spec inherits this shape, and a spec written before its
// parent application's value existed would otherwise have no story at all.
//
// It ABORTS the boot on failure rather than skipping, following migration70Up
// and unlike migration68Up: this is a deterministic UPDATE with no
// possibly-dirty pre-check to fail, and migration68Up's skip-rather-than-abort
// policy is scoped to a CONSTRAINT over data an enforcement layer already
// guards.
//
// Append-only: it does NOT touch baselineCreateStatements, FROZEN as of v60,
// nor migration65Up's create-table for agent_runtime_specs. A fresh install
// gets both columns by replaying this duplicate-tolerant migration, and the
// backfill is a no-op there because both tables are empty.
//
// Nothing in this migration's cut READS the column.
func migration80Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	for _, table := range []string{"applications", "agent_runtime_specs"} {
		if err := addColumnIfMissing(ctx, tx, dl, table,
			"responses_live_timings_enabled integer not null default 0"); err != nil {
			return err
		}
	}
	// Snapshot each spec from its parent application, migration72Up's join:
	// agent_runtime_specs.mapping_id -> model_mappings.application_id ->
	// applications. Cross-driver: postgres UPDATE ... FROM a multi-table
	// join; sqlite correlated subqueries (modernc sqlite supports UPDATE ...
	// FROM only since 3.33 and not across this join shape reliably).
	// The `= 0` guard is one-directional, and copying it as a general
	// idempotency guard is the trap this comment exists to close. Unlike
	// migration72Up's `''` sentinel, 0 is NOT distinguishable from a
	// legitimate value here: it means both "never backfilled" and "the
	// operator's explicit off". So what it protects is a spec the operator
	// has since turned ON -- a replay never drags that back to its parent's
	// value, which is what
	// TestMigration80SnapshotsTheSpecFromItsParentApplication asserts. What
	// it does NOT protect is a spec the operator has explicitly turned OFF: a
	// replay would flip that back on whenever the parent application is on.
	// Harmless here only because the runner applies pending migrations only,
	// so this body runs exactly once per database -- a future spec column
	// whose "off" value is also its DDL default needs a real sentinel, or no
	// backfill at all, not this guard.
	if dl.name() == "postgres" {
		return execTx(ctx, tx, dl, `update agent_runtime_specs s
			set responses_live_timings_enabled = a.responses_live_timings_enabled
			from model_mappings m
			join applications a on a.id = m.application_id
			where m.id = s.mapping_id
			  and s.responses_live_timings_enabled = 0`)
	}
	return execTx(ctx, tx, dl, `update agent_runtime_specs
		set responses_live_timings_enabled = coalesce((select a.responses_live_timings_enabled
			from model_mappings m
			join applications a on a.id = m.application_id
			where m.id = agent_runtime_specs.mapping_id), responses_live_timings_enabled)
		where responses_live_timings_enabled = 0`)
}

// migration81Up adds the non-token billable measure to usage_events as a
// (unit, quantity) PAIR: billing_unit says HOW to read the row, billing_quantity
// is the measure. The defaults are load-bearing rather than incidental --
// billing_unit "" means TOKEN-METERED, so every pre-existing row is backfilled
// truthfully and no LLM path changes at all.
//
// billing_quantity is 'double precision', not 'real': migration43FloatColumns is
// frozen to v43's columns and its own comment puts the type obligation on the
// later migration, and a separate invariant asserts no 'real' column survives a
// full chain. baselineCreateStatements is NOT touched (frozen as of v60), so the
// columns live only here -- the same discipline migration61Up follows.
func migration81Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	for _, col := range []string{
		"billing_unit text not null default ''",
		"billing_quantity double precision not null default 0",
	} {
		if err := addColumnIfMissing(ctx, tx, dl, "usage_events", col); err != nil {
			return err
		}
	}
	return nil
}

// migration82Up adds the per-user external vendor accounts ("Anbieter"): the
// vendor_accounts table itself, its per-account model catalog
// (vendor_account_models, keyed by account + gateway model name) and the
// latest rate-limit usage snapshot scraped from vendor responses
// (vendor_account_usage, one row per account), plus usage_events.account_id so
// a recorded request can name the vendor account that served it (empty for the
// ordinary AI-server path).
//
// owner_user_id cascades from users, and both child tables cascade from
// vendor_accounts, so deleting a user or an account leaves no dangling rows.
// The credential columns (api_key, oauth_tokens) hold SEALED values
// (capture.SealSecret) -- never plaintext.
//
// Wide Go values need wide Postgres columns: the usage percentages are
// 'double precision' (-1 = unknown), and the nullable reset times use
// dl.timestampType(). baselineCreateStatements is NOT touched (frozen as of
// v60), so the tables and the usage_events column live only here -- the same
// discipline migration61Up and migration81Up follow.
func migration82Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	ts := dl.timestampType()
	stmts := []string{
		`create table if not exists vendor_accounts (
			id text primary key,
			owner_user_id text not null references users(id) on delete cascade,
			vendor text not null,
			auth_type text not null,
			name text not null,
			status text not null,
			api_key text not null default '',
			oauth_tokens text not null default '',
			created_at ` + ts + ` not null,
			updated_at ` + ts + ` not null
		)`,
		`create index if not exists idx_vendor_accounts_owner on vendor_accounts(owner_user_id)`,
		`create table if not exists vendor_account_models (
			account_id text not null references vendor_accounts(id) on delete cascade,
			gateway_model text not null,
			upstream_model text not null,
			api_flavor text not null,
			primary key (account_id, gateway_model)
		)`,
		`create table if not exists vendor_account_usage (
			account_id text primary key references vendor_accounts(id) on delete cascade,
			five_hour_pct double precision not null default -1,
			five_hour_reset_at ` + ts + `,
			weekly_pct double precision not null default -1,
			weekly_reset_at ` + ts + `,
			credit_balance text not null default '',
			updated_at ` + ts + ` not null
		)`,
	}
	for _, stmt := range stmts {
		if err := execTx(ctx, tx, dl, stmt); err != nil {
			return err
		}
	}
	return addColumnIfMissing(ctx, tx, dl, "usage_events", "account_id text not null default ''")
}

// migration83Up prepares the vendor accounts for dynamic model discovery: a
// per-account model prefix (vendor_accounts.model_prefix, the optional namespace
// a later change applies to the account's gateway model ids; empty = none) and
// the vendor's human-readable model name (vendor_account_models.display_name;
// empty when the vendor supplied none).
//
// Both are plain text columns with an empty-string default, so every row written
// before the upgrade reads back "no prefix" / "no display name" and the two
// existing writers keep working unchanged. addColumnIfMissing makes the step
// replayable on both dialects. baselineCreateStatements is NOT touched (frozen
// as of v60), so the columns live only here -- the same discipline migration61Up,
// migration81Up and migration82Up follow.
func migration83Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	if err := addColumnIfMissing(ctx, tx, dl, "vendor_accounts", "model_prefix text not null default ''"); err != nil {
		return err
	}
	return addColumnIfMissing(ctx, tx, dl, "vendor_account_models", "display_name text not null default ''")
}

// migration84Up gives the vendor-account usage snapshot (vendor_account_usage) the
// Business-plan spend control and the credit state the active Codex usage fetch
// reports (#195): spend_unit (e.g. "credit") and the vendor's raw
// spend_limit / spend_used / spend_remaining strings, the used share
// spend_used_pct (0..100, -1 = unknown), the nullable spend_reset_at, and
// credit_status ("unlimited" | "has_credits" | "none", "" = unknown).
//
// The amounts are TEXT, not numbers: the vendor's strings are kept verbatim so the
// unit and the exact digits survive. The defaults are the unknown sentinels the
// snapshot already uses (the empty string, -1 for a percent, NULL for a time), so
// every row written before the upgrade reads back "no spend data" -- not a
// fabricated 0 % -- and the two existing writers (the passive header scrape and
// the pre-#195 fetch) keep working unchanged. No data is backfilled. The
// percentage is 'double precision' like the two rate-limit windows (the same
// invariant migration81Up cites: no 'real' column survives a full chain) and the
// reset time uses dl.timestampType() like five_hour_reset_at. addColumnIfMissing
// makes the step replayable on both dialects. baselineCreateStatements is NOT
// touched (frozen as of v60), so the columns live only here -- the same
// discipline migration61Up, migration81Up and migration83Up follow.
func migration84Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	for _, col := range []string{
		"spend_unit text not null default ''",
		"spend_limit text not null default ''",
		"spend_used text not null default ''",
		"spend_remaining text not null default ''",
		"spend_used_pct double precision not null default -1",
		"spend_reset_at " + dl.timestampType(),
		"credit_status text not null default ''",
	} {
		if err := addColumnIfMissing(ctx, tx, dl, "vendor_account_usage", col); err != nil {
			return err
		}
	}
	return nil
}

// migration85Up adds api_tokens.vendor_provider_access: the per-token
// vendor-account access policy (JSON object string; "" = strict default, no
// vendor access). See store.DecodeVendorAccess / EncodeVendorAccess.
func migration85Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	return addColumnIfMissing(ctx, tx, dl, "api_tokens", "vendor_provider_access text not null default ''")
}

// migration86Up adds vendor_accounts.base_url: the upstream ROOT url of an
// OpenAI-compatible account, stored without the /v1 (or /v1beta/openai) prefix
// the gateway adds from its provider-preset registry; "" for openai/anthropic.
// Schema only, no backfill; baselineCreateStatements stays frozen at v60.
func migration86Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	return addColumnIfMissing(ctx, tx, dl, "vendor_accounts", "base_url text not null default ''")
}

// migration87Up creates chat_blobs: the store for the binary payloads of a chat
// (generated images) that used to ride inside the sealed chats.blob transcript.
// One row per payload, owned by a chat: chat_id cascades from chats, so deleting
// a chat (or, transitively, its user) leaves no orphaned payloads. The blob
// column holds the payload sealed under key_version, exactly as chats.blob does
// (Cipher.Seal; key_version 0 is the unsealed RAM-fallback mode). content_type
// and byte_len are plaintext metadata about the payload.
//
// Wide Go values need wide Postgres columns: byte_len is 'bigint' (integer is
// int4 on postgres; ADR-005), blob uses dl.blobType() and created_at uses
// dl.timestampType(), the same substitutions the chats baseline makes.
// baselineCreateStatements is NOT touched (frozen as of v60), so the table
// lives only here -- the same discipline migration61Up and migration82Up follow.
// Both statements are if-not-exists so the step is replayable on both dialects.
func migration87Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	stmts := []string{
		`create table if not exists chat_blobs (
			id text primary key,
			chat_id text not null references chats(id) on delete cascade,
			key_version integer not null,
			blob ` + dl.blobType() + ` not null,
			content_type text not null,
			byte_len bigint not null,
			created_at ` + dl.timestampType() + ` not null
		)`,
		`create index if not exists idx_chat_blobs_chat on chat_blobs(chat_id)`,
	}
	for _, stmt := range stmts {
		if err := execTx(ctx, tx, dl, stmt); err != nil {
			return err
		}
	}
	return nil
}

// migration88Up adds the opt-in api_tokens.claude_model_aliases flag (#225):
// when set, the token's eligible local models and groups are auto-exposed
// under stable `anthropic-local-<hash>` ids. A boolean is `integer not null
// default 0` on both dialects (ADR-005's wide-column rule is about numeric
// widths, not flags), and existing tokens land on 0 = off, so the upgrade
// changes no behavior. addColumnIfMissing keeps it re-runnable.
func migration88Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	return addColumnIfMissing(ctx, tx, dl, "api_tokens", "claude_model_aliases integer not null default 0")
}

// migration89Up adds the opt-in api_tokens.claude_effort_compatibility flag
// (#230): when set, Claude Code's output_config.effort is delivered to
// llama.cpp / vLLM backends as chat_template_kwargs.reasoning_effort. A boolean
// is `integer not null default 0` on both dialects (ADR-005's wide-column rule
// is about numeric widths, not flags), and existing tokens land on 0 = off, so
// the upgrade changes no behavior. addColumnIfMissing keeps it re-runnable.
func migration89Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	return addColumnIfMissing(ctx, tx, dl, "api_tokens", "claude_effort_compatibility integer not null default 0")
}

// migration90Up adds user_group_managers.can_manage_vendor_accounts (shared
// vendor accounts via resource groups, #183 Phase 2) — the SIXTH per-admin-group
// co-manager flag, `integer not null default 1` — mirrors migration49Up and
// migration53Up exactly (same table, same default-1 rationale: a co-manager row
// that predates this migration, and a brand-new row inserted by
// SetUserGroupManager [which does not name this column either], both pick up
// the default of "full co-manager rights", so no existing co-manager is
// narrowed on the day the flag lands, until a later Phase 1 task starts
// consuming it). The default is deliberately 1 and not the 0 of the opt-in
// token flags in migrations 88/89: like every sibling can_manage_* column this
// is a co-manager permission, not a feature switch. Additive,
// duplicate-tolerant, both dialects through addColumnIfMissing.
func migration90Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	return addColumnIfMissing(ctx, tx, dl, "user_group_managers", "can_manage_vendor_accounts integer not null default 1")
}

// migration91Up adds the schema that makes a vendor account shareable (shared
// vendor accounts via resource groups, #183 Phase 2). It mirrors the AI-server
// sharing schema of migration50Up column for column — vendor_accounts takes
// the place of ai_servers — and is schema only: no store accessor, DTO field or
// sharing logic consumes any of it yet.
//
//   - vendor_accounts.share_level, `text not null default 'none'`: an account is
//     private until someone explicitly shares it, so every row that predates
//     this migration (and every row inserted by a writer that does not name the
//     column) is 'none' purely from the DEFAULT — no data step, no behavior
//     change on the day it lands.
//   - vendor_accounts.system_group_id, `text not null` defaulting to the empty
//     string: the immutable containment root, declared exactly like
//     ai_servers.system_group_id (same type, same empty default). It stays empty
//     until the account is shared and assigned a root; like its sibling it is a
//     plain text column, not a foreign key.
//   - vendor_account_admin_groups: the account's management groups, shaped like
//     server_admin_groups. Both sides are REAL foreign keys declared ON DELETE
//     CASCADE — deleting a vendor account drops its group links, and deleting a
//     user group drops its account links — enforced by both SQL dialects;
//     unique(vendor_account_id, group_id) makes a link idempotent, and the
//     group_id index serves the reverse lookup (which accounts does this group
//     manage), the one the unique pair's implicit index does not cover.
//
// created_at uses dl.timestampType() — migration50Up's choice, and the one that
// keeps postgres on timestamptz rather than a narrower type. Additive and
// replayable on both dialects: the columns go through addColumnIfMissing and
// the table and index are create-if-not-exists, so a second run changes
// nothing.
func migration91Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	for _, colDef := range []string{
		"share_level text not null default 'none'",
		"system_group_id text not null default ''",
	} {
		if err := addColumnIfMissing(ctx, tx, dl, "vendor_accounts", colDef); err != nil {
			return err
		}
	}
	ts := dl.timestampType()
	stmts := []string{
		`create table if not exists vendor_account_admin_groups (
			vendor_account_id text not null,
			group_id text not null,
			created_at ` + ts + ` not null,
			unique(vendor_account_id, group_id),
			foreign key(vendor_account_id) references vendor_accounts(id) on delete cascade,
			foreign key(group_id) references user_groups(id) on delete cascade
		)`,
		`create index if not exists idx_vendor_account_admin_groups_group on vendor_account_admin_groups(group_id)`,
	}
	for _, s := range stmts {
		if err := execTx(ctx, tx, dl, s); err != nil {
			return err
		}
	}
	return nil
}

// migration92Up creates resource_group_vendor_accounts, the link table that
// records which vendor accounts are provisioned into a resource group (shared
// vendor accounts via resource groups, #183 Phase 2). It is the vendor-account
// twin of resource_group_servers from migration54Up — vendor_accounts takes the
// place of ai_servers — and is schema only: no store accessor, DTO field or
// routing eligibility check reads it yet.
//
// Both sides are REAL foreign keys declared ON DELETE CASCADE, enforced by both
// SQL dialects: deleting a resource group drops its vendor-account links, and
// deleting a vendor account drops its resource-group links, each side leaving
// the other parent untouched. unique(resource_group_id, vendor_account_id) makes
// a link idempotent, and the vendor_account_id index serves the reverse lookup
// (which resource groups hold this account), the one the unique pair's implicit
// index — led by resource_group_id — does not cover. The index is named by
// migration54Up's rule, idx_<table>_<column without _id>.
//
// Like resource_group_servers, the table has no baseline predecessor: it is
// created SOLELY by this migration, on every database, fresh or upgrading (a
// fresh install runs v1..v91 first, so resource_groups and vendor_accounts
// already exist). created_at uses dl.timestampType(), migration54Up's choice,
// which keeps postgres on timestamptz. Create-if-not-exists on the table and
// the index make a second run change nothing.
func migration92Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	ts := dl.timestampType()
	stmts := []string{
		`create table if not exists resource_group_vendor_accounts (
			resource_group_id text not null,
			vendor_account_id text not null,
			created_at ` + ts + ` not null,
			unique(resource_group_id, vendor_account_id),
			foreign key(resource_group_id) references resource_groups(id) on delete cascade,
			foreign key(vendor_account_id) references vendor_accounts(id) on delete cascade
		)`,
		`create index if not exists idx_resource_group_vendor_accounts_vendor_account on resource_group_vendor_accounts(vendor_account_id)`,
	}
	for _, stmt := range stmts {
		if err := execTx(ctx, tx, dl, stmt); err != nil {
			return err
		}
	}
	return nil
}

// migration93Up adds agent_runtime_specs.config_files (#257), the opaque JSON
// array of {name, content} objects the agent writes into its own per-spec
// config directory (<config_files_dir>/<spec-id>/, never the spec's work_dir)
// before it starts the process. The store never parses it: the portal validates
// and canonicalises it at write time and the agent decodes it at launch -- the
// same contract as args and env.
//
// The column is `text not null` with an empty-string default: text is ADR-005's
// wide type for a string value (an unbounded text column on both dialects, not
// a sized one), and the empty default is the whole of the upgrade story: every
// existing spec reads back "" = no config files, so no running deployment's
// launch behaviour changes. The default is the empty string rather than the
// typed empty array / object migration65Up gave args and env because "" is what
// RuntimeSpec.ConfigFiles holds for "none" everywhere else (memory store,
// portal DTO), so a row never needs translating between two spellings of
// "empty".
//
// Append-only: it does NOT touch baselineCreateStatements, FROZEN as of v60, nor
// migration65Up's create-table for agent_runtime_specs; a fresh install gets the
// column by replaying this duplicate-tolerant migration. addColumnIfMissing
// keeps it re-runnable on both dialects.
func migration93Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	return addColumnIfMissing(ctx, tx, dl, "agent_runtime_specs", "config_files text not null default ''")
}

// migration118Up adds agent_runtime_specs.log_files (#430), the opaque JSON
// array of {name, path} objects naming the log files a spec's server writes
// besides stdout/stderr, which the agent tails per generation. Same contract as
// config_files (migration 93): the store never parses it, the portal validates
// and canonicalises it at write time, and the agent decodes it at launch.
//
// The column is `text not null` with an empty-string default: every existing
// spec reads back "" = no log files, so no running deployment changes, and ""
// is what RuntimeSpec.LogFiles holds for "none" everywhere else.
//
// Append-only: it does NOT touch the frozen baseline nor migration65Up's
// create-table. addColumnIfMissing keeps it re-runnable on both dialects.
func migration118Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	return addColumnIfMissing(ctx, tx, dl, "agent_runtime_specs", "log_files text not null default ''")
}

// migration94Up creates model_mapping_cache (#251) -- a GENERAL per-mapping
// cache of facts the gateway learned about a mapping's model, whose first
// consumer is the TTS voice list (cache_type "voices", an empty scope_key, one
// row per mapping). A later consumer adds a cache_type value, not a table.
//
// The key is (mapping_id, cache_type, scope_key); scope_key is the empty string
// for a payload that is simply "the mapping's X", so the key columns are all
// `not null` (a NULL in a primary-key column would be a distinct key on SQLite
// and rejected on Postgres). mapping_id is a real foreign key that cascades, so
// deleting a mapping drops its cached payloads on both SQL drivers -- the same
// shape as model_mapping_capabilities (migration 78) -- and the store layer
// additionally drops the rows when a mapping's app_model_name changes.
//
// payload is `text`, ADR-005's wide type for a string value (an unbounded text
// column on both dialects, never a sized one): the cached JSON can outgrow any
// fixed width as a model's voice list grows. It defaults to the empty string,
// which is a legitimate payload ("fetched, nothing to offer"), so a row never
// needs NULL. updated_at is dl.timestampType() (timestamptz on Postgres), the
// same substitution migration78Up makes for checked_at.
//
// Append-only: it does NOT touch baselineCreateStatements, FROZEN as of v60, so
// the table lives only here -- the discipline migration78Up, migration82Up and
// migration87Up follow. Both statements are if-not-exists so the step is
// replayable on both dialects. The explicit mapping_id index follows the
// sibling child tables' convention (idx_chat_blobs_chat) and names the access
// path every reader and the delete-by-mapping use; the primary key's leading
// column would serve it too, so the index is cheap redundancy, not a need.
func migration94Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	stmts := []string{
		`create table if not exists model_mapping_cache (
			mapping_id text not null references model_mappings(id) on delete cascade,
			cache_type text not null,
			scope_key text not null default '',
			payload text not null default '',
			updated_at ` + dl.timestampType() + ` not null,
			primary key (mapping_id, cache_type, scope_key)
		)`,
		`create index if not exists idx_model_mapping_cache_mapping on model_mapping_cache(mapping_id)`,
	}
	for _, stmt := range stmts {
		if err := execTx(ctx, tx, dl, stmt); err != nil {
			return err
		}
	}
	return nil
}

// migration95Up adds the audio perf-metric columns to model_mapping_benchmarks
// (#263): ttft_ms, wall_ms and rtf, the time to first byte, the wall time and the
// real-time factor of a kind=="speech" history row -- what the speech benchmark
// measures when it synthesizes a clip to learn a mapping's output byte rate. The
// row's other metric columns are token throughputs and mean nothing for audio,
// and audio models had no benchmark history at all before this.
//
// All three are NULLABLE with no default, on purpose and unlike the table's older
// metric columns (`not null default 0`): a speed, capacity, vision or VRAM row has
// no audio measurement, and a failed speech run measured none, and "never
// measured" must stay distinguishable from a measured zero. So there is no
// backfill either -- every pre-existing row reads back NULL -- and the store
// writes NULL for a zero and reads NULL as zero (sqlite_benchmarks.go).
//
// ADR-005's wide types: `bigint` for the two millisecond counts (Go int64; an
// `integer` would be int4 on PostgreSQL) and `double precision` for the factor
// (Go float64; `real` would be float4). Both are plain, valid column types on
// SQLite too, where they get INTEGER and REAL affinity.
//
// Append-only: the table's v60-frozen baseline is not touched, so a fresh install
// gets the columns by replaying this migration, exactly as it does for
// migration71Up's vram_json. addColumnIfMissing makes the step replayable on both
// dialects (`add column if not exists` on PostgreSQL, the duplicate-column
// tolerance on SQLite).
func migration95Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	for _, col := range []string{
		"ttft_ms bigint",
		"wall_ms bigint",
		"rtf double precision",
	} {
		if err := addColumnIfMissing(ctx, tx, dl, "model_mapping_benchmarks", col); err != nil {
			return err
		}
	}
	return nil
}

// migration96Up adds the per-spec RAM pair to agent_runtime_specs: the
// operator's estimate of the spec's resident host RAM (ram_estimate_mb) and the
// agent's measurement of it (ram_measured_mb), both in MB.
//
// RAM is HOST-scoped -- one process backs one spec, whatever GPUs it spans -- so
// the pair is two scalars on the spec row itself, not rows on the per-GPU
// agent_runtime_spec_gpus table where the vram_* pair lives. The ownership split
// is the same one: the estimate is operator-owned (UpsertRuntimeSpec writes it),
// the measurement is agent-owned (UpdateRuntimeSpecRAMMeasured writes it, and an
// operator re-save of the spec does not touch it).
//
// Both are `integer not null default 0`, declared exactly like vram_estimate_mb
// and vram_measured_mb (ADR-005: a megabyte count fits int4 on PostgreSQL, the
// same reasoning as the VRAM pair). The default 0 is load-bearing and is the
// whole of the upgrade story: 0 is the "unknown" sentinel -- no estimate yet,
// nothing measured yet, never "needs no RAM" -- so every pre-existing row reads
// back as unknown and no running deployment's behaviour changes. There is no
// backfill because there is no prior column either could be derived from.
//
// Append-only: migration 65's create-table and the v60-frozen baseline are not
// touched, so a fresh install gets the columns by replaying this migration.
// addColumnIfMissing makes the step replayable on both dialects (`add column if
// not exists` on PostgreSQL, the duplicate-column tolerance on SQLite).
func migration96Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	for _, col := range []string{
		"ram_estimate_mb integer not null default 0",
		"ram_measured_mb integer not null default 0",
	} {
		if err := addColumnIfMissing(ctx, tx, dl, "agent_runtime_specs", col); err != nil {
			return err
		}
	}
	return nil
}

// migration97Up drops agent_runtime_specs.vram_locked, the per-spec operator
// opt-out from being governed by an agent VRAM measurement. It is superseded by
// the max(measured, estimate) precedence the gateway now applies wherever it
// derives a spec's VRAM demand (the agent push in agentRuntimeSpecDTO and the
// effective value the portal shows): the operator's estimate is a floor that a
// larger measurement raises and a smaller one never lowers, so there is nothing
// left for a lock to protect. The agent's measurement write-back therefore no
// longer consults it either, and the flag has no reader or writer left anywhere
// in the gateway.
//
// Forward-only and append-only, like every migration here: migration 65's
// create-table is NOT edited, so a fresh install still creates the column there
// and this step drops it again straight away -- an upgraded database and a fresh
// one converge on the same schema. dropColumnIfPresent makes the step
// replayable (`drop column if exists` on PostgreSQL, the swallowed "no such
// column" on SQLite, and it refuses to swallow a drop BLOCKED by an index,
// view or trigger -- vram_locked has none). The value is not preserved: a
// locked spec simply reads as unlocked, and what the lock used to hold up now
// holds on its own via max().
func migration97Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	return dropColumnIfPresent(ctx, tx, dl, "agent_runtime_specs", "vram_locked")
}

// migration98Up adds agent_coresidency_rules.verdict, turning the co-residency
// pair table from "a row means allowed" into a per-pair tri-state: an explicit
// row now carries a verdict ('allow' or 'forbid'), and the ABSENCE of a row is
// the third state, "default", whose meaning the application's coresidency_mode
// decides (migration 99).
//
// `text not null default 'allow'`, and the default is the whole of the upgrade
// story: until now a row's presence was the only signal and meant exactly
// "allowed", so every pre-existing row must read back 'allow'. ADD COLUMN with
// a constant default materialises that value for the rows already in the table
// on both dialects (SQLite reads the default for rows written before the
// column existed; PostgreSQL stores it as the column's missing-value default),
// so there is no separate UPDATE to run and nothing a replay could re-flip --
// a replay is addColumnIfMissing's no-op and an operator's later 'forbid' is
// never touched. TestMigration98And99UpgradeAnExistingCoResidencyDeployment
// pins the backfill against a genuine v97 database on both dialects rather
// than trusting that argument.
//
// Text, not a boolean or an integer: the vocabulary is a closed set that is
// meant to read in a raw query, and a third verdict would then be a new value,
// not a new column. The store writes the verdict explicitly (an empty
// CoResidencyRule.Verdict is normalised to 'allow'), so the DDL default is the
// upgrade backfill, not a way for a caller to say "unspecified".
//
// Append-only: migration 65's create-table and the v60-frozen baseline are NOT
// touched, so a fresh install gets the column by replaying this migration over
// the empty table.
func migration98Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	return addColumnIfMissing(ctx, tx, dl, "agent_coresidency_rules",
		"verdict text not null default 'allow'")
}

// migration99Up adds applications.coresidency_mode, the per-server switch that
// decides how a pair with NO explicit row resolves: 'opt_in' (the old
// behaviour -- an unlisted pair is forbidden, only allowed pairs are listed) or
// 'opt_out' (an unlisted pair is allowed, only forbidden pairs are listed). The
// explicit rows (migration 98) are untouched by a mode change, which is what
// makes switching it lossless.
//
// It lives on `applications` because that is where every other per-application
// setting lives, and because the pair table it qualifies is already keyed by
// the server_agent application's id. It is deliberately not a field of the Go
// Application struct: nothing in the application create/update/list path reads
// it, so those statements stay exactly as they are and cannot clobber it --
// the mode has its own accessor pair (GetCoResidencyMode / SetCoResidencyMode).
//
// The two defaults are different on purpose, and that is the migration's one
// judgement call (design 2026-11-02, section 4.5):
//
//   - the DDL default 'opt_out' is what every application created from now on
//     gets, because opt-out is the new standard;
//   - every application that exists at upgrade time is set to 'opt_in' by the
//     UPDATE, because that reproduces today's exact semantics (present row ->
//     allowed, absent row -> forbidden). A running server therefore does not
//     change behaviour until its operator flips the mode.
//
// The UPDATE is unconditional and covers every application, not only
// server_agent ones: the column exists on the whole table, and the pair table
// can only ever name a server_agent application, so the other rows' value is
// inert -- but 'opt_in' is the value that is true to what they have always
// done. It has no `where` guard, so unlike migration98Up it is NOT replay-safe:
// a second run would flip an operator's explicit 'opt_out' back. That is
// harmless here for the reason migration80Up documents for its own backfill --
// the runner applies a pending migration exactly once per database, in the same
// transaction that records its version -- and a guard is not possible, because
// the new value ('opt_out') is also the DDL default, so "never backfilled" and
// "explicitly chosen" are indistinguishable by value. On a fresh install the
// table is empty when this runs, so the UPDATE touches nothing and every
// application created later is 'opt_out'.
//
// It ABORTS the boot on failure rather than skipping, following migration70Up:
// a deterministic UPDATE with no possibly-dirty pre-check to fail, and
// skipping it would leave existing servers on the new default and silently
// change which models may share their host. Append-only: the baseline
// (frozen v60) is not edited.
func migration99Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	if err := addColumnIfMissing(ctx, tx, dl, "applications",
		"coresidency_mode text not null default 'opt_out'"); err != nil {
		return err
	}
	return execTx(ctx, tx, dl, `update applications set coresidency_mode = 'opt_in'`)
}

// migration100Up adds the per-spec instance columns to agent_runtime_specs
// (#340): replicable, min_instances, max_instances and instance_parallelism,
// the operator's settings for running a spec as several processes, and
// startup_measured_ms, the agent's measured startup time that the effective
// idle timeout of a replicable spec is derived from.
//
// The ownership split is migration 96's: the four settings are operator-owned
// (UpsertRuntimeSpec writes them on every save), the measurement is
// agent-owned (UpdateRuntimeSpecStartupMeasured writes it, and an operator
// re-save of the spec never touches it).
//
// Declarations, each `not null default 0` and the default load-bearing: it is
// the whole upgrade story. replicable is an integer-boolean exactly like
// pinned, and 0 -- not replicable -- runs every pre-existing spec as the one
// process it always was. The three counts are plain integers like the
// table's other settings, 0 meaning none / unbounded / one request at a time.
// startup_measured_ms is a millisecond wall time backed by a Go int64, so
// ADR-005 makes it bigint (an `integer` would be int4 on PostgreSQL); 0 is
// "nothing measured yet", never "starts instantly". There is no backfill
// because there is no prior column any of them could be derived from.
//
// Append-only: migration 65's create-table and the v60-frozen baseline are not
// touched, so a fresh install gets the columns by replaying this migration.
// addColumnIfMissing makes the step replayable on both dialects (`add column if
// not exists` on PostgreSQL, the duplicate-column tolerance on SQLite).
func migration100Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	for _, col := range []string{
		"replicable integer not null default 0",
		"min_instances integer not null default 0",
		"max_instances integer not null default 0",
		"instance_parallelism integer not null default 0",
		"startup_measured_ms bigint not null default 0",
	} {
		if err := addColumnIfMissing(ctx, tx, dl, "agent_runtime_specs", col); err != nil {
			return err
		}
	}
	return nil
}

// migration101Up adds the audio performance metrics to model_mappings (#340):
// audio_rate_x, audio_ttfa_ms, audio_realtime_concurrency,
// audio_concurrency_limit and audio_metrics_updated_at -- what the audio
// benchmark's speed and capacity runs measure, stored on the mapping like the
// text metrics so routing and the scaler can use them whether or not the
// model is loaded. They are part of the metrics_locked group:
// UpdateMappingAudioMetrics writes them only while the mapping is unlocked
// and stamps metrics_source / metrics_updated_at as the text writers do, plus
// the audio-only stamp.
//
// The two wide columns follow migration 95, the audio columns of the
// benchmark history: ADR-005's double precision for the factor (a Go float64)
// and bigint for the milliseconds (a Go int64), NULLABLE with no default, so
// a mapping that was never measured stays distinguishable from a measured
// value; the store writes NULL for a zero and reads NULL as zero. The other
// three mirror their text-metric siblings: the concurrency count is
// `integer not null default 0` like max_concurrency, the limit -- why the
// concurrency ramp stopped: performance, resources or cap -- is text, not
// null, defaulting to the empty string like metrics_source, and the stamp is
// the dialect's nullable timestamp like metrics_updated_at. NULL, 0 and the
// empty string read as "unknown" -- the count only while the limit is empty:
// the ramp stores the two together, and its 0 (under "performance" not
// real-time even with one stream, under "resources" nothing could be
// measured) always comes with the reason the ramp stopped, so the count needs
// no NULL of its own. Every pre-existing mapping, at 0 and the empty string,
// reads back unmeasured, and there is nothing to backfill.
//
// Append-only: the v60-frozen baseline is not touched, so a fresh install gets
// the columns by replaying this migration; addColumnIfMissing makes the step
// replayable on both dialects.
func migration101Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	for _, col := range []string{
		"audio_rate_x double precision",
		"audio_ttfa_ms bigint",
		"audio_realtime_concurrency integer not null default 0",
		"audio_concurrency_limit text not null default ''",
		"audio_metrics_updated_at " + dl.timestampType(),
	} {
		if err := addColumnIfMissing(ctx, tx, dl, "model_mappings", col); err != nil {
			return err
		}
	}
	return nil
}

// migration102Up adds route_affinity.instance (#340): a token-affinity pin
// records which instance of the mapping's spec it chose, so a pinned client
// keeps landing on the same process.
//
// `integer not null default 0`, like the spec's instance counts it indexes
// into, and the default is the upgrade story: instance 0 is byte-for-byte the
// address every pin denoted before replicable specs existed, so every
// pre-existing pin keeps meaning exactly what it meant and there is nothing to
// backfill. Append-only (the baseline and migration 42's rebuild are not
// touched); addColumnIfMissing makes the step replayable on both dialects.
//
// Migration 42's SQLite path drops and recreates route_affinity in a frozen
// shape that lacks this column. That is safe only because the ledger always
// runs 42 before 102, on a fresh install and on every upgrade; a test that
// replays 42 on a head database has to replay 102 after it
// (TestMigration42RouteAffinityNullableUpgrade does).
func migration102Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	return addColumnIfMissing(ctx, tx, dl, "route_affinity", "instance integer not null default 0")
}

// migration103Up adds the llama.cpp RPC cluster columns and the per-server
// binary inventory.
//
// agent_runtime_specs gains the head/member settings: cluster_enabled (a head
// that spans RPC members) and lan_exposure_ack (the operator's acknowledgement
// that a LAN-bound member is reachable without NetBird) are integer-booleans
// defaulting to 0; member_mode defaults to 'automatic', device_backend to
// 'auto', and cluster_network / rpc_transport to the empty string, which reads
// as "not chosen" and is only meaningful while cluster_enabled. Every spec
// that existed before is therefore exactly the model spec it was.
//
// ai_servers gains the member-side addressing and consent: netbird_ip and
// lan_address (the addresses a head may reach the member on), lan_bind_only,
// rpc_member_enabled (the server offers automatic RPC members) and
// rpc_allowed_head_groups (an opaque JSON array of group ids, '[]' = none).
//
// server_binaries is the inventory of llama.cpp binaries per server, keyed by
// (server_id, path). Rows with source 'agent' are the agent's reported
// allowlist and are replaced on every report; rows with source 'manual' are
// operator entries (a file-mode agent never reports). version_override is the
// operator's correction of a detected version: it lives in its own column so
// replacing the agent's report never touches it. allowed is the agent-reported
// allowlist status and reported_at the report time.
//
// Append-only: no existing migration or the v60-frozen baseline is touched;
// addColumnIfMissing and `create table if not exists` make the step replayable
// on both dialects.
func migration103Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	for _, col := range []string{
		"cluster_enabled integer not null default 0",
		"member_mode text not null default 'automatic'",
		"cluster_network text not null default ''",
		"rpc_transport text not null default ''",
		"lan_exposure_ack integer not null default 0",
		"device_backend text not null default 'auto'",
	} {
		if err := addColumnIfMissing(ctx, tx, dl, "agent_runtime_specs", col); err != nil {
			return err
		}
	}
	for _, col := range []string{
		"netbird_ip text not null default ''",
		"lan_address text not null default ''",
		"lan_bind_only integer not null default 0",
		"rpc_member_enabled integer not null default 0",
		"rpc_allowed_head_groups text not null default '[]'",
	} {
		if err := addColumnIfMissing(ctx, tx, dl, "ai_servers", col); err != nil {
			return err
		}
	}
	ts := dl.timestampType()
	return execTx(ctx, tx, dl, `create table if not exists server_binaries (
		server_id text not null references ai_servers(id) on delete cascade,
		path text not null,
		kind text not null default '',
		version text not null default '',
		version_override text not null default '',
		build text not null default '',
		"commit" text not null default '',
		version_source text not null default '',
		source text not null default 'agent',
		allowed integer not null default 0,
		reported_at `+ts+` not null,
		primary key (server_id, path)
	)`)
}

// migration104Up adds the llama.cpp RPC cluster membership tables.
//
// rpc_member_specs holds an operator-defined (manual) member: one row per
// member process on a server, with its binary, operator args, environment and
// RAM estimate, plus allowed_head_groups (an opaque JSON array of user-group
// ids, the member side's consent). rpc_member_spec_gpus lists the GPUs such a
// member serves, keyed by (spec_id, gpu_index). Both cascade from the server
// (and the GPU rows from the spec), so a deleted server leaves no member spec.
//
// rpc_cluster_members is the membership of a head spec: one row per member
// server, ordered by position. Unique (head_spec_id, position) keeps the order
// well defined and unique (head_spec_id, server_id) lets a server join a head
// once; the latter is also the target of the composite FK the per-member GPU
// rows use, so they vanish with their membership row. member_spec_id names the
// manual member spec (empty = automatic member, which has no spec row); a partial
// unique index on it where it is not empty makes a manual spec serve one head
// only. A head spec or a server that is deleted takes its membership with it.
// The measured / run-peak columns are usage the agent reports: ram_measured_mb
// with measured_at (NULL until measured) and stale, run_peak_ram_mb with the
// head instance and start time of the run that produced it.
//
// rpc_sessions records which member a head instance used and when: since, and
// until while the session is open (NULL). The indexes serve the per-instance
// lookup and the per-member time-range scan.
//
// Every statement is `if not exists`, so the step replays on both dialects.
func migration104Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	ts := dl.timestampType()
	for _, stmt := range []string{
		`create table if not exists rpc_member_specs (
			id text primary key,
			server_id text not null references ai_servers(id) on delete cascade,
			enabled integer not null default 1,
			binary_path text not null default '',
			args text not null default '',
			env text not null default '',
			cache_enabled integer not null default 0,
			device_backend text not null default 'auto',
			ram_estimate_mb integer not null default 0,
			allowed_head_groups text not null default '[]',
			created_at ` + ts + ` not null,
			updated_at ` + ts + ` not null
		)`,
		`create index if not exists idx_rpc_member_specs_server on rpc_member_specs(server_id)`,
		`create table if not exists rpc_member_spec_gpus (
			spec_id text not null references rpc_member_specs(id) on delete cascade,
			gpu_index integer not null,
			position integer not null default 0,
			vram_estimate_mb integer not null default 0,
			primary key (spec_id, gpu_index)
		)`,
		`create table if not exists rpc_cluster_members (
			head_spec_id text not null references agent_runtime_specs(id) on delete cascade,
			position integer not null,
			server_id text not null references ai_servers(id) on delete cascade,
			member_spec_id text not null default '',
			threads integer not null default 0,
			cache_enabled integer not null default 0,
			device_backend text not null default 'auto',
			ram_estimate_mb integer not null default 0,
			port integer not null default 0,
			ram_measured_mb integer not null default 0,
			measured_at ` + ts + `,
			stale integer not null default 0,
			run_peak_ram_mb integer not null default 0,
			run_head_instance integer not null default 0,
			run_started_at ` + ts + `,
			primary key (head_spec_id, server_id),
			unique (head_spec_id, position)
		)`,
		`create index if not exists idx_rpc_cluster_members_server on rpc_cluster_members(server_id)`,
		`create unique index if not exists idx_rpc_cluster_members_member_spec
			on rpc_cluster_members(member_spec_id) where member_spec_id <> ''`,
		`create table if not exists rpc_cluster_member_gpus (
			head_spec_id text not null,
			server_id text not null,
			gpu_index integer not null,
			position integer not null default 0,
			vram_estimate_mb integer not null default 0,
			vram_measured_mb integer not null default 0,
			run_peak_vram_mb integer not null default 0,
			primary key (head_spec_id, server_id, gpu_index),
			foreign key (head_spec_id, server_id)
				references rpc_cluster_members(head_spec_id, server_id) on delete cascade
		)`,
		`create table if not exists rpc_sessions (
			head_spec_id text not null,
			instance integer not null default 0,
			member_server_id text not null,
			since ` + ts + ` not null,
			until ` + ts + `
		)`,
		`create index if not exists idx_rpc_sessions_head on rpc_sessions(head_spec_id, instance)`,
		`create index if not exists idx_rpc_sessions_member on rpc_sessions(member_server_id, since)`,
	} {
		if err := execTx(ctx, tx, dl, stmt); err != nil {
			return err
		}
	}
	return nil
}

// migration105Up adds the per-host rows of a usage event.
//
// usage_event_hosts lists every server that served an event: a cluster
// request names its head and each RPC member, so overlap queries on a member
// server also find the cluster events it took part in. created_at copies the
// event's created_at so the (server_id, created_at) index answers the window
// scan without a join. usage_event_energy_parts splits an event's energy per
// host (watt-hours, the marginal share and the derivation source) so each
// host can be priced separately. Both cascade from usage_events and the
// (event_id, server_id) key keeps a host listed once per event.
//
// Every statement is `if not exists`, so the step replays on both dialects.
func migration105Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	ts := dl.timestampType()
	for _, stmt := range []string{
		`create table if not exists usage_event_hosts (
			event_id text not null references usage_events(id) on delete cascade,
			server_id text not null,
			role text not null default 'head',
			created_at ` + ts + ` not null,
			primary key (event_id, server_id)
		)`,
		`create index if not exists idx_usage_event_hosts_server on usage_event_hosts(server_id, created_at)`,
		`create table if not exists usage_event_energy_parts (
			event_id text not null references usage_events(id) on delete cascade,
			server_id text not null,
			role text not null default 'head',
			wh double precision not null default 0,
			marginal_wh double precision not null default 0,
			source text not null default '',
			primary key (event_id, server_id)
		)`,
	} {
		if err := execTx(ctx, tx, dl, stmt); err != nil {
			return err
		}
	}
	return nil
}

// migration106Up makes a member's RPC port unique on its server: a partial
// unique index on rpc_cluster_members(server_id, port) for every allocated
// port (0 = none yet). The portal allocates the lowest free port in the RPC
// range under a process-local lock, so two gateway processes saving heads
// at the same time could pick the same port on one server; the index turns
// the second write into a conflict the portal retries. The membership table
// is new in migration 104 and its rows come only from that allocator, so no
// stored data can violate the index. `if not exists`, so the step replays.
func migration106Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	return execTx(ctx, tx, dl, `create unique index if not exists idx_rpc_cluster_members_server_port
		on rpc_cluster_members(server_id, port) where port <> 0`)
}

// migration107Up adds the two decision-endpoint mode columns, decisions_mode
// (POST /v1/decisions) and systemone_mode (POST /v1/systemone), to
// applications and agent_runtime_specs, following migration72Up's pattern: a
// text column, not null, default the empty string, then a backfill guarded on
// the blank value so a re-run is idempotent. decisions_mode backfills to
// 'auto' (translate where the upstream lacks the endpoint, pass-through
// where it has it) and systemone_mode to 'passthrough', the behaviour
// /v1/systemone has always had (ADR-098). A spec is backfilled to the same
// defaults rather than copied from its application: no operator has set
// either mode yet, so the two agree.
func migration107Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	for _, table := range []string{"applications", "agent_runtime_specs"} {
		for _, col := range []string{
			"decisions_mode text not null default ''",
			"systemone_mode text not null default ''",
		} {
			if err := addColumnIfMissing(ctx, tx, dl, table, col); err != nil {
				return err
			}
		}
		if err := execTx(ctx, tx, dl, "update "+table+" set decisions_mode = 'auto' where decisions_mode = ''"); err != nil {
			return err
		}
		if err := execTx(ctx, tx, dl, "update "+table+" set systemone_mode = 'passthrough' where systemone_mode = ''"); err != nil {
			return err
		}
	}
	return nil
}

// migration108Up adds the opt-in api_tokens.decisions_confidence_normalize flag
// (#373, ADR-098): when set, the gateway recomputes `confidence` on a
// /v1/decisions answer for this token. A boolean is `integer not null default
// 0` on both dialects (ADR-005's wide-column rule is about numeric widths, not
// flags), and existing tokens land on 0 = off, so the upgrade changes no
// behavior. addColumnIfMissing keeps it re-runnable.
func migration108Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	return addColumnIfMissing(ctx, tx, dl, "api_tokens", "decisions_confidence_normalize integer not null default 0")
}

// migration109Up adds the execution pair to agent_runtime_specs: execution_mode
// ("native" or "wsl") and wsl_distro (the distro a wsl spec runs in). Both are
// operator-owned. The defaults make every existing row a native spec with no
// distro, so the upgrade changes no behavior and a native spec's pushed
// document stays byte-identical. addColumnIfMissing keeps the step replayable on
// both dialects.
func migration109Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	for _, col := range []string{
		"execution_mode text not null default 'native'",
		"wsl_distro text not null default ''",
	} {
		if err := addColumnIfMissing(ctx, tx, dl, "agent_runtime_specs", col); err != nil {
			return err
		}
	}
	return nil
}

// migration110Up adds the owner's opt-in vendor_accounts.share_usage_with_members
// flag (#407): when set, a member who reaches the account through sharing also sees
// its usage figures (rate-limit windows and spend) in the portal's account page and
// dashboard and receives its subscription's usage-limit headers in Claude Code; the
// owner always does. A boolean is `integer not null default 0` on both dialects, and existing
// accounts land on 0 = off, so the upgrade exposes no usage data to anyone new.
// addColumnIfMissing keeps it re-runnable.
func migration110Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	return addColumnIfMissing(ctx, tx, dl, "vendor_accounts", "share_usage_with_members integer not null default 0")
}

// migration111Up adds the opt-in api_tokens.claude_code_usage_display flag
// (#407): when set, the token's secret carries the JWT-shaped prefix Claude
// Code needs before it shows the usage limits. The flag is recorded so the
// shape survives a rotation. `integer not null default 0` on both dialects,
// existing tokens land on 0 = opaque secret, so the upgrade changes nothing.
// addColumnIfMissing keeps it re-runnable.
func migration111Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	return addColumnIfMissing(ctx, tx, dl, "api_tokens", "claude_code_usage_display integer not null default 0")
}

// migration112Up adds the two opt-in api_tokens switches that decide whether a
// coding client sees the gateway's usage-limit signals (#420):
// send_usage_limits (the rate-limit headers) and codex_model_switch_prompt
// (the Codex CLI's model-switch popup). Both are `integer not null default 0`
// on both dialects. send_usage_limits is backfilled from
// claude_code_usage_display, so a token that already shows the limits in
// Claude Code keeps showing them after the upgrade; every other token, and
// every codex_model_switch_prompt, lands on 0 = off. The backfill is
// idempotent: it only raises a 0 to 1 where the display flag is set.
// addColumnIfMissing keeps the step re-runnable.
func migration112Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	for _, col := range []string{
		"send_usage_limits integer not null default 0",
		"codex_model_switch_prompt integer not null default 0",
	} {
		if err := addColumnIfMissing(ctx, tx, dl, "api_tokens", col); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "update api_tokens set send_usage_limits = 1 where claude_code_usage_display = 1"); err != nil {
		return fmt.Errorf("backfill api_tokens.send_usage_limits: %w", err)
	}
	return nil
}

// migration113Up adds process_tree to agent_runtime_specs: how the agent
// supervises a native spec's process tree on a Windows host ("direct" or
// "job", a Windows Job Object). Operator-owned. The default makes every
// existing row a direct spec, so the upgrade changes no behaviour and a direct
// spec's pushed document stays byte-identical. addColumnIfMissing keeps the
// step replayable on both dialects.
func migration113Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	return addColumnIfMissing(ctx, tx, dl, "agent_runtime_specs", "process_tree text not null default 'direct'")
}

// migration115Up adds users.chat_vendor_provider_access: the encoded
// vendor-access policy (the api_tokens.vendor_provider_access JSON codec) the
// token-less portal chat session carries. The empty default means "unset" and
// keeps today's behaviour (all own accounts, groups included) for every
// existing user; an explicit "no providers" policy is stored as {"all":false},
// never as the empty string. addColumnIfMissing keeps the step replayable on
// both dialects.
func migration115Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	return addColumnIfMissing(ctx, tx, dl, "users", "chat_vendor_provider_access text not null default ''")
}

// migration114Up creates the vendor account group tables and stamps usage rows
// with the group that routed them. vendor_account_groups is a user's personal,
// named, ordered set of their own vendor accounts of one vendor;
// vendor_account_group_members is its link table, the twin of migration92Up's:
// both sides are real foreign keys ON DELETE CASCADE (deleting the group, or a
// member account, drops the link row; deleting the owner drops the group), the
// unique pairs keep a member listed once and positions distinct, and the
// vendor_account_id index serves the reverse lookup the unique pair's implicit
// index (led by group_id) does not. The three threshold columns default to 99
// (routing.DefaultVendorGroupThresholdPct).
//
// usage_events.vendor_group_id is the group's id on a request it served; the
// empty-string default is every pre-upgrade row and every request outside a group.
// Create-if-not-exists and addColumnIfMissing make a second run change nothing.
func migration114Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	ts := dl.timestampType()
	stmts := []string{
		`create table if not exists vendor_account_groups (
			id text primary key,
			owner_user_id text not null references users(id) on delete cascade,
			vendor text not null,
			name text not null,
			model_prefix text not null default '',
			status text not null default 'active',
			threshold_five_hour_pct integer not null default 99,
			threshold_weekly_pct integer not null default 99,
			threshold_credits_pct integer not null default 99,
			created_at ` + ts + ` not null,
			updated_at ` + ts + ` not null
		)`,
		`create index if not exists idx_vendor_account_groups_owner on vendor_account_groups(owner_user_id)`,
		`create table if not exists vendor_account_group_members (
			group_id text not null references vendor_account_groups(id) on delete cascade,
			vendor_account_id text not null references vendor_accounts(id) on delete cascade,
			position integer not null,
			unique(group_id, vendor_account_id),
			unique(group_id, position)
		)`,
		`create index if not exists idx_vendor_account_group_members_vendor_account on vendor_account_group_members(vendor_account_id)`,
	}
	for _, stmt := range stmts {
		if err := execTx(ctx, tx, dl, stmt); err != nil {
			return err
		}
	}
	return addColumnIfMissing(ctx, tx, dl, "usage_events", "vendor_group_id text not null default ''")
}

// migration116Up adds the agent-reported LAN interface list and the LAN
// address source to ai_servers: lan_interfaces (the empty string = never reported,
// '[]' = reported empty), lan_source and lan_interface_id. It then backfills the
// source so an existing setup resolves exactly as before: a server that already
// carries a lan_address is 'manual', every other one 'auto'. The backfill only
// touches rows still at the empty-string default, so a replay never rewrites a choice.
func migration116Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	for _, col := range []string{
		"lan_interfaces text not null default ''",
		"lan_source text not null default ''",
		"lan_interface_id text not null default ''",
	} {
		if err := addColumnIfMissing(ctx, tx, dl, "ai_servers", col); err != nil {
			return err
		}
	}
	return execTx(ctx, tx, dl, `update ai_servers
		set lan_source = case when lan_address <> '' then 'manual' else 'auto' end
		where lan_source = ''`)
}

// migration117Up adds server_binaries.rpc_protocol: the RPC protocol version
// ("X.Y.Z") the agent probed from an rpc_server binary. The empty default
// means unknown and is a true statement about every pre-upgrade row (and about
// manual rows, which never carry one), so there is no backfill; the next agent
// report fills it in. addColumnIfMissing keeps the step replayable on both
// dialects.
func migration117Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	return addColumnIfMissing(ctx, tx, dl, "server_binaries", "rpc_protocol text not null default ''")
}

// migration119RawUp puts the GPU vendor into every GPU key and keys RPC
// cluster members by position (#434, mixed NVIDIA + AMD hosts):
//
//   - agent_runtime_spec_gpus, ai_server_gpu_budgets, rpc_member_spec_gpus and
//     rpc_cluster_member_gpus gain gpu_vendor (text, not null, default the
//     empty string), and it joins their primary keys between the owner and
//     gpu_index, so ('nvidia', 0) and ('amd', 0) are two rows. Existing rows
//     keep the empty vendor, which means the host's only vendor until the
//     gateway backfills them.
//   - rpc_cluster_members is keyed by (head_spec_id, position) instead of
//     (head_spec_id, server_id), so one server may serve a head twice (one
//     member per vendor); the (head_spec_id, server_id) uniqueness is gone.
//   - rpc_cluster_member_gpus gains member_position, backfilled from the
//     member row of the same (head_spec_id, server_id) -- unique until now --
//     and references its member by (head_spec_id, member_position) on delete
//     cascade; server_id stays as a plain column.
//   - ai_servers gains gpu_legacy_vendor (the vendor the empty one stands for,
//     set by every backfill) and gpu_vendor_note (0/1: a backfill rewrote rows
//     on a host that reports more than one vendor, cleared when dismissed).
//
// It is a rawUp for the same reason as migration40RawUp: SQLite cannot change
// a primary key or a foreign key in place, so it rebuilds the five tables,
// and the rebuild's DROP TABLE of rpc_cluster_members would otherwise fire
// the cascade into rpc_cluster_member_gpus (and every drop is checked against
// foreign keys) -- so foreign keys are switched off OUTSIDE the transaction,
// on the dedicated connection that runs it, and switched back on before that
// connection returns to the pool. `pragma foreign_key_check` proves the
// rebuilt tables consistent before the commit. Postgres swaps the constraints
// in place, found by their columns in pg_constraint (never a guessed name).
// Either way the change and its schema_migrations row commit together.
func migration119RawUp(ctx context.Context, s *SQLStore, version int, name string) error {
	if s.dl.name() != "sqlite" {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin migration %d: %w", version, err)
		}
		if err := migration119UpPostgres(ctx, tx, s.dl); err != nil {
			_ = tx.Rollback()
			return err
		}
		return recordRawMigration(ctx, tx, s.dl, version, name)
	}

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire connection for migration %d: %w", version, err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
		return fmt.Errorf("disable foreign_keys for migration %d: %w", version, err)
	}
	// The restore must run even when ctx is already cancelled (a migration
	// aborted by a cancelled ctx): a pooled connection left with foreign keys
	// off would silently skip referential integrity for whoever gets it next.
	defer func() { _, _ = conn.ExecContext(context.WithoutCancel(ctx), "PRAGMA foreign_keys=ON") }()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migration %d: %w", version, err)
	}
	if err := migration119UpSQLite(ctx, tx, s.dl); err != nil {
		_ = tx.Rollback()
		return err
	}
	return recordRawMigration(ctx, tx, s.dl, version, name)
}

// recordRawMigration stamps a rawUp migration in schema_migrations inside its
// own transaction and commits both, rolling back when the stamp fails.
func recordRawMigration(ctx context.Context, tx *sql.Tx, dl dialect, version int, name string) error {
	if _, err := tx.ExecContext(ctx, dl.rebind(
		`insert into schema_migrations (version, name, applied_at) values (?, ?, ?)`),
		version, name, time.Now().UTC()); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("record migration %d: %w", version, err)
	}
	return tx.Commit()
}

// migration119ServerColumns are the two ai_servers columns, added the same
// way on both dialects.
var migration119ServerColumns = []string{
	"gpu_legacy_vendor text not null default ''",
	"gpu_vendor_note integer not null default 0",
}

// migration119MemberIndexes are rpc_cluster_members' indexes (migrations 104
// and 106), which SQLite drops with the old table.
var migration119MemberIndexes = []string{
	`create index if not exists idx_rpc_cluster_members_server on rpc_cluster_members(server_id)`,
	`create unique index if not exists idx_rpc_cluster_members_member_spec
		on rpc_cluster_members(member_spec_id) where member_spec_id <> ''`,
	`create unique index if not exists idx_rpc_cluster_members_server_port
		on rpc_cluster_members(server_id, port) where port <> 0`,
}

// migration119UpSQLite rebuilds the five tables (create <t>_new, copy, drop,
// rename) in the column order Postgres reaches with `add column` (new columns
// last), recreates rpc_cluster_members' indexes and checks the foreign keys of
// the rebuilt tables.
// The members are rebuilt before their GPU rows, whose copy reads each
// member's position by (head_spec_id, server_id); a GPU row without a member
// (impossible while foreign keys were enforced) fails the not-null
// member_position and with it the migration.
func migration119UpSQLite(ctx context.Context, tx *sql.Tx, dl dialect) error {
	for _, col := range migration119ServerColumns {
		if err := addColumnIfMissing(ctx, tx, dl, "ai_servers", col); err != nil {
			return err
		}
	}
	ts := dl.timestampType()
	rebuilds := []struct {
		table, create, insert string
	}{
		{
			table: "agent_runtime_spec_gpus",
			create: `create table agent_runtime_spec_gpus_new (
				spec_id text not null references agent_runtime_specs(id) on delete cascade,
				gpu_index integer not null,
				vram_estimate_mb integer not null default 0,
				vram_measured_mb integer not null default 0,
				position integer not null default 0,
				gpu_vendor text not null default '',
				primary key (spec_id, gpu_vendor, gpu_index)
			)`,
			insert: `insert into agent_runtime_spec_gpus_new
				(spec_id, gpu_index, vram_estimate_mb, vram_measured_mb, position, gpu_vendor)
				select spec_id, gpu_index, vram_estimate_mb, vram_measured_mb, position, ''
				from agent_runtime_spec_gpus`,
		},
		{
			table: "ai_server_gpu_budgets",
			create: `create table ai_server_gpu_budgets_new (
				server_id text not null references ai_servers(id) on delete cascade,
				gpu_index integer not null,
				budget_mb integer not null default 0,
				expected_uuid text not null default '',
				expected_name text not null default '',
				created_at ` + ts + ` not null, updated_at ` + ts + ` not null,
				gpu_vendor text not null default '',
				primary key (server_id, gpu_vendor, gpu_index)
			)`,
			insert: `insert into ai_server_gpu_budgets_new
				(server_id, gpu_index, budget_mb, expected_uuid, expected_name, created_at, updated_at, gpu_vendor)
				select server_id, gpu_index, budget_mb, expected_uuid, expected_name, created_at, updated_at, ''
				from ai_server_gpu_budgets`,
		},
		{
			table: "rpc_member_spec_gpus",
			create: `create table rpc_member_spec_gpus_new (
				spec_id text not null references rpc_member_specs(id) on delete cascade,
				gpu_index integer not null,
				position integer not null default 0,
				vram_estimate_mb integer not null default 0,
				gpu_vendor text not null default '',
				primary key (spec_id, gpu_vendor, gpu_index)
			)`,
			insert: `insert into rpc_member_spec_gpus_new (spec_id, gpu_index, position, vram_estimate_mb, gpu_vendor)
				select spec_id, gpu_index, position, vram_estimate_mb, '' from rpc_member_spec_gpus`,
		},
		{
			table: "rpc_cluster_members",
			create: `create table rpc_cluster_members_new (
				head_spec_id text not null references agent_runtime_specs(id) on delete cascade,
				position integer not null,
				server_id text not null references ai_servers(id) on delete cascade,
				member_spec_id text not null default '',
				threads integer not null default 0,
				cache_enabled integer not null default 0,
				device_backend text not null default 'auto',
				ram_estimate_mb integer not null default 0,
				port integer not null default 0,
				ram_measured_mb integer not null default 0,
				measured_at ` + ts + `,
				stale integer not null default 0,
				run_peak_ram_mb integer not null default 0,
				run_head_instance integer not null default 0,
				run_started_at ` + ts + `,
				primary key (head_spec_id, position)
			)`,
			insert: `insert into rpc_cluster_members_new (head_spec_id, position, server_id, member_spec_id, threads,
				cache_enabled, device_backend, ram_estimate_mb, port, ram_measured_mb, measured_at, stale,
				run_peak_ram_mb, run_head_instance, run_started_at)
				select head_spec_id, position, server_id, member_spec_id, threads,
				cache_enabled, device_backend, ram_estimate_mb, port, ram_measured_mb, measured_at, stale,
				run_peak_ram_mb, run_head_instance, run_started_at
				from rpc_cluster_members`,
		},
		{
			table: "rpc_cluster_member_gpus",
			create: `create table rpc_cluster_member_gpus_new (
				head_spec_id text not null,
				server_id text not null,
				gpu_index integer not null,
				position integer not null default 0,
				vram_estimate_mb integer not null default 0,
				vram_measured_mb integer not null default 0,
				run_peak_vram_mb integer not null default 0,
				gpu_vendor text not null default '',
				member_position integer not null default 0,
				primary key (head_spec_id, member_position, gpu_vendor, gpu_index),
				foreign key (head_spec_id, member_position)
					references rpc_cluster_members(head_spec_id, position) on delete cascade
			)`,
			insert: `insert into rpc_cluster_member_gpus_new (head_spec_id, server_id, gpu_index, position,
				vram_estimate_mb, vram_measured_mb, run_peak_vram_mb, gpu_vendor, member_position)
				select g.head_spec_id, g.server_id, g.gpu_index, g.position,
				g.vram_estimate_mb, g.vram_measured_mb, g.run_peak_vram_mb, '',
				(select m.position from rpc_cluster_members m
					where m.head_spec_id = g.head_spec_id and m.server_id = g.server_id)
				from rpc_cluster_member_gpus g`,
		},
	}
	for _, r := range rebuilds {
		for _, stmt := range []string{
			r.create,
			r.insert,
			`drop table ` + r.table,
			`alter table ` + r.table + `_new rename to ` + r.table,
		} {
			if err := execTx(ctx, tx, dl, stmt); err != nil {
				return fmt.Errorf("rebuild %s: %w", r.table, err)
			}
		}
	}
	for _, stmt := range migration119MemberIndexes {
		if err := execTx(ctx, tx, dl, stmt); err != nil {
			return err
		}
	}
	for _, r := range rebuilds {
		if err := sqliteForeignKeyCheck(ctx, tx, r.table); err != nil {
			return err
		}
	}
	return nil
}

// sqliteForeignKeyCheck fails when `pragma foreign_key_check(table)` reports
// any row, naming the first violation: a rebuild done with foreign keys off
// must leave none behind in the tables it rebuilt. It is scoped to table so a
// pre-existing violation elsewhere in the database (one the rebuild did not
// cause and cannot fix) does not abort the migration. The rebuilt tables are
// checked as children; the only one that is also a parent,
// rpc_cluster_members, is covered by checking its child
// rpc_cluster_member_gpus.
func sqliteForeignKeyCheck(ctx context.Context, tx *sql.Tx, table string) error {
	rows, err := tx.QueryContext(ctx, `PRAGMA foreign_key_check(`+table+`)`)
	if err != nil {
		return fmt.Errorf("foreign_key_check(%s): %w", table, err)
	}
	defer rows.Close()
	if rows.Next() {
		var child, parent string
		var rowid sql.NullInt64
		var fkid int
		if err := rows.Scan(&child, &rowid, &parent, &fkid); err != nil {
			return fmt.Errorf("scan foreign_key_check(%s): %w", table, err)
		}
		return fmt.Errorf("foreign_key_check: %s row %d violates its foreign key to %s", child, rowid.Int64, parent)
	}
	return rows.Err()
}

// migration119UpPostgres adds the columns, backfills member_position and then
// swaps the keys in place: the member GPU rows' foreign key goes first (it
// depends on the members' old primary key), every old key is dropped by the
// name pg_constraint gives for its exact columns, and the new keys are added.
// rpc_cluster_members' indexes are untouched by the swap, so they need no
// recreation here.
func migration119UpPostgres(ctx context.Context, tx *sql.Tx, dl dialect) error {
	for _, col := range migration119ServerColumns {
		if err := addColumnIfMissing(ctx, tx, dl, "ai_servers", col); err != nil {
			return err
		}
	}
	for _, table := range []string{"agent_runtime_spec_gpus", "ai_server_gpu_budgets", "rpc_member_spec_gpus", "rpc_cluster_member_gpus"} {
		if err := addColumnIfMissing(ctx, tx, dl, table, "gpu_vendor text not null default ''"); err != nil {
			return err
		}
	}
	if err := addColumnIfMissing(ctx, tx, dl, "rpc_cluster_member_gpus", "member_position integer not null default 0"); err != nil {
		return err
	}
	if err := execTx(ctx, tx, dl, `update rpc_cluster_member_gpus set member_position = (
		select m.position from rpc_cluster_members m
		where m.head_spec_id = rpc_cluster_member_gpus.head_spec_id and m.server_id = rpc_cluster_member_gpus.server_id)`); err != nil {
		return fmt.Errorf("backfill member_position: %w", err)
	}
	drops := []struct {
		table, contype string
		cols           []string
	}{
		{"rpc_cluster_member_gpus", "f", []string{"head_spec_id", "server_id"}},
		{"rpc_cluster_member_gpus", "p", []string{"head_spec_id", "server_id", "gpu_index"}},
		{"rpc_cluster_members", "p", []string{"head_spec_id", "server_id"}},
		{"rpc_cluster_members", "u", []string{"head_spec_id", "position"}},
		{"agent_runtime_spec_gpus", "p", []string{"spec_id", "gpu_index"}},
		{"ai_server_gpu_budgets", "p", []string{"server_id", "gpu_index"}},
		{"rpc_member_spec_gpus", "p", []string{"spec_id", "gpu_index"}},
	}
	for _, d := range drops {
		if err := pgDropConstraintOn(ctx, tx, d.table, d.contype, d.cols); err != nil {
			return err
		}
	}
	for _, stmt := range []string{
		`alter table rpc_cluster_members add primary key (head_spec_id, position)`,
		`alter table rpc_cluster_member_gpus add primary key (head_spec_id, member_position, gpu_vendor, gpu_index)`,
		`alter table rpc_cluster_member_gpus add foreign key (head_spec_id, member_position)
			references rpc_cluster_members(head_spec_id, position) on delete cascade`,
		`alter table agent_runtime_spec_gpus add primary key (spec_id, gpu_vendor, gpu_index)`,
		`alter table ai_server_gpu_budgets add primary key (server_id, gpu_vendor, gpu_index)`,
		`alter table rpc_member_spec_gpus add primary key (spec_id, gpu_vendor, gpu_index)`,
	} {
		if err := execTx(ctx, tx, dl, stmt); err != nil {
			return err
		}
	}
	return nil
}

// pgDropConstraintOn drops table's one constraint of contype ('p', 'u', 'f')
// over exactly cols, in that order, by the name pg_constraint records for it.
// No such constraint is an error: the schema is not the one this migration
// was written for.
func pgDropConstraintOn(ctx context.Context, tx *sql.Tx, table, contype string, cols []string) error {
	rows, err := tx.QueryContext(ctx, `
		select c.conname, string_agg(a.attname::text, ',' order by k.ord)
		from pg_constraint c
		cross join lateral unnest(c.conkey) with ordinality as k(attnum, ord)
		join pg_attribute a on a.attrelid = c.conrelid and a.attnum = k.attnum
		where c.conrelid = $1::text::regclass and c.contype = $2
		group by c.conname`, table, contype)
	if err != nil {
		return fmt.Errorf("look up %s constraints on %s: %w", contype, table, err)
	}
	want := strings.Join(cols, ",")
	var found string
	var seen []string
	for rows.Next() {
		var conname, conCols string
		if err := rows.Scan(&conname, &conCols); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan %s constraints on %s: %w", contype, table, err)
		}
		seen = append(seen, conname+"("+conCols+")")
		if conCols == want {
			found = conname
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate %s constraints on %s: %w", contype, table, err)
	}
	_ = rows.Close()
	if found == "" {
		return fmt.Errorf("%s has no %s constraint on (%s); found %v", table, contype, want, seen)
	}
	_, err = tx.ExecContext(ctx, `alter table `+table+` drop constraint "`+strings.ReplaceAll(found, `"`, `""`)+`"`)
	return err
}

// migration120Up adds the three decision-emulation columns (#380): the token's
// opt-in api_tokens.decisions_emulation, the owner's opt-in
// vendor_accounts.decision_emulation for an OpenAI subscription account, and the
// per-request mark usage_events.decision_emulated. Each is `integer not null
// default 0` on both dialects, and existing rows land on 0 = off / not
// emulated, so the upgrade changes no behavior. addColumnIfMissing keeps it
// re-runnable.
func migration120Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	for _, c := range []struct{ table, col string }{
		{"api_tokens", "decisions_emulation integer not null default 0"},
		{"vendor_accounts", "decision_emulation integer not null default 0"},
		{"usage_events", "decision_emulated integer not null default 0"},
	} {
		if err := addColumnIfMissing(ctx, tx, dl, c.table, c.col); err != nil {
			return err
		}
	}
	return nil
}

// migration121Up adds the single-row admin price list (the LiteLLM-shaped
// list an admin loaded from a URL or uploaded; it replaces the embedded price
// snapshot while present). The id column is pinned to 1 so there is at most
// one row.
func migration121Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	_, err := tx.ExecContext(ctx, `create table if not exists pricing_price_list (
		id integer primary key check (id = 1),
		source text not null,
		source_ref text not null,
		loaded_at `+dl.timestampType()+` not null,
		model_count integer not null,
		body text not null
	)`)
	return err
}

// migration122Up adds the storage for the subscription share of vendor cost:
//   - the window reading the vendor sent with each request on usage_events
//     (vendor_window_pct, -1 = unknown; vendor_window_reset_at, NULL = unknown;
//     vendor_window_minutes, 0 = unknown; vendor_window_family_other), so every
//     pre-upgrade row reads "unknown" and the upgrade changes no figure;
//   - the account index the per-account event read and the window sums use;
//   - vendor_account_prices, the per-account subscription price history;
//   - vendor_account_credit_readings, the spend readings of the usage pull;
//   - vendor_accounts.auto_usage_refresh, the per-account auto-pull switch
//     (off by default).
//
// The three new tables cascade with their account. addColumnIfMissing and the
// if-not-exists forms keep it re-runnable.
func migration122Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	for _, c := range []struct{ table, col string }{
		{"usage_events", "vendor_window_pct double precision not null default -1"},
		{"usage_events", "vendor_window_reset_at " + dl.timestampType() + " null"},
		{"usage_events", "vendor_window_minutes integer not null default 0"},
		{"usage_events", "vendor_window_family_other integer not null default 0"},
		{"vendor_accounts", "auto_usage_refresh integer not null default 0"},
	} {
		if err := addColumnIfMissing(ctx, tx, dl, c.table, c.col); err != nil {
			return err
		}
	}
	for _, stmt := range []string{
		`create index if not exists idx_usage_events_account_created on usage_events(account_id, created_at)`,
		`create table if not exists vendor_account_prices (
			id text primary key,
			account_id text not null references vendor_accounts(id) on delete cascade,
			valid_from ` + dl.timestampType() + ` not null,
			monthly_price double precision not null,
			currency text not null,
			manual_factor double precision null,
			created_at ` + dl.timestampType() + ` not null,
			created_by text not null default ''
		)`,
		`create index if not exists idx_vendor_account_prices_account_valid on vendor_account_prices(account_id, valid_from)`,
		`create table if not exists vendor_account_credit_readings (
			account_id text not null references vendor_accounts(id) on delete cascade,
			at ` + dl.timestampType() + ` not null,
			spend_used double precision not null,
			spend_limit double precision not null,
			spend_reset_at ` + dl.timestampType() + ` null,
			primary key (account_id, at)
		)`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

// migration123Up adds the storage for vendor cost limits:
//   - principal_limits gets the admin vendor budget (vendor_cost_budget,
//     currency, period, tolerance_pct); the defaults read "unset", so every
//     existing row stays a no-op for the new limit;
//   - vendor_account_cost_limits holds the owner-set limits of a vendor
//     account, one row per scope (per_user | total), cascading with the account.
//
// addColumnIfMissing and the if-not-exists form keep it re-runnable.
func migration123Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	for _, col := range []string{
		"vendor_cost_budget double precision not null default 0",
		"vendor_cost_budget_currency text not null default ''",
		"vendor_cost_budget_period text not null default ''",
		"vendor_cost_tolerance_pct double precision not null default 0",
	} {
		if err := addColumnIfMissing(ctx, tx, dl, "principal_limits", col); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `create table if not exists vendor_account_cost_limits (
		account_id text not null references vendor_accounts(id) on delete cascade,
		scope text not null,
		amount double precision not null,
		currency text not null,
		period text not null,
		tolerance_pct double precision not null,
		updated_at `+dl.timestampType()+` not null,
		primary key (account_id, scope)
	)`)
	return err
}

// migration124Up indexes usage_events by (session_id, created_at), so
// CompareTokenSums can read the conversation chains of the sessions a filtered
// set touches without scanning the table.
func migration124Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	return execTx(ctx, tx, dl, `create index if not exists idx_usage_events_session on usage_events(session_id, created_at)`)
}

// migration125Up adds model_mapping_reasoning: the reasoning levels one model
// mapping offers, one row per mapping, cascading with the mapping. levels is a
// JSON array of canonical level names (empty array = "no reasoning"); source
// is the provenance that ranks writers (manual outranks a probe), mirroring
// model_mapping_capabilities. No row means "automatic / not probed yet".
func migration125Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	return execTx(ctx, tx, dl, `create table if not exists model_mapping_reasoning (
		mapping_id text primary key references model_mappings(id) on delete cascade,
		levels text not null,
		default_level text not null,
		source text not null,
		checked_at `+dl.timestampType()+` not null
	)`)
}

// migration126Up lays the storage-servers foundation. ai_servers.roles is the
// comma-joined role list in canonical order (ai, storage), defaulting to 'ai'
// so every existing row reads back as an AI server only.
// user_group_managers.can_manage_storage_servers is the co-manager right over
// storage-role servers; unlike the older can_manage_* flags it defaults to 0
// (a new write right is granted explicitly). resource_group_storage_provisions
// is the storage-access set of a resource group, shaped exactly like
// resource_group_provisions (migration 55) but a separate table: storage
// access never grants routing and routing provisions never grant storage.
func migration126Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	if err := addColumnIfMissing(ctx, tx, dl, "ai_servers", "roles text not null default 'ai'"); err != nil {
		return err
	}
	if err := addColumnIfMissing(ctx, tx, dl, "user_group_managers", "can_manage_storage_servers integer not null default 0"); err != nil {
		return err
	}
	for _, stmt := range []string{
		`create table if not exists resource_group_storage_provisions (
			resource_group_id text not null,
			target_kind text not null,
			target_id text not null,
			created_at ` + dl.timestampType() + ` not null,
			unique(resource_group_id, target_kind, target_id),
			foreign key(resource_group_id) references resource_groups(id) on delete cascade
		)`,
		`create index if not exists idx_rg_storage_provisions_kind_target
			on resource_group_storage_provisions(target_kind, target_id)`,
	} {
		if err := execTx(ctx, tx, dl, stmt); err != nil {
			return err
		}
	}
	return nil
}

// migration127Up adds the disk telemetry of a sample (per-volume capacity, free
// space and I/O counters of the agent's storage/install volumes) as a JSON
// column next to gpus_json/net_json. Existing rows read back as no disks.
func migration127Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	return addColumnIfMissing(ctx, tx, dl, "server_telemetry_samples", "disks_json text not null default '[]'")
}

// migration128Up lays the storage catalog. storage_packages is the gateway-held
// catalog of packages on storage servers (unique per server, kind, category,
// name and version; sizes are bigint for multi-hundred-GiB models, ADR-005);
// storage_package_files lists a ready package's files and cascades with it.
// storage_jobs persists transfer jobs and deliberately has no foreign keys:
// the history (with its package snapshot) outlives both packages and servers.
// server_transfer_capabilities keeps each agent's reported storage/install
// capability documents verbatim.
func migration128Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	ts := dl.timestampType()
	for _, stmt := range []string{
		`create table if not exists storage_packages (
			id text primary key,
			server_id text not null references ai_servers(id) on delete cascade,
			kind text not null,
			category text not null default '',
			name text not null,
			version text not null,
			archive_format text not null default '',
			source text not null default 'upload',
			hf_repo text not null default '',
			hf_revision text not null default '',
			state text not null,
			error text not null default '',
			entries_json text not null default '',
			created_by text not null default '',
			size_bytes bigint not null default 0,
			unpacked_bytes bigint not null default 0,
			created_at ` + ts + ` not null,
			updated_at ` + ts + ` not null,
			unique(server_id, kind, category, name, version)
		)`,
		`create table if not exists storage_package_files (
			package_id text not null references storage_packages(id) on delete cascade,
			rel_path text not null,
			size bigint not null default 0,
			sha256 text not null default '',
			hf_path text not null default '',
			unique(package_id, rel_path)
		)`,
		`create table if not exists storage_jobs (
			id text primary key,
			kind text not null,
			state text not null,
			initiated_by text not null default '',
			source_server_id text not null default '',
			target_server_id text not null default '',
			package_id text not null default '',
			package_snapshot text not null default '',
			secret_sealed text not null default '',
			error_code text not null default '',
			error_message text not null default '',
			result_json text not null default '',
			bytes_total bigint not null default 0,
			created_at ` + ts + ` not null,
			started_at ` + ts + `,
			finished_at ` + ts + `,
			expires_at ` + ts + `
		)`,
		`create index if not exists idx_storage_jobs_source on storage_jobs(source_server_id, created_at)`,
		`create index if not exists idx_storage_jobs_target on storage_jobs(target_server_id, created_at)`,
		`create index if not exists idx_storage_jobs_state on storage_jobs(state)`,
		`create table if not exists server_transfer_capabilities (
			server_id text primary key references ai_servers(id) on delete cascade,
			storage_json text not null default '',
			install_json text not null default '',
			updated_at ` + ts + ` not null
		)`,
	} {
		if err := execTx(ctx, tx, dl, stmt); err != nil {
			return err
		}
	}
	return nil
}

// migration129Up adds the installed-package inventory of AI servers and the
// finished-copy index. server_installed_packages holds what each agent reports
// from its install ledger (feature runtime_installed_binaries): keyed per
// server by the copy job that installed the package, cascading with the
// server, with the package digest the gateway compares on copy creation.
// storage_jobs(kind, finished_at) serves StorageCopyJobsFinishedSince, which
// filters by kind and a finish time.
func migration129Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	ts := dl.timestampType()
	for _, stmt := range []string{
		`create table if not exists server_installed_packages (
			server_id text not null references ai_servers(id) on delete cascade,
			install_job_id text not null,
			package_id text not null default '',
			kind text not null,
			category text not null default '',
			name text not null,
			version text not null default '',
			digest text not null,
			path text not null,
			files integer not null,
			bytes bigint not null,
			installed_at ` + ts + ` not null,
			primary key (server_id, install_job_id)
		)`,
		`create index if not exists idx_server_installed_packages_coords on server_installed_packages(server_id, kind, category, name, version)`,
		`create index if not exists idx_storage_jobs_kind_finished on storage_jobs(kind, finished_at)`,
	} {
		if err := execTx(ctx, tx, dl, stmt); err != nil {
			return err
		}
	}
	return nil
}

// migration130Up stores a binary package's op-package.json descriptor next to
// its catalog row: descriptor_json is the validated, re-marshalled document
// and platform its platform key. Existing rows read back as legacy packages
// (no descriptor, empty platform).
func migration130Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	for _, col := range []string{
		"descriptor_json text not null default ''",
		"platform text not null default ''",
	} {
		if err := addColumnIfMissing(ctx, tx, dl, "storage_packages", col); err != nil {
			return err
		}
	}
	return nil
}

// migration131Up gives a storage job its copy target and a scripted
// install's outcome details:
//
//   - install_target is where a copy installs, native or wsl:<distro>
//     (default native, which every existing job and every other kind is);
//   - script_log is the bounded tail of the install script's output, stored
//     with the copy's outcome;
//   - snapshot_digest is the digest over the sealed tree of a scripted
//     install, from its done result.
//
// The two text columns default to the empty string.
func migration131Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	for _, col := range []string{
		"install_target text not null default 'native'",
		"script_log text not null default ''",
		"snapshot_digest text not null default ''",
	} {
		if err := addColumnIfMissing(ctx, tx, dl, "storage_jobs", col); err != nil {
			return err
		}
	}
	return nil
}

// migration132Up gives an installed package its target and the agent's
// re-verification of a snapshot package, a display-only second witness:
//
//   - target is where the package is installed, native or wsl:<distro>
//     (default native, which every existing row is);
//   - snapshot_digest is the digest the agent recomputed from the tree on
//     disk (empty without one);
//   - verification_state and verification_class are its last verification
//     result (ok, or failed with an allowlisted class; both empty without
//     one);
//   - verified_at is since when that result holds (null without one).
//
// The three other text columns default to the empty string.
func migration132Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	for _, col := range []string{
		"target text not null default 'native'",
		"snapshot_digest text not null default ''",
		"verification_state text not null default ''",
		"verification_class text not null default ''",
		"verified_at " + dl.timestampType(),
	} {
		if err := addColumnIfMissing(ctx, tx, dl, "server_installed_packages", col); err != nil {
			return err
		}
	}
	return nil
}

// migration133Up lays the storage mirror's desired state:
//
//   - mirror_sources: the upstreams the mirror serves, under a unique short
//     name, with their type, verbatim type-specific config, the redirect
//     hosts a fetch may follow and an optional variant group;
//   - mirror_profiles with their ordered sources (mirror_profile_sources;
//     primary_source flags the profile's default index, a per-profile
//     choice) and their prefill list (mirror_prefill_entries), both
//     cascading with the profile;
//   - storage_mirror_settings and storage_mirror_sources: a storage server's
//     internet switch, retention and size limit, and the sources it serves
//     with their priority and credential env name;
//   - mirror_identities: a server's sealed mirror keys, one per kind: ai
//     (with its profile and container-access flag) and storage (the peer
//     key); a server with a profile that also serves sources holds both;
//   - mirror_prefill_runs with their per-entry results and per-server fills,
//     and mirror_cache_deletes.
//
// The per-server tables cascade with ai_servers. Source and profile ids
// elsewhere carry no foreign key, as storage_jobs does: the service refuses
// deleting a referenced source, and a prefill run is history that outlives
// its profile and servers. server_transfer_capabilities gains the agent's
// verbatim mirror and mirror_client capability blocks, nullable so a server
// that never reported one reads back empty.
func migration133Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	ts := dl.timestampType()
	for _, stmt := range []string{
		`create table if not exists mirror_sources (
			id text primary key,
			name text not null unique,
			type text not null,
			config_json text not null,
			redirect_hosts_json text not null,
			variant_group text not null default '',
			sync integer not null default 0,
			created_at ` + ts + ` not null,
			updated_at ` + ts + ` not null
		)`,
		`create table if not exists mirror_profiles (
			id text primary key,
			name text not null unique,
			target_json text not null,
			created_at ` + ts + ` not null,
			updated_at ` + ts + ` not null
		)`,
		`create table if not exists mirror_profile_sources (
			profile_id text not null references mirror_profiles(id) on delete cascade,
			source_id text not null,
			position integer not null,
			primary_source integer not null default 0,
			primary key (profile_id, source_id)
		)`,
		`create table if not exists mirror_prefill_entries (
			profile_id text not null references mirror_profiles(id) on delete cascade,
			position integer not null,
			type text not null,
			spec text not null,
			primary key (profile_id, position)
		)`,
		`create table if not exists storage_mirror_settings (
			server_id text primary key references ai_servers(id) on delete cascade,
			internet integer not null default 0,
			retention text not null default 'keep',
			max_bytes bigint not null default 0,
			updated_at ` + ts + ` not null
		)`,
		`create table if not exists storage_mirror_sources (
			server_id text not null references ai_servers(id) on delete cascade,
			source_id text not null,
			priority integer not null,
			credential_env text not null default '',
			primary key (server_id, source_id)
		)`,
		`create table if not exists mirror_identities (
			server_id text not null references ai_servers(id) on delete cascade,
			kind text not null,
			profile_id text,
			container_access integer not null default 0,
			key_sealed text not null,
			key_created_at ` + ts + ` not null,
			updated_at ` + ts + ` not null,
			primary key (server_id, kind)
		)`,
		`create table if not exists mirror_prefill_runs (
			id text primary key,
			profile_id text not null,
			resolver_server_id text not null,
			state text not null,
			code text not null default '',
			trigger_kind text not null,
			entries_json text not null default '[]',
			created_at ` + ts + ` not null,
			started_at ` + ts + `,
			finished_at ` + ts + `,
			progress_at ` + ts + `
		)`,
		`create index if not exists idx_mirror_prefill_runs_profile on mirror_prefill_runs(profile_id, created_at)`,
		`create index if not exists idx_mirror_prefill_runs_state on mirror_prefill_runs(state)`,
		`create table if not exists mirror_prefill_results (
			run_id text not null references mirror_prefill_runs(id) on delete cascade,
			position integer not null,
			type text not null default '',
			spec text not null default '',
			state text not null,
			code text not null default '',
			message text not null default '',
			primary key (run_id, position)
		)`,
		`create table if not exists mirror_prefill_fills (
			run_id text not null references mirror_prefill_runs(id) on delete cascade,
			server_id text not null,
			source_name text not null,
			holder_server_id text not null default '',
			paths_json text not null default '[]',
			state text not null,
			done integer not null default 0,
			failed integer not null default 0,
			code text not null default '',
			progress_at ` + ts + `,
			primary key (run_id, server_id, source_name)
		)`,
		`create table if not exists mirror_cache_deletes (
			id text primary key,
			server_id text not null references ai_servers(id) on delete cascade,
			source_name text not null,
			prefix text not null default '',
			state text not null,
			code text not null default '',
			entries bigint not null default 0,
			bytes bigint not null default 0,
			created_at ` + ts + ` not null,
			finished_at ` + ts + `,
			progress_at ` + ts + `
		)`,
		`create index if not exists idx_mirror_cache_deletes_server on mirror_cache_deletes(server_id)`,
	} {
		if err := execTx(ctx, tx, dl, stmt); err != nil {
			return err
		}
	}
	for _, col := range []string{"mirror_json text", "mirror_client_json text"} {
		if err := addColumnIfMissing(ctx, tx, dl, "server_transfer_capabilities", col); err != nil {
			return err
		}
	}
	return nil
}

// migration134Up adds mirror_cache_deletes.exact: a delete of one cache entry
// (prefix is its key) instead of everything below the prefix. Existing rows
// are prefix deletes (0). Append-only: migration 133's create-table is not
// touched, so a fresh install gets the column by replaying this migration.
func migration134Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	return addColumnIfMissing(ctx, tx, dl, "mirror_cache_deletes", "exact integer not null default 0")
}

// migration135Up adds mirror_profile_sources.port_offset: the gateway-assigned
// offset of an oci source's own forwarder port on the profile's AI servers
// (the agent's OCI base port plus the offset). Existing rows and every source
// without an own port read -1 (none); the service assigns offsets on the next
// profile write.
func migration135Up(ctx context.Context, tx *sql.Tx, dl dialect) error {
	return addColumnIfMissing(ctx, tx, dl, "mirror_profile_sources", "port_offset integer not null default -1")
}
