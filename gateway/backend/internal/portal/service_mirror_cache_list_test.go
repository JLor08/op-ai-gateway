// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"encoding/json"
	"errors"
	"fmt"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"testing"
	"time"
)

// cacheListFixture is a prefill fixture whose server st serves source a and
// whose agent declares mirror_cache_list.
type cacheListFixture struct {
	*prefillFixture
}

func newCacheListFixture(t *testing.T) cacheListFixture {
	t.Helper()
	m := cacheListFixture{newPrefillFixture(t)}
	a := m.source(t, "a", "https://a.example.test/simple", "")
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	m.features[m.st.ID] = []string{AgentFeatureStorageRole, AgentFeatureMirrorServe, AgentFeatureMirrorCacheList}
	return m
}

func (m cacheListFixture) request(t *testing.T, serverID string) MirrorCacheListingDTO {
	t.Helper()
	dto, err := m.svc.RequestMirrorCacheListing(m.e.ctx, m.stCM, serverID, MirrorCacheListRequest{Source: "a", Prefix: "files/"})
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	return dto
}

func cacheListIDs(sec *AgentMirrorServeSectionDTO) []string {
	out := []string{}
	if sec != nil {
		for _, l := range sec.CacheLists {
			out = append(out, l.ID)
		}
	}
	return out
}

func cacheListEntry(key string) AgentMirrorCacheEntryDTO {
	return AgentMirrorCacheEntryDTO{Key: key, Size: 10, Kind: "artifact", Origin: "on_demand", FetchedAt: time.Unix(100, 0).UTC(), LastAccess: time.Unix(200, 0).UTC()}
}

func TestCacheListingRoundTrip(t *testing.T) {
	m := newCacheListFixture(t)
	m.notified = nil
	dto := m.request(t, m.st.ID)
	if dto.State != MirrorCacheListPending || dto.Source != "a" || dto.Prefix != "files/" || len(dto.Entries) != 0 || dto.ID == "" {
		t.Fatalf("request = %+v", dto)
	}
	if !slices.Equal(m.notified, []string{m.st.ID}) {
		t.Fatalf("notified %v", m.notified)
	}
	sec := m.serveSection(t, m.st.ID)
	if len(sec.CacheLists) != 1 || sec.CacheLists[0] != (AgentMirrorCacheListDTO{ID: dto.ID, Source: "a", Prefix: "files/", Limit: 100}) {
		t.Fatalf("document lists = %+v", sec.CacheLists)
	}
	m.notified = nil
	m.report(t, m.st.ID, AgentMirrorReport{CacheLists: []AgentMirrorCacheListResult{{
		ID: dto.ID, State: "done", Entries: []AgentMirrorCacheEntryDTO{cacheListEntry("files/a"), cacheListEntry("files/b")}, Next: "files/b", Matched: 5,
	}}})
	if !slices.Equal(m.notified, []string{m.st.ID}) || len(m.serveSection(t, m.st.ID).CacheLists) != 0 {
		t.Fatalf("answered list: notified %v, still in the document", m.notified)
	}
	got, err := m.svc.MirrorCacheListing(m.e.ctx, m.stCM, m.st.ID, dto.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != MirrorCacheListReady || len(got.Entries) != 2 || got.Entries[1].Key != "files/b" || got.Next != "files/b" || got.Matched != 5 || got.Entries[0].Origin != "on_demand" {
		t.Fatalf("listing = %+v", got)
	}
	// A repeated result is ignored.
	m.report(t, m.st.ID, AgentMirrorReport{CacheLists: []AgentMirrorCacheListResult{{ID: dto.ID, State: "failed", Code: "mirror.x"}}})
	if again, _ := m.svc.MirrorCacheListing(m.e.ctx, m.stCM, m.st.ID, dto.ID); again.State != MirrorCacheListReady {
		t.Fatalf("a repeat changed the listing: %+v", again)
	}
}

func TestCacheListingViewerAllowed(t *testing.T) {
	m := newCacheListFixture(t)
	e := m.e
	e.svc.settings = NewMemorySystemSettings()
	e.createUser("usr_viewer", "user")
	e.mustAddMembers(m.system, m.sg.ID, "usr_viewer")
	rg := e.mustCreateResourceGroup(routing.ResourceGroup{
		ID: "rgrp_cl", Name: "RG_CL", Status: routing.ServerStatusActive,
		SystemGroupID: m.sg.ID, CreatedAt: e.now, UpdatedAt: e.now,
	})
	e.mustLinkResourceGroupAdminGroup(rg.ID, m.ag.ID)
	e.mustLinkResourceGroupServer(rg.ID, m.st.ID)
	mustSetProvisioningEnforce(e, true)
	viewer := token("usr_viewer")
	req := MirrorCacheListRequest{Source: "a"}
	if _, err := m.svc.RequestMirrorCacheListing(e.ctx, viewer, m.st.ID, req); err != ErrServerNotFound {
		t.Fatalf("an unprovisioned caller: %v, want ErrServerNotFound", err)
	}
	if err := e.routes.SetResourceGroupStorageProvisions(e.ctx, rg.ID, []routing.ResourceGroupProvision{{Kind: routing.ProvisionKindUser, TargetID: "usr_viewer"}}); err != nil {
		t.Fatal(err)
	}
	dto, err := m.svc.RequestMirrorCacheListing(e.ctx, viewer, m.st.ID, req)
	if err != nil {
		t.Fatalf("a viewer: %v", err)
	}
	if _, err := m.svc.MirrorCacheListing(e.ctx, viewer, m.st.ID, dto.ID); err != nil {
		t.Fatalf("a viewer polling: %v", err)
	}
	// The viewer cannot delete.
	if _, err := m.svc.DeleteMirrorCache(e.ctx, viewer, m.st.ID, "a", "", false); !errors.Is(err, ErrStorageManageForbidden) {
		t.Fatalf("a viewer's delete = %v, want ErrStorageManageForbidden", err)
	}
	// A caller who cannot see the server, and an unknown server.
	if _, err := m.svc.RequestMirrorCacheListing(e.ctx, m.stranger, m.st.ID, req); err != ErrServerNotFound {
		t.Fatalf("stranger: %v, want ErrServerNotFound", err)
	}
	if _, err := m.svc.MirrorCacheListing(e.ctx, m.stranger, m.st.ID, dto.ID); err != ErrServerNotFound {
		t.Fatalf("stranger polling: %v, want ErrServerNotFound", err)
	}
	// Another server's listing id is expired for this server.
	m.features[m.st2.ID] = []string{AgentFeatureStorageRole, AgentFeatureMirrorServe, AgentFeatureMirrorCacheList}
	if _, err := m.svc.MirrorCacheListing(e.ctx, m.system, m.st2.ID, dto.ID); err != ErrMirrorCacheListExpired {
		t.Fatalf("foreign listing: %v", err)
	}
}

func TestCacheListingRefusals(t *testing.T) {
	m := newCacheListFixture(t)
	ctx := m.e.ctx
	req := MirrorCacheListRequest{Source: "a"}
	// An agent that does not declare mirror_cache_list.
	m.features[m.st.ID] = []string{AgentFeatureStorageRole, AgentFeatureMirrorServe}
	_, err := m.svc.RequestMirrorCacheListing(ctx, m.stCM, m.st.ID, req)
	wantErr(t, "agent without mirror_cache_list", err, ErrMirrorCacheListUnsupported)
	// Not serving the mirror at all outranks the missing feature.
	m.features[m.st.ID] = []string{AgentFeatureStorageRole}
	_, err = m.svc.RequestMirrorCacheListing(ctx, m.stCM, m.st.ID, req)
	wantErr(t, "agent without mirror_serve", err, ErrMirrorConfigInvalid)
	m.features[m.st.ID] = []string{AgentFeatureStorageRole, AgentFeatureMirrorServe, AgentFeatureMirrorCacheList}
	// A server serving no source.
	m.features[m.st2.ID] = []string{AgentFeatureStorageRole, AgentFeatureMirrorServe, AgentFeatureMirrorCacheList}
	_, err = m.svc.RequestMirrorCacheListing(ctx, m.system, m.st2.ID, req)
	wantErr(t, "server serving nothing", err, ErrMirrorConfigInvalid)
	// Validation comes before the server check: a bad source sent to a server
	// serving nothing is a validation error either way, and an unknown
	// feature does not matter.
	_, err = m.svc.RequestMirrorCacheListing(ctx, m.system, m.st2.ID, MirrorCacheListRequest{Source: "Bad Name"})
	wantErr(t, "bad source on a server serving nothing", err, ErrMirrorConfigInvalid)
	if err == nil || !strings.Contains(err.Error(), `source "Bad Name"`) {
		t.Fatalf("validation did not win: %v", err)
	}
	// Validation.
	for name, bad := range map[string]MirrorCacheListRequest{
		"bad source":    {Source: "Bad Name"},
		"long prefix":   {Source: "a", Prefix: strings.Repeat("x", 1025)},
		"control after": {Source: "a", After: "x\ny"},
		"long after":    {Source: "a", After: strings.Repeat("x", 1025)},
		"negative":      {Source: "a", Limit: -1},
		"limit":         {Source: "a", Limit: 201},
	} {
		_, err = m.svc.RequestMirrorCacheListing(ctx, m.stCM, m.st.ID, bad)
		wantErr(t, name, err, ErrMirrorConfigInvalid)
	}
	if _, err = m.svc.RequestMirrorCacheListing(ctx, m.stCM, m.st.ID, MirrorCacheListRequest{Source: "a", Prefix: strings.Repeat("x", 1024), Limit: 200}); err != nil {
		t.Fatalf("prefix of 1024 bytes, limit 200: %v", err)
	}
	// The third pending request of a server.
	m.request(t, m.st.ID)
	_, err = m.svc.RequestMirrorCacheListing(ctx, m.stCM, m.st.ID, req)
	wantErr(t, "third pending", err, ErrMirrorCacheListLimit)
	if n := len(m.serveSection(t, m.st.ID).CacheLists); n != mirrorCacheListMaxPending {
		t.Fatalf("document carries %d lists, want %d", n, mirrorCacheListMaxPending)
	}
	// Answering one makes room again.
	ids := cacheListIDs(m.serveSection(t, m.st.ID))
	m.report(t, m.st.ID, AgentMirrorReport{CacheLists: []AgentMirrorCacheListResult{{ID: ids[0], State: "done", Entries: []AgentMirrorCacheEntryDTO{}}}})
	if _, err = m.svc.RequestMirrorCacheListing(ctx, m.stCM, m.st.ID, req); err != nil {
		t.Fatalf("after an answer: %v", err)
	}
}

func TestCacheListingResultFromOtherServerIgnored(t *testing.T) {
	m := newCacheListFixture(t)
	dto := m.request(t, m.st.ID)
	m.report(t, m.st2.ID, AgentMirrorReport{CacheLists: []AgentMirrorCacheListResult{{ID: dto.ID, State: "done", Entries: []AgentMirrorCacheEntryDTO{cacheListEntry("files/x")}}}})
	got, err := m.svc.MirrorCacheListing(m.e.ctx, m.stCM, m.st.ID, dto.ID)
	if err != nil || got.State != MirrorCacheListPending || len(got.Entries) != 0 {
		t.Fatalf("a foreign result changed the listing: %+v, %v", got, err)
	}
	if !slices.Equal(cacheListIDs(m.serveSection(t, m.st.ID)), []string{dto.ID}) {
		t.Fatal("a foreign result took the request out of the document")
	}
	// A result for an id nobody asked is dropped quietly.
	m.report(t, m.st.ID, AgentMirrorReport{CacheLists: []AgentMirrorCacheListResult{{ID: "mcl_nope", State: "done"}}})
}

func TestCacheListingExpires(t *testing.T) {
	m := newCacheListFixture(t)
	dto := m.request(t, m.st.ID)
	if len(m.serveSection(t, m.st.ID).CacheLists) != 1 {
		t.Fatal("the request is not in the document")
	}
	m.advance(mirrorCacheListTTL)
	m.notified = nil
	_, err := m.svc.MirrorCacheListing(m.e.ctx, m.stCM, m.st.ID, dto.ID)
	wantErr(t, "expired", err, ErrMirrorCacheListExpired)
	m.svc.pruneMirrorCacheListings()
	if !slices.Equal(m.notified, []string{m.st.ID}) {
		t.Fatalf("the prune notified %v", m.notified)
	}
	if n := len(m.serveSection(t, m.st.ID).CacheLists); n != 0 {
		t.Fatalf("the expired request is still in the document (%d)", n)
	}
	// A ready listing lives a full TTL after it arrived.
	dto = m.request(t, m.st.ID)
	m.advance(mirrorCacheListTTL - 10*time.Second)
	m.report(t, m.st.ID, AgentMirrorReport{CacheLists: []AgentMirrorCacheListResult{{ID: dto.ID, State: "done", Entries: []AgentMirrorCacheEntryDTO{cacheListEntry("files/a")}, Matched: 1}}})
	m.advance(mirrorCacheListTTL - 30*time.Second)
	if got, err := m.svc.MirrorCacheListing(m.e.ctx, m.stCM, m.st.ID, dto.ID); err != nil || got.State != MirrorCacheListReady {
		t.Fatalf("a ready listing within its TTL: %+v, %v", got, err)
	}
	m.advance(mirrorCacheListTTL)
	_, err = m.svc.MirrorCacheListing(m.e.ctx, m.stCM, m.st.ID, dto.ID)
	wantErr(t, "ready listing after its TTL", err, ErrMirrorCacheListExpired)
}

func TestCacheListingBadResultsFail(t *testing.T) {
	m := newCacheListFixture(t)
	long := strings.Repeat("k", 1025)
	e := cacheListEntry("files/a")
	cases := map[string]AgentMirrorCacheListResult{
		"unknown state":  {State: "maybe"},
		"bad next":       {State: "done", Next: long},
		"matched < page": {State: "done", Entries: []AgentMirrorCacheEntryDTO{e}, Matched: 0},
		"too many":       {State: "done", Entries: make([]AgentMirrorCacheEntryDTO, 3), Matched: 3},
	}
	for name, res := range cases {
		dto, err := m.svc.RequestMirrorCacheListing(m.e.ctx, m.stCM, m.st.ID, MirrorCacheListRequest{Source: "a", Limit: 2})
		if err != nil {
			t.Fatal(err)
		}
		res.ID = dto.ID
		m.report(t, m.st.ID, AgentMirrorReport{CacheLists: []AgentMirrorCacheListResult{res}})
		got, _ := m.svc.MirrorCacheListing(m.e.ctx, m.stCM, m.st.ID, dto.ID)
		if got.State != MirrorCacheListFailed || got.ErrorCode != "mirror.bad_response" || len(got.Entries) != 0 {
			t.Fatalf("%s: %+v", name, got)
		}
	}
	// An agent failure keeps its code when it is well-formed.
	dto := m.request(t, m.st.ID)
	m.report(t, m.st.ID, AgentMirrorReport{CacheLists: []AgentMirrorCacheListResult{{ID: dto.ID, State: "failed", Code: "mirror.source_unknown"}}})
	if got, _ := m.svc.MirrorCacheListing(m.e.ctx, m.stCM, m.st.ID, dto.ID); got.State != MirrorCacheListFailed || got.ErrorCode != "mirror.source_unknown" {
		t.Fatalf("failed result: %+v", got)
	}
}

// An unusable entry (an empty, over-long or non-printable key, a negative
// size, a kind or origin that is not a token) is left out of the listing
// instead of failing the page; a kind or origin this gateway does not know
// but that is a token is kept as sent, so a newer agent's values do not
// break an older gateway.
func TestCacheListingSkipsUnusableEntries(t *testing.T) {
	m := newCacheListFixture(t)
	with := func(key string, f func(*AgentMirrorCacheEntryDTO)) AgentMirrorCacheEntryDTO {
		e := cacheListEntry(key)
		f(&e)
		return e
	}
	keep := func(*AgentMirrorCacheEntryDTO) {}
	entries := []AgentMirrorCacheEntryDTO{
		with("files/a", keep),
		with("", keep),
		with(strings.Repeat("k", 1025), keep),
		with("files/\x01", keep),
		with("files/\xff", keep),
		with("files/neg", func(e *AgentMirrorCacheEntryDTO) { e.Size = -1 }),
		with("files/badkind", func(e *AgentMirrorCacheEntryDTO) { e.Kind = "Weird!" }),
		with("files/badorigin", func(e *AgentMirrorCacheEntryDTO) { e.Origin = "x y" }),
		with("files/newkind", func(e *AgentMirrorCacheEntryDTO) { e.Kind = "blob" }),
		with("files/neworigin", func(e *AgentMirrorCacheEntryDTO) { e.Origin = "peer_sync" }),
	}
	dto, err := m.svc.RequestMirrorCacheListing(m.e.ctx, m.stCM, m.st.ID, MirrorCacheListRequest{Source: "a", Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	m.report(t, m.st.ID, AgentMirrorReport{CacheLists: []AgentMirrorCacheListResult{{ID: dto.ID, State: "done", Entries: entries, Next: "files/neworigin", Matched: 40}}})
	got, err := m.svc.MirrorCacheListing(m.e.ctx, m.stCM, m.st.ID, dto.ID)
	if err != nil {
		t.Fatal(err)
	}
	keys := []string{}
	for _, e := range got.Entries {
		keys = append(keys, e.Key)
	}
	if got.State != MirrorCacheListReady || !slices.Equal(keys, []string{"files/a", "files/newkind", "files/neworigin"}) || got.Matched != 40 || got.Next != "files/neworigin" {
		t.Fatalf("listing = %+v (keys %v)", got, keys)
	}
	if got.Entries[1].Kind != "blob" || got.Entries[2].Origin != "peer_sync" {
		t.Fatalf("unknown token values not kept: %+v", got.Entries)
	}
}

func TestCacheListingAnsweredBounds(t *testing.T) {
	m := newCacheListFixture(t)
	var ids []string
	for range mirrorCacheListMaxAnswered + 2 {
		dto := m.request(t, m.st.ID)
		ids = append(ids, dto.ID)
		m.report(t, m.st.ID, AgentMirrorReport{CacheLists: []AgentMirrorCacheListResult{{ID: dto.ID, State: "done", Entries: []AgentMirrorCacheEntryDTO{}}}})
	}
	for i, id := range ids {
		_, err := m.svc.MirrorCacheListing(m.e.ctx, m.stCM, m.st.ID, id)
		if want := i >= 2; (err == nil) != want {
			t.Fatalf("listing %d kept = %v, want %v (the server's own oldest leave first)", i, err == nil, want)
		}
	}
	// The byte budget: answered listings of other servers go oldest first.
	now := m.tick
	m.svc.storage.mu.Lock()
	m.svc.storage.cacheListings = map[string]*mirrorCacheListing{}
	for i, id := range []string{"mcl_old", "mcl_new"} {
		m.svc.storage.cacheListings[id] = &mirrorCacheListing{
			id: id, serverID: m.st2.ID, state: MirrorCacheListReady, bytes: 5 << 20,
			createdAt: now.Add(time.Duration(i) * time.Second), expiresAt: now.Add(time.Hour),
		}
	}
	m.svc.storage.mu.Unlock()
	dto := m.request(t, m.st.ID)
	m.report(t, m.st.ID, AgentMirrorReport{CacheLists: []AgentMirrorCacheListResult{{ID: dto.ID, State: "done", Entries: []AgentMirrorCacheEntryDTO{cacheListEntry("files/a")}, Matched: 1}}})
	m.svc.storage.mu.Lock()
	_, oldKept := m.svc.storage.cacheListings["mcl_old"]
	_, newKept := m.svc.storage.cacheListings["mcl_new"]
	total := m.svc.mirrorCacheListingBytesLocked()
	m.svc.storage.mu.Unlock()
	if oldKept || !newKept || total > mirrorCacheListMaxBytes {
		t.Fatalf("old kept %v, new kept %v, %d bytes of %d", oldKept, newKept, total, mirrorCacheListMaxBytes)
	}
}

// An exact delete names one key: it is stored with exact set and travels in
// the document's cache_entry_deletes {id, source, key} only; a prefix delete
// keeps its cache_deletes shape.
func TestCacheDeleteExactPassthrough(t *testing.T) {
	m := newCacheListFixture(t)
	ctx := m.e.ctx
	_, err := m.svc.DeleteMirrorCache(ctx, m.stCM, m.st.ID, "a", "", true)
	wantErr(t, "exact without a key", err, ErrMirrorConfigInvalid)
	exact, err := m.svc.DeleteMirrorCache(ctx, m.stCM, m.st.ID, "a", "files/x.whl", true)
	if err != nil || !exact.Exact || exact.Prefix != "files/x.whl" {
		t.Fatalf("exact delete = %+v, %v", exact, err)
	}
	prefix, err := m.svc.DeleteMirrorCache(ctx, m.stCM, m.st.ID, "a", "files/", false)
	if err != nil || prefix.Exact {
		t.Fatalf("prefix delete = %+v, %v", prefix, err)
	}
	sec := m.serveSection(t, m.st.ID)
	if len(sec.CacheDeletes) != 1 || sec.CacheDeletes[0] != (AgentMirrorCacheDeleteDTO{ID: prefix.ID, Source: "a", Prefix: "files/"}) {
		t.Fatalf("cache_deletes = %+v, want only the prefix delete", sec.CacheDeletes)
	}
	if len(sec.CacheEntryDeletes) != 1 || sec.CacheEntryDeletes[0] != (AgentMirrorCacheEntryDeleteDTO{ID: exact.ID, Source: "a", Key: "files/x.whl"}) {
		t.Fatalf("cache_entry_deletes = %+v, want the exact delete", sec.CacheEntryDeletes)
	}
}

// What an agent before 0.31.0 reads of the document: its cache delete knows
// only id, source and prefix, and it has no cache_entry_deletes. An exact
// delete must not be among the deletes it sees (it would delete every key
// starting with the named key), and no cache_deletes item carries a field
// such an agent would drop.
func TestCacheDeleteExactInvisibleToOldAgent(t *testing.T) {
	m := newCacheListFixture(t)
	ctx := m.e.ctx
	exact, err := m.svc.DeleteMirrorCache(ctx, m.stCM, m.st.ID, "a", "files/x.whl", true)
	if err != nil {
		t.Fatal(err)
	}
	prefix, err := m.svc.DeleteMirrorCache(ctx, m.stCM, m.st.ID, "a", "files/", false)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(m.serveSection(t, m.st.ID))
	if err != nil {
		t.Fatal(err)
	}
	// The 0.30.0 MirrorCacheDelete, field for field.
	var old struct {
		CacheDeletes []struct {
			ID     string `json:"id"`
			Source string `json:"source"`
			Prefix string `json:"prefix"`
		} `json:"cache_deletes"`
	}
	if err := json.Unmarshal(raw, &old); err != nil {
		t.Fatal(err)
	}
	if len(old.CacheDeletes) != 1 || old.CacheDeletes[0].ID != prefix.ID || old.CacheDeletes[0].ID == exact.ID {
		t.Fatalf("an old agent sees deletes %+v", old.CacheDeletes)
	}
	var generic struct {
		CacheDeletes []map[string]any `json:"cache_deletes"`
	}
	if err := json.Unmarshal(raw, &generic); err != nil {
		t.Fatal(err)
	}
	for _, d := range generic.CacheDeletes {
		for k := range d {
			if k != "id" && k != "source" && k != "prefix" {
				t.Fatalf("cache_deletes item carries %q, unknown to a 0.30.0 agent: %v", k, d)
			}
		}
	}
}

// An exact delete is held back from a server whose mirror_cache_list
// declaration is not (or no longer) known: it is not in the document. One no
// document carried yet (queued while the budget held it back) keeps waiting
// without aging; one a document already carried ages like any delivered
// delete. Once the server is known to lack the feature, the reconcile fails
// it with mirror.cache_list_unsupported and publishes the document.
func TestCacheDeleteExactHeldBackWithoutCacheListFeature(t *testing.T) {
	m := newCacheListFixture(t)
	rec := &finishRecorder{Store: m.svc.routes}
	m.svc.routes = rec
	ctx := m.e.ctx
	delivered, err := m.svc.DeleteMirrorCache(ctx, m.stCM, m.st.ID, "a", "files/x.whl", true)
	if err != nil {
		t.Fatal(err)
	}
	queued := routing.MirrorCacheDelete{
		ID: "mcdl_queued", ServerID: m.st.ID, SourceName: "a", Prefix: "files/y.whl", Exact: true,
		State: routing.MirrorCacheDeleteQueued, CreatedAt: m.tick,
	}
	if err := m.e.routes.CreateMirrorCacheDelete(ctx, queued); err != nil {
		t.Fatal(err)
	}
	delete(m.features, m.st.ID)
	if sec := m.serveSection(t, m.st.ID); sec != nil && mirrorDeleteCount(sec) != 0 {
		t.Fatalf("an exact delete travels to an unknown declaration: %+v %+v", sec.CacheEntryDeletes, sec.CacheDeletes)
	}
	m.advance(7 * time.Hour)
	m.svc.reconcileMirrorPrefill(ctx)
	if len(rec.finished) != 1 || rec.finished[0].ID != delivered.ID || rec.finished[0].Code != mirrorCodeDeleteStalled {
		t.Fatalf("finished = %+v, want only the delivered one stalled", rec.finished)
	}
	active, err := m.e.routes.ActiveMirrorCacheDeletes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 1 || active[0].ID != queued.ID || active[0].ProgressAt != nil {
		t.Fatalf("the held-back exact delete aged or ended: %+v", active)
	}
	m.features[m.st.ID] = []string{AgentFeatureStorageRole, AgentFeatureMirrorServe}
	m.notified = nil
	m.svc.reconcileMirrorPrefill(ctx)
	if len(rec.finished) != 2 || rec.finished[1].ID != queued.ID || rec.finished[1].State != routing.MirrorCacheDeleteFailed || rec.finished[1].Code != mirrorCodeCacheListUnsupported {
		t.Fatalf("finished = %+v, want the exact delete failed with %s", rec.finished, mirrorCodeCacheListUnsupported)
	}
	if !slices.Equal(m.notified, []string{m.st.ID}) {
		t.Fatalf("notified %v", m.notified)
	}
}

// An exact delete needs mirror_cache_list: an older agent ignores exact and
// would delete every key starting with the named key, so the gateway refuses
// it (nothing stored, nothing in the document). A prefix delete stays allowed.
func TestCacheDeleteExactNeedsCacheListFeature(t *testing.T) {
	m := newCacheListFixture(t)
	ctx := m.e.ctx
	m.features[m.st.ID] = []string{AgentFeatureStorageRole, AgentFeatureMirrorServe}
	m.notified = nil
	_, err := m.svc.DeleteMirrorCache(ctx, m.stCM, m.st.ID, "a", "files/x.whl", true)
	wantErr(t, "exact delete to an agent without mirror_cache_list", err, ErrMirrorCacheListUnsupported)
	active, err := m.e.routes.ActiveMirrorCacheDeletes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 0 || len(m.notified) != 0 {
		t.Fatalf("a refused exact delete was stored (%+v) or pushed (%v)", active, m.notified)
	}
	if sec := m.serveSection(t, m.st.ID); sec != nil && len(sec.CacheDeletes)+len(sec.CacheEntryDeletes) != 0 {
		t.Fatalf("a refused exact delete is in the document: %+v %+v", sec.CacheDeletes, sec.CacheEntryDeletes)
	}
	prefix, err := m.svc.DeleteMirrorCache(ctx, m.stCM, m.st.ID, "a", "files/", false)
	if err != nil || prefix.Exact {
		t.Fatalf("prefix delete to an older agent = %+v, %v", prefix, err)
	}
	if sec := m.serveSection(t, m.st.ID); len(sec.CacheDeletes) != 1 || sec.CacheDeletes[0].ID != prefix.ID {
		t.Fatalf("document deletes = %+v", sec.CacheDeletes)
	}
}

// The global bound of 64 cached listings: a new request evicts the oldest
// answered listing of another server; when all 64 are pending it is refused.
func TestCacheListingGlobalCap(t *testing.T) {
	m := newCacheListFixture(t)
	now := m.tick
	fill := func(state string) {
		m.svc.storage.mu.Lock()
		defer m.svc.storage.mu.Unlock()
		m.svc.storage.cacheListings = map[string]*mirrorCacheListing{}
		for i := range mirrorCacheListMaxCached {
			id := fmt.Sprintf("mcl_%03d", i)
			m.svc.storage.cacheListings[id] = &mirrorCacheListing{
				id: id, serverID: m.st2.ID, state: state,
				createdAt: now.Add(time.Duration(i) * time.Second), expiresAt: now.Add(time.Hour),
			}
		}
	}
	fill(MirrorCacheListReady)
	dto := m.request(t, m.st.ID)
	m.svc.storage.mu.Lock()
	_, oldestKept := m.svc.storage.cacheListings["mcl_000"]
	_, secondKept := m.svc.storage.cacheListings["mcl_001"]
	_, newKept := m.svc.storage.cacheListings[dto.ID]
	n := len(m.svc.storage.cacheListings)
	m.svc.storage.mu.Unlock()
	if oldestKept || !secondKept || !newKept || n != mirrorCacheListMaxCached {
		t.Fatalf("oldest kept %v, second kept %v, new kept %v, %d cached", oldestKept, secondKept, newKept, n)
	}
	fill(MirrorCacheListPending)
	_, err := m.svc.RequestMirrorCacheListing(m.e.ctx, m.stCM, m.st.ID, MirrorCacheListRequest{Source: "a"})
	wantErr(t, "all 64 pending", err, ErrMirrorCacheListLimit)
}
