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
	// The mirror part: prefill runs, fills, cache deletes, and the artifact
	// paths over all prefill runs (a run is capped at 20 000 paths,
	// mirror.prefill_too_large).
	maxTransferReportMirrorPrefill = 64
	maxTransferReportMirrorFills   = 256
	maxTransferReportMirrorDeletes = 64
	maxTransferReportMirrorPaths   = 20000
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
	if len(rep.Jobs) > maxTransferReportJobs || len(rep.HFLists) > maxTransferReportHFLists || !mirrorReportWithinBounds(rep.Mirror) {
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

// mirrorReportWithinBounds reports whether a report's mirror part (nil
// passes) stays within the maxTransferReportMirror* bounds.
func mirrorReportWithinBounds(m *portal.AgentMirrorReport) bool {
	if m == nil {
		return true
	}
	if len(m.Prefill) > maxTransferReportMirrorPrefill || len(m.Fills) > maxTransferReportMirrorFills || len(m.CacheDeletes) > maxTransferReportMirrorDeletes {
		return false
	}
	paths := 0
	for _, run := range m.Prefill {
		for _, a := range run.Artifacts {
			paths += len(a.Paths)
			if paths > maxTransferReportMirrorPaths {
				return false
			}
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
// validInstallCaps does with its targets).
const (
	maxMirrorCapsTypes        = 32
	maxMirrorCapsTypeFields   = 32 // config fields, and target fields, per type
	maxMirrorCapsTypePresets  = 32
	maxMirrorCapsTools        = 32
	maxMirrorCapsUsage        = 256
	maxMirrorClientSources    = 256
	maxMirrorClientConfigs    = maxInstallTargets // native plus the WSL roots
	maxMirrorClientFiles      = 8
	maxMirrorClientSetups     = maxInstallTargets
	maxMirrorClientBinaryLen  = 4096
	maxMirrorCapsTypeNameLen  = 32
	maxMirrorCapsSourceLength = 32 // a source name's longest form
)

// agentMirrorCaps is the wire shape of the telemetry "mirror" block (mirrors
// the agent's sample.MirrorCaps).
type agentMirrorCaps = portal.MirrorCaps

// validMirrorCaps parses the block; only a block that is not a JSON object of
// the right shape is invalid. Within it, a types list over
// maxMirrorCapsTypes, a tools map over maxMirrorCapsTools and a usage list
// over maxMirrorCapsUsage are dropped whole; a type without a name, with a
// negative adapter version, a repeated name, or more fields or presets than
// allowed is dropped on its own, as is a usage row without a source or with
// negative figures. A negative local cap reads as none. Lists come back
// non-nil.
func validMirrorCaps(raw json.RawMessage) (agentMirrorCaps, bool) {
	var c agentMirrorCaps
	if err := json.Unmarshal(raw, &c); err != nil {
		return agentMirrorCaps{}, false
	}
	c.MaxBytes = max(c.MaxBytes, 0)
	types := []portal.MirrorTypeDTO{}
	if len(c.Types) <= maxMirrorCapsTypes {
		seen := map[string]bool{}
		for _, t := range c.Types {
			if !validMirrorCapsType(t) || seen[t.Type] {
				continue
			}
			seen[t.Type] = true
			types = append(types, normalizeMirrorCapsType(t))
		}
	}
	c.Types = types
	if c.Tools == nil || len(c.Tools) > maxMirrorCapsTools {
		c.Tools = map[string]bool{}
	}
	usage := []portal.MirrorSourceUsage{}
	if len(c.Usage) <= maxMirrorCapsUsage {
		for _, u := range c.Usage {
			if u.Source == "" || len(u.Source) > maxMirrorCapsSourceLength || u.Entries < 0 || u.Bytes < 0 || u.PrefillBytes < 0 {
				continue
			}
			usage = append(usage, u)
		}
	}
	c.Usage = usage
	return c, true
}

// validMirrorCapsType checks one type descriptor's name, version and list
// sizes.
func validMirrorCapsType(t portal.MirrorTypeDTO) bool {
	return t.Type != "" && len(t.Type) <= maxMirrorCapsTypeNameLen && t.AdapterVersion >= 0 &&
		len(t.ConfigFields) <= maxMirrorCapsTypeFields && len(t.TargetFields) <= maxMirrorCapsTypeFields &&
		len(t.Presets) <= maxMirrorCapsTypePresets
}

// normalizeMirrorCapsType gives a descriptor's lists and maps non-nil values,
// as the agent marshals them.
func normalizeMirrorCapsType(t portal.MirrorTypeDTO) portal.MirrorTypeDTO {
	if t.ConfigFields == nil {
		t.ConfigFields = []portal.MirrorFieldDTO{}
	}
	if t.TargetFields == nil {
		t.TargetFields = []portal.MirrorFieldDTO{}
	}
	if t.Presets == nil {
		t.Presets = []portal.MirrorPresetDTO{}
	}
	for i := range t.Presets {
		if t.Presets[i].Config == nil {
			t.Presets[i].Config = map[string]string{}
		}
		if t.Presets[i].RedirectHosts == nil {
			t.Presets[i].RedirectHosts = []string{}
		}
	}
	return t
}

// agentMirrorClientCaps is the wire shape of the telemetry "mirror_client"
// block (mirrors the agent's sample.MirrorClientCaps).
type agentMirrorClientCaps = portal.MirrorClientCaps

// validMirrorClientCaps parses the block; only a block that is not a JSON
// object of the right shape is invalid. Within it, a port outside 0..65535
// reads as 0 and a bridge address that is not an IP as none; a sources,
// config or setup list over its bound is dropped whole, and a config row
// with too many files, or a setup row whose binary is too long or holds a
// control character (an admin pastes it into a root shell), on its own.
// Lists come back non-nil.
func validMirrorClientCaps(raw json.RawMessage) (agentMirrorClientCaps, bool) {
	var c agentMirrorClientCaps
	if err := json.Unmarshal(raw, &c); err != nil {
		return agentMirrorClientCaps{}, false
	}
	if c.Port < 0 || c.Port > 65535 {
		c.Port = 0
	}
	if c.BridgeAddr != "" {
		if _, err := netip.ParseAddr(c.BridgeAddr); err != nil {
			c.BridgeAddr = ""
		}
	}
	if c.Sources == nil || len(c.Sources) > maxMirrorClientSources {
		c.Sources = []portal.MirrorSourceStatus{}
	}
	configs := []portal.MirrorConfigStatus{}
	if len(c.Config) <= maxMirrorClientConfigs {
		for _, cfg := range c.Config {
			if len(cfg.Files) > maxMirrorClientFiles {
				continue
			}
			if cfg.Files == nil {
				cfg.Files = []portal.MirrorConfigFile{}
			}
			configs = append(configs, cfg)
		}
	}
	c.Config = configs
	setups := []portal.MirrorSetupStatus{}
	if len(c.Setup) <= maxMirrorClientSetups {
		for _, st := range c.Setup {
			if len(st.Binary) > maxMirrorClientBinaryLen || strings.ContainsFunc(st.Binary, unicode.IsControl) {
				continue
			}
			setups = append(setups, st)
		}
	}
	c.Setup = setups
	return c, true
}
