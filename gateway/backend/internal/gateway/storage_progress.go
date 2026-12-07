// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"op-ai-gateway/internal/portal"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Bounds of what an agent's progress report may keep in memory.
const (
	maxProgressCurrentFileBytes = 512
	maxProgressPhaseBytes       = 32
)

// storageProgressRegistry keeps the newest progress report of each running
// storage job, in memory only (progress is volatile; the job's outcome is what
// is persisted). Usable at its zero value and safe for concurrent use.
type storageProgressRegistry struct {
	mu      sync.Mutex
	entries map[string]storageProgressEntry
}

type storageProgressEntry struct {
	serverID string
	progress portal.StorageJobProgressDTO
	at       time.Time
}

// Set records rep as the job's newest progress: sizes and rates are clamped to
// >= 0, the phase and current file are length-bounded, and the ETA is derived
// from the rate (nil while the rate is zero).
func (r *storageProgressRegistry) Set(serverID string, rep portal.AgentTransferJobReport, now time.Time) {
	if r == nil || rep.JobID == "" {
		return
	}
	done, total, rate := max(rep.BytesDone, 0), max(rep.BytesTotal, 0), max(rep.RateBPS, 0)
	dto := portal.StorageJobProgressDTO{
		Phase:       clampUTF8(rep.Phase, maxProgressPhaseBytes),
		BytesDone:   done,
		BytesTotal:  total,
		RateBPS:     rate,
		CurrentFile: clampUTF8(rep.CurrentFile, maxProgressCurrentFileBytes),
		UpdatedAt:   now,
	}
	if rate > 0 && total > 0 {
		var eta int64
		if remaining := total - done; remaining > 0 {
			eta = (remaining + rate - 1) / rate
		}
		dto.ETASeconds = &eta
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.entries == nil {
		r.entries = map[string]storageProgressEntry{}
	}
	r.entries[rep.JobID] = storageProgressEntry{serverID: serverID, progress: dto, at: now}
}

// Get returns the job's newest progress.
func (r *storageProgressRegistry) Get(jobID string) (portal.StorageJobProgressDTO, bool) {
	if r == nil {
		return portal.StorageJobProgressDTO{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.entries[jobID]
	return e.progress, ok
}

// LastReport returns when the job's newest progress arrived (the sweeper's
// silence measure).
func (r *storageProgressRegistry) LastReport(jobID string) (time.Time, bool) {
	if r == nil {
		return time.Time{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.entries[jobID]
	return e.at, ok
}

// Forget drops the job's progress.
func (r *storageProgressRegistry) Forget(jobID string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.entries, jobID)
}

// prune drops every entry older than maxAge, so the progress of a job that
// ended without a terminal report (swept, cancelled) does not stay forever.
func (r *storageProgressRegistry) prune(now time.Time, maxAge time.Duration) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, e := range r.entries {
		if now.Sub(e.at) > maxAge {
			delete(r.entries, id)
		}
	}
}

// clampUTF8 cuts s to at most n bytes without splitting a rune.
func clampUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return strings.ToValidUTF8(s, "")
}
