// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"time"
)

// Bounds of the job list.
const (
	defaultStorageJobLimit = 50
	maxStorageJobLimit     = 500
)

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
// gets its post-cancel state and the source server's document is republished
// (the agent then drops the job). A finished job is ErrStorageJobFinished.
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
	defer s.storage.catalogMu.Unlock()
	if err := s.routes.FinishStorageJob(ctx, job.ID, routing.StorageJobCancelled, s.clock().UTC(), "", "", ""); err != nil {
		return err
	}
	s.forgetUploadChunk(job.ID)
	pkgErr := s.settleCancelledPackage(ctx, job)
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
