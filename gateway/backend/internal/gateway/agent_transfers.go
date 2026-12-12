// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

// storageTransfersFeature is the gateway-declared feature that says this
// gateway derives and serves the transfer document and ingests transfer
// reports. The agent fetches and applies nothing while it is not declared (its
// transfer.GatewayFeature spells the same string).
const storageTransfersFeature = "storage_transfers"

// storageMirrorFeature is the gateway-declared feature that says this gateway
// derives the transfer document's mirror sections (storage.mirror and the
// client mirror) and ingests the agents' mirror capabilities and the report's
// mirror part. The agent's transfer.MirrorGatewayFeature spells the same
// string; it applies no mirror section while this is not declared.
const storageMirrorFeature = "storage_mirror"

// Bounds of one transfer report: far above anything real, they only keep a
// misbehaving agent from driving unbounded store reads.
const (
	maxTransferReportJobs    = 1024
	maxTransferReportHFLists = 64
	// The mirror part: prefill runs, fills and cache deletes. The artifact
	// paths are bounded by the frame alone: the portal fails a run over its
	// path cap (mirror.prefill_too_large), which it could not do if an
	// over-cap run were dropped here.
	maxTransferReportMirrorPrefill = 64
	maxTransferReportMirrorFills   = 256
	maxTransferReportMirrorDeletes = 64
	// Per prefill run: its entries (a profile's prefill list holds at most
	// 500) and its artifact groups (one per source and holder).
	maxTransferReportMirrorEntries   = 500
	maxTransferReportMirrorArtifacts = 256
	// The cache list results: the agent answers two lists at a time (it
	// holds two results of up to 64 KiB in one report), each with at most
	// 200 entries; keys and the cursor are at most 1024 bytes.
	maxTransferReportMirrorLists       = 2
	maxTransferReportMirrorListEntries = 200
	maxTransferReportMirrorListKey     = 1024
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
// decodes and bounds the report (a mirror part out of bounds is dropped on its
// own, a cache list result out of bounds fails alone), records the progress of the entries that name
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
	if !mirrorReportWithinBounds(rep.Mirror) {
		// Only the mirror part is malformed: it is dropped, the jobs and
		// listings still count.
		slog.Warn("agent transfer report: mirror part out of bounds; dropped", "server_id", serverID)
		rep.Mirror = nil
	}
	boundMirrorCacheLists(serverID, rep.Mirror)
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

// mirrorReportWithinBounds reports whether a report's mirror part (nil
// passes) stays within the maxTransferReportMirror* bounds of its prefill,
// fill and delete results. The cache list results are bounded on their own
// (boundMirrorCacheLists), so one bad list result costs only itself.
func mirrorReportWithinBounds(m *portal.AgentMirrorReport) bool {
	if m == nil {
		return true
	}
	if len(m.Prefill) > maxTransferReportMirrorPrefill || len(m.Fills) > maxTransferReportMirrorFills || len(m.CacheDeletes) > maxTransferReportMirrorDeletes {
		return false
	}
	for _, run := range m.Prefill {
		if len(run.Entries) > maxTransferReportMirrorEntries || len(run.Artifacts) > maxTransferReportMirrorArtifacts {
			return false
		}
	}
	return true
}

// codeMirrorListBadResponse is the code a cache list result over its bounds
// fails with (the portal's mirror.bad_response).
const codeMirrorListBadResponse = "mirror.bad_response"

// boundMirrorCacheLists bounds a mirror part's cache list results (nil m
// passes): more than maxTransferReportMirrorLists results drop the list
// results (which of them to trust is unknown), and one result over its
// entry or key bounds becomes a failed result with mirror.bad_response, so
// its listing ends at once; the other results stay.
func boundMirrorCacheLists(serverID string, m *portal.AgentMirrorReport) {
	if m == nil {
		return
	}
	if len(m.CacheLists) > maxTransferReportMirrorLists {
		slog.Warn("agent transfer report: too many mirror cache list results; dropped", "server_id", serverID, "results", len(m.CacheLists))
		m.CacheLists = nil
		return
	}
	for i, res := range m.CacheLists {
		if !mirrorCacheListResultWithinBounds(res) {
			slog.Warn("agent transfer report: mirror cache list result out of bounds; failed", "server_id", serverID, "list_id", res.ID)
			m.CacheLists[i] = portal.AgentMirrorCacheListResult{ID: res.ID, State: "failed", Code: codeMirrorListBadResponse}
		}
	}
}

// mirrorCacheListResultWithinBounds reports whether one cache list result
// stays within the maxTransferReportMirrorList* bounds.
func mirrorCacheListResultWithinBounds(res portal.AgentMirrorCacheListResult) bool {
	if len(res.Entries) > maxTransferReportMirrorListEntries || len(res.Next) > maxTransferReportMirrorListKey {
		return false
	}
	for _, e := range res.Entries {
		if len(e.Key) > maxTransferReportMirrorListKey {
			return false
		}
	}
	return true
}

// PushTransferDocument is the WS push of serverID's current transfer document,
// the twin of PushRuntimeConfig on its own per-server worker. It returns at
// once; see runtimeConfigPusher for the ordering and coalescing rules.
func (s *Server) PushTransferDocument(serverID string) {
	s.transferPush.notify(serverID, s.pushRuntimeConfigSpacing, s.pushTransferDocumentPass)
}

// pushTransferDocumentPass derives serverID's document and enqueues it as a
// transfer_config frame on every open connection of the server. It is gated on
// the agent having declared storage_role, storage_target or mirror_client (a
// binary that declared none would not understand the frame); a failed or
// timed-out derivation pushes nothing --
// the agent's poll is the backstop and the gateway never pushes a document it
// did not derive.
func (s *Server) pushTransferDocumentPass(serverID string) (sent bool) {
	declared := s.AgentFeatures.Has(serverID, portal.AgentFeatureStorageRole) || s.AgentFeatures.Has(serverID, portal.AgentFeatureStorageTarget) ||
		s.AgentFeatures.Has(serverID, portal.AgentFeatureMirrorClient)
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

// runStorageSweeper fails the storage jobs whose agent went silent and ends
// stalled mirror prefill work (portal.Service.SweepStorageJobs) every
// storageSweepInterval.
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
// debug). kind names the block and only labels the log line.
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
	mirrorDoc := capabilityDoc(serverID, "mirror", req.Mirror, validMirrorCaps)
	mirrorClientDoc := capabilityDoc(serverID, "mirror_client", req.MirrorClient, validMirrorClientCaps)
	if storageDoc != nil || installDoc != nil || mirrorDoc != nil || mirrorClientDoc != nil {
		if err := s.Portal.RecordTransferCapabilities(ctx, serverID, storageDoc, installDoc, mirrorDoc, mirrorClientDoc); err != nil {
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

// Bounds of the telemetry mirror blocks. A list over its bound, or one entry
// that is malformed, is dropped on its own: the rest of the block stays (as
// validInstallCaps does with its targets). A descriptor field out of bounds
// drops its whole type, never the field alone: a type without one of its
// fields would validate sources more loosely than its adapter does.
const (
	maxMirrorCapsTypes       = 32
	maxMirrorCapsTypeFields  = 32 // config fields, and target fields, per type
	maxMirrorCapsTypePresets = 32
	maxMirrorCapsTools       = 32
	maxMirrorCapsUsage       = 256
	maxMirrorCapsTypeNameLen = 32
	// maxMirrorNameLen bounds a source name (its wire rule's longest form),
	// a tool key and a variant group.
	maxMirrorNameLen = 32
	// maxMirrorTokenLen bounds a field's name and kind, an enum value, a
	// preset name and config key, a state, a file name and a server id.
	maxMirrorTokenLen = 64
	// maxMirrorFieldEnum bounds an enum field's values.
	maxMirrorFieldEnum = 64
	// maxMirrorFieldPatternLen bounds a pattern field's regular expression.
	maxMirrorFieldPatternLen = 512
	// maxMirrorValueLen bounds a field default and a preset config value
	// (the portal's own bound on a config value).
	maxMirrorValueLen = 2048
	// maxMirrorPresetRedirectHosts bounds a preset's redirect hosts (the
	// portal's bound on a source's); a host is a DNS name.
	maxMirrorPresetRedirectHosts = 16
	maxMirrorHostLen             = 253
	maxMirrorClientSources       = 256
	maxMirrorClientConfigs       = maxInstallTargets // native plus the WSL roots
	maxMirrorClientFiles         = 8
	maxMirrorClientSetups        = maxInstallTargets
	maxMirrorClientBinaryLen     = 4096
	// maxMirrorClientSetupFlags bounds a setup row's flags (the agent
	// reports five today: hf, no-pypi, apt, oci, docker).
	maxMirrorClientSetupFlags = 8
	// maxMirrorTargetLen bounds a client target: native or wsl:<distro>.
	maxMirrorTargetLen = 128
	// The container environment's bounds: the agent produces 13 names at
	// most (clientcfg.EnvNames), and an entry grows with the extra indexes
	// (the agent leaves the whole environment out past this length).
	maxMirrorClientEnvEntries  = 16
	maxMirrorClientEnvEntryLen = 32 << 10
)

// mirrorEnvNameRE is a container environment entry's name.
var mirrorEnvNameRE = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)

// mirrorSourceCodeRE is a source row's code (mirror.port_unavailable); the
// portal shows it as a label, so anything else reads as none.
var mirrorSourceCodeRE = regexp.MustCompile(`^[a-z0-9_.]+$`)

// mirrorSetupFlagRE is one optional mirror-setup flag a setup row reports
// ("hf", "no-pypi", "apt", "oci", "docker"); the portal only compares them
// with its own names.
var mirrorSetupFlagRE = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)

// agentMirrorCaps is the wire shape of the telemetry "mirror" block (mirrors
// the agent's sample.MirrorCaps).
type agentMirrorCaps = portal.MirrorCaps

// validMirrorCaps parses the block; only a block that is not a JSON object of
// the right shape is invalid. Within it, a types list over
// maxMirrorCapsTypes, a tools map over maxMirrorCapsTools and a usage list
// over maxMirrorCapsUsage are dropped whole. A type that fails
// validMirrorCapsType or repeats a name is dropped on its own, as is a preset
// out of bounds (validMirrorCapsPreset), a tool key that is empty or too long,
// and a usage row without a source or with negative figures. A negative local
// cap reads as none. Lists come back non-nil.
func validMirrorCaps(raw json.RawMessage) (agentMirrorCaps, bool) {
	var c agentMirrorCaps
	if err := json.Unmarshal(raw, &c); err != nil {
		return agentMirrorCaps{}, false
	}
	c.MaxBytes = max(c.MaxBytes, 0)
	c.UsedBytes = max(c.UsedBytes, 0)
	c.Types = sanitizeMirrorCapsTypes(c.Types)
	c.Tools = sanitizeMirrorCapsTools(c.Tools)
	c.Usage = keepRows(c.Usage, maxMirrorCapsUsage, validMirrorCapsUsage)
	return c, true
}

// keepRows filters rows through keep, which may also rewrite a row. The
// result is non-nil, and empty when rows is longer than limit.
func keepRows[T any](rows []T, limit int, keep func(T) (T, bool)) []T {
	out := []T{}
	if len(rows) > limit {
		return out
	}
	for _, r := range rows {
		if r, ok := keep(r); ok {
			out = append(out, r)
		}
	}
	return out
}

// sanitizeMirrorCapsTypes drops the types that fail validMirrorCapsType or
// repeat a name, and normalizes the rest; a list over maxMirrorCapsTypes is
// dropped whole.
func sanitizeMirrorCapsTypes(in []portal.MirrorTypeDTO) []portal.MirrorTypeDTO {
	seen := map[string]bool{}
	return keepRows(in, maxMirrorCapsTypes, func(t portal.MirrorTypeDTO) (portal.MirrorTypeDTO, bool) {
		if !validMirrorCapsType(t) || seen[t.Type] {
			return t, false
		}
		seen[t.Type] = true
		return normalizeMirrorCapsType(t), true
	})
}

// sanitizeMirrorCapsTools drops the tool keys that are empty or too long; a
// map over maxMirrorCapsTools is dropped whole. The result is non-nil.
func sanitizeMirrorCapsTools(in map[string]bool) map[string]bool {
	tools := map[string]bool{}
	if len(in) > maxMirrorCapsTools {
		return tools
	}
	for k, v := range in {
		if k != "" && len(k) <= maxMirrorNameLen {
			tools[k] = v
		}
	}
	return tools
}

// validMirrorCapsUsage keeps a usage row that has a source within bounds and
// no negative figure.
func validMirrorCapsUsage(u portal.MirrorSourceUsage) (portal.MirrorSourceUsage, bool) {
	ok := u.Source != "" && len(u.Source) <= maxMirrorNameLen && u.Entries >= 0 && u.Bytes >= 0 && u.PrefillBytes >= 0
	return u, ok
}

// validMirrorCapsType checks one type descriptor: its name, version, tool key,
// list sizes and every field (validMirrorCapsField).
func validMirrorCapsType(t portal.MirrorTypeDTO) bool {
	if t.Type == "" || len(t.Type) > maxMirrorCapsTypeNameLen || t.AdapterVersion < 0 || len(t.Tool) > maxMirrorNameLen ||
		len(t.ConfigFields) > maxMirrorCapsTypeFields || len(t.TargetFields) > maxMirrorCapsTypeFields ||
		len(t.Presets) > maxMirrorCapsTypePresets {
		return false
	}
	for _, f := range slices.Concat(t.ConfigFields, t.TargetFields) {
		if !validMirrorCapsField(f) {
			return false
		}
	}
	return true
}

// validMirrorCapsField checks one field's name, kind, enum, pattern and
// default against their bounds.
func validMirrorCapsField(f portal.MirrorFieldDTO) bool {
	if f.Name == "" || len(f.Name) > maxMirrorTokenLen || len(f.Kind) > maxMirrorTokenLen || len(f.Enum) > maxMirrorFieldEnum ||
		len(f.Pattern) > maxMirrorFieldPatternLen || len(f.Default) > maxMirrorValueLen {
		return false
	}
	return !slices.ContainsFunc(f.Enum, func(v string) bool { return len(v) > maxMirrorTokenLen })
}

// validMirrorCapsPreset checks one preset's name, variant group, config
// (at most maxMirrorCapsTypeFields values) and redirect hosts.
func validMirrorCapsPreset(p portal.MirrorPresetDTO) bool {
	if p.Name == "" || len(p.Name) > maxMirrorTokenLen || len(p.VariantGroup) > maxMirrorNameLen ||
		len(p.Config) > maxMirrorCapsTypeFields || len(p.RedirectHosts) > maxMirrorPresetRedirectHosts {
		return false
	}
	for k, v := range p.Config {
		if k == "" || len(k) > maxMirrorTokenLen || len(v) > maxMirrorValueLen {
			return false
		}
	}
	return !slices.ContainsFunc(p.RedirectHosts, func(h string) bool { return h == "" || len(h) > maxMirrorHostLen })
}

// normalizeMirrorCapsType drops the presets out of bounds and gives a
// descriptor's lists and maps non-nil values, as the agent marshals them.
func normalizeMirrorCapsType(t portal.MirrorTypeDTO) portal.MirrorTypeDTO {
	if t.ConfigFields == nil {
		t.ConfigFields = []portal.MirrorFieldDTO{}
	}
	if t.TargetFields == nil {
		t.TargetFields = []portal.MirrorFieldDTO{}
	}
	presets := []portal.MirrorPresetDTO{}
	for _, p := range t.Presets {
		if !validMirrorCapsPreset(p) {
			continue
		}
		if p.Config == nil {
			p.Config = map[string]string{}
		}
		if p.RedirectHosts == nil {
			p.RedirectHosts = []string{}
		}
		presets = append(presets, p)
	}
	t.Presets = presets
	return t
}

// agentMirrorClientCaps is the wire shape of the telemetry "mirror_client"
// block (mirrors the agent's sample.MirrorClientCaps).
type agentMirrorClientCaps = portal.MirrorClientCaps

// validMirrorClientCaps parses the block; only a block that is not a JSON
// object of the right shape is invalid. Within it, a port (the main port,
// the OCI base port, a source row's own port) outside 0..65535 reads as 0
// and a bridge address that is not an IP as none; a sources,
// config or setup list over its bound is dropped whole, and a row whose
// strings are out of bounds on its own. A setup row is also dropped when its
// binary is not an absolute path or holds a control character: the binary
// opens the setup command the portal prints (which shell-quotes it), and a
// leading dash would read as a sudo option. Lists come back non-nil.
func validMirrorClientCaps(raw json.RawMessage) (agentMirrorClientCaps, bool) {
	var c agentMirrorClientCaps
	if err := json.Unmarshal(raw, &c); err != nil {
		return agentMirrorClientCaps{}, false
	}
	c.Port = mirrorPortOrZero(c.Port)
	c.OCIBasePort = mirrorPortOrZero(c.OCIBasePort)
	if c.BridgeAddr != "" {
		if _, err := netip.ParseAddr(c.BridgeAddr); err != nil {
			c.BridgeAddr = ""
		}
	}
	c.Sources = keepRows(c.Sources, maxMirrorClientSources, validMirrorClientSource)
	c.Config = keepRows(c.Config, maxMirrorClientConfigs, validMirrorClientConfigRow)
	c.Setup = keepRows(c.Setup, maxMirrorClientSetups, func(st portal.MirrorSetupStatus) (portal.MirrorSetupStatus, bool) {
		return st, validMirrorClientSetup(st)
	})
	if !validMirrorContainerEnv(c.ContainerEnv) {
		c.ContainerEnv = nil
	}
	return c, true
}

// mirrorPortOrZero is p, or 0 outside 0..65535.
func mirrorPortOrZero(p int) int {
	if p < 0 || p > 65535 {
		return 0
	}
	return p
}

// validMirrorClientSource keeps a source row whose strings are in bounds. Its
// own port reads as 0 outside 0..65535, and its code as none unless it is a
// token of mirrorSourceCodeRE within maxMirrorTokenLen.
func validMirrorClientSource(src portal.MirrorSourceStatus) (portal.MirrorSourceStatus, bool) {
	ok := src.Name != "" && len(src.Name) <= maxMirrorNameLen && len(src.State) <= maxMirrorTokenLen && len(src.ActiveServerID) <= maxMirrorTokenLen
	src.Port = mirrorPortOrZero(src.Port)
	if len(src.Code) > maxMirrorTokenLen || (src.Code != "" && !mirrorSourceCodeRE.MatchString(src.Code)) {
		src.Code = ""
	}
	return src, ok
}

// validMirrorClientConfigRow keeps a valid config row, with a non-nil file
// list.
func validMirrorClientConfigRow(cfg portal.MirrorConfigStatus) (portal.MirrorConfigStatus, bool) {
	if !validMirrorClientConfig(cfg) {
		return cfg, false
	}
	if cfg.Files == nil {
		cfg.Files = []portal.MirrorConfigFile{}
	}
	return cfg, true
}

// validMirrorContainerEnv checks the container environment: at most
// maxMirrorClientEnvEntries NAME=value entries, each within
// maxMirrorClientEnvEntryLen and free of control characters. The portal
// prints it, so one bad entry drops the whole environment.
func validMirrorContainerEnv(env []string) bool {
	if len(env) > maxMirrorClientEnvEntries {
		return false
	}
	for _, kv := range env {
		name, value, ok := strings.Cut(kv, "=")
		if !ok || len(kv) > maxMirrorClientEnvEntryLen || !mirrorEnvNameRE.MatchString(name) ||
			strings.ContainsFunc(value, unicode.IsControl) {
			return false
		}
	}
	return true
}

// validMirrorClientConfig checks one config row's target, state and files.
func validMirrorClientConfig(cfg portal.MirrorConfigStatus) bool {
	if cfg.Target == "" || len(cfg.Target) > maxMirrorTargetLen || len(cfg.State) > maxMirrorTokenLen || len(cfg.Files) > maxMirrorClientFiles {
		return false
	}
	return !slices.ContainsFunc(cfg.Files, func(f portal.MirrorConfigFile) bool {
		return len(f.Name) > maxMirrorTokenLen || len(f.State) > maxMirrorTokenLen
	})
}

// validMirrorClientSetup checks one setup row's target, state, binary
// (empty, or an absolute path without control characters) and flags (at
// most maxMirrorClientSetupFlags tokens of mirrorSetupFlagRE).
func validMirrorClientSetup(st portal.MirrorSetupStatus) bool {
	if st.Target == "" || len(st.Target) > maxMirrorTargetLen || len(st.State) > maxMirrorTokenLen || len(st.Binary) > maxMirrorClientBinaryLen {
		return false
	}
	if len(st.Flags) > maxMirrorClientSetupFlags || slices.ContainsFunc(st.Flags, func(f string) bool { return !mirrorSetupFlagRE.MatchString(f) }) {
		return false
	}
	return st.Binary == "" || (strings.HasPrefix(st.Binary, "/") && !strings.ContainsFunc(st.Binary, unicode.IsControl))
}
