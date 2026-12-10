// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"op-ai-gateway/internal/routing"
	"time"
)

const storagePackageColumns = `id, server_id, kind, category, name, version, archive_format, source, hf_repo, hf_revision,
	state, error, entries_json, created_by, size_bytes, unpacked_bytes, descriptor_json, platform, created_at, updated_at`

func scanStoragePackage(row interface{ Scan(...any) error }) (routing.StoragePackage, error) {
	var p routing.StoragePackage
	if err := row.Scan(&p.ID, &p.ServerID, &p.Kind, &p.Category, &p.Name, &p.Version, &p.ArchiveFormat, &p.Source,
		&p.HFRepo, &p.HFRevision, &p.State, &p.Error, &p.EntriesJSON, &p.CreatedBy, &p.SizeBytes, &p.UnpackedBytes,
		&p.DescriptorJSON, &p.Platform, &p.CreatedAt, &p.UpdatedAt); err != nil {
		return routing.StoragePackage{}, err
	}
	p.CreatedAt, p.UpdatedAt = p.CreatedAt.UTC(), p.UpdatedAt.UTC()
	return p, nil
}

func (s *SQLStore) insertStoragePackageFiles(ctx context.Context, tx *sql.Tx, id string, files []routing.StoragePackageFile) error {
	for _, f := range files {
		if _, err := s.execOn(ctx, tx, `insert into storage_package_files (package_id, rel_path, size, sha256, hf_path)
			values (?, ?, ?, ?, ?)`, id, f.RelPath, f.Size, f.SHA256, f.HFPath); err != nil {
			return fmt.Errorf("insert storage package file: %w", err)
		}
	}
	return nil
}

// CreateStoragePackage inserts the package and any files it carries in one
// transaction. A duplicate unique key (or id) is ErrStoragePackageExists.
func (s *SQLStore) CreateStoragePackage(ctx context.Context, p routing.StoragePackage) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("create storage package tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := s.execOn(ctx, tx, `insert into storage_packages (`+storagePackageColumns+`)
		values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.ID, p.ServerID, p.Kind, p.Category, p.Name, p.Version, p.ArchiveFormat, p.Source, p.HFRepo, p.HFRevision,
		p.State, p.Error, p.EntriesJSON, p.CreatedBy, p.SizeBytes, p.UnpackedBytes, p.DescriptorJSON, p.Platform, p.CreatedAt, p.UpdatedAt); err != nil {
		if s.dl.isUniqueViolation(err) {
			return routing.ErrStoragePackageExists
		}
		return fmt.Errorf("insert storage package: %w", err)
	}
	if err := s.insertStoragePackageFiles(ctx, tx, p.ID, p.Files); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit storage package: %w", err)
	}
	return nil
}

func (s *SQLStore) storagePackageFiles(ctx context.Context, id string) ([]routing.StoragePackageFile, error) {
	rows, err := s.query(ctx, `select rel_path, size, sha256, hf_path from storage_package_files
		where package_id = ? order by rel_path`, id)
	if err != nil {
		return nil, fmt.Errorf("list storage package files: %w", err)
	}
	defer rows.Close()
	var out []routing.StoragePackageFile
	for rows.Next() {
		var f routing.StoragePackageFile
		if err := rows.Scan(&f.RelPath, &f.Size, &f.SHA256, &f.HFPath); err != nil {
			return nil, fmt.Errorf("scan storage package file: %w", err)
		}
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	routing.SortStorageFiles(out)
	return out, nil
}

// StoragePackage returns the package with its files ordered by rel_path.
func (s *SQLStore) StoragePackage(ctx context.Context, id string) (routing.StoragePackage, error) {
	p, err := scanStoragePackage(s.queryRow(ctx, `select `+storagePackageColumns+` from storage_packages where id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return routing.StoragePackage{}, routing.ErrStoragePackageNotFound
	}
	if err != nil {
		return routing.StoragePackage{}, fmt.Errorf("get storage package: %w", err)
	}
	if p.Files, err = s.storagePackageFiles(ctx, id); err != nil {
		return routing.StoragePackage{}, err
	}
	return p, nil
}

// StoragePackagesByServer lists a server's packages, files included, ordered by
// kind, category, name, version.
func (s *SQLStore) StoragePackagesByServer(ctx context.Context, serverID string) ([]routing.StoragePackage, error) {
	rows, err := s.query(ctx, `select `+storagePackageColumns+` from storage_packages
		where server_id = ? order by kind, category, name, version, id`, serverID)
	if err != nil {
		return nil, fmt.Errorf("list storage packages: %w", err)
	}
	out := make([]routing.StoragePackage, 0)
	for rows.Next() {
		p, err := scanStoragePackage(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan storage package: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	routing.SortStoragePackages(out)
	for i := range out {
		if out[i].Files, err = s.storagePackageFiles(ctx, out[i].ID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// SetStoragePackageReady marks the package ready and replaces its file set.
func (s *SQLStore) SetStoragePackageReady(ctx context.Context, id string, c routing.StoragePackageContent) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("set storage package ready tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := s.execOn(ctx, tx, `update storage_packages set state = ?, error = '', entries_json = ?, size_bytes = ?,
		unpacked_bytes = ?, descriptor_json = ?, platform = ?, updated_at = ? where id = ?`,
		routing.StoragePackageReady, c.EntriesJSON, c.SizeBytes, c.UnpackedBytes, c.DescriptorJSON, c.Platform, time.Now().UTC(), id)
	if err != nil {
		return fmt.Errorf("update storage package: %w", err)
	}
	if err := requireAffectedAs(res, routing.ErrStoragePackageNotFound); err != nil {
		return err
	}
	if _, err := s.execOn(ctx, tx, `delete from storage_package_files where package_id = ?`, id); err != nil {
		return fmt.Errorf("clear storage package files: %w", err)
	}
	if err := s.insertStoragePackageFiles(ctx, tx, id, c.Files); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit storage package ready: %w", err)
	}
	return nil
}

// requireAffectedAs is requireAffected with a caller-chosen not-found error.
func requireAffectedAs(result sql.Result, notFound error) error {
	if err := requireAffected(result); err != nil {
		if errors.Is(err, ErrNotFound) {
			return notFound
		}
		return err
	}
	return nil
}

// SetStoragePackageState writes state and error only.
func (s *SQLStore) SetStoragePackageState(ctx context.Context, id, state, errMsg string) error {
	res, err := s.exec(ctx, `update storage_packages set state = ?, error = ?, updated_at = ? where id = ?`,
		state, errMsg, time.Now().UTC(), id)
	if err != nil {
		return fmt.Errorf("set storage package state: %w", err)
	}
	return requireAffectedAs(res, routing.ErrStoragePackageNotFound)
}

// DeleteStoragePackage removes the package; its files cascade.
func (s *SQLStore) DeleteStoragePackage(ctx context.Context, id string) error {
	res, err := s.exec(ctx, `delete from storage_packages where id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete storage package: %w", err)
	}
	return requireAffectedAs(res, routing.ErrStoragePackageNotFound)
}

const storageJobColumns = `id, kind, state, initiated_by, source_server_id, target_server_id, package_id, package_snapshot,
	secret_sealed, error_code, error_message, result_json, bytes_total, created_at, started_at, finished_at, expires_at,
	install_target, script_log, snapshot_digest`

func scanStorageJob(row interface{ Scan(...any) error }) (routing.StorageJob, error) {
	var (
		j                           routing.StorageJob
		started, finished, expiresA sql.NullTime
	)
	if err := row.Scan(&j.ID, &j.Kind, &j.State, &j.InitiatedBy, &j.SourceServerID, &j.TargetServerID, &j.PackageID,
		&j.PackageSnapshot, &j.SecretSealed, &j.ErrorCode, &j.ErrorMessage, &j.ResultJSON, &j.BytesTotal,
		&j.CreatedAt, &started, &finished, &expiresA, &j.InstallTarget, &j.ScriptLog, &j.SnapshotDigest); err != nil {
		return routing.StorageJob{}, err
	}
	j.CreatedAt = j.CreatedAt.UTC()
	for _, c := range []struct {
		n  sql.NullTime
		to **time.Time
	}{{started, &j.StartedAt}, {finished, &j.FinishedAt}, {expiresA, &j.ExpiresAt}} {
		if c.n.Valid {
			t := c.n.Time.UTC()
			*c.to = &t
		}
	}
	return j, nil
}

// CreateStorageJob inserts a job (no foreign keys: history outlives packages
// and servers).
func (s *SQLStore) CreateStorageJob(ctx context.Context, j routing.StorageJob) error {
	if _, err := s.exec(ctx, `insert into storage_jobs (`+storageJobColumns+`)
		values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		j.ID, j.Kind, j.State, j.InitiatedBy, j.SourceServerID, j.TargetServerID, j.PackageID, j.PackageSnapshot,
		j.SecretSealed, j.ErrorCode, j.ErrorMessage, j.ResultJSON, j.BytesTotal, j.CreatedAt, j.StartedAt, j.FinishedAt, j.ExpiresAt,
		routing.StorageJobInstallTarget(j.InstallTarget), j.ScriptLog, j.SnapshotDigest); err != nil {
		if s.dl.isUniqueViolation(err) {
			return ErrConflict
		}
		return fmt.Errorf("insert storage job: %w", err)
	}
	return nil
}

// StorageJob returns the job or ErrStorageJobNotFound.
func (s *SQLStore) StorageJob(ctx context.Context, id string) (routing.StorageJob, error) {
	j, err := scanStorageJob(s.queryRow(ctx, `select `+storageJobColumns+` from storage_jobs where id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return routing.StorageJob{}, routing.ErrStorageJobNotFound
	}
	if err != nil {
		return routing.StorageJob{}, fmt.Errorf("get storage job: %w", err)
	}
	return j, nil
}

func (s *SQLStore) storageJobExists(ctx context.Context, id string) error {
	var one int
	err := s.queryRow(ctx, `select 1 from storage_jobs where id = ?`, id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return routing.ErrStorageJobNotFound
	}
	return err
}

// StartStorageJob moves a queued job to running. The conditional UPDATE makes
// the transition atomic.
func (s *SQLStore) StartStorageJob(ctx context.Context, id string, at time.Time, expiresAt *time.Time) error {
	res, err := s.exec(ctx, `update storage_jobs set state = ?, started_at = ?, expires_at = ?
		where id = ? and state = ?`, routing.StorageJobRunning, at, expiresAt, id, routing.StorageJobQueued)
	if err != nil {
		return fmt.Errorf("start storage job: %w", err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	if err := s.storageJobExists(ctx, id); err != nil {
		return err
	}
	return routing.ErrStorageJobNotQueued
}

// FinishStorageJob moves a non-terminal job to a terminal state exactly once
// and clears its sealed secret.
func (s *SQLStore) FinishStorageJob(ctx context.Context, id, state string, at time.Time, errCode, errMsg, resultJSON string) error {
	return s.FinishStorageCopyJob(ctx, id, routing.StorageJobOutcome{State: state, At: at, ErrorCode: errCode, ErrorMessage: errMsg, ResultJSON: resultJSON})
}

// FinishStorageCopyJob is FinishStorageJob that also writes a copy's script
// log and snapshot digest, in the same conditional UPDATE.
func (s *SQLStore) FinishStorageCopyJob(ctx context.Context, id string, out routing.StorageJobOutcome) error {
	if !routing.IsTerminalStorageJobState(out.State) {
		return fmt.Errorf("finish storage job: %q is not a terminal state", out.State)
	}
	res, err := s.exec(ctx, `update storage_jobs set state = ?, finished_at = ?, error_code = ?, error_message = ?,
		result_json = ?, script_log = ?, snapshot_digest = ?, secret_sealed = '' where id = ? and state in (?, ?)`,
		out.State, out.At, out.ErrorCode, out.ErrorMessage, out.ResultJSON, out.ScriptLog, out.SnapshotDigest, id, routing.StorageJobQueued, routing.StorageJobRunning)
	if err != nil {
		return fmt.Errorf("finish storage job: %w", err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	if err := s.storageJobExists(ctx, id); err != nil {
		return err
	}
	return routing.ErrStorageJobFinished
}

// SetStorageJobSecret replaces the sealed secret of a job.
func (s *SQLStore) SetStorageJobSecret(ctx context.Context, id, sealed string) error {
	res, err := s.exec(ctx, `update storage_jobs set secret_sealed = ? where id = ?`, sealed, id)
	if err != nil {
		return fmt.Errorf("set storage job secret: %w", err)
	}
	return requireAffectedAs(res, routing.ErrStorageJobNotFound)
}

func (s *SQLStore) listStorageJobs(ctx context.Context, q string, args ...any) ([]routing.StorageJob, error) {
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list storage jobs: %w", err)
	}
	defer rows.Close()
	out := make([]routing.StorageJob, 0)
	for rows.Next() {
		j, err := scanStorageJob(rows)
		if err != nil {
			return nil, fmt.Errorf("scan storage job: %w", err)
		}
		out = append(out, j)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// StorageJobsByServer lists jobs where the server is source or target, newest
// first. A non-positive limit means no limit.
func (s *SQLStore) StorageJobsByServer(ctx context.Context, serverID string, active bool, limit int) ([]routing.StorageJob, error) {
	q := `select ` + storageJobColumns + ` from storage_jobs where (source_server_id = ? or target_server_id = ?)`
	args := []any{serverID, serverID}
	if active {
		q += ` and state in (?, ?)`
		args = append(args, routing.StorageJobQueued, routing.StorageJobRunning)
	}
	q += ` order by created_at desc, id desc`
	if limit > 0 {
		q += ` limit ?`
		args = append(args, limit)
	}
	jobs, err := s.listStorageJobs(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	routing.SortStorageJobsNewestFirst(jobs)
	return jobs, nil
}

// StorageJobsBySource lists the jobs whose source is serverID, newest first
// (idx_storage_jobs_source serves the lookup). A non-positive limit means no
// limit; an empty serverID lists nothing (delete_installed has no source).
func (s *SQLStore) StorageJobsBySource(ctx context.Context, serverID string, active bool, limit int) ([]routing.StorageJob, error) {
	if serverID == "" {
		return []routing.StorageJob{}, nil
	}
	q := `select ` + storageJobColumns + ` from storage_jobs where source_server_id = ?`
	args := []any{serverID}
	if active {
		q += ` and state in (?, ?)`
		args = append(args, routing.StorageJobQueued, routing.StorageJobRunning)
	}
	q += ` order by created_at desc, id desc`
	if limit > 0 {
		q += ` limit ?`
		args = append(args, limit)
	}
	jobs, err := s.listStorageJobs(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	routing.SortStorageJobsNewestFirst(jobs)
	return jobs, nil
}

// StorageCopyJobsByTarget lists the copy jobs targeting serverID, newest
// first (idx_storage_jobs_target serves the lookup). A non-positive limit
// means no limit.
func (s *SQLStore) StorageCopyJobsByTarget(ctx context.Context, serverID string, active bool, limit int) ([]routing.StorageJob, error) {
	return s.StorageJobsByTargetKind(ctx, serverID, routing.StorageJobCopy, active, limit)
}

// StorageJobsByTargetKind lists the jobs of the given kind targeting serverID,
// newest first. A non-positive limit means no limit.
func (s *SQLStore) StorageJobsByTargetKind(ctx context.Context, serverID, kind string, active bool, limit int) ([]routing.StorageJob, error) {
	q := `select ` + storageJobColumns + ` from storage_jobs where target_server_id = ? and kind = ?`
	args := []any{serverID, kind}
	if active {
		q += ` and state in (?, ?)`
		args = append(args, routing.StorageJobQueued, routing.StorageJobRunning)
	}
	q += ` order by created_at desc, id desc`
	if limit > 0 {
		q += ` limit ?`
		args = append(args, limit)
	}
	jobs, err := s.listStorageJobs(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	routing.SortStorageJobsNewestFirst(jobs)
	return jobs, nil
}

// ActiveStorageJobs lists every queued or running job, oldest first.
func (s *SQLStore) ActiveStorageJobs(ctx context.Context) ([]routing.StorageJob, error) {
	jobs, err := s.listStorageJobs(ctx, `select `+storageJobColumns+` from storage_jobs where state in (?, ?)
		order by created_at, id`, routing.StorageJobQueued, routing.StorageJobRunning)
	if err != nil {
		return nil, err
	}
	routing.SortStorageJobsOldestFirst(jobs)
	return jobs, nil
}

// StorageCopyJobsFinishedSince lists the copy jobs that started and finished
// at or after since, oldest finish first, selecting only the routing columns
// (the heavy snapshot and result are not read).
func (s *SQLStore) StorageCopyJobsFinishedSince(ctx context.Context, since time.Time) ([]routing.StorageJob, error) {
	rows, err := s.query(ctx, `select id, kind, state, source_server_id, target_server_id, created_at, started_at, finished_at
		from storage_jobs where kind = ? and started_at is not null and finished_at is not null and finished_at >= ?
		order by finished_at, id`, routing.StorageJobCopy, since)
	if err != nil {
		return nil, fmt.Errorf("list finished copy jobs: %w", err)
	}
	defer rows.Close()
	out := make([]routing.StorageJob, 0)
	for rows.Next() {
		var (
			j                 routing.StorageJob
			started, finished sql.NullTime
		)
		if err := rows.Scan(&j.ID, &j.Kind, &j.State, &j.SourceServerID, &j.TargetServerID, &j.CreatedAt, &started, &finished); err != nil {
			return nil, fmt.Errorf("scan finished copy job: %w", err)
		}
		j.CreatedAt = j.CreatedAt.UTC()
		st, fi := started.Time.UTC(), finished.Time.UTC()
		j.StartedAt, j.FinishedAt = &st, &fi
		out = append(out, j)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// UpsertTransferCapabilities writes the non-nil documents of serverID; a nil
// document leaves its column as it is. The mirror columns are nullable: a
// first report without a mirror block stores NULL there, read back empty.
func (s *SQLStore) UpsertTransferCapabilities(ctx context.Context, serverID string, storageJSON, installJSON, mirrorJSON, mirrorClientJSON *string, at time.Time) error {
	var st, in string
	var mi, mc any
	var setSt, setIn, setMi, setMc int64
	if storageJSON != nil {
		st, setSt = *storageJSON, 1
	}
	if installJSON != nil {
		in, setIn = *installJSON, 1
	}
	if mirrorJSON != nil {
		mi, setMi = *mirrorJSON, 1
	}
	if mirrorClientJSON != nil {
		mc, setMc = *mirrorClientJSON, 1
	}
	if _, err := s.exec(ctx, `insert into server_transfer_capabilities (server_id, storage_json, install_json, mirror_json, mirror_client_json, updated_at)
		values (?, ?, ?, ?, ?, ?)
		on conflict (server_id) do update set
			storage_json = case when ? = 1 then excluded.storage_json else server_transfer_capabilities.storage_json end,
			install_json = case when ? = 1 then excluded.install_json else server_transfer_capabilities.install_json end,
			mirror_json = case when ? = 1 then excluded.mirror_json else server_transfer_capabilities.mirror_json end,
			mirror_client_json = case when ? = 1 then excluded.mirror_client_json else server_transfer_capabilities.mirror_client_json end,
			updated_at = excluded.updated_at`,
		serverID, st, in, mi, mc, at, setSt, setIn, setMi, setMc); err != nil {
		if s.dl.isForeignKeyViolation(err) {
			return ErrNotFound
		}
		return fmt.Errorf("upsert transfer capabilities: %w", err)
	}
	return nil
}

// TransferCapabilities returns the stored documents of serverID; ok is false
// when the server never reported any. A NULL mirror column reads back empty.
func (s *SQLStore) TransferCapabilities(ctx context.Context, serverID string) (routing.TransferCapabilities, bool, error) {
	var (
		c      routing.TransferCapabilities
		mi, mc sql.NullString
	)
	err := s.queryRow(ctx, `select server_id, storage_json, install_json, mirror_json, mirror_client_json, updated_at
		from server_transfer_capabilities where server_id = ?`, serverID).Scan(&c.ServerID, &c.StorageJSON, &c.InstallJSON, &mi, &mc, &c.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return routing.TransferCapabilities{}, false, nil
	}
	if err != nil {
		return routing.TransferCapabilities{}, false, fmt.Errorf("get transfer capabilities: %w", err)
	}
	c.MirrorJSON, c.MirrorClientJSON = mi.String, mc.String
	c.UpdatedAt = c.UpdatedAt.UTC()
	return c, true, nil
}
