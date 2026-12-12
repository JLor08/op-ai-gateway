// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"encoding/json"
	"maps"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"testing"
	"time"
)

// mirrorDocFixture is a mirror fixture whose servers have storage listeners
// and loopback LAN addresses, so every copy path between them exists.
type mirrorDocFixture struct {
	*mirrorFixture
	ai2 routing.AIServer
	st2 routing.AIServer
}

func newMirrorDocFixture(t *testing.T) *mirrorDocFixture {
	t.Helper()
	m := &mirrorDocFixture{mirrorFixture: newMirrorFixture(t)}
	m.ai2 = mustCreateAIServer(t, m.e, routing.AIServer{ID: "srv_ai2", Name: "srv_ai2", Roles: []string{routing.ServerRoleAI}})
	m.st2 = mustCreateAIServer(t, m.e, routing.AIServer{ID: "srv_st2", Name: "srv_st2", Roles: []string{routing.ServerRoleStorage}})
	m.features[m.ai2.ID] = []string{AgentFeatureMirrorClient}
	m.features[m.st2.ID] = []string{AgentFeatureStorageRole, AgentFeatureMirrorServe}
	for _, id := range []string{m.ai.ID, m.ai2.ID, m.st.ID, m.both.ID, m.st2.ID} {
		m.setLAN(t, id, "127.0.0.1")
	}
	for _, id := range []string{m.st.ID, m.both.ID, m.st2.ID} {
		m.listener(t, id, StorageCaps{BinariesDir: true, ListenPort: 7443, Listening: true, MaxConcurrentTransfers: 1})
	}
	return m
}

func (m *mirrorDocFixture) setLAN(t *testing.T, id, addr string) {
	t.Helper()
	srv, err := m.e.routes.AIServerByID(m.e.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	srv.LANAddress, srv.LANSource = addr, routing.LANSourceManual
	if err := m.e.routes.UpdateAIServer(m.e.ctx, srv); err != nil {
		t.Fatal(err)
	}
}

func (m *mirrorDocFixture) listener(t *testing.T, id string, c StorageCaps) {
	t.Helper()
	raw, _ := json.Marshal(c)
	js := string(raw)
	if err := m.e.routes.UpsertTransferCapabilities(m.e.ctx, id, &js, nil, nil, nil, m.e.now); err != nil {
		t.Fatal(err)
	}
}

func (m *mirrorDocFixture) serve(t *testing.T, serverID string, internet bool, sources ...StorageMirrorSourceRequest) {
	t.Helper()
	if _, err := m.svc.PutStorageMirror(m.e.ctx, m.system, serverID, StorageMirrorRequest{Internet: internet, Retention: "lru", MaxBytes: 1 << 30, Sources: sources}); err != nil {
		t.Fatalf("serve on %s: %v", serverID, err)
	}
}

func (m *mirrorDocFixture) assign(t *testing.T, serverID, profileID string, containers bool) {
	t.Helper()
	if _, err := m.svc.PutServerMirror(m.e.ctx, m.system, serverID, ServerMirrorRequest{ProfileID: &profileID, ContainerAccess: containers}); err != nil {
		t.Fatalf("assign %s: %v", serverID, err)
	}
}

func (m *mirrorDocFixture) doc(t *testing.T, serverID string) AgentTransferDocumentDTO {
	t.Helper()
	doc, err := m.svc.AgentTransferDocument(m.e.ctx, serverID)
	if err != nil {
		t.Fatalf("document of %s: %v", serverID, err)
	}
	return doc
}

func (m *mirrorDocFixture) plainKey(t *testing.T, serverID, kind string) string {
	t.Helper()
	id, ok := m.identity(t, serverID, kind)
	if !ok {
		t.Fatalf("no %s identity on %s", kind, serverID)
	}
	plain, err := m.svc.openSecret(id.KeySealed)
	if err != nil {
		t.Fatal(err)
	}
	return plain
}

func grantsByServer(keys []AgentMirrorKeyGrantDTO) map[string]AgentMirrorKeyGrantDTO {
	out := map[string]AgentMirrorKeyGrantDTO{}
	for _, k := range keys {
		out[k.ServerID+"/"+k.Kind] = k
	}
	return out
}

func endpointIDs(eps []AgentMirrorEndpointDTO) []string {
	out := []string{}
	for _, ep := range eps {
		out = append(out, ep.ServerID)
	}
	return out
}

func TestMirrorServeSectionKeysAndScopes(t *testing.T) {
	m := newMirrorDocFixture(t)
	a := m.source(t, "a", "https://a.example.test/simple", "")
	b := m.source(t, "b", "https://b.example.test/simple", "")
	c := m.source(t, "c", "https://c.example.test/simple", "")
	p1 := m.profile(t, "p1", MirrorProfileSourceRequest{SourceID: a.ID, Primary: true}, MirrorProfileSourceRequest{SourceID: b.ID})
	p2 := m.profile(t, "p2", MirrorProfileSourceRequest{SourceID: b.ID, Primary: true}, MirrorProfileSourceRequest{SourceID: c.ID})
	m.serve(t, m.st.ID, true,
		StorageMirrorSourceRequest{SourceID: c.ID, Priority: 3, CredentialEnv: "OP_MIRROR_CRED_C"},
		StorageMirrorSourceRequest{SourceID: a.ID, Priority: 1},
		StorageMirrorSourceRequest{SourceID: b.ID, Priority: 2})
	m.serve(t, m.both.ID, false, StorageMirrorSourceRequest{SourceID: a.ID})
	m.assign(t, m.ai.ID, p1.ID, false)
	m.assign(t, m.ai2.ID, p2.ID, false)

	doc := m.doc(t, m.st.ID)
	if doc.Storage == nil || doc.Storage.Mirror == nil {
		t.Fatalf("storage server document has no mirror section: %+v", doc.Storage)
	}
	sec := doc.Storage.Mirror
	if !sec.Internet || sec.Retention != (AgentMirrorRetentionDTO{Mode: "lru", MaxBytes: 1 << 30}) {
		t.Fatalf("internet/retention = %v %+v", sec.Internet, sec.Retention)
	}
	var names []string
	for _, src := range sec.Sources {
		names = append(names, src.Name)
	}
	if !slices.Equal(names, []string{"a", "b", "c"}) {
		t.Fatalf("sources = %v, want priority order a, b, c", names)
	}
	if got := sec.Sources[2]; got.CredentialEnv != "OP_MIRROR_CRED_C" || got.Type != "pypi" || got.Config["index_url"] != "https://c.example.test/simple" || got.RedirectHosts == nil {
		t.Fatalf("source c = %+v", got)
	}
	grants := grantsByServer(sec.Keys)
	want := map[string][]string{
		m.ai.ID + "/ai":        {"a", "b"},
		m.ai2.ID + "/ai":       {"b", "c"},
		m.both.ID + "/storage": {"a", "b", "c"},
	}
	if len(grants) != len(want) {
		t.Fatalf("grants = %+v, want %v", sec.Keys, want)
	}
	for k, scope := range want {
		g, ok := grants[k]
		if !ok || !slices.Equal(g.Sources, scope) {
			t.Fatalf("grant %s = %+v, want scope %v", k, g, scope)
		}
	}
	aiID, _ := m.identity(t, m.ai.ID, routing.MirrorIdentityAI)
	if grants[m.ai.ID+"/ai"].KeySHA256 != m.keyHash(t, aiID) {
		t.Fatal("ai grant hash is not the SHA-256 of the key")
	}
	if sec.PeerKey != m.plainKey(t, m.st.ID, routing.MirrorIdentityStorage) {
		t.Fatal("peer key is not the server's own storage key")
	}
	raw, _ := json.Marshal(sec)
	for _, other := range []struct{ id, kind string }{{m.ai.ID, "ai"}, {m.ai2.ID, "ai"}, {m.both.ID, "storage"}} {
		if strings.Contains(string(raw), m.plainKey(t, other.id, other.kind)) {
			t.Fatalf("the plaintext %s key of %s travels in another server's section", other.kind, other.id)
		}
	}

	// The peer storage server: its one source, ai's grant scoped to it, no
	// grant for ai2 (p2 lacks a), and st's peer key.
	sec = m.doc(t, m.both.ID).Storage.Mirror
	grants = grantsByServer(sec.Keys)
	if len(sec.Sources) != 1 || sec.Internet || len(grants) != 2 ||
		!slices.Equal(grants[m.ai.ID+"/ai"].Sources, []string{"a"}) || !slices.Equal(grants[m.st.ID+"/storage"].Sources, []string{"a"}) {
		t.Fatalf("peer section = %+v", sec)
	}
	if sec.Prefill == nil || sec.Fills == nil || sec.CacheDeletes == nil {
		t.Fatal("prefill, fills and cache deletes must be present and empty")
	}
}

func TestMirrorServeSectionRequiresFeatureAndSources(t *testing.T) {
	m := newMirrorDocFixture(t)
	a := m.source(t, "a", "https://a.example.test/simple", "")

	// Declared, nothing served: no section.
	if doc := m.doc(t, m.st.ID); doc.Storage == nil || doc.Storage.Mirror != nil {
		t.Fatalf("no served source: storage = %+v", doc.Storage)
	}
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	if doc := m.doc(t, m.st.ID); doc.Storage.Mirror == nil {
		t.Fatal("served source with mirror_serve: no section")
	}
	// Serving, but mirror_serve not declared: the storage section stays,
	// without its mirror.
	m.features[m.st.ID] = []string{AgentFeatureStorageRole}
	if doc := m.doc(t, m.st.ID); doc.Storage == nil || doc.Storage.Mirror != nil {
		t.Fatalf("without mirror_serve: storage = %+v", doc.Storage)
	}
}

func TestMirrorClientSectionEndpointsOrder(t *testing.T) {
	m := newMirrorDocFixture(t)
	st3 := mustCreateAIServer(t, m.e, routing.AIServer{ID: "srv_st3", Name: "srv_st3", Roles: []string{routing.ServerRoleStorage}})
	old := mustCreateAIServer(t, m.e, routing.AIServer{ID: "srv_old", Name: "srv_old", Roles: []string{routing.ServerRoleStorage}})
	m.features[st3.ID] = []string{AgentFeatureStorageRole, AgentFeatureMirrorServe}
	m.features[old.ID] = []string{AgentFeatureStorageRole, AgentFeatureMirrorServe}
	for _, id := range []string{st3.ID, old.ID} {
		m.setLAN(t, id, "127.0.0.1")
		m.listener(t, id, StorageCaps{BinariesDir: true, ListenPort: 7500, Listening: true, MaxConcurrentTransfers: 1})
	}
	a := m.source(t, "a", "https://a.example.test/simple", "")
	b := m.source(t, "b", "https://b.example.test/simple", "")
	p := m.profile(t, "p", MirrorProfileSourceRequest{SourceID: b.ID}, MirrorProfileSourceRequest{SourceID: a.ID, Primary: true})
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID, Priority: 5})
	m.serve(t, st3.ID, true, StorageMirrorSourceRequest{SourceID: a.ID, Priority: 1})
	m.serve(t, m.both.ID, true, StorageMirrorSourceRequest{SourceID: a.ID, Priority: 1})
	m.serve(t, old.ID, true, StorageMirrorSourceRequest{SourceID: a.ID, Priority: 0})
	m.serve(t, m.st2.ID, true, StorageMirrorSourceRequest{SourceID: a.ID, Priority: 0}, StorageMirrorSourceRequest{SourceID: b.ID})
	m.assign(t, m.ai.ID, p.ID, true)
	// st2's listener is down: no path. old's agent is known to lack
	// mirror_serve: not a mirror server.
	m.listener(t, m.st2.ID, StorageCaps{BinariesDir: true, ListenPort: 7443, MaxConcurrentTransfers: 1})
	m.features[old.ID] = []string{AgentFeatureStorageRole}

	doc := m.doc(t, m.ai.ID)
	sec := doc.Mirror
	if sec == nil {
		t.Fatal("no client section")
	}
	if sec.ReadKey != m.plainKey(t, m.ai.ID, routing.MirrorIdentityAI) || !sec.ContainerAccess {
		t.Fatalf("read key / container access = %v", sec.ContainerAccess)
	}
	if len(sec.Sources) != 2 || sec.Sources[0].Name != "b" || sec.Sources[1].Name != "a" || sec.Sources[0].Primary || !sec.Sources[1].Primary {
		t.Fatalf("sources = %+v, want profile order b, a(primary)", sec.Sources)
	}
	if got := endpointIDs(sec.Sources[1].Endpoints); !slices.Equal(got, []string{m.both.ID, st3.ID, m.st.ID}) {
		t.Fatalf("endpoints of a = %v, want priority then id, the down server omitted", got)
	}
	if ep := sec.Sources[1].Endpoints[1]; ep.Host != "127.0.0.1" || ep.Port != 7500 || ep.TLS {
		t.Fatalf("endpoint = %+v", ep)
	}
	raw, _ := json.Marshal(sec.Sources[0])
	if sec.Sources[0].Endpoints == nil || !strings.Contains(string(raw), `"endpoints":[]`) {
		t.Fatalf("a source without a reachable server must list endpoints: [], got %s", raw)
	}
}

// R-T8b: an AI server that serves a source itself lists its own listener,
// ordered by priority like any other; a plaintext listener it cannot reach
// over the LAN rule is dialled on loopback.
func TestMirrorClientSectionIncludesOwnListener(t *testing.T) {
	m := newMirrorDocFixture(t)
	a := m.source(t, "a", "https://a.example.test/simple", "")
	p := m.profile(t, "p", MirrorProfileSourceRequest{SourceID: a.ID, Primary: true})
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID, Priority: 0})
	m.serve(t, m.both.ID, true, StorageMirrorSourceRequest{SourceID: a.ID, Priority: 4})
	m.assign(t, m.both.ID, p.ID, false)

	eps := m.doc(t, m.both.ID).Mirror.Sources[0].Endpoints
	if got := endpointIDs(eps); !slices.Equal(got, []string{m.st.ID, m.both.ID}) {
		t.Fatalf("endpoints = %v, want st (priority 0) then the server itself", got)
	}
	// Its own key opens its own listener.
	grants := grantsByServer(m.doc(t, m.both.ID).Storage.Mirror.Keys)
	if !slices.Equal(grants[m.both.ID+"/ai"].Sources, []string{"a"}) {
		t.Fatalf("own grants = %+v", grants)
	}

	// A plaintext listener on a LAN address the copy rule refuses (st's
	// plaintext listener is now refused too: the requester is no longer a
	// loopback address): the server itself still reaches its own on
	// loopback; nobody else does.
	m.setLAN(t, m.both.ID, "192.0.2.10")
	eps = m.doc(t, m.both.ID).Mirror.Sources[0].Endpoints
	if len(eps) != 1 || eps[0].ServerID != m.both.ID || eps[0].Host != mirrorLoopbackHost || eps[0].Port != 7443 || eps[0].TLS {
		t.Fatalf("own endpoint = %+v", eps)
	}
	m.assign(t, m.ai.ID, p.ID, false)
	if got := endpointIDs(m.doc(t, m.ai.ID).Mirror.Sources[0].Endpoints); !slices.Equal(got, []string{m.st.ID}) {
		t.Fatalf("another server's endpoints = %v, want st only", got)
	}
	// Its listener down: omitted, and the source keeps an empty list.
	m.listener(t, m.both.ID, StorageCaps{BinariesDir: true, ListenPort: 7443, MaxConcurrentTransfers: 1})
	if eps := m.doc(t, m.both.ID).Mirror.Sources[0].Endpoints; eps == nil || len(eps) != 0 {
		t.Fatalf("endpoints with the own listener down = %+v", eps)
	}
}

// R-T16a: ServerMirror names the profile sources the document routes with
// endpoints: [] (no serving server, or none reachable), in profile order.
func TestServerMirrorNoNetworkPathFollowsDocument(t *testing.T) {
	m := newMirrorDocFixture(t)
	a := m.source(t, "a", "https://a.example.test/simple", "")
	b := m.source(t, "b", "https://b.example.test/simple", "")
	c := m.source(t, "c", "https://c.example.test/simple", "")
	p := m.profile(t, "p", MirrorProfileSourceRequest{SourceID: c.ID}, MirrorProfileSourceRequest{SourceID: a.ID, Primary: true}, MirrorProfileSourceRequest{SourceID: b.ID})
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	m.serve(t, m.st2.ID, true, StorageMirrorSourceRequest{SourceID: b.ID})

	unassigned, err := m.svc.ServerMirror(m.e.ctx, m.system, m.ai.ID)
	if err != nil {
		t.Fatal(err)
	}
	if unassigned.NoNetworkPath == nil || len(unassigned.NoNetworkPath) != 0 {
		t.Fatalf("without a profile no_network_path = %#v, want []", unassigned.NoNetworkPath)
	}
	raw, _ := json.Marshal(unassigned)
	if !strings.Contains(string(raw), `"no_network_path":[]`) {
		t.Fatalf("wire shape = %s", raw)
	}

	m.assign(t, m.ai.ID, p.ID, false)
	// st2's listener goes down: b keeps no endpoint; c is served by nobody.
	m.listener(t, m.st2.ID, StorageCaps{BinariesDir: true, ListenPort: 7443, MaxConcurrentTransfers: 1})
	dto, err := m.svc.ServerMirror(m.e.ctx, m.system, m.ai.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(dto.NoNetworkPath, []string{"c", "b"}) {
		t.Fatalf("no_network_path = %v, want [c b]", dto.NoNetworkPath)
	}
	var empty []string
	for _, r := range m.doc(t, m.ai.ID).Mirror.Sources {
		if len(r.Endpoints) == 0 {
			empty = append(empty, r.Name)
		}
	}
	if !slices.Equal(dto.NoNetworkPath, empty) {
		t.Fatalf("no_network_path = %v, document routes with endpoints: [] = %v", dto.NoNetworkPath, empty)
	}
}

func TestMirrorClientSectionRequiresFeature(t *testing.T) {
	m := newMirrorDocFixture(t)
	a := m.source(t, "a", "https://a.example.test/simple", "")
	p := m.profile(t, "p", MirrorProfileSourceRequest{SourceID: a.ID, Primary: true})
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	m.assign(t, m.ai.ID, p.ID, false)
	key := m.plainKey(t, m.ai.ID, routing.MirrorIdentityAI)
	noKey := func(what string) {
		t.Helper()
		doc := m.doc(t, m.ai.ID)
		raw, _ := json.Marshal(doc)
		if doc.Mirror != nil || strings.Contains(string(raw), key) {
			t.Fatalf("%s: document carries the mirror section or the key: %s", what, raw)
		}
	}
	if m.doc(t, m.ai.ID).Mirror == nil {
		t.Fatal("declared, with a profile: no section")
	}
	m.features[m.ai.ID] = []string{AgentFeatureStorageTarget}
	noKey("without mirror_client")

	// A stale assignment on a server that lost the ai role.
	m.features[m.ai.ID] = []string{AgentFeatureMirrorClient}
	if err := m.e.routes.UpdateServerRoles(m.e.ctx, m.ai.ID, []string{routing.ServerRoleStorage}); err != nil {
		t.Fatal(err)
	}
	noKey("without the ai role")
	// And st no longer grants its key either.
	if keys := m.doc(t, m.st.ID).Storage.Mirror.Keys; len(keys) != 0 {
		t.Fatalf("grants for a server without the ai role = %+v", keys)
	}
	if err := m.e.routes.UpdateServerRoles(m.e.ctx, m.ai.ID, []string{routing.ServerRoleAI}); err != nil {
		t.Fatal(err)
	}
	// Unassigned: no section.
	if _, err := m.svc.PutServerMirror(m.e.ctx, m.system, m.ai.ID, ServerMirrorRequest{}); err != nil {
		t.Fatal(err)
	}
	if m.doc(t, m.ai.ID).Mirror != nil {
		t.Fatal("unassigned server has a section")
	}
}

func TestDocumentHeldUntilFeaturesKnown(t *testing.T) {
	m := newMirrorDocFixture(t)
	a := m.source(t, "a", "https://a.example.test/simple", "")
	p := m.profile(t, "p", MirrorProfileSourceRequest{SourceID: a.ID, Primary: true})
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	m.assign(t, m.ai.ID, p.ID, false)
	for _, id := range []string{m.ai.ID, m.st.ID} {
		delete(m.features, id)
		doc := m.doc(t, id)
		if !doc.AwaitsAgentFeatures || doc.Mirror != nil || doc.Storage != nil || doc.ETag != "" {
			t.Fatalf("%s with an unknown declaration: %+v", id, doc)
		}
	}
	// A storage server whose declaration is unknown still counts as an
	// endpoint for the others (a gateway restart does not drop it).
	m.features[m.ai.ID] = []string{AgentFeatureMirrorClient}
	if got := endpointIDs(m.doc(t, m.ai.ID).Mirror.Sources[0].Endpoints); !slices.Equal(got, []string{m.st.ID}) {
		t.Fatalf("endpoints while st is unknown = %v", got)
	}
}

func TestMirrorDocumentETagFollowsKeysAndEndpoints(t *testing.T) {
	m := newMirrorDocFixture(t)
	a := m.source(t, "a", "https://a.example.test/simple", "")
	p := m.profile(t, "p", MirrorProfileSourceRequest{SourceID: a.ID, Primary: true})
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	m.assign(t, m.ai.ID, p.ID, false)
	aiTag, stTag := m.doc(t, m.ai.ID).ETag, m.doc(t, m.st.ID).ETag
	if again := m.doc(t, m.ai.ID).ETag; again != aiTag {
		t.Fatal("the ETag is not stable across derivations")
	}
	if err := m.svc.RotateServerMirrorKey(m.e.ctx, m.system, m.ai.ID); err != nil {
		t.Fatal(err)
	}
	if m.doc(t, m.ai.ID).ETag == aiTag || m.doc(t, m.st.ID).ETag == stTag {
		t.Fatal("a rotated key did not change both documents' ETags")
	}
	aiTag = m.doc(t, m.ai.ID).ETag
	m.listener(t, m.st.ID, StorageCaps{BinariesDir: true, ListenPort: 7444, Listening: true, MaxConcurrentTransfers: 1})
	if m.doc(t, m.ai.ID).ETag == aiTag {
		t.Fatal("a moved endpoint did not change the client's ETag")
	}
}

func TestRecordTransferCapabilitiesMirrorBlocks(t *testing.T) {
	m := newMirrorDocFixture(t)
	a := m.source(t, "a", "https://a.example.test/simple", "")
	p := m.profile(t, "p", MirrorProfileSourceRequest{SourceID: a.ID, Primary: true})
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	m.assign(t, m.ai.ID, p.ID, false)
	m.assign(t, m.ai2.ID, p.ID, false)
	ctx := m.e.ctx
	serve := func(bytes int64) string {
		raw, _ := json.Marshal(MirrorCaps{Types: []MirrorTypeDTO{mirrorPypiType(2)}, Tools: map[string]bool{}, Usage: []MirrorSourceUsage{{Source: "a", Entries: 1, Bytes: bytes}}, Listening: true})
		return string(raw)
	}

	m.notified = nil
	s1 := serve(10)
	if err := m.svc.RecordTransferCapabilities(ctx, m.st.ID, nil, nil, &s1, nil); err != nil {
		t.Fatal(err)
	}
	caps, _, _ := m.e.routes.TransferCapabilities(ctx, m.st.ID)
	var stored MirrorCaps
	if err := json.Unmarshal([]byte(caps.MirrorJSON), &stored); err != nil || len(stored.Usage) != 0 || len(stored.Types) != 1 || stored.Types[0].AdapterVersion != 2 {
		t.Fatalf("stored mirror block = %s (%v), want the types without usage", caps.MirrorJSON, err)
	}
	live, _, err := m.svc.mirrorCapsOf(ctx, m.st.ID)
	if err != nil || live == nil || len(live.Usage) != 1 || live.Usage[0].Bytes != 10 {
		t.Fatalf("runtime mirror block = %+v (%v)", live, err)
	}
	// Only usage moved: nothing written, the runtime follows.
	tampered := `{"types":[]}`
	if err := m.e.routes.UpsertTransferCapabilities(ctx, m.st.ID, nil, nil, &tampered, nil, m.e.now); err != nil {
		t.Fatal(err)
	}
	s2 := serve(20)
	if err := m.svc.RecordTransferCapabilities(ctx, m.st.ID, nil, nil, &s2, nil); err != nil {
		t.Fatal(err)
	}
	if caps, _, _ = m.e.routes.TransferCapabilities(ctx, m.st.ID); caps.MirrorJSON != tampered {
		t.Fatal("a usage-only change was written")
	}
	if live, _, _ = m.svc.mirrorCapsOf(ctx, m.st.ID); live.Usage[0].Bytes != 20 {
		t.Fatalf("runtime usage = %+v", live.Usage)
	}
	// The client block is stored and kept in memory.
	cl := `{"port":7480,"listening":true,"container_access":false,"bridge_addr":"","key_held":true,"sources":[{"name":"a","state":"ok"}],"config":[],"setup":[]}`
	if err := m.svc.RecordTransferCapabilities(ctx, m.ai.ID, nil, nil, nil, &cl); err != nil {
		t.Fatal(err)
	}
	if caps, _, _ = m.e.routes.TransferCapabilities(ctx, m.ai.ID); caps.MirrorClientJSON != cl {
		t.Fatalf("stored client block = %q", caps.MirrorClientJSON)
	}
	if _, client, _ := m.svc.mirrorCapsOf(ctx, m.ai.ID); client == nil || !client.KeyHeld || len(client.Sources) != 1 {
		t.Fatalf("runtime client block = %+v", client)
	}
	if len(m.notified) != 0 {
		t.Fatalf("mirror blocks published documents: %v", m.notified)
	}
	// A storage block change publishes the server's own document and the AI
	// servers routing to its mirror.
	st := `{"binaries_dir":true,"listen_port":7999,"listening":true,"max_concurrent_transfers":1}`
	if err := m.svc.RecordTransferCapabilities(ctx, m.st.ID, &st, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{m.st.ID, m.ai.ID, m.ai2.ID} {
		if !slices.Contains(m.notified, id) {
			t.Fatalf("notified = %v, want %s", m.notified, id)
		}
	}
	if slices.Contains(m.notified, m.both.ID) {
		t.Fatalf("a server without a profile was notified: %v", m.notified)
	}
}

// The DTOs mirror server-agent/internal/transfer's JSON byte for byte.
func TestMirrorDocumentDTOWireShape(t *testing.T) {
	doc := AgentTransferDocumentDTO{
		ETag: "e",
		Storage: &AgentStorageSectionDTO{Mirror: &AgentMirrorServeSectionDTO{
			Internet: true, Retention: AgentMirrorRetentionDTO{Mode: "keep"},
			Sources:           []AgentMirrorSourceSpecDTO{{Name: "a", Type: "pypi", Config: map[string]string{}, RedirectHosts: []string{}}},
			Keys:              []AgentMirrorKeyGrantDTO{{KeySHA256: "h", Kind: "ai", ServerID: "s", Sources: []string{"a"}}},
			PeerKey:           "p",
			Prefill:           []AgentMirrorPrefillRunDTO{{RunID: "r", Target: map[string]string{}, Sources: []AgentMirrorRouteSourceDTO{{Name: "g", Type: "files", Endpoints: []AgentMirrorEndpointDTO{}, Config: map[string]string{"base_url": "https://x"}}}, Entries: []AgentMirrorPrefillEntryDTO{{Index: 0, Type: "pypi", Spec: "x"}}}},
			Fills:             []AgentMirrorFillDTO{{RunID: "r", Source: "a", Paths: []string{}, Holder: AgentMirrorEndpointDTO{ServerID: "h", Host: "x", Port: 1}}},
			CacheDeletes:      []AgentMirrorCacheDeleteDTO{{ID: "d", Source: "a", Prefix: ""}},
			CacheEntryDeletes: []AgentMirrorCacheEntryDeleteDTO{{ID: "e", Source: "a", Key: "k"}},
			CacheLists:        []AgentMirrorCacheListDTO{{ID: "l", Source: "a", Prefix: "p", After: "q", Limit: 5}},
		}},
		Mirror: &AgentMirrorClientSectionDTO{ReadKey: "k", Sources: []AgentMirrorRouteSourceDTO{{Name: "a", Type: "pypi", Primary: true, Endpoints: []AgentMirrorEndpointDTO{{ServerID: "s", Host: "h", Port: 2, TLS: true, ServerName: "n"}}}}},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"etag":"e","storage":{"uploads":null,"hf_lists":null,"hf_imports":null,"deletes":null,"grants":null,` +
		`"mirror":{"internet":true,"retention":{"mode":"keep","max_bytes":0},` +
		`"sources":[{"name":"a","type":"pypi","config":{},"redirect_hosts":[]}],` +
		`"keys":[{"key_sha256":"h","kind":"ai","server_id":"s","sources":["a"]}],"peer_key":"p",` +
		`"prefill":[{"run_id":"r","target":{},"sources":[{"name":"g","type":"files","primary":false,"endpoints":[],"config":{"base_url":"https://x"}}],"entries":[{"index":0,"type":"pypi","spec":"x"}]}],` +
		`"fills":[{"run_id":"r","source":"a","paths":[],"holder":{"server_id":"h","host":"x","port":1,"tls":false}}],` +
		`"cache_deletes":[{"id":"d","source":"a","prefix":""}],"cache_entry_deletes":[{"id":"e","source":"a","key":"k"}],` +
		`"cache_lists":[{"id":"l","source":"a","prefix":"p","after":"q","limit":5}]}},` +
		`"mirror":{"read_key":"k","container_access":false,"sources":[{"name":"a","type":"pypi","primary":true,` +
		`"endpoints":[{"server_id":"s","host":"h","port":2,"tls":true,"server_name":"n"}]}]}}`
	if string(raw) != want {
		t.Fatalf("document JSON =\n%s\nwant\n%s", raw, want)
	}
	rep := AgentTransferReport{Jobs: []AgentTransferJobReport{}, Mirror: &AgentMirrorReport{
		Prefill:      []AgentMirrorPrefillResult{{RunID: "r", State: "done", Entries: []AgentMirrorPrefillEntryResult{{Index: 1, State: "failed", Code: "c", Message: "m"}}, Artifacts: []AgentMirrorArtifacts{{Source: "a", Paths: []string{"p"}}}}},
		Fills:        []AgentMirrorFillResult{{RunID: "r", Source: "a", State: "done", Done: 1}},
		CacheDeletes: []AgentMirrorCacheDeleteResult{{ID: "d", State: "done", Entries: 2, Bytes: 3}},
		CacheLists:   []AgentMirrorCacheListResult{{ID: "l", State: "done", Entries: []AgentMirrorCacheEntryDTO{{Key: "k", Size: 1, Kind: "meta", Origin: "sync", FetchedAt: time.Unix(0, 0).UTC(), LastAccess: time.Unix(0, 0).UTC()}}, Next: "k", Matched: 9}},
	}}
	raw, _ = json.Marshal(rep)
	want = `{"jobs":[],"mirror":{"prefill":[{"run_id":"r","state":"done","entries":[{"index":1,"state":"failed","code":"c","message":"m"}],` +
		`"artifacts":[{"source":"a","holder_server_id":"","paths":["p"]}]}],` +
		`"fills":[{"run_id":"r","source":"a","state":"done","done":1,"failed":0}],` +
		`"cache_deletes":[{"id":"d","state":"done","entries":2,"bytes":3}],` +
		`"cache_lists":[{"id":"l","state":"done","entries":[{"key":"k","size":1,"kind":"meta","origin":"sync","fetched_at":"1970-01-01T00:00:00Z","last_access":"1970-01-01T00:00:00Z","unverified":false}],"next":"k","matched":9}]}}`
	if string(raw) != want {
		t.Fatalf("report JSON =\n%s\nwant\n%s", raw, want)
	}
}

// A source whose stored config cannot be decoded is neither served nor
// routed: a client never gets an endpoint that would answer
// mirror.source_unknown.
func TestMirrorUnreadableSourceConfigIsNeitherServedNorRouted(t *testing.T) {
	m := newMirrorDocFixture(t)
	a := m.source(t, "a", "https://a.example.test/simple", "")
	b := m.source(t, "b", "https://b.example.test/simple", "")
	p := m.profile(t, "p", MirrorProfileSourceRequest{SourceID: a.ID, Primary: true}, MirrorProfileSourceRequest{SourceID: b.ID})
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID}, StorageMirrorSourceRequest{SourceID: b.ID})
	m.assign(t, m.ai.ID, p.ID, false)
	srcs, err := m.e.routes.MirrorSources(m.e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, src := range srcs {
		if src.ID == b.ID {
			src.ConfigJSON = "{not json"
			if err := m.e.routes.UpdateMirrorSource(m.e.ctx, src); err != nil {
				t.Fatal(err)
			}
		}
	}
	sec := m.doc(t, m.st.ID).Storage.Mirror
	if len(sec.Sources) != 1 || sec.Sources[0].Name != "a" {
		t.Fatalf("served sources = %+v, want a only", sec.Sources)
	}
	if g := grantsByServer(sec.Keys)[m.ai.ID+"/ai"]; !slices.Equal(g.Sources, []string{"a"}) {
		t.Fatalf("ai grant = %+v, want a only", g)
	}
	route := m.doc(t, m.ai.ID).Mirror.Sources
	if len(route) != 2 || endpointIDs(route[0].Endpoints)[0] != m.st.ID || route[1].Name != "b" || route[1].Endpoints == nil || len(route[1].Endpoints) != 0 {
		t.Fatalf("routes = %+v, want b listed without endpoints", route)
	}
}

// An unreadable source config is logged once across derivations, and again
// only after the stored config changed.
func TestMirrorUnreadableSourceConfigLoggedOnce(t *testing.T) {
	m := newMirrorDocFixture(t)
	a := m.source(t, "a", "https://a.example.test/simple", "")
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: a.ID})
	corrupt := func(cfg string) {
		t.Helper()
		srcs, err := m.e.routes.MirrorSources(m.e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		src := srcs[0]
		src.ConfigJSON = cfg
		if err := m.e.routes.UpdateMirrorSource(m.e.ctx, src); err != nil {
			t.Fatal(err)
		}
	}
	count := func(log string) int { return strings.Count(log, "source config unreadable") }
	corrupt("{not json")
	if n := count(captureSlog(t, func() { m.doc(t, m.st.ID); m.doc(t, m.st.ID) })); n != 1 {
		t.Fatalf("two derivations logged %d times, want once", n)
	}
	if n := count(captureSlog(t, func() { m.doc(t, m.st.ID) })); n != 0 {
		t.Fatalf("a third derivation logged %d times", n)
	}
	corrupt("{still not json")
	if n := count(captureSlog(t, func() { m.doc(t, m.st.ID); m.doc(t, m.st.ID) })); n != 1 {
		t.Fatalf("a changed corrupt config logged %d times, want once", n)
	}
	// Healed, then corrupt again: logged anew.
	corrupt(`{"index_url":"https://a.example.test/simple"}`)
	m.doc(t, m.st.ID)
	corrupt("{not json")
	if n := count(captureSlog(t, func() { m.doc(t, m.st.ID) })); n != 1 {
		t.Fatalf("a renewed corruption logged %d times, want once", n)
	}
}

// A prefill run's document carries each source's config, so the resolver can
// match a files URL to a source it does not serve itself; the AI client
// section of an agent without mirror_oci_ports carries no config (and hf
// and files sources have no client config keys anyway).
func TestPrefillRunDocCarriesConfig(t *testing.T) {
	m := newPrefillFixture(t)
	for _, id := range []string{m.st.ID, m.both.ID} {
		m.hfFilesCaps(id)
	}
	hf, gh, prof := m.hfFilesProfile(t)
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: hf.ID})
	m.serve(t, m.both.ID, true, StorageMirrorSourceRequest{SourceID: gh.ID})
	m.assign(t, m.both.ID, prof.ID, false)
	run := m.start(t, prof.ID)
	sec := m.serveSection(t, run.ResolverServerID)
	if sec == nil || len(sec.Prefill) != 1 {
		t.Fatalf("resolver %s section = %+v", run.ResolverServerID, sec)
	}
	byName := map[string]AgentMirrorRouteSourceDTO{}
	for _, s := range sec.Prefill[0].Sources {
		byName[s.Name] = s
	}
	if byName["github"].Config["base_url"] != "https://github.com" || byName["hf"].Config["base_url"] != "https://huggingface.co" {
		t.Fatalf("run sources = %+v", sec.Prefill[0].Sources)
	}
	if want := `{"url":"https://github.com/o/r/releases/download/v1/x"}`; sec.Prefill[0].Entries[1].Spec != want {
		t.Fatalf("files entry = %q, want %q", sec.Prefill[0].Entries[1].Spec, want)
	}
	doc := m.doc(t, m.both.ID)
	if doc.Mirror == nil || len(doc.Mirror.Sources) != 2 {
		t.Fatalf("client section = %+v", doc.Mirror)
	}
	for _, s := range doc.Mirror.Sources {
		if s.Config != nil {
			t.Fatalf("client source %s carries config %v", s.Name, s.Config)
		}
	}
	raw, _ := json.Marshal(doc.Mirror)
	if strings.Contains(string(raw), `"config"`) {
		t.Fatalf("client section JSON carries config: %s", raw)
	}
}

// TestClientSectionPortOffsetsAndConfig: for an agent declaring
// mirror_oci_ports, an oci route carries its port offset and an own-port
// source's client config (library_prefix only on the Docker Hub source), an
// apt route its base_url, a pypi route no config; an agent without the
// feature gets neither offsets nor config.
func TestClientSectionPortOffsetsAndConfig(t *testing.T) {
	m := newMirrorDocFixture(t)
	m.reportServe(t, m.st.ID, mirrorPypiType(1), mirrorAptTypeDTO(), mirrorOCITypeDTO())
	pypi := m.source(t, "pypi", "https://pypi.org/simple", "")
	apt := m.typedSource(t, "ubuntu", "apt", ubuntuAptConfig())
	hub := m.typedSource(t, "dockerhub", "oci", dockerHubConfig())
	ghcr := m.typedSource(t, "ghcr", "oci", map[string]string{"base_url": "https://ghcr.io", "auth_host": "ghcr.io", "library_prefix": "false"})
	p, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{
		Name: "p", Target: map[string]string{"platform": "linux-x86_64", "python_version": "3.12", "codename": "noble"},
		Sources: []MirrorProfileSourceRequest{{SourceID: pypi.ID, Primary: true}, {SourceID: apt.ID}, {SourceID: hub.ID}, {SourceID: ghcr.ID}},
	})
	if err != nil {
		t.Fatal(err)
	}
	m.serve(t, m.st.ID, true, StorageMirrorSourceRequest{SourceID: pypi.ID}, StorageMirrorSourceRequest{SourceID: apt.ID},
		StorageMirrorSourceRequest{SourceID: hub.ID}, StorageMirrorSourceRequest{SourceID: ghcr.ID})
	m.assign(t, m.ai.ID, p.ID, false)
	m.assign(t, m.ai2.ID, p.ID, false)
	m.features[m.ai.ID] = []string{AgentFeatureMirrorClient, AgentFeatureMirrorOCIPorts}

	routes := func(serverID string) map[string]AgentMirrorRouteSourceDTO {
		t.Helper()
		doc := m.doc(t, serverID)
		if doc.Mirror == nil || len(doc.Mirror.Sources) != 4 {
			t.Fatalf("client section of %s = %+v", serverID, doc.Mirror)
		}
		out := map[string]AgentMirrorRouteSourceDTO{}
		for _, r := range doc.Mirror.Sources {
			out[r.Name] = r
		}
		return out
	}
	got := routes(m.ai.ID)
	if r := got["dockerhub"]; r.PortOffset == nil || *r.PortOffset != 0 || !maps.Equal(r.Config, map[string]string{"library_prefix": "true"}) {
		t.Fatalf("dockerhub route = %+v", r)
	}
	if r := got["ghcr"]; r.PortOffset == nil || *r.PortOffset != 1 || r.Config != nil {
		t.Fatalf("ghcr route = %+v (library_prefix false travels not at all)", r)
	}
	if r := got["ubuntu"]; r.PortOffset != nil || !maps.Equal(r.Config, map[string]string{"base_url": "https://archive.ubuntu.com/ubuntu/"}) {
		t.Fatalf("apt route = %+v", r)
	}
	if r := got["pypi"]; r.PortOffset != nil || r.Config != nil {
		t.Fatalf("pypi route = %+v", r)
	}
	raw, _ := json.Marshal(got["dockerhub"])
	if want := `"config":{"library_prefix":"true"},"port_offset":0}`; !strings.HasSuffix(string(raw), want) {
		t.Fatalf("dockerhub route JSON = %s, want suffix %s", raw, want)
	}

	// An agent before mirror_oci_ports gets the Phase 2 shape.
	doc := m.doc(t, m.ai2.ID)
	raw, _ = json.Marshal(doc.Mirror)
	if strings.Contains(string(raw), "port_offset") || strings.Contains(string(raw), `"config"`) {
		t.Fatalf("client section without mirror_oci_ports = %s", raw)
	}
}
