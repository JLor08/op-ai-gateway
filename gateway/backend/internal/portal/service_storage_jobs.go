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
	"slices"
	"time"
)

// StorageErrJobCancelledInstalled marks the package of an upload or import
// the agent finished after the gateway had cancelled it or the sweeper had
// failed it (a late done): its files are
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
// the live progress registry. InstallTarget is a copy's target (native or
// wsl:<distro>). ScriptLog is a scripted copy's output tail, set only for a
// caller who manages the copy's target server (withScriptLogs): it is free
// text from that server.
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
	InstallTarget   string                 `json:"install_target,omitempty"`
	ScriptLog       string                 `json:"script_log,omitempty"`
	Progress        *StorageJobProgressDTO `json:"progress,omitempty"`
}

// StorageJobs lists the storage-side jobs of serverID, newest first (manage
// gate): its uploads, imports and package deletes, and the copies it serves as
// the source. limit defaults to 50 and is capped at 500.
//
// Jobs that only TARGET serverID are AI-side operations of a dual-role server
// and are left out: a copy onto it from another storage server (whose catalog
// the caller may not see) is listed, reduced where needed, by
// ServerStorageJobs behind the AI gate; a delete_installed job is shown through
// InstalledPackages. Listing them here would hand a storage-side manager the
// hidden source's id, files, hashes and Hugging Face origin.
func (s *Service) StorageJobs(ctx context.Context, principal auth.Token, serverID string, active bool, limit int) ([]StorageJobDTO, error) {
	if _, err := s.authorizeStorageManage(ctx, principal, serverID); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = defaultStorageJobLimit
	}
	limit = min(limit, maxStorageJobLimit)
	// By source in the store, so the limit counts only listed jobs: an upload
	// or import has the storage server as its source, delete_installed has
	// none (see above).
	jobs, err := s.routes.StorageJobsBySource(ctx, serverID, active, limit)
	if err != nil {
		return nil, err
	}
	dtos := s.storageJobDTOs(ctx, jobs)
	if err := s.withScriptLogs(ctx, principal, dtos, jobs); err != nil {
		return nil, err
	}
	return dtos, nil
}

// withScriptLogs sets the script log of each copy in dtos (built from jobs,
// in the same order) whose target server the caller manages
// (authorizeServer); the other jobs keep none.
func (s *Service) withScriptLogs(ctx context.Context, principal auth.Token, dtos []StorageJobDTO, jobs []routing.StorageJob) error {
	manages := map[string]bool{}
	for i, j := range jobs {
		if j.Kind != routing.StorageJobCopy || j.ScriptLog == "" {
			continue
		}
		ok, known := manages[j.TargetServerID]
		if !known {
			_, err := s.authorizeServer(ctx, principal, j.TargetServerID)
			switch {
			case err == nil:
				ok = true
			case errors.Is(err, ErrServerNotFound):
			default:
				return err
			}
			manages[j.TargetServerID] = ok
		}
		if ok {
			dtos[i].ScriptLog = j.ScriptLog
		}
	}
	return nil
}

// ServerStorageJobs lists the copy jobs that target serverID, newest first
// (authorizeServer: the AI server's own view, so anyone who can see the server
// sees the copies onto it). limit defaults to 50 and is capped at 500.
//
// The caller manages the target, not necessarily the source: a job whose
// source storage server the caller cannot see in the catalog is reduced
// to what the target side may know. Its source_server_id, package_id and
// error_message are blank and its package snapshot keeps only kind, category,
// name and version; the files,
// hashes, Hugging Face origin and archive manifest stay storage-side data.
//
// delete_installed jobs are deliberately NOT listed here: this list is the
// copy history of the target (and the reduction is about a copy's source,
// which a delete has none of). A delete is shown beside its package by
// InstalledPackages (the running one, or the newest that failed, with its
// error code).
func (s *Service) ServerStorageJobs(ctx context.Context, principal auth.Token, serverID string, active bool, limit int) ([]StorageJobDTO, error) {
	if _, err := s.authorizeServer(ctx, principal, serverID); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = defaultStorageJobLimit
	}
	limit = min(limit, maxStorageJobLimit)
	jobs, err := s.routes.StorageCopyJobsByTarget(ctx, serverID, active, limit)
	if err != nil {
		return nil, err
	}
	dtos := s.storageJobDTOs(ctx, jobs)
	// The caller manages the target (authorizeServer above): every copy
	// shows its script log.
	for i, j := range jobs {
		dtos[i].ScriptLog = j.ScriptLog
	}
	sees := map[string]bool{}
	for i := range dtos {
		src := dtos[i].SourceServerID
		visible, known := sees[src]
		if !known {
			_, _, err := s.authorizeStorageCatalog(ctx, principal, src)
			switch {
			case err == nil:
				visible = true
			case errors.Is(err, ErrServerNotFound):
			default:
				return nil, err
			}
			sees[src] = visible
		}
		if !visible {
			dtos[i] = reduceServerScopeJob(dtos[i])
		}
	}
	return dtos, nil
}

// reduceServerScopeJob blanks the source server, the source's catalog package
// id and the free-text error message (it may name a source address or path;
// error_code stays) and cuts the package snapshot down to its identity.
func reduceServerScopeJob(dto StorageJobDTO) StorageJobDTO {
	dto.SourceServerID = ""
	dto.PackageID = ""
	dto.ErrorMessage = ""
	var snap StorageJobSnapshot
	if err := json.Unmarshal(dto.Package, &snap); err != nil {
		dto.Package = json.RawMessage("null")
		return dto
	}
	reduced, err := json.Marshal(struct {
		Kind     string `json:"kind"`
		Category string `json:"category,omitempty"`
		Name     string `json:"name"`
		Version  string `json:"version,omitempty"`
	}{snap.Kind, snap.Category, snap.Name, snap.Version})
	if err != nil {
		dto.Package = json.RawMessage("null")
		return dto
	}
	dto.Package = reduced
	return dto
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
		if j.Kind == routing.StorageJobCopy {
			dto.InstallTarget = routing.StorageJobInstallTarget(j.InstallTarget)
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
	switch job.Kind {
	case routing.StorageJobCopy:
		err = s.authorizeCopyCancel(ctx, principal, job)
	case routing.StorageJobInstalledDelete:
		// No source: whoever manages the target may cancel.
		_, err = s.authorizeServer(ctx, principal, job.TargetServerID)
	default:
		_, err = s.authorizeStorageManage(ctx, principal, job.SourceServerID)
	}
	if err != nil {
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
	// A cancelled import or copy frees a slot for a queued one.
	for _, id := range jobServerIDs(job) {
		if err := s.releaseQueuedStorageJobs(context.WithoutCancel(ctx), id); err != nil {
			slog.Warn("storage cancel: releasing queued jobs failed", "server_id", id, "err", err)
		}
		s.transferDocumentChanged(id)
	}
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
// still have been working (a late done): cancelled, or failed by the sweeper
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

// lateIngestDeleteJobID is the id of the storage_delete job removeLateIngest creates for a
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
// already cancelled or the sweeper already failed (a late done): the agent installed the files and wrote its
// manifest anyway, so they must not stay on disk without a catalog entry. A
// storage_delete job for the package id is created first (job first), once per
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

// lateIngestDeleteSnapshot is the snapshot and byte total of the delete job
// that removes a late ingest: from the package row when it exists, else from
// the ingest job's own snapshot, else an empty one.
func lateIngestDeleteSnapshot(job routing.StorageJob, pkg routing.StoragePackage, found bool) (StorageJobSnapshot, int64) {
	if found {
		return storageDeleteSnapshot(pkg), pkg.SizeBytes
	}
	if parsed, ok := parseStorageSnapshot(job); ok {
		return parsed, job.BytesTotal
	}
	return StorageJobSnapshot{ID: job.PackageID, Files: []StorageSnapshotFile{}}, job.BytesTotal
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
	snap, bytesTotal := lateIngestDeleteSnapshot(job, pkg, found)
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

// retryLateIngestMarkLocked marks the package of a late-done delete deleting when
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

// storageInstallCap is the server's concurrent copy-target cap: the
// max_concurrent_transfers of its install capabilities,
// defaultMaxConcurrentTransfers when unknown.
func (s *Service) storageInstallCap(ctx context.Context, serverID string) (int, error) {
	caps, ok, err := s.routes.TransferCapabilities(ctx, serverID)
	if err != nil {
		return 0, err
	}
	if !ok || caps.InstallJSON == "" {
		return defaultMaxConcurrentTransfers, nil
	}
	var raw InstallCaps
	if json.Unmarshal([]byte(caps.InstallJSON), &raw) != nil || raw.MaxConcurrentTransfers <= 0 {
		return defaultMaxConcurrentTransfers, nil
	}
	return raw.MaxConcurrentTransfers, nil
}

// jobServerIDs lists the distinct servers a job involves: its source and, for
// a copy, its target. A delete_installed job has no source, so only its
// target is listed -- which also keeps the sweeper's job.server_deleted rule
// from looking up an empty server id.
func jobServerIDs(job routing.StorageJob) []string {
	var ids []string
	if job.SourceServerID != "" {
		ids = append(ids, job.SourceServerID)
	}
	if job.TargetServerID != "" && job.TargetServerID != job.SourceServerID {
		ids = append(ids, job.TargetServerID)
	}
	return ids
}

// releaseQueuedStorageJobs starts the queued agent-driven jobs that involve
// serverID, oldest first. A Hugging Face import counts against its source's
// cap (storageImportCap) together with the running copies it serves; a copy
// starts only while its source is below that cap AND its target's running
// copies are below the target's install cap (storageInstallCap). Uploads
// never count and never queue; deletes are created running. It runs on every
// outcome, on job creation, after a cancel and in the sweeper. Starting
// happens under catalogMu with the store's conditional queued -> running
// transition, so two concurrent releases never start a job twice nor exceed a
// cap (within one gateway process, see storageRuntime); the documents of
// every server a started job involves are pushed after the lock is released.
func (s *Service) releaseQueuedStorageJobs(ctx context.Context, serverID string) error {
	s.storage.catalogMu.Lock()
	touched, err := s.startQueuedStorageJobsLocked(ctx, serverID)
	s.storage.catalogMu.Unlock()
	for _, id := range touched {
		s.transferDocumentChanged(id)
	}
	return err
}

func (s *Service) startQueuedStorageJobsLocked(ctx context.Context, serverID string) ([]string, error) {
	jobs, err := s.routes.ActiveStorageJobs(ctx)
	if err != nil {
		return nil, err
	}
	st := &storageStartState{srcCaps: map[string]int{}, tgtCaps: map[string]int{}}
	var queued []routing.StorageJob
	st.srcRunning, st.tgtRunning, queued = tallyActiveStorageJobs(jobs, serverID)
	var touched []string
	for _, j := range queued { // ActiveStorageJobs is oldest first
		started, err := s.startQueuedStorageJob(ctx, j, st)
		if err != nil {
			return touched, err
		}
		if !started {
			continue
		}
		for _, id := range jobServerIDs(j) {
			if !slices.Contains(touched, id) {
				touched = append(touched, id)
			}
		}
	}
	return touched, nil
}

// storageStartState is the running tally and the cached caps one release pass
// starts jobs against.
type storageStartState struct {
	srcRunning map[string]int // running imports + copies by source
	tgtRunning map[string]int // running copies by target
	srcCaps    map[string]int
	tgtCaps    map[string]int
}

// tallyActiveStorageJobs counts the running imports and copies by source and
// the running copies by target, and lists the queued imports and copies that
// involve serverID (as its source, or for a copy its target).
func tallyActiveStorageJobs(jobs []routing.StorageJob, serverID string) (srcRunning, tgtRunning map[string]int, queued []routing.StorageJob) {
	srcRunning, tgtRunning = map[string]int{}, map[string]int{}
	for _, j := range jobs {
		if j.Kind != routing.StorageJobHFImport && j.Kind != routing.StorageJobCopy {
			continue
		}
		switch j.State {
		case routing.StorageJobRunning:
			srcRunning[j.SourceServerID]++
			if j.Kind == routing.StorageJobCopy {
				tgtRunning[j.TargetServerID]++
			}
		case routing.StorageJobQueued:
			if queuedJobInvolves(j, serverID) {
				queued = append(queued, j)
			}
		}
	}
	return srcRunning, tgtRunning, queued
}

// queuedJobInvolves reports whether serverID is the job's source or, for a
// copy, its target.
func queuedJobInvolves(j routing.StorageJob, serverID string) bool {
	return j.SourceServerID == serverID || (j.Kind == routing.StorageJobCopy && j.TargetServerID == serverID)
}

// cachedStorageCap reads a server's cap once per pass.
func cachedStorageCap(ctx context.Context, cache map[string]int, id string, read func(context.Context, string) (int, error)) (int, error) {
	if v, ok := cache[id]; ok {
		return v, nil
	}
	v, err := read(ctx, id)
	if err != nil {
		return 0, err
	}
	cache[id] = v
	return v, nil
}

// startQueuedStorageJob starts one queued job when its source (and, for a
// copy, its target) is below its cap, and counts it as running. A job
// cancelled or started meanwhile is skipped (not started, no error).
func (s *Service) startQueuedStorageJob(ctx context.Context, j routing.StorageJob, st *storageStartState) (bool, error) {
	srcLimit, err := cachedStorageCap(ctx, st.srcCaps, j.SourceServerID, s.storageImportCap)
	if err != nil {
		return false, err
	}
	if st.srcRunning[j.SourceServerID] >= srcLimit {
		return false, nil
	}
	var expiresAt *time.Time
	now := s.clock().UTC()
	if j.Kind == routing.StorageJobCopy {
		tgtLimit, err := cachedStorageCap(ctx, st.tgtCaps, j.TargetServerID, s.storageInstallCap)
		if err != nil {
			return false, err
		}
		if st.tgtRunning[j.TargetServerID] >= tgtLimit {
			return false, nil
		}
		exp := now.Add(CopyGrantTTL)
		expiresAt = &exp
	}
	err = s.routes.StartStorageJob(ctx, j.ID, now, expiresAt)
	if errors.Is(err, routing.ErrStorageJobNotQueued) || errors.Is(err, routing.ErrStorageJobNotFound) {
		return false, nil // cancelled or started meanwhile
	}
	if err != nil {
		return false, err
	}
	st.srcRunning[j.SourceServerID]++
	if j.Kind == routing.StorageJobCopy {
		st.tgtRunning[j.TargetServerID]++
	}
	return true, nil
}

// releaseAllQueuedStorageJobs runs releaseQueuedStorageJobs for every server
// with a queued job, as its source or (a copy) its target (the sweeper's
// pass).
func (s *Service) releaseAllQueuedStorageJobs(ctx context.Context, jobs []routing.StorageJob) {
	seen := map[string]struct{}{}
	for _, j := range jobs {
		if j.State != routing.StorageJobQueued {
			continue
		}
		for _, id := range jobServerIDs(j) {
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			if err := s.releaseQueuedStorageJobs(ctx, id); err != nil {
				slog.Error("storage sweep: releasing queued jobs failed", "server_id", id, "err", err)
			}
		}
	}
}
