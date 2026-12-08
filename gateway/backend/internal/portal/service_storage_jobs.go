// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"time"
)

// StorageErrJobCancelledInstalled marks the package of an upload or import
// the agent finished after the gateway had cancelled it or the sweeper had
// failed it (R31): its files are
// on disk but were never verified or catalogued, so it is removed through the
// agent; a failed removal restores failed with this code.
const StorageErrJobCancelledInstalled = "job.cancelled_installed"

// Bounds of the job list.
const (
	defaultStorageJobLimit = 50
	maxStorageJobLimit     = 500
)

// defaultMaxConcurrentTransfers is the import cap of a storage server whose
// capabilities do not say (the agent's default).
const defaultMaxConcurrentTransfers = 2

// StorageJobDTO is one storage job as the portal shows it. Package is the
// job's package snapshot; Progress is overlaid by the gateway endpoint from
// the live progress registry.
type StorageJobDTO struct {
	ID              string                 `json:"id"`
	Kind            string                 `json:"kind"`
	State           string                 `json:"state"`
	InitiatedBy     string                 `json:"initiated_by"`
	InitiatedByName string                 `json:"initiated_by_name"`
	SourceServerID  string                 `json:"source_server_id"`
	TargetServerID  string                 `json:"target_server_id"`
	PackageID       string                 `json:"package_id"`
	ErrorCode       string                 `json:"error_code"`
	ErrorMessage    string                 `json:"error_message"`
	Package         json.RawMessage        `json:"package"`
	BytesTotal      int64                  `json:"bytes_total"`
	CreatedAt       time.Time              `json:"created_at"`
	StartedAt       *time.Time             `json:"started_at"`
	FinishedAt      *time.Time             `json:"finished_at"`
	Progress        *StorageJobProgressDTO `json:"progress,omitempty"`
}

// StorageJobs lists the jobs whose source or target is serverID, newest
// first (manage gate). limit defaults to 50 and is capped at 500.
func (s *Service) StorageJobs(ctx context.Context, principal auth.Token, serverID string, active bool, limit int) ([]StorageJobDTO, error) {
	if _, err := s.authorizeStorageManage(ctx, principal, serverID); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = defaultStorageJobLimit
	}
	limit = min(limit, maxStorageJobLimit)
	jobs, err := s.routes.StorageJobsByServer(ctx, serverID, active, limit)
	if err != nil {
		return nil, err
	}
	return s.storageJobDTOs(ctx, jobs), nil
}

func (s *Service) storageJobDTOs(ctx context.Context, jobs []routing.StorageJob) []StorageJobDTO {
	ids := make([]string, 0, len(jobs))
	for _, j := range jobs {
		ids = append(ids, j.InitiatedBy)
	}
	names := s.DisplayNames(ctx, ids)
	out := make([]StorageJobDTO, 0, len(jobs))
	for _, j := range jobs {
		dto := StorageJobDTO{
			ID: j.ID, Kind: j.Kind, State: j.State, InitiatedBy: j.InitiatedBy, InitiatedByName: names[j.InitiatedBy],
			SourceServerID: j.SourceServerID, TargetServerID: j.TargetServerID, PackageID: j.PackageID,
			ErrorCode: j.ErrorCode, ErrorMessage: j.ErrorMessage, BytesTotal: j.BytesTotal,
			CreatedAt: j.CreatedAt, StartedAt: j.StartedAt, FinishedAt: j.FinishedAt,
		}
		if json.Valid([]byte(j.PackageSnapshot)) {
			dto.Package = json.RawMessage(j.PackageSnapshot)
		} else {
			dto.Package = json.RawMessage("null")
		}
		out = append(out, dto)
	}
	return out
}

// CancelStorageJob cancels a queued or running job of a server the caller
// manages. An unknown job is indistinguishable from one on a server the caller
// cannot see (ErrServerNotFound). The job is finished as cancelled, the package
// gets its post-cancel state, the server's queued jobs are released and the
// source server's document is republished (the agent then drops the job). A
// finished job is ErrStorageJobFinished.
func (s *Service) CancelStorageJob(ctx context.Context, principal auth.Token, jobID string) error {
	job, err := s.routes.StorageJob(ctx, jobID)
	if errors.Is(err, routing.ErrStorageJobNotFound) {
		return ErrServerNotFound
	}
	if err != nil {
		return err
	}
	if _, err := s.authorizeStorageManage(ctx, principal, job.SourceServerID); err != nil {
		return err
	}
	if routing.IsTerminalStorageJobState(job.State) {
		return routing.ErrStorageJobFinished
	}
	s.storage.catalogMu.Lock()
	if err := s.routes.FinishStorageJob(ctx, job.ID, routing.StorageJobCancelled, s.clock().UTC(), "", "", ""); err != nil {
		s.storage.catalogMu.Unlock()
		return err
	}
	s.forgetUploadChunk(job.ID)
	pkgErr := s.settleCancelledPackage(ctx, job)
	s.storage.catalogMu.Unlock()
	// A cancelled import frees a slot for a queued one.
	if err := s.releaseQueuedStorageJobs(context.WithoutCancel(ctx), job.SourceServerID); err != nil {
		slog.Warn("storage cancel: releasing queued jobs failed", "server_id", job.SourceServerID, "err", err)
	}
	s.transferDocumentChanged(job.SourceServerID)
	return pkgErr
}

// settleCancelledPackage gives the package of a cancelled job its state: an
// ingesting package (upload, import) fails with job.cancelled, a deleting one
// returns to the state its delete job recorded. Call with catalogMu held.
func (s *Service) settleCancelledPackage(ctx context.Context, job routing.StorageJob) error {
	switch job.Kind {
	case routing.StorageJobStorageDelete:
		return s.settleDeletePackage(ctx, job, false)
	case routing.StorageJobUpload, routing.StorageJobHFImport:
		pkg, err := s.routes.StoragePackage(ctx, job.PackageID)
		if errors.Is(err, routing.ErrStoragePackageNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if pkg.State != routing.StoragePackageIngesting {
			return nil
		}
		return s.routes.SetStoragePackageState(ctx, pkg.ID, routing.StoragePackageFailed, StorageErrJobCancelled)
	}
	return nil
}

// lateIngestDone reports whether jr is a done report for an upload or import
// of serverID that the gateway already finished itself while the agent may
// still have been working (R31): cancelled, or failed by the sweeper
// (job.agent_silent, upload.expired).
func lateIngestDone(job routing.StorageJob, serverID string, jr AgentTransferJobReport) bool {
	return jr.Phase == transferPhaseDone && StorageJobReportedBy(job, serverID) && lateIngestState(job)
}

// lateIngestState reports whether job is an upload or import the gateway
// finished itself while its agent may still have been working: cancelled, or
// failed by the sweeper (job.agent_silent, upload.expired).
func lateIngestState(job routing.StorageJob) bool {
	if job.Kind != routing.StorageJobUpload && job.Kind != routing.StorageJobHFImport {
		return false
	}
	switch job.State {
	case routing.StorageJobCancelled:
		return true
	case routing.StorageJobFailed:
		return job.ErrorCode == StorageErrAgentSilent || job.ErrorCode == StorageErrUploadExpired
	}
	return false
}

// lateIngestDeleteJobID is the id of the storage_delete job R31 creates for a
// cancelled or sweeper-failed ingest job: derived from the ingest job's id,
// so the store's primary key makes the delete happen once per job however
// often the agent repeats its done report, also across gateway restarts. (It
// would hold across replicas too, but the storage state as a whole assumes a
// single gateway process, see storageRuntime.)
func lateIngestDeleteJobID(ingestJobID string) string {
	sum := sha256.Sum256([]byte("storage_delete/late_ingest/" + ingestJobID))
	return "sjb_" + hex.EncodeToString(sum[:16])
}

// removeLateIngest handles a done report for an upload or import the gateway
// already cancelled or the sweeper already failed (R31): the agent installed the files and wrote its
// manifest anyway, so they must not stay on disk without a catalog entry. A
// storage_delete job for the package id is created first (R28), once per
// ingest job (lateIngestDeleteJobID); then a package that is still failed or
// ingesting becomes deleting with job.cancelled_installed, so it cannot be
// removed or replaced behind the agent's back. A package already gone gets
// the delete too (the agent's delete is idempotent; the outcome finds no
// row). The document is pushed after catalogMu is released.
func (s *Service) removeLateIngest(ctx context.Context, job routing.StorageJob) error {
	s.storage.catalogMu.Lock()
	created, err := s.removeLateIngestLocked(ctx, job)
	s.storage.catalogMu.Unlock()
	if created {
		s.transferDocumentChanged(job.SourceServerID)
	}
	return err
}

func (s *Service) removeLateIngestLocked(ctx context.Context, job routing.StorageJob) (bool, error) {
	delID := lateIngestDeleteJobID(job.ID)
	if del, err := s.routes.StorageJob(ctx, delID); err == nil {
		// A repeat: the delete exists. Retry only a mark that failed after
		// the delete was created, while that delete still runs.
		return false, s.retryLateIngestMarkLocked(ctx, del)
	} else if !errors.Is(err, routing.ErrStorageJobNotFound) {
		return false, err
	}
	pkg, err := s.routes.StoragePackage(ctx, job.PackageID)
	found := err == nil
	if err != nil && !errors.Is(err, routing.ErrStoragePackageNotFound) {
		return false, err
	}
	var snap StorageJobSnapshot
	bytesTotal := job.BytesTotal
	if found {
		snap, bytesTotal = storageDeleteSnapshot(pkg), pkg.SizeBytes
	} else if parsed, ok := parseStorageSnapshot(job); ok {
		snap = parsed
	} else {
		snap = StorageJobSnapshot{ID: job.PackageID, Files: []StorageSnapshotFile{}}
	}
	snap.PreviousState = routing.StoragePackageFailed
	raw, err := json.Marshal(snap)
	if err != nil {
		return false, err
	}
	now := s.clock().UTC()
	del := routing.StorageJob{
		ID: delID, Kind: routing.StorageJobStorageDelete, State: routing.StorageJobRunning,
		InitiatedBy: job.InitiatedBy, SourceServerID: job.SourceServerID, PackageID: job.PackageID,
		PackageSnapshot: string(raw), BytesTotal: bytesTotal, CreatedAt: now, StartedAt: &now,
	}
	if err := s.routes.CreateStorageJob(ctx, del); err != nil {
		if errors.Is(err, store.ErrConflict) {
			return false, nil // another gateway created it
		}
		return false, err
	}
	slog.Info("storage: removing an ingest the agent finished after its cancel", "job_id", job.ID, "delete_job_id", delID, "package_id", job.PackageID)
	if found && (pkg.State == routing.StoragePackageFailed || pkg.State == routing.StoragePackageIngesting) {
		if err := s.routes.SetStoragePackageState(ctx, pkg.ID, routing.StoragePackageDeleting, StorageErrJobCancelledInstalled); err != nil {
			// The delete stays running: its done outcome removes the row, and
			// its active job keeps the package from being removed or replaced
			// meanwhile.
			return true, err
		}
	}
	return true, nil
}

// retryLateIngestMarkLocked marks the package of an R31 delete deleting when
// an earlier mark failed: the delete still runs and the package is still
// failed or ingesting with a code that allows removing it without the agent.
// Without the mark, a failed delete would leave it so (settleDeletePackage
// only restores a deleting package). Call with catalogMu held.
func (s *Service) retryLateIngestMarkLocked(ctx context.Context, del routing.StorageJob) error {
	if routing.IsTerminalStorageJobState(del.State) {
		return nil
	}
	pkg, err := s.routes.StoragePackage(ctx, del.PackageID)
	if errors.Is(err, routing.ErrStoragePackageNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if (pkg.State != routing.StoragePackageFailed && pkg.State != routing.StoragePackageIngesting) || storageErrFilesOnDisk(pkg.Error) {
		return nil
	}
	return s.routes.SetStoragePackageState(ctx, pkg.ID, routing.StoragePackageDeleting, StorageErrJobCancelledInstalled)
}

// storageImportCap is the server's concurrent import cap: its reported
// max_concurrent_transfers, defaultMaxConcurrentTransfers when unknown.
func (s *Service) storageImportCap(ctx context.Context, serverID string) (int, error) {
	caps, ok, err := s.routes.TransferCapabilities(ctx, serverID)
	if err != nil {
		return 0, err
	}
	if !ok || caps.StorageJSON == "" {
		return defaultMaxConcurrentTransfers, nil
	}
	var raw StorageCaps
	if json.Unmarshal([]byte(caps.StorageJSON), &raw) != nil || raw.MaxConcurrentTransfers <= 0 {
		return defaultMaxConcurrentTransfers, nil
	}
	return raw.MaxConcurrentTransfers, nil
}

// releaseQueuedStorageJobs starts serverID's queued agent-driven jobs, oldest
// first, while its running Hugging Face imports are below the server's cap
// (storageImportCap). Uploads never count and never queue; deletes are
// created running. It runs on every outcome, on job creation, after a cancel
// and in the sweeper. Starting happens under catalogMu with the store's
// conditional queued -> running transition, so two concurrent releases never
// start a job twice nor exceed the cap (within one gateway process, see
// storageRuntime); the document is pushed after the lock is released when
// anything started.
func (s *Service) releaseQueuedStorageJobs(ctx context.Context, serverID string) error {
	s.storage.catalogMu.Lock()
	started, err := s.startQueuedStorageJobsLocked(ctx, serverID)
	s.storage.catalogMu.Unlock()
	if started {
		s.transferDocumentChanged(serverID)
	}
	return err
}

func (s *Service) startQueuedStorageJobsLocked(ctx context.Context, serverID string) (bool, error) {
	jobs, err := s.routes.ActiveStorageJobs(ctx)
	if err != nil {
		return false, err
	}
	running := 0
	var queued []routing.StorageJob
	for _, j := range jobs {
		if j.SourceServerID != serverID || j.Kind != routing.StorageJobHFImport {
			continue
		}
		switch j.State {
		case routing.StorageJobRunning:
			running++
		case routing.StorageJobQueued:
			queued = append(queued, j)
		}
	}
	if len(queued) == 0 {
		return false, nil
	}
	limit, err := s.storageImportCap(ctx, serverID)
	if err != nil {
		return false, err
	}
	started := false
	for _, j := range queued { // ActiveStorageJobs is oldest first
		if running >= limit {
			break
		}
		err := s.routes.StartStorageJob(ctx, j.ID, s.clock().UTC(), nil)
		if errors.Is(err, routing.ErrStorageJobNotQueued) || errors.Is(err, routing.ErrStorageJobNotFound) {
			continue // cancelled or started meanwhile
		}
		if err != nil {
			return started, err
		}
		running++
		started = true
	}
	return started, nil
}

// releaseAllQueuedStorageJobs runs releaseQueuedStorageJobs for every server
// with a queued job (the sweeper's pass).
func (s *Service) releaseAllQueuedStorageJobs(ctx context.Context, jobs []routing.StorageJob) {
	seen := map[string]struct{}{}
	for _, j := range jobs {
		if j.State != routing.StorageJobQueued {
			continue
		}
		if _, ok := seen[j.SourceServerID]; ok {
			continue
		}
		seen[j.SourceServerID] = struct{}{}
		if err := s.releaseQueuedStorageJobs(ctx, j.SourceServerID); err != nil {
			slog.Error("storage sweep: releasing queued jobs failed", "server_id", j.SourceServerID, "err", err)
		}
	}
}
