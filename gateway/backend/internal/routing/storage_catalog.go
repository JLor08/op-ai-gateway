// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
)

// Package kinds, archive formats, sources and states of the storage catalog.
const (
	StorageKindBinary = "binary"
	StorageKindModel  = "model"

	StorageArchiveZip   = "zip"
	StorageArchiveTarGz = "tar.gz"

	StorageSourceUpload      = "upload"
	StorageSourceHuggingFace = "huggingface"

	StoragePackageIngesting = "ingesting"
	StoragePackageReady     = "ready"
	StoragePackageFailed    = "failed"
	StoragePackageDeleting  = "deleting"
	StoragePackageMissing   = "missing"
)

// Job kinds and states of a persisted storage job. StorageJobCopy and
// StorageJobInstalledDelete (value "delete_installed") are used from the later copy/install phases.
const (
	StorageJobUpload          = "upload"
	StorageJobHFImport        = "hf_import"
	StorageJobStorageDelete   = "storage_delete"
	StorageJobCopy            = "copy"
	StorageJobInstalledDelete = "delete_installed"

	StorageJobQueued    = "queued"
	StorageJobRunning   = "running"
	StorageJobDone      = "done"
	StorageJobFailed    = "failed"
	StorageJobCancelled = "cancelled"
)

// StorageModelCategories are the model categories of the catalog; they mirror
// ModelRole (model_role.go) one to one.
var StorageModelCategories = []string{"chat", "embedding", "reranker", "image", "asr", "tts", "other"}

const (
	storageSegmentMaxLen  = 128
	storageRelPathMaxSegs = 8
	storageRelPathMaxLen  = 512
)

// ValidStorageSegment reports whether s is a safe name, version or path
// segment: [A-Za-z0-9._-]{1,128}, no leading dot (which also refuses "." and
// ".."), no trailing dot, and not a Windows reserved device name (CON, PRN,
// AUX, NUL, COM1-COM9, LPT1-LPT9, any case, with or without an extension).
// The server agent validates with the identical test vectors.
func ValidStorageSegment(s string) bool {
	if s == "" || len(s) > storageSegmentMaxLen || s[0] == '.' || s[len(s)-1] == '.' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '_', c == '-':
		default:
			return false
		}
	}
	base, _, _ := strings.Cut(s, ".")
	return !storageReservedDeviceName(strings.ToUpper(base))
}

func storageReservedDeviceName(base string) bool {
	switch base {
	case "CON", "PRN", "AUX", "NUL":
		return true
	}
	if len(base) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) {
		return base[3] >= '1' && base[3] <= '9'
	}
	return false
}

// ValidStorageRelPath reports whether p is a safe relative file path: 1 to 8
// safe segments joined by "/", at most 512 bytes.
func ValidStorageRelPath(p string) bool {
	if p == "" || len(p) > storageRelPathMaxLen {
		return false
	}
	segs := strings.Split(p, "/")
	if len(segs) > storageRelPathMaxSegs {
		return false
	}
	for _, seg := range segs {
		if !ValidStorageSegment(seg) {
			return false
		}
	}
	return true
}

// ValidStorageCategory reports whether c is one of StorageModelCategories.
func ValidStorageCategory(c string) bool {
	return slices.Contains(StorageModelCategories, c)
}

var (
	ErrStoragePackageNotFound = errors.New("routing: storage package not found")
	ErrStoragePackageExists   = errors.New("routing: storage package already exists")
	ErrStorageJobNotFound     = errors.New("routing: storage job not found")
	ErrStorageJobFinished     = errors.New("routing: storage job already finished")
	// ErrStorageJobNotQueued is StartStorageJob on a job that is not queued.
	ErrStorageJobNotQueued = errors.New("routing: storage job is not queued")
)

// StoragePackage is one catalog entry: a binary archive or a model on one
// storage server. The unique key is (ServerID, Kind, Category, Name, Version);
// Category is empty for a binary. Source is upload or huggingface.
type StoragePackage struct {
	ID, ServerID, Kind, Category, Name, Version, ArchiveFormat string
	Source, HFRepo, HFRevision, State, Error, EntriesJSON      string
	// DescriptorJSON is the validated op-package.json of a binary; Platform is
	// its platform key. Both are empty for a legacy package.
	DescriptorJSON, Platform string
	CreatedBy                string
	SizeBytes, UnpackedBytes int64
	Files                    []StoragePackageFile
	CreatedAt, UpdatedAt     time.Time
}

// StoragePackageFile is one file of a ready package, ordered by RelPath.
type StoragePackageFile struct {
	RelPath        string
	Size           int64
	SHA256, HFPath string
}

// StorageInstallTargetNative is the install target of a copy onto the target
// agent's own host (StorageJob.InstallTarget); a copy into one of its WSL
// distros has "wsl:<distro>".
const StorageInstallTargetNative = "native"

// StorageJob is a persisted storage job. PackageSnapshot is the package's JSON
// at job creation so the history survives package deletion (PackageID has no
// foreign key). SecretSealed is cleared when the job finishes.
//
// InstallTarget is where a copy installs (StorageInstallTargetNative or
// "wsl:<distro>"); every store reads an empty one back as native, and every
// other job kind keeps native. ScriptLog (the bounded tail of a scripted
// install's output) and SnapshotDigest (the digest over its sealed tree) are
// written by FinishStorageCopyJob only.
type StorageJob struct {
	ID, Kind, State, InitiatedBy, SourceServerID, TargetServerID string
	PackageID, PackageSnapshot, SecretSealed                     string
	ErrorCode, ErrorMessage, ResultJSON                          string
	InstallTarget, ScriptLog, SnapshotDigest                     string
	BytesTotal                                                   int64
	CreatedAt                                                    time.Time
	StartedAt, FinishedAt, ExpiresAt                             *time.Time
}

// StoragePackageContent is what SetStoragePackageReady stores on a package
// that became ready: its files (replacing the old set), the entries and
// descriptor documents, its platform and its sizes.
type StoragePackageContent struct {
	Files                    []StoragePackageFile
	EntriesJSON              string
	DescriptorJSON, Platform string
	SizeBytes, UnpackedBytes int64
}

// StorageJobOutcome is the terminal result FinishStorageCopyJob writes to a
// job: its terminal State, when it finished, the error code and message, the
// result document, and a copy's script log and snapshot digest.
type StorageJobOutcome struct {
	State                   string
	At                      time.Time
	ErrorCode, ErrorMessage string
	ResultJSON              string
	ScriptLog               string
	SnapshotDigest          string
}

// StorageJobInstallTarget is the install target a job is stored with: its
// InstallTarget, native when empty.
func StorageJobInstallTarget(target string) string {
	if target == "" {
		return StorageInstallTargetNative
	}
	return target
}

// TransferCapabilities is the agent-reported storage, install, mirror and
// mirror_client capability documents of one server, kept verbatim as JSON.
// A document the agent never reported reads back empty.
type TransferCapabilities struct {
	ServerID, StorageJSON, InstallJSON string
	MirrorJSON, MirrorClientJSON       string
	UpdatedAt                          time.Time
}

// StorageCatalogStore persists the storage catalog, storage jobs and the
// transfer capabilities of servers.
type StorageCatalogStore interface {
	// CreateStoragePackage inserts a package (and any Files it carries). A
	// duplicate unique key is ErrStoragePackageExists.
	CreateStoragePackage(ctx context.Context, pkg StoragePackage) error
	// StoragePackage returns the package with its files ordered by rel_path.
	StoragePackage(ctx context.Context, id string) (StoragePackage, error)
	// StoragePackagesByServer lists a server's packages with their files.
	StoragePackagesByServer(ctx context.Context, serverID string) ([]StoragePackage, error)
	// SetStoragePackageReady marks the package ready, REPLACING its files.
	SetStoragePackageReady(ctx context.Context, id string, content StoragePackageContent) error
	// SetStoragePackageState writes state and error only.
	SetStoragePackageState(ctx context.Context, id, state, errMsg string) error
	// DeleteStoragePackage removes the package and its files.
	DeleteStoragePackage(ctx context.Context, id string) error

	CreateStorageJob(ctx context.Context, job StorageJob) error
	StorageJob(ctx context.Context, id string) (StorageJob, error)
	// StartStorageJob moves queued to running; any other state is
	// ErrStorageJobNotQueued.
	StartStorageJob(ctx context.Context, id string, at time.Time, expiresAt *time.Time) error
	// FinishStorageJob moves a non-terminal job to a terminal state and clears
	// secret_sealed; a job already terminal is ErrStorageJobFinished.
	FinishStorageJob(ctx context.Context, id, state string, at time.Time, errCode, errMsg, resultJSON string) error
	// FinishStorageCopyJob is FinishStorageJob that also stores a copy's
	// script log and snapshot digest in the same write.
	FinishStorageCopyJob(ctx context.Context, id string, out StorageJobOutcome) error
	SetStorageJobSecret(ctx context.Context, id, sealed string) error
	// StorageJobsByServer lists jobs whose source or target is serverID, newest
	// first; active restricts to queued and running.
	StorageJobsByServer(ctx context.Context, serverID string, active bool, limit int) ([]StorageJob, error)
	// StorageJobsBySource lists the jobs whose source is serverID, newest
	// first; active restricts to queued and running. A non-positive limit
	// means no limit; an empty serverID lists nothing.
	StorageJobsBySource(ctx context.Context, serverID string, active bool, limit int) ([]StorageJob, error)
	// StorageCopyJobsByTarget lists the copy jobs whose target is serverID,
	// newest first; active restricts to queued and running. A non-positive
	// limit means no limit.
	StorageCopyJobsByTarget(ctx context.Context, serverID string, active bool, limit int) ([]StorageJob, error)
	// StorageJobsByTargetKind is StorageCopyJobsByTarget for any job kind
	// (the installed-package delete history reads delete_installed jobs).
	StorageJobsByTargetKind(ctx context.Context, serverID, kind string, active bool, limit int) ([]StorageJob, error)
	// ActiveStorageJobs lists every queued or running job, oldest first.
	ActiveStorageJobs(ctx context.Context) ([]StorageJob, error)
	// StorageCopyJobsFinishedSince lists the copy jobs that ran (started_at
	// set) and finished at or after since, oldest finish first. Only the
	// routing fields are filled (ID, Kind, State, SourceServerID,
	// TargetServerID, CreatedAt, StartedAt, FinishedAt); a copy cancelled
	// while queued never started and is not listed.
	StorageCopyJobsFinishedSince(ctx context.Context, since time.Time) ([]StorageJob, error)

	// UpsertTransferCapabilities writes the non-nil documents; a nil one leaves
	// its column untouched. An unknown server is store.ErrNotFound.
	UpsertTransferCapabilities(ctx context.Context, serverID string, storageJSON, installJSON, mirrorJSON, mirrorClientJSON *string, at time.Time) error
	TransferCapabilities(ctx context.Context, serverID string) (TransferCapabilities, bool, error)
}

// IsTerminalStorageJobState reports done, failed or cancelled.
func IsTerminalStorageJobState(state string) bool {
	return state == StorageJobDone || state == StorageJobFailed || state == StorageJobCancelled
}

// SortStorageFiles orders files by rel_path in byte order. Every driver sorts
// with it after reading so a database collation cannot reorder them.
func SortStorageFiles(files []StoragePackageFile) {
	slices.SortFunc(files, func(a, b StoragePackageFile) int { return strings.Compare(a.RelPath, b.RelPath) })
}

// StoragePackageSortKey is the byte-order listing key of a package: kind,
// category, name, version, id.
func StoragePackageSortKey(p StoragePackage) string {
	return strings.Join([]string{p.Kind, p.Category, p.Name, p.Version, p.ID}, "\x00")
}

// SortStoragePackages orders packages by StoragePackageSortKey.
func SortStoragePackages(pkgs []StoragePackage) {
	slices.SortFunc(pkgs, func(a, b StoragePackage) int {
		return strings.Compare(StoragePackageSortKey(a), StoragePackageSortKey(b))
	})
}

// SortStorageJobsNewestFirst orders jobs by created_at descending, then id
// descending in byte order.
func SortStorageJobsNewestFirst(jobs []StorageJob) {
	slices.SortFunc(jobs, func(a, b StorageJob) int {
		if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(b.ID, a.ID)
	})
}

// SortStorageJobsOldestFirst orders jobs by created_at ascending, then id
// ascending in byte order.
func SortStorageJobsOldestFirst(jobs []StorageJob) {
	slices.SortFunc(jobs, func(a, b StorageJob) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
}
