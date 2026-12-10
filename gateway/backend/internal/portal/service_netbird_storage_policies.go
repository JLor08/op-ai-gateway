// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"log/slog"
	"op-ai-gateway/internal/netbird"
	"op-ai-gateway/internal/routing"
	"slices"
	"sort"
	"strconv"
	"time"
)

const (
	// StoragePolicyPrefix is the name prefix of the managed policy that lets
	// target AI servers reach one storage server's listener for copy jobs on
	// the mesh path: "op-gw-storage-<storage server id>". It deliberately does
	// not start with NetbirdManagedPolicyPrefix ("op-gw-access-"), so the status
	// endpoint's managed_policy_count never counts these, and it differs from
	// NetbirdRPCPolicyPrefix, so the families never delete each other's policies.
	StoragePolicyPrefix = "op-gw-storage-"
	// StorageCopyPolicyLinger is how long a storage policy rule outlives the
	// last copy job that needed it, measured from the job's FinishedAt.
	StorageCopyPolicyLinger = 24 * time.Hour
	// netbirdStoragePolicyPurpose is the managedPolicyDescription purpose of
	// the per-storage-server "op-gw-storage-<id>" policy.
	netbirdStoragePolicyPurpose = "copy target → storage listener (listen port)"
)

// storageRule is one grant of a storage policy: a target server's tracking
// group may open the listen port on the storage server's tracking group.
// DestGroupID is the storage server's group, kept in the rule so drift of the
// destination is detected like drift of the source.
type storageRule struct {
	SourceGroupID string
	DestGroupID   string
	Port          string
}

func sortStorageRules(rules []storageRule) {
	sort.Slice(rules, func(i, j int) bool {
		a, b := rules[i], rules[j]
		if a.SourceGroupID != b.SourceGroupID {
			return a.SourceGroupID < b.SourceGroupID
		}
		if a.DestGroupID != b.DestGroupID {
			return a.DestGroupID < b.DestGroupID
		}
		return a.Port < b.Port
	})
}

// storageJobNeedsPolicy reports whether a copy job keeps its rule: queued and
// running jobs always, a finished one while it is younger than the linger. A
// copy that finished without ever starting (cancelled while queued) never used
// the path and does not linger.
func storageJobNeedsPolicy(job routing.StorageJob, now time.Time) bool {
	if job.Kind != routing.StorageJobCopy {
		return false
	}
	if !routing.IsTerminalStorageJobState(job.State) {
		return true
	}
	return job.StartedAt != nil && job.FinishedAt != nil && now.Sub(*job.FinishedAt) < StorageCopyPolicyLinger
}

// desiredStorageRules groups the grants every mesh-path copy job needs by
// storage server id. Mesh-ness is decided the way copyNetworkPath decides it
// (both servers NetBird-enabled with a tracking group and a mesh address); ports
// holds the listen port of each storage server whose listener is reachable
// (the capability report copyNetworkPath reads), and a server without an
// entry gets no rule, as its jobs cannot take any path. A job on the LAN path,
// or whose servers are gone, gets none. Grants are deduplicated (several jobs
// of one target share one) and sorted so the desired policy is stable.
func desiredStorageRules(jobs []routing.StorageJob, servers map[string]routing.AIServer, ports map[string]int, now time.Time) map[string][]storageRule {
	out := map[string][]storageRule{}
	for _, job := range jobs {
		if !storageJobNeedsPolicy(job, now) {
			continue
		}
		src, okSrc := servers[job.SourceServerID]
		dst, okDst := servers[job.TargetServerID]
		port := ports[job.SourceServerID]
		if !okSrc || !okDst || port <= 0 || port > 65535 || !netbirdMeshReady(src) || !netbirdMeshReady(dst) {
			continue
		}
		r := storageRule{SourceGroupID: dst.NetbirdGroupID, DestGroupID: src.NetbirdGroupID, Port: strconv.Itoa(port)}
		if !slices.Contains(out[src.ID], r) {
			out[src.ID] = append(out[src.ID], r)
		}
	}
	for id := range out {
		sortStorageRules(out[id])
	}
	return out
}

// storageFamily is the "op-gw-storage-<id>" policy family.
var storageFamily = storageRuleFamily{prefix: StoragePolicyPrefix, purpose: netbirdStoragePolicyPurpose, label: "storage"}

// desiredStoragePolicyRequest builds the "op-gw-storage-<storage server id>"
// policy: one accept/tcp/unidirectional rule per target group, each opening the
// listen port only. Rules are named by position, which the sorted grants keep
// stable.
func desiredStoragePolicyRequest(storage routing.AIServer, rules []storageRule) netbird.PolicyRequest {
	return storageFamily.request(storage, rules)
}

// storagePolicyInputs reads what the desired rules derive from: every queued
// or running copy (ActiveStorageJobs, unbounded, so nothing active is ever
// dropped), the copies that ran and finished inside the linger
// (StorageCopyJobsFinishedSince, routing columns only) and the listen port of
// each storage server whose listener is reachable. Read-only apart from
// byID, which it patches: for an active copy whose fresh derivation fails, the
// last good mesh derivation (deriveCopyGraced) stands in for the address and
// port while that failure is within CopyDerivationGrace, so a blip does not delete
// the rule under a running copy. Any store error is returned whole: a caller
// that acts on a partial list would delete policies of copies it failed to
// read.
func (s *Service) storagePolicyInputs(ctx context.Context, servers []routing.AIServer, byID map[string]routing.AIServer, now time.Time) ([]routing.StorageJob, map[string]int, error) {
	active, err := s.routes.ActiveStorageJobs(ctx)
	if err != nil {
		return nil, nil, err
	}
	finished, err := s.routes.StorageCopyJobsFinishedSince(ctx, now.Add(-StorageCopyPolicyLinger))
	if err != nil {
		return nil, nil, err
	}
	jobs := slices.Concat(active, finished)
	ports := map[string]int{}
	for _, srv := range servers {
		if !srv.HasRole(routing.ServerRoleStorage) {
			continue
		}
		st, err := s.storageStatusErr(ctx, srv)
		if err != nil {
			return nil, nil, err
		}
		if storageListenerReachable(st) == nil {
			ports[srv.ID] = st.ListenPort
		}
	}
	for _, job := range active {
		if job.Kind == routing.StorageJobCopy {
			s.applyLastGoodMesh(job, byID, ports, now)
		}
	}
	return jobs, ports, nil
}

// applyLastGoodMesh lets an active copy keep its rule across a transient
// failure of the fresh derivation: when the source's listener port is missing,
// or either server lost its mesh address, and the copy's last good derivation
// was a mesh path, the remembered address and port are used (both servers must
// still carry a tracking group). Only within CopyDerivationGrace of the first
// failure the sweeper recorded; later the rule goes, as the copy fails.
func (s *Service) applyLastGoodMesh(job routing.StorageJob, byID map[string]routing.AIServer, ports map[string]int, now time.Time) {
	src, okSrc := byID[job.SourceServerID]
	dst, okDst := byID[job.TargetServerID]
	if !okSrc || !okDst || !serverHasGroup(src) || !serverHasGroup(dst) {
		return
	}
	if ports[src.ID] > 0 && netbirdMeshReady(src) && netbirdMeshReady(dst) {
		return
	}
	s.storage.mu.Lock()
	good, ok := s.storage.copyGood[job.ID]
	since, failing := s.storage.copyFailSince[job.ID]
	s.storage.mu.Unlock()
	if !ok || !good.path.Mesh || len(good.path.RequesterAddrs) == 0 || (failing && now.Sub(since) >= CopyDerivationGrace) {
		return
	}
	if ports[src.ID] <= 0 {
		ports[src.ID] = good.path.Port
	}
	if src.NetbirdIP == "" {
		src.NetbirdIP = good.path.Host
		byID[src.ID] = src
	}
	if dst.NetbirdIP == "" {
		dst.NetbirdIP = good.path.RequesterAddrs[0]
		byID[dst.ID] = dst
	}
}

// reconcileStoragePoliciesWith creates, updates and deletes the per-storage
// server policies against an already-fetched policy list. It must run under
// policyMu. Policies with the prefix whose storage server has no rule anymore
// are removed. A store error skips the whole pass: nothing is created or
// deleted from a job list that could not be read. Best-effort, errors are
// Debug-logged.
func (s *Service) reconcileStoragePoliciesWith(ctx context.Context, ncfg netbird.Config, servers []routing.AIServer, policies []netbird.Policy) {
	byID := make(map[string]routing.AIServer, len(servers))
	for _, srv := range servers {
		byID[srv.ID] = srv
	}
	now := s.clock().UTC()
	jobs, ports, err := s.storagePolicyInputs(ctx, servers, byID, now)
	if err != nil {
		slog.Debug("storage policy reconcile: read jobs", "error", err)
		return
	}
	desired := desiredStorageRules(jobs, byID, ports, now)
	storageFamily.sync(ctx, ncfg, byID, desired, policies)
}

// storagePolicyPassTimeout bounds a pass run for a request or a capability
// change, which must not depend on (or be cut by) the caller's context.
const storagePolicyPassTimeout = 30 * time.Second

// reconcileStoragePoliciesDetached runs one pass on a context detached from
// the caller's, bounded by storagePolicyPassTimeout.
func (s *Service) reconcileStoragePoliciesDetached(ctx context.Context) {
	s.reconcileFamilyDetached(ctx, s.reconcileStoragePolicies)
}

// reconcileStoragePoliciesAsync starts a background pass, tracked like the
// other policy side effects.
func (s *Service) reconcileStoragePoliciesAsync() {
	s.reconcileFamilyAsync(s.reconcileStoragePolicies)
}

// reconcileStoragePolicies is the synchronous hook of copy job creation: it
// reconciles the storage policy family on its own policy snapshot, so the rule
// for a new copy exists before the target first connects. Gated on the module
// and on policy management; best-effort and never fails the request.
func (s *Service) reconcileStoragePolicies(ctx context.Context) {
	s.reconcileFamilyLocked(ctx, storageFamily.label, s.reconcileStoragePoliciesWith)
}
