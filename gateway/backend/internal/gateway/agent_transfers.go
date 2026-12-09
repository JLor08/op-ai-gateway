// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"time"
)

// storageTransfersFeature is the gateway-declared feature that says this
// gateway derives and serves the transfer document and ingests transfer
// reports. The agent fetches and applies nothing while it is not declared (its
// transfer.GatewayFeature spells the same string).
const storageTransfersFeature = "storage_transfers"

// Bounds of one transfer report: far above anything real, they only keep a
// misbehaving agent from driving unbounded store reads.
const (
	maxTransferReportJobs    = 1024
	maxTransferReportHFLists = 64
)

// errAgentTransferReportInvalid marks a report that cannot be decoded or is
// out of bounds (POST -> 400 agent.transfer_report_invalid; WS -> skip the
// frame, keep streaming).
var errAgentTransferReportInvalid = errors.New("agent transfer report: invalid payload")

// handleAgentTransfers serves ONE agent its transfer document -- the desired
// state of the uploads, imports and deletes of its own storage role. Like
// handleAgentRuntimeConfig the server comes only from the agent token, a
// conditional GET answers 304, and a failed derivation is a static 500: the
// agent keeps the last document it applied on every answer but 200, and the
// gateway never serves a document it did not derive (an empty one in particular
// would make the agent delete the staging of every job).
func (s *Server) handleAgentTransfers(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	principal, ok := s.authenticateAgent(w, r)
	if !ok {
		return
	}
	serverID := principal.ServerID
	if s.Portal == nil {
		writeJSON(w, http.StatusInternalServerError, apierror.Response("transfers.read_failed", "could not derive transfer document", ""))
		return
	}
	dto, err := s.Portal.AgentTransferDocument(r.Context(), serverID)
	if err != nil {
		// Deliberately static: err.Error() could carry store internals.
		slog.Error("agent transfer document derivation failed", "server_id", serverID, "err", err)
		writeJSON(w, http.StatusInternalServerError, apierror.Response("transfers.read_failed", "could not derive transfer document", ""))
		return
	}
	// A document derived while the agent's declaration is unknown (after a
	// gateway start, until its first telemetry sample) lacks a target section
	// whatever the agent is, and one whose running copy cannot be derived
	// yet (no earlier derivation after a restart) would omit it; an agent
	// handed either deletes the staging of every copy. Held: 503, no
	// document, no ETag. The agent keeps the document it applied on every
	// status but 200 (transfer source Load); the ingest pushes once the
	// declaration arrives (portal.AgentTransferDocumentDTO.AwaitsAgentFeatures).
	if dto.AwaitsAgentFeatures {
		w.Header().Set("Retry-After", "1")
		writeJSON(w, http.StatusServiceUnavailable, apierror.Response("transfers.agent_features_pending", "transfers are held until the agent declares its features", ""))
		return
	}
	if dto.AwaitsCopyDerivation {
		w.Header().Set("Retry-After", "1")
		writeJSON(w, http.StatusServiceUnavailable, apierror.Response("transfers.copy_derivation_pending", "transfers are held until a running copy can be derived", ""))
		return
	}
	w.Header().Set("ETag", `"`+dto.ETag+`"`)
	if etagMatches(r.Header.Get("If-None-Match"), dto.ETag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

// handleAgentTransferReport is POST /api/agent/v1/transfer-report, the HTTP
// twin of the transfer_report stream frame.
func (s *Server) handleAgentTransferReport(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	principal, ok := s.authenticateAgent(w, r)
	if !ok {
		return
	}
	raw, ok := readRawJSONLimit(w, r, maxAgentFrameBytes)
	if !ok {
		return
	}
	if err := s.ingestTransferReport(r.Context(), principal.ServerID, raw); err != nil {
		if errors.Is(err, errAgentTransferReportInvalid) {
			writeJSON(w, http.StatusBadRequest, apierror.Response("agent.transfer_report_invalid", "invalid transfer report", ""))
			return
		}
		writeJSON(w, http.StatusInternalServerError, apierror.Response("agent.transfer_report_failed", "transfer report ingest failed", ""))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"accepted": true, "server_id": principal.ServerID})
}

// ingestTransferReport is the transport-agnostic core of the report ingest. It
// decodes and bounds the report, records the progress of the entries that name
// a running job of serverID, and hands the report to the portal, which finishes
// the jobs that report a terminal phase. A store error is returned (the agent
// repeats a terminal outcome until the job leaves its document).
func (s *Server) ingestTransferReport(ctx context.Context, serverID string, raw json.RawMessage) error {
	var rep portal.AgentTransferReport
	if err := json.Unmarshal(raw, &rep); err != nil {
		return errors.Join(errAgentTransferReportInvalid, err)
	}
	if len(rep.Jobs) > maxTransferReportJobs || len(rep.HFLists) > maxTransferReportHFLists {
		return errors.Join(errAgentTransferReportInvalid, errors.New("report too large"))
	}
	if s.Portal == nil {
		return errors.New("transfer report: no portal")
	}
	// Progress is trusted only for the entries the portal accepted: a running
	// job this server reports (the portal reads each job once).
	accepted, err := s.Portal.RecordTransferReport(ctx, serverID, rep)
	now := time.Now().UTC()
	for _, jr := range accepted {
		switch jr.Phase {
		case "done", "failed", "cancelled":
			s.storageProgress.Forget(jr.JobID)
		default:
			s.storageProgress.Set(serverID, jr, now)
		}
	}
	return err
}

// PushTransferDocument is the WS push of serverID's current transfer document,
// the twin of PushRuntimeConfig on its own per-server worker. It returns at
// once; see runtimeConfigPusher for the ordering and coalescing rules.
func (s *Server) PushTransferDocument(serverID string) {
	s.transferPush.notify(serverID, s.pushRuntimeConfigSpacing, s.pushTransferDocumentPass)
}

// pushTransferDocumentPass derives serverID's document and enqueues it as a
// transfer_config frame on every open connection of the server. It is gated on
// the agent having declared storage_role or storage_target (a binary that never declared it would
// not understand the frame); a failed or timed-out derivation pushes nothing --
// the agent's poll is the backstop and the gateway never pushes a document it
// did not derive.
func (s *Server) pushTransferDocumentPass(serverID string) (sent bool) {
	declared := s.AgentFeatures.Has(serverID, portal.AgentFeatureStorageRole) || s.AgentFeatures.Has(serverID, portal.AgentFeatureStorageTarget)
	if !declared || s.Portal == nil {
		return false
	}
	timeout := s.pushRuntimeConfigTimeout
	if timeout <= 0 {
		timeout = defaultPushRuntimeConfigTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	dto, err := s.Portal.AgentTransferDocument(ctx, serverID)
	if err != nil {
		slog.Debug("push transfer document: derive failed", "server_id", serverID, "err", err)
		return false
	}
	if dto.AwaitsAgentFeatures || dto.AwaitsCopyDerivation {
		slog.Debug("push transfer document: held", "server_id", serverID)
		return false
	}
	b, err := json.Marshal(dto)
	if err != nil {
		slog.Debug("push transfer document: marshal failed", "server_id", serverID, "err", err)
		return false
	}
	return s.AgentStreams.NotifyTransferDocument(serverID, b) > 0
}

// storageSweepInterval is how often the storage job sweeper runs; the progress
// registry keeps an entry for storageProgressMaxAge after its last report.
const (
	storageSweepInterval  = 30 * time.Second
	storageProgressMaxAge = time.Hour
)

// StartStorageSweeper runs the storage job sweeper until ctx is cancelled; the
// caller runs it in its own goroutine.
func (s *Server) StartStorageSweeper(ctx context.Context) { s.runStorageSweeper(ctx) }

// runStorageSweeper fails the storage jobs whose agent went silent
// (portal.Service.SweepStorageJobs) every storageSweepInterval.
func (s *Server) runStorageSweeper(ctx context.Context) {
	ticker := time.NewTicker(storageSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.sweepStorageOnce(ctx, time.Now().UTC())
		}
	}
}

func (s *Server) sweepStorageOnce(ctx context.Context, now time.Time) {
	if s.Portal != nil {
		s.Portal.SweepStorageJobs(ctx, now, s.storageProgress.LastReport)
	}
	s.storageProgress.prune(now, storageProgressMaxAge)
}

// --- storage capabilities and inventory ingest ------------------------------

// Bounds of an agent's reported storage inventory.
const (
	maxStoragePackagesPerInventory = 10000
	maxStorageFilesPerPackage      = 4096
)

// agentStorageCaps is the wire shape of the telemetry "storage" block (mirrors
// the agent's sample.StorageCaps; the gateway does not import the agent
// module). The validated, re-marshalled value is what the store keeps.
type agentStorageCaps = portal.StorageCaps

// agentStoragePackageInventory and agentStorageFileInventory mirror the agent's
// storage_inventory wire shape.
type agentStoragePackageInventory struct {
	PackageID string                      `json:"package_id"`
	Files     []agentStorageFileInventory `json:"files"`
}

type agentStorageFileInventory struct {
	RelPath string `json:"rel_path"`
	Size    int64  `json:"size"`
}

// validStorageCaps parses the block and reports whether it is plausible: a
// listen port in 1..65535, a transfer concurrency in 1..16 and a non-negative
// bandwidth cap. An invalid block is ignored, never rejects the sample.
func validStorageCaps(raw json.RawMessage) (agentStorageCaps, bool) {
	var c agentStorageCaps
	if err := json.Unmarshal(raw, &c); err != nil {
		return agentStorageCaps{}, false
	}
	if c.ListenPort < 1 || c.ListenPort > 65535 || c.MaxConcurrentTransfers < 1 || c.MaxConcurrentTransfers > 16 || c.MaxTransferMbps < 0 {
		return agentStorageCaps{}, false
	}
	return c, true
}

// agentInstallCaps is the wire shape of the telemetry "install" block.
type agentInstallCaps = portal.InstallCaps

// validInstallCaps parses the block and reports whether it is plausible: a
// transfer concurrency in 1..16. An invalid block is ignored, never rejects
// the sample. A host platform that is none of the package platforms is kept
// as unknown, and a malformed targets list (validInstallTargets) is dropped
// on its own: the rest of the block stays.
func validInstallCaps(raw json.RawMessage) (agentInstallCaps, bool) {
	var c agentInstallCaps
	if err := json.Unmarshal(raw, &c); err != nil {
		return agentInstallCaps{}, false
	}
	if c.MaxConcurrentTransfers < 1 || c.MaxConcurrentTransfers > 16 {
		return agentInstallCaps{}, false
	}
	if c.Platform != "" && !portal.ValidPackagePlatform(c.Platform) {
		c.Platform = ""
	}
	if !validInstallTargets(c.Targets) {
		c.Targets = nil
	}
	return c, true
}

// maxInstallTargets bounds an agent's reported copy targets: native plus at
// most eight WSL install roots. The agent's configuration refuses more
// roots (server-agent config.MaxWSLInstallRoots), so a valid agent never
// reports a list this check drops whole.
const maxInstallTargets = 9

// WSL install helper statuses an agent reports (InstallTarget.Helper and
// .LastStatus).
var installHelperStatuses = []string{"ok", "missing", "version_mismatch", "unavailable", "stopped"}

// validInstallTargets reports whether a reported targets list is well formed:
// at most maxInstallTargets rows, exactly one native row without helper fields, the
// others wsl:<distro> with a helper status (and a last status, when present)
// from the list, no target twice, and every platform a package platform or
// empty.
func validInstallTargets(ts []portal.InstallTarget) bool {
	if ts == nil {
		return true
	}
	if len(ts) > maxInstallTargets {
		return false
	}
	seen := make(map[string]struct{}, len(ts))
	natives := 0
	for _, t := range ts {
		if _, dup := seen[t.Target]; dup || !portal.ValidCopyTarget(t.Target) {
			return false
		}
		seen[t.Target] = struct{}{}
		if !validInstallTargetRow(t) {
			return false
		}
		if t.Target == routing.StorageInstallTargetNative {
			natives++
		}
	}
	return natives == 1
}

// validInstallTargetRow checks one row of a targets list on its own: a
// package platform or empty; the native row without helper fields, a WSL
// row with a helper status (and a last status, when present) from the list.
func validInstallTargetRow(t portal.InstallTarget) bool {
	if t.Platform != "" && !portal.ValidPackagePlatform(t.Platform) {
		return false
	}
	if t.Target == routing.StorageInstallTargetNative {
		return t.Helper == "" && t.LastStatus == ""
	}
	return slices.Contains(installHelperStatuses, t.Helper) && (t.LastStatus == "" || slices.Contains(installHelperStatuses, t.LastStatus))
}

// sanitizeStorageInventory bounds and cleans a reported inventory: more than
// maxStoragePackagesPerInventory packages or maxStorageFilesPerPackage files in
// one package makes it invalid (nil, false); a package without an id, a
// repeated id and a file whose rel_path is not a safe relative path are
// dropped; a size below -1 is -1 (missing).
func sanitizeStorageInventory(in []agentStoragePackageInventory) ([]portal.StorageInventoryEntry, bool) {
	if len(in) > maxStoragePackagesPerInventory {
		return nil, false
	}
	out := make([]portal.StorageInventoryEntry, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, p := range in {
		if len(p.Files) > maxStorageFilesPerPackage {
			return nil, false
		}
		id := strings.TrimSpace(p.PackageID)
		if id == "" || len(id) > 128 {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		entry := portal.StorageInventoryEntry{PackageID: id, Files: make([]portal.StorageInventoryFile, 0, len(p.Files))}
		for _, f := range p.Files {
			if !routing.ValidStorageRelPath(f.RelPath) {
				continue
			}
			entry.Files = append(entry.Files, portal.StorageInventoryFile{RelPath: f.RelPath, Size: max(f.Size, -1)})
		}
		out = append(out, entry)
	}
	return out, true
}

// capabilityDoc returns the canonical JSON of one telemetry capability block
// (nil when the block is absent, null or invalid; an invalid one is logged at
// debug). kind is "storage" or "install" and only labels the log line.
func capabilityDoc[T any](serverID, kind string, raw *json.RawMessage, valid func(json.RawMessage) (T, bool)) *string {
	if raw == nil || len(*raw) == 0 || string(*raw) == "null" {
		return nil
	}
	caps, ok := valid(*raw)
	if !ok {
		slog.Debug("agent telemetry: invalid "+kind+" block ignored", "server_id", serverID)
		return nil
	}
	canonical, _ := json.Marshal(caps)
	doc := string(canonical)
	return &doc
}

// ingestStorageTelemetry hands the telemetry's validated storage block and
// inventory to the portal, best-effort: a failure here never rejects the sample.
func (s *Server) ingestStorageTelemetry(ctx context.Context, serverID string, req agentTelemetryRequest) {
	if s.Portal == nil {
		return
	}
	storageDoc := capabilityDoc(serverID, "storage", req.Storage, validStorageCaps)
	installDoc := capabilityDoc(serverID, "install", req.Install, validInstallCaps)
	if storageDoc != nil || installDoc != nil {
		if err := s.Portal.RecordTransferCapabilities(ctx, serverID, storageDoc, installDoc); err != nil {
			slog.Warn("agent telemetry: capabilities write failed", "server_id", serverID, "err", err)
		}
	}
	if req.StorageInventory != nil {
		entries, ok := sanitizeStorageInventory(*req.StorageInventory)
		if !ok {
			slog.Debug("agent telemetry: oversized storage inventory ignored", "server_id", serverID)
			return
		}
		if err := s.Portal.RecordStorageInventory(ctx, serverID, entries); err != nil {
			slog.Warn("agent telemetry: storage inventory write failed", "server_id", serverID, "err", err)
		}
	}
}
