// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
)

// Disk-telemetry directory kinds of a copy target's install directories.
const (
	storageDirInstallBinaries = "install_binaries"
	storageDirInstallModels   = "install_models"
)

// maxCopyTargets bounds the targets of one CreateCopyJobs call.
const maxCopyTargets = 32

// Reason codes of a target that cannot take a copy (CopyTargetDTO.Reason and
// CopyJobResultDTO.ErrorCode).
const (
	CopyReasonTargetNotConfigured = "copy.target_not_configured"
	CopyReasonKindNotConfigured   = "copy.kind_not_configured"
	CopyReasonNoNetworkPath       = "copy.no_network_path"
	CopyReasonSpaceUnknown        = "copy.space_unknown"
	CopyReasonSpaceInsufficient   = "copy.space_insufficient"
	CopyReasonAlreadyRunning      = "copy.already_running"
	// copyResultServerNotFound is the result code of a target the caller may
	// not copy onto (or that does not exist or has no ai role).
	copyResultServerNotFound = "server.not_found"
	// CopyResultFailed is the result code of a target whose job could not be
	// written (a store error); targets queued before it are kept.
	CopyResultFailed = "storage.copy_failed"
)

var (
	// ErrStoragePackageNotReady is a copy of a package that is not ready
	// (ingesting, failed, deleting or missing).
	ErrStoragePackageNotReady = errors.New("storage.package_not_ready")
	// ErrStorageCopyInvalid is a copy request that fails validation; the
	// wrapped message names the field.
	ErrStorageCopyInvalid = errors.New("storage.copy_invalid")
	// errCopyNoNetworkPath is a source/target pair without an allowed path.
	errCopyNoNetworkPath = errors.New("copy: no network path")
)

func storageCopyInvalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrStorageCopyInvalid, fmt.Sprintf(format, args...))
}

// copyPath is how a target reaches a storage server's listener for one copy:
// the dial Host and Port (the listener's reported listen_port), whether the
// listener serves TLS and the name its certificate is verified against
// (ServerName, TLS only), the addresses the target will connect from
// (RequesterAddrs, which the listener checks) and whether it is a NetBird
// mesh path.
type copyPath struct {
	Host           string
	Port           int
	TLS            bool
	ServerName     string
	RequesterAddrs []string
	Mesh           bool
}

// copyNetworkPath decides the path of a copy from src (storage server) to dst
// (AI server). Mesh comes first: both servers NetBird-enabled with a tracking
// group and a known mesh address (the cluster rule, netbirdMeshReady). Else
// the LAN: the source's effective LAN address, the requester being the
// target's identity addresses, and only when the listener serves TLS or both
// sides are loopback. Anything else is errCopyNoNetworkPath.
func (s *Service) copyNetworkPath(ctx context.Context, src, dst routing.AIServer) (copyPath, error) {
	st, err := s.storageStatusErr(ctx, src)
	if err != nil {
		return copyPath{}, err
	}
	if storageListenerReachable(st) != nil {
		return copyPath{}, errCopyNoNetworkPath
	}
	p := copyPath{Port: st.ListenPort, TLS: st.TLS}
	if netbirdMeshReady(src) && netbirdMeshReady(dst) {
		p.Host, p.RequesterAddrs, p.Mesh = src.NetbirdIP, []string{dst.NetbirdIP}, true
	} else {
		res := LANResolutionOf(src)
		switch {
		case res.Address != "":
			p.Host = res.Address
		case res.Source == LANSourceDomain:
			p.Host = strings.TrimSpace(src.Domain)
		}
		p.RequesterAddrs = slices.Clone(LANResolutionOf(dst).IdentityIPs)
		if p.Host == "" || len(p.RequesterAddrs) == 0 {
			return copyPath{}, errCopyNoNetworkPath
		}
		if !p.TLS && !(loopbackHost(p.Host) && !slices.ContainsFunc(p.RequesterAddrs, func(a string) bool { return !loopbackHost(a) })) {
			return copyPath{}, errCopyNoNetworkPath
		}
	}
	if p.TLS {
		cert, err := s.agentCertRow(ctx, src.ID)
		if errors.Is(err, ErrCertificateNotFound) {
			return copyPath{}, errCopyNoNetworkPath
		}
		if err != nil {
			return copyPath{}, err
		}
		p.ServerName = cert.Domain
	}
	return p, nil
}

// loopbackHost reports whether host is a loopback IP literal.
func loopbackHost(host string) bool {
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.Unmap().IsLoopback()
}

// CopyTargetDTO is one AI server the caller manages and whether a package can
// be copied onto it. Reason (when not Eligible) is a Copy* reason code. Fits,
// FreeBytes and RequiredBytes are set once the space was judged.
type CopyTargetDTO struct {
	ServerID      string `json:"server_id"`
	Name          string `json:"name"`
	Eligible      bool   `json:"eligible"`
	Reason        string `json:"reason,omitempty"`
	Fits          *bool  `json:"fits,omitempty"`
	FreeBytes     int64  `json:"free_bytes,omitempty"`
	RequiredBytes int64  `json:"required_bytes,omitempty"`
}

// CreateCopyJobsRequest names the AI servers to copy onto (1 to 32, distinct).
type CreateCopyJobsRequest struct {
	TargetServerIDs []string `json:"target_server_ids"`
}

// CopyJobResultDTO is the outcome for one target: the queued job, or the
// reason code it was refused with.
type CopyJobResultDTO struct {
	TargetServerID string         `json:"target_server_id"`
	Job            *StorageJobDTO `json:"job,omitempty"`
	ErrorCode      string         `json:"error_code,omitempty"`
}

// copySource authorizes the catalog read of the source and loads the ready
// package: ErrServerNotFound for an invisible source,
// routing.ErrStoragePackageNotFound for another server's package,
// ErrStoragePackageNotReady for any state but ready.
func (s *Service) copySource(ctx context.Context, principal auth.Token, storageID, packageID string) (routing.AIServer, routing.StoragePackage, error) {
	src, _, err := s.authorizeStorageCatalog(ctx, principal, storageID)
	if err != nil {
		return routing.AIServer{}, routing.StoragePackage{}, err
	}
	pkg, err := s.routes.StoragePackage(ctx, packageID)
	if err != nil {
		return routing.AIServer{}, routing.StoragePackage{}, err
	}
	if pkg.ServerID != src.ID {
		return routing.AIServer{}, routing.StoragePackage{}, routing.ErrStoragePackageNotFound
	}
	if pkg.State != routing.StoragePackageReady || !copyManifestUsable(pkg) {
		return routing.AIServer{}, routing.StoragePackage{}, ErrStoragePackageNotReady
	}
	return src, pkg, nil
}

// copyManifestUsable reports whether pkg can be copied: a binary needs a
// parseable entries manifest (the target's copy entry is built from the
// snapshot, which must never lack it). An unusable one is treated as not
// ready, for the whole call.
func copyManifestUsable(pkg routing.StoragePackage) bool {
	return pkg.Kind != routing.StorageKindBinary || json.Valid([]byte(pkg.EntriesJSON))
}

// copyRequiredBytes is what a target's volume must hold for pkg: the archive
// and its unpacked tree plus the safety margin.
func copyRequiredBytes(pkg routing.StoragePackage) int64 {
	need := pkg.SizeBytes + pkg.UnpackedBytes
	return need + storageSafetyMargin(need)
}

// CopyTargets lists every AI server the caller manages with whether pkg can
// be copied onto it from the storage server. The source must be catalog
// visible to the caller.
func (s *Service) CopyTargets(ctx context.Context, principal auth.Token, storageID, packageID string) ([]CopyTargetDTO, error) {
	src, pkg, err := s.copySource(ctx, principal, storageID, packageID)
	if err != nil {
		return nil, err
	}
	list, err := s.ListServers(ctx, principal)
	if err != nil {
		return nil, err
	}
	active, err := s.routes.ActiveStorageJobs(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]CopyTargetDTO, 0, len(list.Data))
	for _, d := range list.Data {
		if d.ID == src.ID {
			continue
		}
		dst, err := s.authorizeServer(ctx, principal, d.ID)
		if errors.Is(err, ErrServerNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		dto, err := s.copyVerdict(ctx, src, dst, pkg, active)
		if err != nil {
			return nil, err
		}
		dto.ServerID, dto.Name = dst.ID, dst.Name
		out = append(out, dto)
	}
	return out, nil
}

// copyVerdict judges one target; the returned DTO lacks ServerID and Name.
// An error is a store failure, never a verdict.
func (s *Service) copyVerdict(ctx context.Context, src, dst routing.AIServer, pkg routing.StoragePackage, active []routing.StorageJob) (CopyTargetDTO, error) {
	refuse := func(reason string) (CopyTargetDTO, error) { return CopyTargetDTO{Reason: reason}, nil }
	ts := s.storageTargetStatus(ctx, dst)
	if !ts.Declared || (!ts.BinariesDir && !ts.ModelsDir) {
		return refuse(CopyReasonTargetNotConfigured)
	}
	dirKind, hasDir := storageDirInstallModels, ts.ModelsDir
	if pkg.Kind == routing.StorageKindBinary {
		dirKind, hasDir = storageDirInstallBinaries, ts.BinariesDir
	}
	if !hasDir {
		return refuse(CopyReasonKindNotConfigured)
	}
	if hasActiveCopy(active, pkg.ID, dst.ID) {
		return refuse(CopyReasonAlreadyRunning)
	}
	if _, err := s.copyNetworkPath(ctx, src, dst); errors.Is(err, errCopyNoNetworkPath) {
		return refuse(CopyReasonNoNetworkPath)
	} else if err != nil {
		return CopyTargetDTO{}, err
	}
	required := copyRequiredBytes(pkg)
	free, known, err := s.newestDiskFree(ctx, dst.ID, dirKind)
	if err != nil {
		return CopyTargetDTO{}, err
	}
	if !known {
		return CopyTargetDTO{Reason: CopyReasonSpaceUnknown, RequiredBytes: required}, nil
	}
	fits := free >= uint64(required)
	dto := CopyTargetDTO{Fits: &fits, FreeBytes: int64(min(free, uint64(1)<<62)), RequiredBytes: required}
	if !fits {
		dto.Reason = CopyReasonSpaceInsufficient
		return dto, nil
	}
	dto.Eligible = true
	return dto, nil
}

// hasActiveCopy reports whether a queued or running copy of packageID onto
// targetID exists.
func hasActiveCopy(active []routing.StorageJob, packageID, targetID string) bool {
	return slices.ContainsFunc(active, func(j routing.StorageJob) bool {
		return j.Kind == routing.StorageJobCopy && j.PackageID == packageID && j.TargetServerID == targetID
	})
}

// normalizeCopyTargets validates and deduplicates the requested targets,
// keeping the request order.
func normalizeCopyTargets(ids []string) ([]string, error) {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if !routing.ValidStorageSegment(id) {
			return nil, storageCopyInvalid("a target server id must be a safe segment of at most 128 characters")
		}
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	if len(out) == 0 || len(out) > maxCopyTargets {
		return nil, storageCopyInvalid("a copy has 1 to %d target servers", maxCopyTargets)
	}
	return out, nil
}

// copySnapshot is the package as a copy job keeps it. A binary also carries
// its archive manifest and unpacked size (R34).
func copySnapshot(pkg routing.StoragePackage) (StorageJobSnapshot, error) {
	snap := storageDeleteSnapshot(pkg)
	snap.PreviousState = ""
	if pkg.Kind == routing.StorageKindBinary {
		if !copyManifestUsable(pkg) {
			return snap, ErrStoragePackageNotReady
		}
		snap.Entries = json.RawMessage(pkg.EntriesJSON)
		snap.UnpackedBytes = pkg.UnpackedBytes
	}
	return snap, nil
}

// CreateCopyJobs queues a copy of a ready package of a storage server onto
// each requested AI server. Authorization: the source must be catalog-visible
// to the caller (else ErrServerNotFound); per target the caller must pass
// authorizeServer (an ai-role server they manage), else that target's result
// is server.not_found. A target the verdict refuses carries its reason code;
// every other target gets a queued copy job recording the initiating user,
// the package snapshot, the byte total and a fresh sealed secret. The
// storage policy pass (a hook Task 8 fills) and the release of queued jobs
// of the source and every target follow.
func (s *Service) CreateCopyJobs(ctx context.Context, principal auth.Token, storageID, packageID string, req CreateCopyJobsRequest) ([]CopyJobResultDTO, error) {
	ids, err := normalizeCopyTargets(req.TargetServerIDs)
	if err != nil {
		return nil, err
	}
	src, pkg, err := s.copySource(ctx, principal, storageID, packageID)
	if err != nil {
		return nil, err
	}
	active, err := s.routes.ActiveStorageJobs(ctx)
	if err != nil {
		return nil, err
	}
	results := make([]CopyJobResultDTO, 0, len(ids))
	var created []routing.StorageJob
	for _, id := range ids {
		res := CopyJobResultDTO{TargetServerID: id}
		// A store error fails only this target: the ones already queued keep
		// their jobs and are released below.
		fail := func(err error) {
			slog.Warn("storage copy: target failed", "server_id", id, "err", err)
			res.ErrorCode = CopyResultFailed
		}
		dst, err := s.authorizeServer(ctx, principal, id)
		switch {
		case errors.Is(err, ErrServerNotFound) || (err == nil && dst.ID == src.ID):
			res.ErrorCode = copyResultServerNotFound
		case err != nil:
			fail(err)
		default:
			verdict, err := s.copyVerdict(ctx, src, dst, pkg, active)
			switch {
			case err != nil:
				fail(err)
			case !verdict.Eligible:
				res.ErrorCode = verdict.Reason
			default:
				job, code, err := s.insertCopyJob(ctx, principal, src, dst, pkg)
				switch {
				case errors.Is(err, ErrStoragePackageNotReady):
					res.ErrorCode = ErrStoragePackageNotReady.Error()
				case err != nil:
					fail(err)
				case code != "":
					res.ErrorCode = code
				default:
					created = append(created, job)
					active = append(active, job)
				}
			}
		}
		results = append(results, res)
	}
	if len(created) == 0 {
		return results, nil
	}
	s.reconcileStoragePoliciesForCopy(ctx)
	wctx := context.WithoutCancel(ctx)
	released := map[string]struct{}{}
	for _, srvID := range append([]string{src.ID}, copyTargetIDs(created)...) {
		if _, done := released[srvID]; done {
			continue
		}
		released[srvID] = struct{}{}
		if err := s.releaseQueuedStorageJobs(wctx, srvID); err != nil {
			// The sweeper releases them on its next pass.
			slog.Warn("storage copy: releasing queued jobs failed", "server_id", srvID, "err", err)
		}
	}
	byTarget := make(map[string]routing.StorageJob, len(created))
	for _, j := range created {
		if cur, err := s.routes.StorageJob(ctx, j.ID); err == nil {
			j = cur
		}
		byTarget[j.TargetServerID] = j
	}
	for i := range results {
		if j, ok := byTarget[results[i].TargetServerID]; ok {
			dto := s.storageJobDTOs(ctx, []routing.StorageJob{j})[0]
			results[i].Job = &dto
		}
	}
	return results, nil
}

func copyTargetIDs(jobs []routing.StorageJob) []string {
	out := make([]string, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, j.TargetServerID)
	}
	return out
}

// insertCopyJob writes the queued copy job under catalogMu, re-reading the
// package there: a delete takes the same lock, so a package that is still
// ready cannot start deleting before its job exists (R28: job first). A
// concurrent copy to the same target answers copy.already_running; a package
// that changed meanwhile answers ErrStoragePackageNotReady.
func (s *Service) insertCopyJob(ctx context.Context, principal auth.Token, src, dst routing.AIServer, pkg routing.StoragePackage) (routing.StorageJob, string, error) {
	secret, err := compactRandomHexWithError(storageUploadSecretBytes)
	if err != nil {
		return routing.StorageJob{}, "", err
	}
	sealed, err := s.sealSecret(secret)
	if err != nil {
		return routing.StorageJob{}, "", err
	}
	s.storage.catalogMu.Lock()
	defer s.storage.catalogMu.Unlock()
	cur, err := s.routes.StoragePackage(ctx, pkg.ID)
	if err != nil {
		return routing.StorageJob{}, "", err
	}
	if cur.State != routing.StoragePackageReady {
		return routing.StorageJob{}, "", ErrStoragePackageNotReady
	}
	active, err := s.routes.ActiveStorageJobs(ctx)
	if err != nil {
		return routing.StorageJob{}, "", err
	}
	if hasActiveCopy(active, cur.ID, dst.ID) {
		return routing.StorageJob{}, CopyReasonAlreadyRunning, nil
	}
	snap, err := copySnapshot(cur)
	if err != nil {
		return routing.StorageJob{}, "", err
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return routing.StorageJob{}, "", err
	}
	job := routing.StorageJob{
		ID: "sjb_" + compactRandomHex(16), Kind: routing.StorageJobCopy, State: routing.StorageJobQueued,
		InitiatedBy: principal.UserID, SourceServerID: src.ID, TargetServerID: dst.ID, PackageID: cur.ID,
		PackageSnapshot: string(raw), SecretSealed: sealed, BytesTotal: cur.SizeBytes, CreatedAt: s.clock().UTC(),
	}
	if err := s.routes.CreateStorageJob(ctx, job); err != nil {
		return routing.StorageJob{}, "", err
	}
	return job, "", nil
}

// reconcileStoragePoliciesForCopy is the hook of the NetBird storage-policy
// pass: it runs once per CreateCopyJobs call that queued jobs, before they
// are released, so the mesh rule for a new copy exists when the target first
// connects. Task 8 fills it; until then it does nothing.
func (s *Service) reconcileStoragePoliciesForCopy(_ context.Context) {}
