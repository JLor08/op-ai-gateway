// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"time"
)

var (
	// ErrStorageManageForbidden is a viewer attempting a manage action on a
	// storage server they may see.
	ErrStorageManageForbidden = errors.New("storage.manage_forbidden")
	// ErrStoragePackageBusy is a delete of a package that is being ingested or
	// is already being deleted.
	ErrStoragePackageBusy = errors.New("storage.package_busy")
)

// Error codes the gateway records on a package it fails itself.
const (
	// StorageErrJobCancelled marks an ingesting package whose job was cancelled.
	StorageErrJobCancelled = "job.cancelled"
	// storageErrFilesMissing marks a package whose files left the storage disk.
	storageErrFilesMissing = "package.files_missing"
)

// StoragePackageFileDTO is one file of a catalog package.
type StoragePackageFileDTO struct {
	RelPath   string `json:"rel_path"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256,omitempty"`
}

// StoragePackageDTO is one catalog entry as the portal shows it.
type StoragePackageDTO struct {
	ID            string                  `json:"id"`
	Kind          string                  `json:"kind"`
	Category      string                  `json:"category"`
	Name          string                  `json:"name"`
	Version       string                  `json:"version"`
	ArchiveFormat string                  `json:"archive_format"`
	Source        string                  `json:"source"`
	HFRepo        string                  `json:"hf_repo"`
	HFRevision    string                  `json:"hf_revision"`
	State         string                  `json:"state"`
	Error         string                  `json:"error"`
	SizeBytes     int64                   `json:"size_bytes"`
	UnpackedBytes int64                   `json:"unpacked_bytes"`
	Files         []StoragePackageFileDTO `json:"files"`
	EntryCount    int                     `json:"entry_count"`
	CreatedAt     time.Time               `json:"created_at"`
}

// StorageCatalogDTO is a storage server's catalog and its live status.
type StorageCatalogDTO struct {
	Packages  []StoragePackageDTO   `json:"packages"`
	CanManage bool                  `json:"can_manage"`
	Status    StorageAgentStatusDTO `json:"status"`
}

// authorizeStorageCatalog admits a caller who may see the storage server: it
// carries the storage role and is in StorageVisibleServerIDs (managed, or
// reached through a storage-access provision). Anything else is
// ErrServerNotFound. canManage is the storage side of the caller's rights.
func (s *Service) authorizeStorageCatalog(ctx context.Context, principal auth.Token, serverID string) (routing.AIServer, bool, error) {
	if srv, err := s.authorizeStorageServer(ctx, principal, serverID); err == nil {
		return srv, true, nil
	} else if !errors.Is(err, ErrServerNotFound) {
		return routing.AIServer{}, false, err
	}
	srv, err := s.routes.AIServerByID(ctx, serverID)
	if err != nil || !srv.HasRole(routing.ServerRoleStorage) {
		return routing.AIServer{}, false, ErrServerNotFound
	}
	visible, err := s.StorageVisibleServerIDs(ctx, principal)
	if err != nil {
		return routing.AIServer{}, false, err
	}
	if !visible[serverID] {
		return routing.AIServer{}, false, ErrServerNotFound
	}
	return srv, false, nil
}

// authorizeStorageManage is the manage gate: ErrServerNotFound for what the
// caller cannot see, ErrStorageManageForbidden for a viewer.
func (s *Service) authorizeStorageManage(ctx context.Context, principal auth.Token, serverID string) (routing.AIServer, error) {
	srv, canManage, err := s.authorizeStorageCatalog(ctx, principal, serverID)
	if err != nil {
		return routing.AIServer{}, err
	}
	if !canManage {
		return routing.AIServer{}, ErrStorageManageForbidden
	}
	return srv, nil
}

// StorageCatalog returns the server's packages and status. A viewer gets the
// same catalog; HFTokenConfigured is a manager's knowledge only.
func (s *Service) StorageCatalog(ctx context.Context, principal auth.Token, serverID string) (StorageCatalogDTO, error) {
	srv, canManage, err := s.authorizeStorageCatalog(ctx, principal, serverID)
	if err != nil {
		return StorageCatalogDTO{}, err
	}
	pkgs, err := s.routes.StoragePackagesByServer(ctx, srv.ID)
	if err != nil {
		return StorageCatalogDTO{}, err
	}
	routing.SortStoragePackages(pkgs)
	out := StorageCatalogDTO{Packages: make([]StoragePackageDTO, 0, len(pkgs)), CanManage: canManage, Status: s.storageStatus(ctx, srv)}
	if !canManage {
		out.Status.HFTokenConfigured = false
	}
	for _, p := range pkgs {
		out.Packages = append(out.Packages, storagePackageDTO(p))
	}
	return out, nil
}

func storagePackageDTO(p routing.StoragePackage) StoragePackageDTO {
	dto := StoragePackageDTO{
		ID: p.ID, Kind: p.Kind, Category: p.Category, Name: p.Name, Version: p.Version,
		ArchiveFormat: p.ArchiveFormat, Source: p.Source, HFRepo: p.HFRepo, HFRevision: p.HFRevision,
		State: p.State, Error: p.Error, SizeBytes: p.SizeBytes, UnpackedBytes: p.UnpackedBytes,
		Files: make([]StoragePackageFileDTO, 0, len(p.Files)), CreatedAt: p.CreatedAt,
	}
	for _, f := range p.Files {
		dto.Files = append(dto.Files, StoragePackageFileDTO{RelPath: f.RelPath, SizeBytes: f.Size, SHA256: f.SHA256})
	}
	if p.EntriesJSON != "" {
		var entries []json.RawMessage
		if json.Unmarshal([]byte(p.EntriesJSON), &entries) == nil {
			dto.EntryCount = len(entries)
		}
	}
	return dto
}

// DeleteStoragePackage removes a package from a storage server. A failed
// package has nothing on disk and is removed at once; a ready or missing one
// becomes deleting and a storage_delete job asks the agent to remove it. The
// job's snapshot is the package as it was, plus the state to return to.
func (s *Service) DeleteStoragePackage(ctx context.Context, principal auth.Token, serverID, packageID string) (StorageJobDTO, error) {
	srv, err := s.authorizeStorageManage(ctx, principal, serverID)
	if err != nil {
		return StorageJobDTO{}, err
	}
	s.storage.catalogMu.Lock()
	defer s.storage.catalogMu.Unlock()
	pkg, err := s.routes.StoragePackage(ctx, packageID)
	if err != nil {
		return StorageJobDTO{}, err
	}
	if pkg.ServerID != srv.ID {
		return StorageJobDTO{}, routing.ErrStoragePackageNotFound
	}
	switch pkg.State {
	case routing.StoragePackageReady, routing.StoragePackageMissing, routing.StoragePackageFailed:
	default:
		return StorageJobDTO{}, ErrStoragePackageBusy
	}
	now := s.clock().UTC()
	snap := storageDeleteSnapshot(pkg)
	raw, err := json.Marshal(snap)
	if err != nil {
		return StorageJobDTO{}, err
	}
	job := routing.StorageJob{
		ID: "sjb_" + compactRandomHex(16), Kind: routing.StorageJobStorageDelete, State: routing.StorageJobRunning,
		InitiatedBy: principal.UserID, SourceServerID: srv.ID, PackageID: pkg.ID,
		PackageSnapshot: string(raw), BytesTotal: pkg.SizeBytes, CreatedAt: now, StartedAt: &now,
	}
	if pkg.State == routing.StoragePackageFailed {
		// Nothing on disk: remove the row now and keep a finished job as the
		// audit trail.
		job.State, job.FinishedAt = routing.StorageJobDone, &now
		if err := s.routes.DeleteStoragePackage(ctx, pkg.ID); err != nil {
			return StorageJobDTO{}, err
		}
		if err := s.routes.CreateStorageJob(ctx, job); err != nil {
			return StorageJobDTO{}, err
		}
		return s.storageJobDTOs(ctx, []routing.StorageJob{job})[0], nil
	}
	if err := s.routes.SetStoragePackageState(ctx, pkg.ID, routing.StoragePackageDeleting, ""); err != nil {
		return StorageJobDTO{}, err
	}
	if err := s.routes.CreateStorageJob(ctx, job); err != nil {
		if rerr := s.routes.SetStoragePackageState(ctx, pkg.ID, pkg.State, pkg.Error); rerr != nil {
			slog.Error("storage delete: restoring package state failed", "package_id", pkg.ID, "err", rerr)
		}
		return StorageJobDTO{}, err
	}
	s.transferDocumentChanged(srv.ID)
	return s.storageJobDTOs(ctx, []routing.StorageJob{job})[0], nil
}

func storageDeleteSnapshot(pkg routing.StoragePackage) StorageJobSnapshot {
	snap := StorageJobSnapshot{
		ID: pkg.ID, Kind: pkg.Kind, Category: pkg.Category, Name: pkg.Name, Version: pkg.Version,
		ArchiveFormat: pkg.ArchiveFormat, Files: make([]StorageSnapshotFile, 0, len(pkg.Files)),
		HFRepo: pkg.HFRepo, HFCommit: pkg.HFRevision, PreviousState: pkg.State,
	}
	for _, f := range pkg.Files {
		snap.Files = append(snap.Files, StorageSnapshotFile{RelPath: f.RelPath, Size: f.Size, SHA256: f.SHA256})
	}
	return snap
}

// recordStorageDeleteOutcome settles a delete job. The package is changed
// first (both changes are idempotent, so a retry after a failure is safe),
// then the job is finished: done removes the row (an unknown package is
// already gone), anything else returns the package to the state it had.
func (s *Service) recordStorageDeleteOutcome(ctx context.Context, job routing.StorageJob, out storageOutcome) error {
	s.storage.catalogMu.Lock()
	err := s.settleDeletePackage(ctx, job, out.State == routing.StorageJobDone)
	s.storage.catalogMu.Unlock()
	if err != nil {
		return err
	}
	return s.finishStorageJob(ctx, job, out)
}

func (s *Service) settleDeletePackage(ctx context.Context, job routing.StorageJob, deleted bool) error {
	if deleted {
		if err := s.routes.DeleteStoragePackage(ctx, job.PackageID); err != nil && !errors.Is(err, routing.ErrStoragePackageNotFound) {
			return err
		}
		return nil
	}
	pkg, err := s.routes.StoragePackage(ctx, job.PackageID)
	if errors.Is(err, routing.ErrStoragePackageNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if pkg.State != routing.StoragePackageDeleting {
		return nil
	}
	prev := routing.StoragePackageReady
	if snap, ok := parseStorageSnapshot(job); ok && snap.PreviousState != "" && snap.PreviousState != routing.StoragePackageDeleting {
		prev = snap.PreviousState
	}
	return s.routes.SetStoragePackageState(ctx, pkg.ID, prev, "")
}

// RecordStorageInventory judges the ready and missing packages of serverID
// against the agent's on-disk inventory: every catalogued file present with
// the catalogued size is ready, anything else missing. Packages in another
// state are left alone (they are changing), and inventory ids the catalog does
// not know are ignored (a job cancelled mid-install can leave one). The first
// call per server per process marks the inventory as known; until then
// nothing is ever flipped.
func (s *Service) RecordStorageInventory(ctx context.Context, serverID string, inv []StorageInventoryEntry) error {
	reported := make(map[string]map[string]int64, len(inv))
	for _, e := range inv {
		files := make(map[string]int64, len(e.Files))
		for _, f := range e.Files {
			files[f.RelPath] = f.Size
		}
		reported[e.PackageID] = files
	}
	s.storage.catalogMu.Lock()
	defer s.storage.catalogMu.Unlock()
	pkgs, err := s.routes.StoragePackagesByServer(ctx, serverID)
	if err != nil {
		return err
	}
	for _, p := range pkgs {
		if p.State != routing.StoragePackageReady && p.State != routing.StoragePackageMissing {
			continue
		}
		want, errMsg := routing.StoragePackageReady, ""
		if !inventoryHolds(reported, p) {
			want, errMsg = routing.StoragePackageMissing, storageErrFilesMissing
		}
		if want == p.State {
			continue
		}
		if err := s.routes.SetStoragePackageState(ctx, p.ID, want, errMsg); err != nil {
			return err
		}
	}
	s.storage.mu.Lock()
	if s.storage.inventoryKnown == nil {
		s.storage.inventoryKnown = map[string]bool{}
	}
	s.storage.inventoryKnown[serverID] = true
	s.storage.mu.Unlock()
	return nil
}

// inventoryHolds reports whether the reported inventory has the package with
// every catalogued file at its catalogued size.
func inventoryHolds(reported map[string]map[string]int64, p routing.StoragePackage) bool {
	files, ok := reported[p.ID]
	if !ok {
		return false
	}
	for _, f := range p.Files {
		if size, ok := files[f.RelPath]; !ok || size != f.Size {
			return false
		}
	}
	return true
}
