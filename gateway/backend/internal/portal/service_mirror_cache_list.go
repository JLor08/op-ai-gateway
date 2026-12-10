// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Cache listing bounds. A storage agent lists its own store on request; the
// gateway only puts list requests into the server's transfer document and
// keeps the answers in memory for the portal's cache browser, modelled on the
// Hugging Face listings (service_storage_hf.go). Nothing is persisted.
const (
	// mirrorCacheListTTL is how long a request and its answer stay cached: a
	// pending request leaves the document when it expires, and an answer
	// lives a full TTL after it arrived.
	mirrorCacheListTTL = 2 * time.Minute
	// mirrorCacheListMaxPending bounds the pending requests of one storage
	// server. The agent answers two lists at a time (its report holds two
	// results), so more would only wait unanswered in the document.
	mirrorCacheListMaxPending = 2
	// mirrorCacheListMaxAnswered bounds the answered (ready or failed)
	// listings one server keeps: its own oldest leave first.
	mirrorCacheListMaxAnswered = 4
	// mirrorCacheListMaxCached bounds the listings held over all servers.
	mirrorCacheListMaxCached = 64
	// mirrorCacheListMaxBytes is the budget for the agent-supplied data of
	// all cached listings; the oldest answered listings leave first.
	mirrorCacheListMaxBytes = 8 << 20
	// mirrorCacheListDefaultLimit and mirrorCacheListMaxLimit are the page
	// size (0 asks for the default) and its upper bound.
	mirrorCacheListDefaultLimit = 100
	mirrorCacheListMaxLimit     = 200
	// mirrorCacheKeyMaxBytes bounds a key, a prefix and a cursor.
	mirrorCacheKeyMaxBytes = 1024
)

// States of a cache listing.
const (
	MirrorCacheListPending = "pending"
	MirrorCacheListReady   = "ready"
	MirrorCacheListFailed  = "failed"
)

// storageErrMirrorListBadResponse is the code of a result the gateway cannot
// use (the agent answered something outside the wire contract).
const storageErrMirrorListBadResponse = "mirror.bad_response"

var (
	// ErrMirrorCacheListUnsupported is a list request or an exact cache
	// delete to an agent that does not declare mirror_cache_list (an older
	// agent).
	ErrMirrorCacheListUnsupported = errors.New("mirror.cache_list_unsupported")
	// ErrMirrorCacheListLimit is a list request beyond the pending bound of
	// the server (or the global bound of cached listings).
	ErrMirrorCacheListLimit = errors.New("mirror.cache_list_limit")
	// ErrMirrorCacheListExpired is a listing that is unknown, belongs to
	// another server or has left the cache.
	ErrMirrorCacheListExpired = errors.New("mirror.cache_list_expired")
)

var (
	mirrorCacheListCodeRE = regexp.MustCompile(`^[a-z0-9_.]{1,64}$`)
	// mirrorCacheListTokenRE is what an entry's kind and origin must look
	// like: the known values (artifact, meta; on_demand, prefill, sync) and
	// any other a newer agent may report, passed through as sent.
	mirrorCacheListTokenRE  = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	errMirrorCacheListEntry = errors.New("unusable cache entry")
)

// MirrorCacheListRequest asks a storage server to list a source's cache
// entries whose key starts with Prefix and sorts after After (a cursor from a
// previous page), at most Limit (1..200, 0 = 100).
type MirrorCacheListRequest struct {
	Source string `json:"source"`
	Prefix string `json:"prefix"`
	After  string `json:"after"`
	Limit  int    `json:"limit"`
}

// MirrorCacheListingDTO is a cache listing as the portal shows it. State is
// pending, ready or failed; Entries, Next ("" when this is the last page) and
// Matched (all matching entries) are set once ready, ErrorCode once failed.
type MirrorCacheListingDTO struct {
	ID        string                `json:"id"`
	State     string                `json:"state"`
	Source    string                `json:"source"`
	Prefix    string                `json:"prefix"`
	After     string                `json:"after"`
	Next      string                `json:"next"`
	ErrorCode string                `json:"error_code"`
	Matched   int                   `json:"matched"`
	Entries   []MirrorCacheEntryDTO `json:"entries"`
}

// MirrorCacheEntryDTO is one cached entry. Kind is artifact or meta, Origin
// on_demand, prefill or sync; Unverified marks an entry whose upstream hash
// was never checked.
type MirrorCacheEntryDTO struct {
	Key        string    `json:"key"`
	Size       int64     `json:"size"`
	Kind       string    `json:"kind"`
	Origin     string    `json:"origin"`
	FetchedAt  time.Time `json:"fetched_at"`
	LastAccess time.Time `json:"last_access"`
	Unverified bool      `json:"unverified"`
}

// mirrorCacheListing is one cached list request and, once the agent answered,
// its result. Entries are replaced, never changed in place, so a copy read
// under storageRuntime.mu stays consistent.
type mirrorCacheListing struct {
	id, serverID, source, prefix, after string
	limit                               int
	state, next, errorCode              string
	matched                             int
	entries                             []MirrorCacheEntryDTO
	createdAt, expiresAt                time.Time
	// bytes approximates the memory the agent-supplied entries hold.
	bytes int
}

func (l mirrorCacheListing) dto() MirrorCacheListingDTO {
	entries := l.entries
	if entries == nil {
		entries = []MirrorCacheEntryDTO{}
	}
	return MirrorCacheListingDTO{
		ID: l.id, State: l.state, Source: l.source, Prefix: l.prefix, After: l.after, Next: l.next,
		ErrorCode: l.errorCode, Matched: l.matched, Entries: entries,
	}
}

// validMirrorCacheText reports whether s is at most mirrorCacheKeyMaxBytes of
// printable UTF-8 (a key, prefix or cursor).
func validMirrorCacheText(s string) bool {
	return len(s) <= mirrorCacheKeyMaxBytes && utf8.ValidString(s) && !strings.ContainsFunc(s, unicode.IsControl)
}

// ---- requests ----

// RequestMirrorCacheListing asks a storage server to list a source's cache
// entries (the catalog gate: managers and viewers of the server). Refusals,
// in order: an invalid source name, prefix, cursor or limit and a server that
// cannot be asked at all (its agent lacks mirror_serve, or it serves no
// source) are ErrMirrorConfigInvalid; an agent not known to declare
// mirror_cache_list is ErrMirrorCacheListUnsupported; a server with its
// pending requests used up is ErrMirrorCacheListLimit. The request is cached
// for mirrorCacheListTTL, put into the server's document and pushed; the
// browser polls MirrorCacheListing for the answer.
func (s *Service) RequestMirrorCacheListing(ctx context.Context, p auth.Token, serverID string, req MirrorCacheListRequest) (MirrorCacheListingDTO, error) {
	srv, _, err := s.authorizeStorageCatalog(ctx, p, serverID)
	if err != nil {
		return MirrorCacheListingDTO{}, err
	}
	if err := validateMirrorCacheListRequest(req); err != nil {
		return MirrorCacheListingDTO{}, err
	}
	if err := s.checkMirrorCacheServer(ctx, srv); err != nil {
		return MirrorCacheListingDTO{}, err
	}
	if !s.agentHas(srv.ID, AgentFeatureMirrorCacheList) {
		return MirrorCacheListingDTO{}, fmt.Errorf("%w: the agent of %s does not list its mirror cache", ErrMirrorCacheListUnsupported, srv.Name)
	}
	limit := req.Limit
	if limit == 0 {
		limit = mirrorCacheListDefaultLimit
	}
	now := s.clock().UTC()
	l := &mirrorCacheListing{
		id: "mcl_" + compactRandomHex(16), serverID: srv.ID, source: req.Source, prefix: req.Prefix, after: req.After,
		limit: limit, state: MirrorCacheListPending, createdAt: now, expiresAt: now.Add(mirrorCacheListTTL),
	}
	changed, err := s.addMirrorCacheListing(l, now)
	if err == nil {
		if changed == nil {
			changed = map[string]struct{}{}
		}
		changed[srv.ID] = struct{}{}
	}
	// Expired pending requests (of any server) leave their documents too.
	for id := range changed {
		s.transferDocumentChanged(id)
	}
	if err != nil {
		return MirrorCacheListingDTO{}, err
	}
	return l.dto(), nil
}

func validateMirrorCacheListRequest(req MirrorCacheListRequest) error {
	if !validMirrorSourceName(req.Source) {
		return fmt.Errorf("%w: source %q", ErrMirrorConfigInvalid, req.Source)
	}
	if !validMirrorCacheText(req.Prefix) || !validMirrorCacheText(req.After) {
		return fmt.Errorf("%w: prefix or cursor too long or not printable text", ErrMirrorConfigInvalid)
	}
	if req.Limit < 0 || req.Limit > mirrorCacheListMaxLimit {
		return fmt.Errorf("%w: limit must be 1 to %d", ErrMirrorConfigInvalid, mirrorCacheListMaxLimit)
	}
	return nil
}

// checkMirrorCacheServer refuses a server that cannot act on cache work: its
// agent is known to lack mirror_serve, or it serves no mirror source (only a
// server that runs the mirror and serves some source carries a storage.mirror
// section, so anything else would sit in a document no agent acts on). The
// source itself need not be served or still exist: the agent lists and
// deletes a left-over cache too.
func (s *Service) checkMirrorCacheServer(ctx context.Context, srv routing.AIServer) error {
	if s.agentLacks(srv.ID, AgentFeatureMirrorServe) {
		return fmt.Errorf("%w: the agent of %s does not serve the mirror", ErrMirrorConfigInvalid, srv.Name)
	}
	st, err := s.loadMirrorState(ctx)
	if err != nil {
		return err
	}
	if set, _ := st.settingsOf(srv.ID); len(set.Sources) == 0 {
		return fmt.Errorf("%w: %s serves no mirror source", ErrMirrorConfigInvalid, srv.Name)
	}
	return nil
}

// addMirrorCacheListing caches a new pending listing within the bounds: at
// most mirrorCacheListMaxPending pending per server, at most
// mirrorCacheListMaxCached in all (the oldest answered listings make room
// first). It returns the servers whose document lost a pending request to
// expiry.
func (s *Service) addMirrorCacheListing(l *mirrorCacheListing, now time.Time) (map[string]struct{}, error) {
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	if s.storage.cacheListings == nil {
		s.storage.cacheListings = map[string]*mirrorCacheListing{}
	}
	changed := s.pruneMirrorCacheListingsLocked(now)
	if s.pendingMirrorCacheListingsLocked(l.serverID) >= mirrorCacheListMaxPending {
		return changed, ErrMirrorCacheListLimit
	}
	for len(s.storage.cacheListings) >= mirrorCacheListMaxCached {
		oldest := s.oldestAnsweredMirrorCacheListingLocked("", func(*mirrorCacheListing) bool { return true })
		if oldest == nil {
			return changed, ErrMirrorCacheListLimit
		}
		delete(s.storage.cacheListings, oldest.id)
	}
	s.storage.cacheListings[l.id] = l
	return changed, nil
}

// MirrorCacheListing returns a listing of the server (the catalog gate); an
// unknown or expired one, or one of another server, is
// ErrMirrorCacheListExpired.
func (s *Service) MirrorCacheListing(ctx context.Context, p auth.Token, serverID, listingID string) (MirrorCacheListingDTO, error) {
	srv, _, err := s.authorizeStorageCatalog(ctx, p, serverID)
	if err != nil {
		return MirrorCacheListingDTO{}, err
	}
	now := s.clock().UTC()
	s.storage.mu.Lock()
	l, ok := s.storage.cacheListings[listingID]
	if !ok || l.serverID != srv.ID || !now.Before(l.expiresAt) {
		s.storage.mu.Unlock()
		return MirrorCacheListingDTO{}, ErrMirrorCacheListExpired
	}
	cp := *l
	s.storage.mu.Unlock()
	return cp.dto(), nil
}

// ---- document ----

// pendingMirrorCacheLists returns serverID's unexpired pending list requests
// as its document carries them, ordered by id (the document's ETag must be
// stable). They are outside the mirror work budget: at most
// mirrorCacheListMaxPending per server, each a few KiB at most.
func (s *Service) pendingMirrorCacheLists(serverID string) []AgentMirrorCacheListDTO {
	now := s.clock().UTC()
	s.storage.mu.Lock()
	out := []AgentMirrorCacheListDTO{}
	for _, l := range s.storage.cacheListings {
		if l.serverID == serverID && l.state == MirrorCacheListPending && now.Before(l.expiresAt) {
			out = append(out, AgentMirrorCacheListDTO{ID: l.id, Source: l.source, Prefix: l.prefix, After: l.after, Limit: l.limit})
		}
	}
	s.storage.mu.Unlock()
	slices.SortFunc(out, func(a, b AgentMirrorCacheListDTO) int { return strings.Compare(a.ID, b.ID) })
	return out
}

// pruneMirrorCacheListingsLocked drops the expired listings and returns the
// servers that lost a pending request (their document changed). Call with
// storageRuntime.mu held.
func (s *Service) pruneMirrorCacheListingsLocked(now time.Time) map[string]struct{} {
	var changed map[string]struct{}
	for id, l := range s.storage.cacheListings {
		if now.Before(l.expiresAt) {
			continue
		}
		delete(s.storage.cacheListings, id)
		if l.state == MirrorCacheListPending {
			if changed == nil {
				changed = map[string]struct{}{}
			}
			changed[l.serverID] = struct{}{}
		}
	}
	return changed
}

// pruneMirrorCacheListings drops the expired listings and republishes the
// documents that lost a pending request (the sweeper runs it).
func (s *Service) pruneMirrorCacheListings() {
	s.storage.mu.Lock()
	changed := s.pruneMirrorCacheListingsLocked(s.clock().UTC())
	s.storage.mu.Unlock()
	for id := range changed {
		s.transferDocumentChanged(id)
	}
}

// ---- report ----

// recordMirrorCacheListResults stores the agent's list results. A result
// counts only from the server whose document carried the request and only
// while the request is pending: the agent repeats a result in every report
// until the request leaves its document, so it is recorded once and the
// repeats are ignored. A list the agent has not answered yet simply has no
// result and stays pending until it expires. Recording takes the request out
// of the document, which is republished.
func (s *Service) recordMirrorCacheListResults(serverID string, results []AgentMirrorCacheListResult) {
	changed := false
	for _, res := range results {
		if s.recordMirrorCacheListResult(serverID, res) {
			changed = true
		}
	}
	if changed {
		s.transferDocumentChanged(serverID)
	}
}

func (s *Service) recordMirrorCacheListResult(serverID string, res AgentMirrorCacheListResult) bool {
	pendingNow := func(now time.Time) (*mirrorCacheListing, bool) {
		l, ok := s.storage.cacheListings[res.ID]
		return l, ok && l.serverID == serverID && l.state == MirrorCacheListPending && now.Before(l.expiresAt)
	}
	s.storage.mu.Lock()
	l, ok := pendingNow(s.clock().UTC())
	s.storage.mu.Unlock()
	if !ok {
		return false
	}
	// Judged outside storageRuntime.mu, which also serves every relayed
	// upload chunk, and swapped in only if the request is still the same
	// pending entry.
	next := *l
	next.state, next.next, next.matched, next.entries, next.errorCode = judgeMirrorCacheListResult(res, l.limit)
	next.bytes = mirrorCacheEntriesBytes(next.entries) + len(next.next)
	now := s.clock().UTC()
	// The answer stays readable for a full TTL after it arrived.
	next.expiresAt = now.Add(mirrorCacheListTTL)
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	if cur, ok := pendingNow(now); !ok || cur != l {
		return false
	}
	s.storage.cacheListings[res.ID] = &next
	s.trimMirrorCacheListingsLocked(next.serverID, next.id)
	return true
}

// judgeMirrorCacheListResult turns an agent's list result into a listing
// state. A failure keeps a code of the agent's alphabet; a success must carry
// at most limit entries, a well-formed cursor and a matched count of at
// least the entries it lists, else the listing fails with
// mirror.bad_response. An unusable entry (checkMirrorCacheEntry) is left out
// of the page rather than failing it, so one odd key does not hide the rest.
func judgeMirrorCacheListResult(res AgentMirrorCacheListResult, limit int) (state, next string, matched int, entries []MirrorCacheEntryDTO, code string) {
	bad := func(reason string) (string, string, int, []MirrorCacheEntryDTO, string) {
		slog.Warn("mirror cache listing: unusable result", "list_id", res.ID, "reason", reason)
		return MirrorCacheListFailed, "", 0, nil, storageErrMirrorListBadResponse
	}
	switch res.State {
	case "failed":
		code = res.Code
		if !mirrorCacheListCodeRE.MatchString(code) {
			code = storageErrMirrorListBadResponse
		}
		return MirrorCacheListFailed, "", 0, nil, code
	case "done":
	default:
		return bad("unknown state")
	}
	if len(res.Entries) > limit || len(res.Entries) > mirrorCacheListMaxLimit {
		return bad("too many entries")
	}
	if !validMirrorCacheText(res.Next) || res.Matched < len(res.Entries) {
		return bad("invalid cursor or count")
	}
	entries = make([]MirrorCacheEntryDTO, 0, len(res.Entries))
	skipped := 0
	for _, e := range res.Entries {
		if checkMirrorCacheEntry(e) != nil {
			skipped++
			continue
		}
		entries = append(entries, MirrorCacheEntryDTO(e))
	}
	if skipped > 0 {
		slog.Warn("mirror cache listing: unusable entries left out", "list_id", res.ID, "skipped", skipped)
	}
	return MirrorCacheListReady, res.Next, res.Matched, entries, ""
}

// checkMirrorCacheEntry is why one listed entry is unusable (nil when fine):
// an empty key or one validMirrorCacheText refuses, a negative size, or a
// kind or origin that is not a token (mirrorCacheListTokenRE).
func checkMirrorCacheEntry(e AgentMirrorCacheEntryDTO) error {
	if e.Key == "" || !validMirrorCacheText(e.Key) || e.Size < 0 ||
		!mirrorCacheListTokenRE.MatchString(e.Kind) || !mirrorCacheListTokenRE.MatchString(e.Origin) {
		return errMirrorCacheListEntry
	}
	return nil
}

// mirrorCacheEntriesBytes approximates the memory a listing's entries hold.
func mirrorCacheEntriesBytes(entries []MirrorCacheEntryDTO) int {
	n := 0
	for _, e := range entries {
		n += len(e.Key) + len(e.Kind) + len(e.Origin) + 64
	}
	return n
}

// trimMirrorCacheListingsLocked enforces the answered-listing bounds after
// keep (an answered listing of serverID) was stored: serverID keeps at most
// mirrorCacheListMaxAnswered answered listings (its oldest leave), and all
// listings together stay within mirrorCacheListMaxBytes (the oldest answered
// listings of any server leave). keep itself is never evicted. Call with
// storageRuntime.mu held.
func (s *Service) trimMirrorCacheListingsLocked(serverID, keep string) {
	for s.answeredMirrorCacheListingsLocked(serverID) > mirrorCacheListMaxAnswered {
		victim := s.oldestAnsweredMirrorCacheListingLocked(keep, func(e *mirrorCacheListing) bool { return e.serverID == serverID })
		if victim == nil {
			break
		}
		delete(s.storage.cacheListings, victim.id)
	}
	for s.mirrorCacheListingBytesLocked() > mirrorCacheListMaxBytes {
		victim := s.oldestAnsweredMirrorCacheListingLocked(keep, func(*mirrorCacheListing) bool { return true })
		if victim == nil {
			return
		}
		delete(s.storage.cacheListings, victim.id)
	}
}

// oldestAnsweredMirrorCacheListingLocked is the oldest answered listing other
// than keep that match accepts (nil when there is none). Call with
// storageRuntime.mu held.
func (s *Service) oldestAnsweredMirrorCacheListingLocked(keep string, match func(*mirrorCacheListing) bool) *mirrorCacheListing {
	var oldest *mirrorCacheListing
	for _, e := range s.storage.cacheListings {
		if e.state == MirrorCacheListPending || e.id == keep || !match(e) {
			continue
		}
		if oldest == nil || e.createdAt.Before(oldest.createdAt) {
			oldest = e
		}
	}
	return oldest
}

// answeredMirrorCacheListingsLocked counts serverID's answered listings.
// Call with storageRuntime.mu held.
func (s *Service) answeredMirrorCacheListingsLocked(serverID string) int {
	n := 0
	for _, e := range s.storage.cacheListings {
		if e.serverID == serverID && e.state != MirrorCacheListPending {
			n++
		}
	}
	return n
}

// pendingMirrorCacheListingsLocked counts serverID's pending listings. Call
// with storageRuntime.mu held.
func (s *Service) pendingMirrorCacheListingsLocked(serverID string) int {
	n := 0
	for _, e := range s.storage.cacheListings {
		if e.serverID == serverID && e.state == MirrorCacheListPending {
			n++
		}
	}
	return n
}

// mirrorCacheListingBytesLocked sums the bytes of every cached listing. Call
// with storageRuntime.mu held.
func (s *Service) mirrorCacheListingBytesLocked() int {
	total := 0
	for _, e := range s.storage.cacheListings {
		total += e.bytes
	}
	return total
}
