// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"
)

// Retention modes of a storage server's mirror (StorageMirrorSettings).
const (
	MirrorRetentionKeep = "keep"
	MirrorRetentionLRU  = "lru"
)

// Kinds of a mirror identity (MirrorIdentity.Kind): an AI server's read key,
// which opens its profile's sources, or a storage server's peer key, which
// opens every source of every other mirror server.
const (
	MirrorIdentityAI      = "ai"
	MirrorIdentityStorage = "storage"
)

// States and trigger kinds of a prefill run (MirrorPrefillRun). queued,
// resolving and filling are active; done and failed are terminal.
const (
	MirrorPrefillQueued    = "queued"
	MirrorPrefillResolving = "resolving"
	MirrorPrefillFilling   = "filling"
	MirrorPrefillDone      = "done"
	MirrorPrefillFailed    = "failed"

	MirrorPrefillTriggerManual      = "manual"
	MirrorPrefillTriggerListChanged = "list_changed"
	// MirrorPrefillTriggerTargetChanged and MirrorPrefillTriggerSourcesChanged
	// start a run after the profile's target, or its sources (set, order or
	// primary), changed while its list did not.
	MirrorPrefillTriggerTargetChanged  = "target_changed"
	MirrorPrefillTriggerSourcesChanged = "sources_changed"
)

// States of a cache delete (MirrorCacheDelete). A delete is active until
// FinishMirrorCacheDelete gives it a terminal state.
const (
	MirrorCacheDeleteQueued = "queued"
	MirrorCacheDeleteDone   = "done"
	MirrorCacheDeleteFailed = "failed"
)

var (
	// ErrMirrorNameTaken is a source or profile name (or id) that already
	// exists.
	ErrMirrorNameTaken = errors.New("routing: mirror name already taken")
	// ErrMirrorNotFound is an unknown source, profile, identity, prefill run
	// or cache delete.
	ErrMirrorNotFound = errors.New("routing: mirror object not found")
)

// MirrorSource is one upstream the mirror serves under its Name. ConfigJSON
// is the type-specific upstream configuration, kept verbatim; the service
// validates it against the type's descriptor. VariantGroup marks sources that
// serve the same packages in different builds (at most one per profile).
type MirrorSource struct {
	ID, Name, Type string
	ConfigJSON     string
	// RedirectHosts are the hosts a fetch may follow redirects to; it reads
	// back non-nil.
	RedirectHosts        []string
	VariantGroup         string
	Sync                 bool
	CreatedAt, UpdatedAt time.Time
}

// MirrorProfileSource is one source of a profile. Primary flags the
// profile's default index among its sources of one type (the pypi default
// index); the position is the source's index in MirrorProfile.Sources.
// PortOffset is the gateway-assigned offset of the source's own forwarder
// port on the profile's AI servers (an oci source: the agent's OCI base port
// plus the offset), -1 for a source without an own port.
type MirrorProfileSource struct {
	SourceID   string
	Primary    bool
	PortOffset int
}

// MirrorPrefillEntry is one entry of a profile's prefill list; the position
// is its index in MirrorProfile.Prefill.
type MirrorPrefillEntry struct {
	Type, Spec string
}

// MirrorProfile is the set of sources, in order, an AI server assigned to it
// sees, with the target the client config and prefill resolve for. Sources,
// Prefill and Target read back non-nil.
type MirrorProfile struct {
	ID, Name             string
	Target               map[string]string
	Sources              []MirrorProfileSource
	Prefill              []MirrorPrefillEntry
	CreatedAt, UpdatedAt time.Time
}

// StorageMirrorSource is one source a storage server serves: its Priority
// orders the servers of a source on AI servers, and CredentialEnv names the
// storage server's environment variable that holds the upstream token.
type StorageMirrorSource struct {
	SourceID      string
	Priority      int
	CredentialEnv string
}

// StorageMirrorSettings is a storage server's portal-side mirror settings
// and the sources it serves (read back by priority, then source id, and
// non-nil).
type StorageMirrorSettings struct {
	ServerID  string
	Internet  bool
	Retention string
	MaxBytes  int64
	Sources   []StorageMirrorSource
	UpdatedAt time.Time
}

// MirrorIdentity is one of a server's mirror keys, sealed, keyed by
// (ServerID, Kind): a server that has a profile and also serves sources holds
// an ai and a storage identity side by side. An ai identity carries the
// assigned ProfileID (empty when none) and the container-access flag; a
// storage identity carries neither.
type MirrorIdentity struct {
	ServerID, Kind, ProfileID string
	ContainerAccess           bool
	KeySealed                 string
	KeyCreatedAt, UpdatedAt   time.Time
}

// MirrorPrefillResult is the outcome of one prefill entry, by its position in
// the profile's list at run start, with that entry's type and spec (empty
// when the list was not known), so the result keeps naming its package after
// the list changes.
type MirrorPrefillResult struct {
	Position                         int
	Type, Spec, State, Code, Message string
}

// MirrorPrefillFill is the fan-out of one artifact group of a run to one
// other server serving the source: the paths it takes from the holder, and
// its progress. Paths reads back non-nil.
type MirrorPrefillFill struct {
	ServerID, SourceName, HolderServerID string
	Paths                                []string
	State                                string
	Done, Failed                         int
	Code                                 string
	// ProgressAt is when the fill last changed (nil: never recorded); the
	// service fails a fill that stalls.
	ProgressAt *time.Time
}

// MirrorPrefillRun is one prefill run of a profile on its resolver. Entries
// is the profile's prefill list as the run started (a snapshot: positions in
// results and in the resolver's document refer to it, whatever the profile's
// list became since). Results are ordered by position and Fills by server
// id, then source name; Entries, Results and Fills read back non-nil.
// ProfileID and the server ids have no foreign key: a run is history that
// outlives its profile and servers.
type MirrorPrefillRun struct {
	ID, ProfileID, ResolverServerID string
	State, Code, TriggerKind        string
	CreatedAt                       time.Time
	StartedAt, FinishedAt           *time.Time
	// ProgressAt is when the run last changed (nil: never recorded); the
	// service fails a run that stalls.
	ProgressAt *time.Time
	Entries    []MirrorPrefillEntry
	Results    []MirrorPrefillResult
	Fills      []MirrorPrefillFill
}

// MirrorCacheDelete is a delete of a source's cache entries under Prefix (all
// of the source when empty) on one storage server, with the counts the agent
// reported when it finished and the gateway's code when it failed it.
// ProgressAt is when its server's document first carried it or the agent
// last reported on it (nil until then). With Exact the delete removes the one
// entry whose key is Prefix instead of everything below it.
type MirrorCacheDelete struct {
	ID, ServerID, SourceName, Prefix, State, Code string
	Exact                                         bool
	Entries, Bytes                                int64
	CreatedAt                                     time.Time
	FinishedAt, ProgressAt                        *time.Time
}

// MirrorStore persists the storage mirror's desired state: sources, profiles,
// storage-server settings, identities, prefill runs and cache deletes. A
// source referenced by a profile or a storage server is refused by the
// service, not here: source ids carry no foreign key.
//
// An unknown server (the foreign key of settings, identities and cache
// deletes) is store.ErrNotFound; a duplicate key that is not a name is
// store.ErrConflict.
type MirrorStore interface {
	// MirrorSources lists every source by name.
	MirrorSources(ctx context.Context) ([]MirrorSource, error)
	// CreateMirrorSource inserts a source; a taken name or id is
	// ErrMirrorNameTaken.
	CreateMirrorSource(ctx context.Context, src MirrorSource) error
	// UpdateMirrorSource rewrites every field but CreatedAt.
	UpdateMirrorSource(ctx context.Context, src MirrorSource) error
	DeleteMirrorSource(ctx context.Context, id string) error

	// MirrorProfiles lists every profile by name, with its sources and
	// prefill entries in their order.
	MirrorProfiles(ctx context.Context) ([]MirrorProfile, error)
	// CreateMirrorProfile inserts a profile with its sources and entries in
	// one transaction; a taken name or id is ErrMirrorNameTaken, a source
	// listed twice store.ErrConflict.
	CreateMirrorProfile(ctx context.Context, p MirrorProfile) error
	// UpdateMirrorProfile rewrites name, target and UpdatedAt and REPLACES
	// the sources and entries, in one transaction.
	UpdateMirrorProfile(ctx context.Context, p MirrorProfile) error
	// DeleteMirrorProfile removes the profile with its sources and entries.
	DeleteMirrorProfile(ctx context.Context, id string) error

	// StorageMirrorSettingsAll lists every server's settings by server id.
	StorageMirrorSettingsAll(ctx context.Context) ([]StorageMirrorSettings, error)
	// PutStorageMirrorSettings upserts the settings and REPLACES the served
	// sources, in one transaction; a source listed twice is
	// store.ErrConflict.
	PutStorageMirrorSettings(ctx context.Context, st StorageMirrorSettings) error

	// MirrorIdentities lists every identity by server id, then kind.
	MirrorIdentities(ctx context.Context) ([]MirrorIdentity, error)
	// PutMirrorIdentity upserts the identity of (ServerID, Kind), every
	// field; the server's identity of the other kind is untouched.
	PutMirrorIdentity(ctx context.Context, id MirrorIdentity) error
	// DeleteMirrorIdentity removes the server's identity of kind only.
	DeleteMirrorIdentity(ctx context.Context, serverID, kind string) error

	// CreateMirrorPrefillRun inserts a run with any results and fills it
	// carries, in one transaction; a taken id is store.ErrConflict.
	CreateMirrorPrefillRun(ctx context.Context, run MirrorPrefillRun) error
	// UpdateMirrorPrefillRun writes the run's resolver, state, code and
	// times (progress included); its results and fills are written by their
	// own methods.
	UpdateMirrorPrefillRun(ctx context.Context, run MirrorPrefillRun) error
	// MirrorPrefillRuns lists a profile's runs newest first, with results
	// and fills; a non-positive limit means no limit.
	MirrorPrefillRuns(ctx context.Context, profileID string, limit int) ([]MirrorPrefillRun, error)
	// ActiveMirrorPrefillRuns lists every queued, resolving or filling run,
	// oldest first, with results and fills.
	ActiveMirrorPrefillRuns(ctx context.Context) ([]MirrorPrefillRun, error)
	// PutMirrorPrefillResults REPLACES the run's results.
	PutMirrorPrefillResults(ctx context.Context, runID string, results []MirrorPrefillResult) error
	// PutMirrorPrefillFill upserts one fill of the run by (server, source).
	PutMirrorPrefillFill(ctx context.Context, runID string, fill MirrorPrefillFill) error

	// CreateMirrorCacheDelete inserts a delete; a taken id is
	// store.ErrConflict.
	CreateMirrorCacheDelete(ctx context.Context, d MirrorCacheDelete) error
	// FinishMirrorCacheDelete gives the delete a terminal state (done or
	// failed), its code, its counts and its finish time.
	FinishMirrorCacheDelete(ctx context.Context, id, state, code string, entries, bytes int64, at time.Time) error
	// MarkMirrorCacheDeleteProgress sets an unfinished delete's progress
	// time; an unknown or finished delete is ErrMirrorNotFound.
	MarkMirrorCacheDeleteProgress(ctx context.Context, id string, at time.Time) error
	// ActiveMirrorCacheDeletes lists every unfinished delete, oldest first.
	ActiveMirrorCacheDeletes(ctx context.Context) ([]MirrorCacheDelete, error)
}

// IsActiveMirrorPrefillState reports queued, resolving or filling.
func IsActiveMirrorPrefillState(state string) bool {
	return state == MirrorPrefillQueued || state == MirrorPrefillResolving || state == MirrorPrefillFilling
}

// IsTerminalMirrorCacheDeleteState reports done or failed.
func IsTerminalMirrorCacheDeleteState(state string) bool {
	return state == MirrorCacheDeleteDone || state == MirrorCacheDeleteFailed
}

// The sort helpers below give every driver the same byte-order listing, so a
// database collation cannot reorder them; drivers sort after reading.

// SortMirrorSources orders sources by name, then id.
func SortMirrorSources(list []MirrorSource) {
	slices.SortFunc(list, func(a, b MirrorSource) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
}

// SortMirrorProfiles orders profiles by name, then id.
func SortMirrorProfiles(list []MirrorProfile) {
	slices.SortFunc(list, func(a, b MirrorProfile) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
}

// SortStorageMirrorSources orders served sources by priority, then source id.
func SortStorageMirrorSources(list []StorageMirrorSource) {
	slices.SortFunc(list, func(a, b StorageMirrorSource) int {
		if c := cmp.Compare(a.Priority, b.Priority); c != 0 {
			return c
		}
		return strings.Compare(a.SourceID, b.SourceID)
	})
}

// SortMirrorPrefillFills orders fills by server id, then source name.
func SortMirrorPrefillFills(list []MirrorPrefillFill) {
	slices.SortFunc(list, func(a, b MirrorPrefillFill) int {
		if c := strings.Compare(a.ServerID, b.ServerID); c != 0 {
			return c
		}
		return strings.Compare(a.SourceName, b.SourceName)
	})
}

// SortMirrorPrefillRunsNewestFirst orders runs by created_at descending, then
// id descending.
func SortMirrorPrefillRunsNewestFirst(list []MirrorPrefillRun) {
	slices.SortFunc(list, func(a, b MirrorPrefillRun) int {
		if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(b.ID, a.ID)
	})
}

// SortMirrorPrefillRunsOldestFirst orders runs by created_at ascending, then
// id ascending.
func SortMirrorPrefillRunsOldestFirst(list []MirrorPrefillRun) {
	slices.SortFunc(list, func(a, b MirrorPrefillRun) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
}

// SortMirrorCacheDeletesOldestFirst orders deletes by created_at ascending,
// then id ascending.
func SortMirrorCacheDeletesOldestFirst(list []MirrorCacheDelete) {
	slices.SortFunc(list, func(a, b MirrorCacheDelete) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
}

// SortStorageMirrorSettings orders settings by server id.
func SortStorageMirrorSettings(list []StorageMirrorSettings) {
	slices.SortFunc(list, func(a, b StorageMirrorSettings) int { return strings.Compare(a.ServerID, b.ServerID) })
}

// SortMirrorIdentities orders identities by server id, then kind.
func SortMirrorIdentities(list []MirrorIdentity) {
	slices.SortFunc(list, func(a, b MirrorIdentity) int {
		if c := strings.Compare(a.ServerID, b.ServerID); c != 0 {
			return c
		}
		return strings.Compare(a.Kind, b.Kind)
	})
}
