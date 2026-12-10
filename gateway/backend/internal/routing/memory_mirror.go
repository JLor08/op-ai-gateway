// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"op-ai-gateway/internal/storeerr"
	"slices"
	"time"
)

// The memory store mirrors the SQL drivers' read-back shape: slices and maps
// are cloned on the way in and out and read back non-nil, and times are UTC.

func cloneStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return slices.Clone(in)
}

func cloneMirrorSource(s MirrorSource) MirrorSource {
	s.RedirectHosts = cloneStrings(s.RedirectHosts)
	s.CreatedAt, s.UpdatedAt = s.CreatedAt.UTC(), s.UpdatedAt.UTC()
	return s
}

func cloneMirrorProfile(p MirrorProfile) MirrorProfile {
	if p.Target == nil {
		p.Target = map[string]string{}
	} else {
		p.Target = maps.Clone(p.Target)
	}
	p.Sources = append([]MirrorProfileSource{}, p.Sources...)
	p.Prefill = append([]MirrorPrefillEntry{}, p.Prefill...)
	p.CreatedAt, p.UpdatedAt = p.CreatedAt.UTC(), p.UpdatedAt.UTC()
	return p
}

func cloneStorageMirrorSettings(st StorageMirrorSettings) StorageMirrorSettings {
	st.Sources = append([]StorageMirrorSource{}, st.Sources...)
	SortStorageMirrorSources(st.Sources)
	st.UpdatedAt = st.UpdatedAt.UTC()
	return st
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := t.UTC()
	return &v
}

func cloneMirrorPrefillFill(f MirrorPrefillFill) MirrorPrefillFill {
	f.Paths = cloneStrings(f.Paths)
	f.ProgressAt = cloneTimePtr(f.ProgressAt)
	return f
}

func cloneMirrorPrefillRun(r MirrorPrefillRun) MirrorPrefillRun {
	r.CreatedAt = r.CreatedAt.UTC()
	r.StartedAt, r.FinishedAt, r.ProgressAt = cloneTimePtr(r.StartedAt), cloneTimePtr(r.FinishedAt), cloneTimePtr(r.ProgressAt)
	r.Entries = append([]MirrorPrefillEntry{}, r.Entries...)
	r.Results = append([]MirrorPrefillResult{}, r.Results...)
	slices.SortFunc(r.Results, func(a, b MirrorPrefillResult) int { return cmp.Compare(a.Position, b.Position) })
	fills := make([]MirrorPrefillFill, 0, len(r.Fills))
	for _, f := range r.Fills {
		fills = append(fills, cloneMirrorPrefillFill(f))
	}
	SortMirrorPrefillFills(fills)
	r.Fills = fills
	return r
}

func cloneMirrorCacheDelete(d MirrorCacheDelete) MirrorCacheDelete {
	d.CreatedAt = d.CreatedAt.UTC()
	d.FinishedAt = cloneTimePtr(d.FinishedAt)
	d.ProgressAt = cloneTimePtr(d.ProgressAt)
	return d
}

func (m *MemoryStore) MirrorSources(_ context.Context) ([]MirrorSource, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]MirrorSource, 0, len(m.mirrorSources))
	for _, s := range m.mirrorSources {
		out = append(out, cloneMirrorSource(s))
	}
	SortMirrorSources(out)
	return out, nil
}

// mirrorSourceNameTakenLocked reports whether another source than id holds
// name (the unique name column).
func (m *MemoryStore) mirrorSourceNameTakenLocked(id, name string) bool {
	for _, s := range m.mirrorSources {
		if s.ID != id && s.Name == name {
			return true
		}
	}
	return false
}

func (m *MemoryStore) CreateMirrorSource(_ context.Context, src MirrorSource) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.mirrorSources[src.ID]; ok || m.mirrorSourceNameTakenLocked(src.ID, src.Name) {
		return ErrMirrorNameTaken
	}
	m.mirrorSources[src.ID] = cloneMirrorSource(src)
	return nil
}

func (m *MemoryStore) UpdateMirrorSource(_ context.Context, src MirrorSource) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.mirrorSources[src.ID]
	if !ok {
		return ErrMirrorNotFound
	}
	if m.mirrorSourceNameTakenLocked(src.ID, src.Name) {
		return ErrMirrorNameTaken
	}
	src.CreatedAt = cur.CreatedAt
	m.mirrorSources[src.ID] = cloneMirrorSource(src)
	return nil
}

func (m *MemoryStore) DeleteMirrorSource(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.mirrorSources[id]; !ok {
		return ErrMirrorNotFound
	}
	delete(m.mirrorSources, id)
	return nil
}

func (m *MemoryStore) MirrorProfiles(_ context.Context) ([]MirrorProfile, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]MirrorProfile, 0, len(m.mirrorProfiles))
	for _, p := range m.mirrorProfiles {
		out = append(out, cloneMirrorProfile(p))
	}
	SortMirrorProfiles(out)
	return out, nil
}

// checkMirrorProfileLocked mirrors the profile's unique name and the
// (profile_id, source_id) primary key of its sources.
func (m *MemoryStore) checkMirrorProfileLocked(p MirrorProfile) error {
	for _, other := range m.mirrorProfiles {
		if other.ID != p.ID && other.Name == p.Name {
			return ErrMirrorNameTaken
		}
	}
	seen := make(map[string]bool, len(p.Sources))
	for _, s := range p.Sources {
		if seen[s.SourceID] {
			return storeerr.ErrConflict
		}
		seen[s.SourceID] = true
	}
	return nil
}

func (m *MemoryStore) CreateMirrorProfile(_ context.Context, p MirrorProfile) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.mirrorProfiles[p.ID]; ok {
		return ErrMirrorNameTaken
	}
	if err := m.checkMirrorProfileLocked(p); err != nil {
		return err
	}
	m.mirrorProfiles[p.ID] = cloneMirrorProfile(p)
	return nil
}

func (m *MemoryStore) UpdateMirrorProfile(_ context.Context, p MirrorProfile) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.mirrorProfiles[p.ID]
	if !ok {
		return ErrMirrorNotFound
	}
	if err := m.checkMirrorProfileLocked(p); err != nil {
		return err
	}
	p.CreatedAt = cur.CreatedAt
	m.mirrorProfiles[p.ID] = cloneMirrorProfile(p)
	return nil
}

func (m *MemoryStore) DeleteMirrorProfile(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.mirrorProfiles[id]; !ok {
		return ErrMirrorNotFound
	}
	delete(m.mirrorProfiles, id)
	return nil
}

func (m *MemoryStore) StorageMirrorSettingsAll(_ context.Context) ([]StorageMirrorSettings, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]StorageMirrorSettings, 0, len(m.storageMirror))
	for _, st := range m.storageMirror {
		out = append(out, cloneStorageMirrorSettings(st))
	}
	SortStorageMirrorSettings(out)
	return out, nil
}

// PutStorageMirrorSettings mirrors the server foreign key and the
// (server_id, source_id) primary key of the served sources.
func (m *MemoryStore) PutStorageMirrorSettings(_ context.Context, st StorageMirrorSettings) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.servers[st.ServerID]; !ok {
		return storeerr.ErrNotFound
	}
	seen := make(map[string]bool, len(st.Sources))
	for _, s := range st.Sources {
		if seen[s.SourceID] {
			return storeerr.ErrConflict
		}
		seen[s.SourceID] = true
	}
	m.storageMirror[st.ServerID] = cloneStorageMirrorSettings(st)
	return nil
}

// mirrorIdentityKey mirrors the (server_id, kind) primary key of
// mirror_identities.
type mirrorIdentityKey struct{ serverID, kind string }

func (m *MemoryStore) MirrorIdentities(_ context.Context) ([]MirrorIdentity, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]MirrorIdentity, 0, len(m.mirrorIdentities))
	for _, id := range m.mirrorIdentities {
		out = append(out, id)
	}
	SortMirrorIdentities(out)
	return out, nil
}

func (m *MemoryStore) PutMirrorIdentity(_ context.Context, id MirrorIdentity) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.servers[id.ServerID]; !ok {
		return storeerr.ErrNotFound
	}
	id.KeyCreatedAt, id.UpdatedAt = id.KeyCreatedAt.UTC(), id.UpdatedAt.UTC()
	m.mirrorIdentities[mirrorIdentityKey{id.ServerID, id.Kind}] = id
	return nil
}

func (m *MemoryStore) DeleteMirrorIdentity(_ context.Context, serverID, kind string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := mirrorIdentityKey{serverID, kind}
	if _, ok := m.mirrorIdentities[k]; !ok {
		return ErrMirrorNotFound
	}
	delete(m.mirrorIdentities, k)
	return nil
}

// checkMirrorPrefillResults mirrors the (run_id, position) primary key.
func checkMirrorPrefillResults(results []MirrorPrefillResult) error {
	seen := make(map[int]bool, len(results))
	for _, r := range results {
		if seen[r.Position] {
			return storeerr.ErrConflict
		}
		seen[r.Position] = true
	}
	return nil
}

// CreateMirrorPrefillRun mirrors the run's primary key and the primary keys
// of the results and fills it carries.
func (m *MemoryStore) CreateMirrorPrefillRun(_ context.Context, run MirrorPrefillRun) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.mirrorPrefillRuns[run.ID]; ok {
		return storeerr.ErrConflict
	}
	if err := checkMirrorPrefillResults(run.Results); err != nil {
		return err
	}
	type fillKey struct{ server, source string }
	seen := make(map[fillKey]bool, len(run.Fills))
	for _, f := range run.Fills {
		k := fillKey{f.ServerID, f.SourceName}
		if seen[k] {
			return storeerr.ErrConflict
		}
		seen[k] = true
	}
	m.mirrorPrefillRuns[run.ID] = cloneMirrorPrefillRun(run)
	return nil
}

func (m *MemoryStore) UpdateMirrorPrefillRun(_ context.Context, run MirrorPrefillRun) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.mirrorPrefillRuns[run.ID]
	if !ok {
		return ErrMirrorNotFound
	}
	cur.ResolverServerID, cur.State, cur.Code = run.ResolverServerID, run.State, run.Code
	cur.StartedAt, cur.FinishedAt, cur.ProgressAt = cloneTimePtr(run.StartedAt), cloneTimePtr(run.FinishedAt), cloneTimePtr(run.ProgressAt)
	m.mirrorPrefillRuns[run.ID] = cur
	return nil
}

func (m *MemoryStore) MirrorPrefillRuns(_ context.Context, profileID string, limit int) ([]MirrorPrefillRun, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]MirrorPrefillRun, 0)
	for _, r := range m.mirrorPrefillRuns {
		if r.ProfileID == profileID {
			out = append(out, cloneMirrorPrefillRun(r))
		}
	}
	SortMirrorPrefillRunsNewestFirst(out)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MemoryStore) ActiveMirrorPrefillRuns(_ context.Context) ([]MirrorPrefillRun, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]MirrorPrefillRun, 0)
	for _, r := range m.mirrorPrefillRuns {
		if IsActiveMirrorPrefillState(r.State) {
			out = append(out, cloneMirrorPrefillRun(r))
		}
	}
	SortMirrorPrefillRunsOldestFirst(out)
	return out, nil
}

func (m *MemoryStore) PutMirrorPrefillResults(_ context.Context, runID string, results []MirrorPrefillResult) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.mirrorPrefillRuns[runID]
	if !ok {
		return ErrMirrorNotFound
	}
	if err := checkMirrorPrefillResults(results); err != nil {
		return err
	}
	cur.Results = results
	m.mirrorPrefillRuns[runID] = cloneMirrorPrefillRun(cur)
	return nil
}

func (m *MemoryStore) PutMirrorPrefillFill(_ context.Context, runID string, fill MirrorPrefillFill) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.mirrorPrefillRuns[runID]
	if !ok {
		return ErrMirrorNotFound
	}
	fills := slices.DeleteFunc(slices.Clone(cur.Fills), func(f MirrorPrefillFill) bool {
		return f.ServerID == fill.ServerID && f.SourceName == fill.SourceName
	})
	fills = append(fills, fill)
	cur.Fills = fills
	m.mirrorPrefillRuns[runID] = cloneMirrorPrefillRun(cur)
	return nil
}

// CreateMirrorCacheDelete mirrors the server foreign key and the primary key.
func (m *MemoryStore) CreateMirrorCacheDelete(_ context.Context, d MirrorCacheDelete) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.servers[d.ServerID]; !ok {
		return storeerr.ErrNotFound
	}
	if _, ok := m.mirrorCacheDeletes[d.ID]; ok {
		return storeerr.ErrConflict
	}
	m.mirrorCacheDeletes[d.ID] = cloneMirrorCacheDelete(d)
	return nil
}

func (m *MemoryStore) FinishMirrorCacheDelete(_ context.Context, id, state, code string, entries, bytes int64, at time.Time) error {
	if !IsTerminalMirrorCacheDeleteState(state) {
		return fmt.Errorf("finish mirror cache delete: %q is not a terminal state", state)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.mirrorCacheDeletes[id]
	if !ok {
		return ErrMirrorNotFound
	}
	d.State, d.Code, d.Entries, d.Bytes, d.FinishedAt = state, code, entries, bytes, &at
	m.mirrorCacheDeletes[id] = cloneMirrorCacheDelete(d)
	return nil
}

func (m *MemoryStore) MarkMirrorCacheDeleteProgress(_ context.Context, id string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.mirrorCacheDeletes[id]
	if !ok || d.FinishedAt != nil {
		return ErrMirrorNotFound
	}
	d.ProgressAt = &at
	m.mirrorCacheDeletes[id] = cloneMirrorCacheDelete(d)
	return nil
}

func (m *MemoryStore) ActiveMirrorCacheDeletes(_ context.Context) ([]MirrorCacheDelete, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]MirrorCacheDelete, 0)
	for _, d := range m.mirrorCacheDeletes {
		if d.FinishedAt == nil {
			out = append(out, cloneMirrorCacheDelete(d))
		}
	}
	SortMirrorCacheDeletesOldestFirst(out)
	return out, nil
}

// deleteMirrorForServerLocked mirrors the ON DELETE CASCADE of
// storage_mirror_settings, storage_mirror_sources, mirror_identities and
// mirror_cache_deletes. Sources, profiles and prefill runs carry no server
// foreign key and stay.
func (m *MemoryStore) deleteMirrorForServerLocked(serverID string) {
	delete(m.storageMirror, serverID)
	for k := range m.mirrorIdentities {
		if k.serverID == serverID {
			delete(m.mirrorIdentities, k)
		}
	}
	for id, d := range m.mirrorCacheDeletes {
		if d.ServerID == serverID {
			delete(m.mirrorCacheDeletes, id)
		}
	}
}
