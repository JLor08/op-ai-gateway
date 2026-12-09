// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"time"
)

// InstallErrPackageInUse is the code of a delete_installed outcome the agent
// refuses because a runtime instance still runs a binary of the package.
const InstallErrPackageInUse = "install.package_in_use"

var (
	// ErrInstalledPackagesUnsupported is an installed-package request for an
	// agent that does not declare runtime_installed_binaries (too old, or its
	// declaration is not known yet).
	ErrInstalledPackagesUnsupported = errors.New("storage.installed_packages_unsupported")
	// ErrInstalledPackageNotFound is a delete of an install job id the agent's
	// inventory does not list.
	ErrInstalledPackageNotFound = errors.New("storage.installed_package_not_found")
)

// catalogPackageDigest is the digest of a package's file list, identical to the
// agent's pkgfmt.PackageDigest: hex SHA-256 over rel_path + "\x00" + sha256 +
// "\n" for every file, sorted by rel_path (ties by SHA-256). The agent records
// it for an installed package from the manifest of the copy job, which is the
// gateway's file list of the catalog package; for a binary that is the archive
// file, for a model its files.
func catalogPackageDigest(files []routing.StoragePackageFile) string {
	sorted := slices.Clone(files)
	slices.SortStableFunc(sorted, func(a, b routing.StoragePackageFile) int {
		if c := strings.Compare(a.RelPath, b.RelPath); c != 0 {
			return c
		}
		return strings.Compare(a.SHA256, b.SHA256)
	})
	h := sha256.New()
	for _, f := range sorted {
		h.Write([]byte(f.RelPath + "\x00" + f.SHA256 + "\n"))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// installedDeclared reports whether the agent of serverID declares
// runtime_installed_binaries AND storage_target: a delete is accepted only for
// an agent that will also be handed it (the target section is gated on
// storage_target). An unknown declaration counts as not declared.
func (s *Service) installedDeclared(serverID string) bool {
	return s.agentFeatures != nil && s.agentFeatures.Has(serverID, AgentFeatureInstalledBinaries) &&
		s.agentFeatures.Has(serverID, AgentFeatureStorageTarget)
}

// installedCopyVerdict compares the installed inventory of dst at target with
// pkg for a target that declares runtime_installed_binaries: a row of that
// target with the same kind, category, name and version and an equal digest is
// CopyReasonAlreadyPresent, with a different digest CopyReasonCollision,
// otherwise "". A row of another target never counts: a package installed
// natively does not block a copy into a WSL distro, nor the other way round.
// The verdict reads only the coordinates, the package digest and the target,
// never the re-verification witness (snapshot digest, verification). A target
// that does not declare the feature is never judged here (its agent refuses
// with install.target_exists).
func (s *Service) installedCopyVerdict(ctx context.Context, dst routing.AIServer, target string, pkg routing.StoragePackage) (string, error) {
	if !s.installedDeclared(dst.ID) {
		return "", nil
	}
	rows, err := s.routes.InstalledPackages(ctx, dst.ID)
	if err != nil {
		return "", err
	}
	digest := catalogPackageDigest(pkg.Files)
	reason := ""
	for _, r := range rows {
		if routing.StorageJobInstallTarget(r.Target) != target ||
			r.Kind != pkg.Kind || r.Category != pkg.Category || r.Name != pkg.Name || r.Version != pkg.Version {
			continue
		}
		if r.Digest == digest {
			return CopyReasonAlreadyPresent, nil
		}
		reason = CopyReasonCollision
	}
	return reason, nil
}

// InstalledPackageDTO is one package installed on an AI server, as its agent
// reports it. DeleteJob is the running delete_installed job of the package, or
// else the newest delete of it that failed or was cancelled (so the refusal,
// e.g. install.package_in_use, stays visible until a new delete is started).
//
// Target is where it is installed (native or wsl:<distro>; Path is then a
// POSIX path inside the distro). The rest is a display-only second witness of
// a snapshot package, which never permits a start, a copy or a delete (the
// agent decides those from its own ledger): SnapshotDigest is the digest the
// agent recomputed from the tree on disk, InstallSnapshotDigest the one of the
// install job's done result (both empty when unknown), Verification the
// agent's last verification result, and StateChanged flags a package whose
// state differs from its install (installedStateChanged).
type InstalledPackageDTO struct {
	InstallJobID          string           `json:"install_job_id"`
	PackageID             string           `json:"package_id"`
	Kind                  string           `json:"kind"`
	Category              string           `json:"category"`
	Name                  string           `json:"name"`
	Version               string           `json:"version"`
	Digest                string           `json:"digest"`
	Path                  string           `json:"path"`
	Files                 int              `json:"files"`
	Bytes                 int64            `json:"bytes"`
	InstalledAt           time.Time        `json:"installed_at"`
	DeleteJob             *StorageJobDTO   `json:"delete_job,omitempty"`
	Target                string           `json:"target"`
	SnapshotDigest        string           `json:"snapshot_digest"`
	InstallSnapshotDigest string           `json:"install_snapshot_digest"`
	StateChanged          bool             `json:"state_changed"`
	Verification          *VerificationDTO `json:"verification,omitempty"`
}

// VerificationDTO is the agent's last verification result of an installed
// snapshot package: State ok or failed, the allowlisted failure Class (only
// with failed; never a path) and At, since when this result holds. At is not
// the time of the last check: a later check with the same result keeps it.
type VerificationDTO struct {
	State string    `json:"state"`
	Class string    `json:"class,omitempty"`
	At    time.Time `json:"at"`
}

// installedStateChanged reports whether an installed package's witness says
// its state differs from its install: the reported snapshot digest differs
// from the install job's while both are non-empty, or the verification
// failed. A legacy package (no digests), and one whose reported digest is
// empty while its verification is ok, has not changed.
func installedStateChanged(reported, install, verificationState string) bool {
	if verificationState == routing.InstalledVerificationFailed {
		return true
	}
	return reported != "" && install != "" && reported != install
}

// InstalledPackagesDTO is the installed inventory of one AI server. Supported
// is whether its agent declares runtime_installed_binaries;
// AllowInstalledBinaries mirrors the agent-local opt-in that lets an installed
// binary run (informational: the gateway cannot change it, ADR-024).
type InstalledPackagesDTO struct {
	Supported              bool                  `json:"supported"`
	AllowInstalledBinaries bool                  `json:"allow_installed_binaries"`
	Packages               []InstalledPackageDTO `json:"packages"`
}

// InstalledPackages lists the packages the agent of serverID reports as
// installed (authorizeServer). The list is driven by the agent's inventory,
// never by jobs: a package whose copy job ended cancelled (the agent finished
// it anyway, a late done) is listed and can be deleted like any other.
func (s *Service) InstalledPackages(ctx context.Context, principal auth.Token, serverID string) (InstalledPackagesDTO, error) {
	srv, err := s.authorizeServer(ctx, principal, serverID)
	if err != nil {
		return InstalledPackagesDTO{}, err
	}
	rows, err := s.routes.InstalledPackages(ctx, srv.ID)
	if err != nil {
		return InstalledPackagesDTO{}, err
	}
	out := InstalledPackagesDTO{Supported: s.installedDeclared(srv.ID), Packages: make([]InstalledPackageDTO, 0, len(rows))}
	out.AllowInstalledBinaries = s.copyTargetView(ctx, srv).caps.AllowInstalledBinaries
	deletes, err := s.installedDeleteJobs(ctx, srv.ID)
	if err != nil {
		return InstalledPackagesDTO{}, err
	}
	for _, r := range rows {
		dto := InstalledPackageDTO{
			InstallJobID: r.InstallJobID, PackageID: r.PackageID, Kind: r.Kind, Category: r.Category, Name: r.Name,
			Version: r.Version, Digest: r.Digest, Path: r.Path, Files: r.Files, Bytes: r.Bytes, InstalledAt: r.InstalledAt,
			Target: routing.StorageJobInstallTarget(r.Target), SnapshotDigest: r.SnapshotDigest,
		}
		if r.VerificationState != "" && r.VerifiedAt != nil {
			dto.Verification = &VerificationDTO{State: r.VerificationState, Class: r.VerificationClass, At: *r.VerifiedAt}
		}
		if dto.InstallSnapshotDigest, err = s.installSnapshotDigest(ctx, r); err != nil {
			return InstalledPackagesDTO{}, err
		}
		dto.StateChanged = installedStateChanged(r.SnapshotDigest, dto.InstallSnapshotDigest, r.VerificationState)
		if j, ok := deletes[r.InstallJobID]; ok {
			d := s.storageJobDTOs(ctx, []routing.StorageJob{j})[0]
			dto.DeleteJob = &d
		}
		out.Packages = append(out.Packages, dto)
	}
	return out, nil
}

// installSnapshotDigest is the snapshot digest of the done result of r's
// install job, "" when the job is gone, is not a copy of r's server, or
// recorded none. Only a row that carries a witness (a reported snapshot digest
// or a verification) reads it: without one there is nothing to compare, so
// the inventory of plain packages costs no job lookups.
func (s *Service) installSnapshotDigest(ctx context.Context, r routing.InstalledPackage) (string, error) {
	if r.SnapshotDigest == "" && r.VerificationState == "" {
		return "", nil
	}
	job, err := s.routes.StorageJob(ctx, r.InstallJobID)
	if errors.Is(err, routing.ErrStorageJobNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if job.Kind != routing.StorageJobCopy || job.TargetServerID != r.ServerID {
		return "", nil
	}
	return job.SnapshotDigest, nil
}

// installedDeleteIDOf is the install job id a delete_installed job targets.
func installedDeleteIDOf(job routing.StorageJob) string {
	snap, ok := parseStorageSnapshot(job)
	if !ok {
		return ""
	}
	return snap.InstallJobID
}

// installedDeleteJobs maps an install job id to the delete job to show for it:
// the active one, else the newest one that did not succeed. The jobs are read
// by target and kind (not from the mixed per-server list), newest first.
func (s *Service) installedDeleteJobs(ctx context.Context, serverID string) (map[string]routing.StorageJob, error) {
	jobs, err := s.routes.StorageJobsByTargetKind(ctx, serverID, routing.StorageJobInstalledDelete, false, 0)
	if err != nil {
		return nil, err
	}
	out := map[string]routing.StorageJob{}
	seen := map[string]bool{}
	for _, j := range jobs {
		id := installedDeleteIDOf(j)
		if id == "" {
			continue
		}
		if !routing.IsTerminalStorageJobState(j.State) {
			out[id] = j
			seen[id] = true
			continue
		}
		if seen[id] {
			continue
		}
		seen[id] = true // the newest finished job decides
		if j.State != routing.StorageJobDone {
			out[id] = j
		}
	}
	return out, nil
}

// DeleteInstalledPackage asks the agent of serverID to remove the package it
// installed through the copy job installJobID. Authorization is authorizeServer
// (whoever manages the server), the agent must declare
// runtime_installed_binaries (else ErrInstalledPackagesUnsupported) and list the
// package (else ErrInstalledPackageNotFound). It creates a running
// delete_installed job with no source and the server as target, delivered as a
// delete entry of the target's document; its outcome is accepted only from that
// target. A delete already running for the package returns that job.
func (s *Service) DeleteInstalledPackage(ctx context.Context, principal auth.Token, serverID, installJobID string) (StorageJobDTO, error) {
	srv, err := s.authorizeServer(ctx, principal, serverID)
	if err != nil {
		return StorageJobDTO{}, err
	}
	if !s.installedDeclared(srv.ID) {
		return StorageJobDTO{}, ErrInstalledPackagesUnsupported
	}
	s.storage.catalogMu.Lock()
	job, created, err := s.createInstalledDeleteLocked(ctx, principal, srv, installJobID)
	s.storage.catalogMu.Unlock()
	if err != nil {
		return StorageJobDTO{}, err
	}
	if created {
		s.transferDocumentChanged(srv.ID)
	}
	return s.storageJobDTOs(ctx, []routing.StorageJob{job})[0], nil
}

func (s *Service) createInstalledDeleteLocked(ctx context.Context, principal auth.Token, srv routing.AIServer, installJobID string) (routing.StorageJob, bool, error) {
	rows, err := s.routes.InstalledPackages(ctx, srv.ID)
	if err != nil {
		return routing.StorageJob{}, false, err
	}
	i := slices.IndexFunc(rows, func(r routing.InstalledPackage) bool { return r.InstallJobID == installJobID })
	if i < 0 {
		return routing.StorageJob{}, false, ErrInstalledPackageNotFound
	}
	row := rows[i]
	active, err := s.routes.ActiveStorageJobs(ctx)
	if err != nil {
		return routing.StorageJob{}, false, err
	}
	for _, j := range active {
		if j.Kind == routing.StorageJobInstalledDelete && j.TargetServerID == srv.ID && installedDeleteIDOf(j) == installJobID {
			return j, false, nil
		}
	}
	raw, err := json.Marshal(StorageJobSnapshot{
		Kind: row.Kind, Category: row.Category, Name: row.Name, Version: row.Version,
		Files: []StorageSnapshotFile{}, InstallJobID: row.InstallJobID,
	})
	if err != nil {
		return routing.StorageJob{}, false, err
	}
	now := s.clock().UTC()
	job := routing.StorageJob{
		ID: "sjb_" + compactRandomHex(16), Kind: routing.StorageJobInstalledDelete, State: routing.StorageJobRunning,
		InitiatedBy: principal.UserID, TargetServerID: srv.ID, PackageSnapshot: string(raw), BytesTotal: row.Bytes,
		CreatedAt: now, StartedAt: &now,
	}
	if err := s.routes.CreateStorageJob(ctx, job); err != nil {
		return routing.StorageJob{}, false, err
	}
	return job, true, nil
}

// recordInstalledDeleteOutcome settles a delete_installed job from the outcome
// the target reported (RecordTransferReport passes only the target through,
// StorageJobReportedBy) or the sweeper produced. The installed inventory is not
// touched: it follows the agent's next sample, which drops the package once its
// ledger entry is gone. The job finishes under catalogMu (a cancel or sweep that
// already finished it is not an error) and the target's document is pushed
// after the lock is released.
func (s *Service) recordInstalledDeleteOutcome(ctx context.Context, job routing.StorageJob, out storageOutcome) error {
	out.Result = nil
	s.storage.catalogMu.Lock()
	err := s.finishStorageJobStore(ctx, job, out)
	s.storage.catalogMu.Unlock()
	if err != nil {
		return err
	}
	for _, id := range jobServerIDs(job) {
		s.transferDocumentChanged(id)
	}
	return nil
}

// installedDeletes lists the running delete_installed jobs of serverID as
// document entries; a job whose snapshot is unreadable is omitted (the sweeper
// fails it).
func installedDeletes(jobs []routing.StorageJob, serverID string) []AgentInstalledDeleteDTO {
	out := []AgentInstalledDeleteDTO{}
	for _, j := range jobs {
		if j.Kind != routing.StorageJobInstalledDelete || j.State != routing.StorageJobRunning || j.TargetServerID != serverID {
			continue
		}
		if id := installedDeleteIDOf(j); id != "" {
			out = append(out, AgentInstalledDeleteDTO{JobID: j.ID, InstallJobID: id})
		}
	}
	return out
}
