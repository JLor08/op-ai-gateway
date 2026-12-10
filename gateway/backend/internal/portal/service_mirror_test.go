// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"testing"
)

// mirrorPypiType is the pypi descriptor as the agent's adapter reports it.
func mirrorPypiType(version int) MirrorTypeDTO {
	return MirrorTypeDTO{
		Type: "pypi", AdapterVersion: version, Tool: "uv",
		ConfigFields: []MirrorFieldDTO{{Name: "index_url", Kind: "url", Required: true}},
		TargetFields: []MirrorFieldDTO{
			{Name: "platform", Kind: "enum", Required: true, Enum: []string{"linux-x86_64", "linux-aarch64"}},
			{Name: "python_version", Kind: "pattern", Required: true, Pattern: `^3\.[0-9]{1,2}$`},
			{Name: "manylinux", Kind: "enum", Enum: []string{"2_17", "2_28", "2_34", "2_40"}, Default: "2_28"},
		},
		Presets: []MirrorPresetDTO{{Name: "pypi", Config: map[string]string{"index_url": "https://pypi.org/simple"}, RedirectHosts: []string{"files.pythonhosted.org"}}},
	}
}

type mirrorFixture struct {
	accessFixture
	svc      *Service
	features fakeAgentFeatures
	notified []string
}

func newMirrorFixture(t *testing.T) *mirrorFixture {
	t.Helper()
	f := newAccessFixture(t)
	m := &mirrorFixture{accessFixture: f, svc: f.e.svc}
	m.svc.settingsVolatile = true
	m.features = fakeAgentFeatures{
		f.st.ID:   {AgentFeatureStorageRole, AgentFeatureMirrorServe},
		f.both.ID: {AgentFeatureStorageRole, AgentFeatureMirrorServe, AgentFeatureMirrorClient},
		f.ai.ID:   {AgentFeatureMirrorClient},
	}
	m.svc.agentFeatures = m.features
	m.svc.SetTransferDocumentChangedHook(func(id string) { m.notified = append(m.notified, id) })
	m.reportServe(t, f.st.ID, mirrorPypiType(1))
	return m
}

// reportServe stores a mirror capability block for serverID, as Task 12's
// ingestion does.
func (m *mirrorFixture) reportServe(t *testing.T, serverID string, types ...MirrorTypeDTO) {
	t.Helper()
	raw, err := json.Marshal(MirrorCaps{Types: types, Internet: true, Tools: map[string]bool{"uv": true}, Usage: []MirrorSourceUsage{}})
	if err != nil {
		t.Fatal(err)
	}
	js := string(raw)
	if err := m.e.routes.UpsertTransferCapabilities(m.e.ctx, serverID, nil, nil, &js, nil, m.e.now); err != nil {
		t.Fatal(err)
	}
}

func (m *mirrorFixture) reportClient(t *testing.T, serverID string, caps MirrorClientCaps) {
	t.Helper()
	raw, err := json.Marshal(caps)
	if err != nil {
		t.Fatal(err)
	}
	js := string(raw)
	if err := m.e.routes.UpsertTransferCapabilities(m.e.ctx, serverID, nil, nil, nil, &js, m.e.now); err != nil {
		t.Fatal(err)
	}
}

func (m *mirrorFixture) source(t *testing.T, name, url, group string) MirrorSourceDTO {
	t.Helper()
	dto, err := m.svc.CreateMirrorSource(m.e.ctx, m.system, MirrorSourceRequest{
		Name: name, Type: "pypi", Config: map[string]string{"index_url": url}, VariantGroup: group,
	})
	if err != nil {
		t.Fatalf("create source %s: %v", name, err)
	}
	return dto
}

func pypiTarget() map[string]string {
	return map[string]string{"platform": "linux-x86_64", "python_version": "3.12"}
}

func (m *mirrorFixture) profile(t *testing.T, name string, sources ...MirrorProfileSourceRequest) MirrorProfileDTO {
	t.Helper()
	dto, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{Name: name, Target: pypiTarget(), Sources: sources})
	if err != nil {
		t.Fatalf("create profile %s: %v", name, err)
	}
	return dto
}

func (m *mirrorFixture) identity(t *testing.T, serverID, kind string) (routing.MirrorIdentity, bool) {
	t.Helper()
	ids, err := m.e.routes.MirrorIdentities(m.e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if id.ServerID == serverID && id.Kind == kind {
			return id, true
		}
	}
	return routing.MirrorIdentity{}, false
}

func (m *mirrorFixture) keyHash(t *testing.T, id routing.MirrorIdentity) string {
	t.Helper()
	plain, err := m.svc.openSecret(id.KeySealed)
	if err != nil {
		t.Fatal(err)
	}
	if len(plain) != 64 {
		t.Fatalf("key length = %d, want 64 hex chars", len(plain))
	}
	sum := sha256.Sum256([]byte(plain))
	return hex.EncodeToString(sum[:])
}

// wantMirrorRefErr asserts a request body's reference to a missing source or
// profile: mirror.config_invalid (a 400, unlike a missing id in the path),
// with the reference named in the message.
func wantMirrorRefErr(t *testing.T, what string, err error, ref string) {
	t.Helper()
	if !errors.Is(err, ErrMirrorConfigInvalid) || errors.Is(err, ErrMirrorNotFound) || !strings.Contains(err.Error(), ref) {
		t.Fatalf("%s = %v, want %v naming %q", what, err, ErrMirrorConfigInvalid, ref)
	}
}

func TestMirrorConfigRequiresSystem(t *testing.T) {
	m := newMirrorFixture(t)
	src := m.source(t, "pypi", "https://pypi.org/simple", "")
	prof := m.profile(t, "base", MirrorProfileSourceRequest{SourceID: src.ID, Primary: true})
	none := ""
	for name, p := range m.principals() {
		if name == "system" {
			continue
		}
		ctx := m.e.ctx
		_, err := m.svc.CreateMirrorSource(ctx, p, MirrorSourceRequest{Name: "x", Type: "pypi", Config: map[string]string{"index_url": "https://x.example"}})
		wantErr(t, name+" create source", err, ErrPrincipalForbidden)
		_, err = m.svc.UpdateMirrorSource(ctx, p, src.ID, MirrorSourceRequest{Name: "pypi", Type: "pypi", Config: map[string]string{"index_url": "https://x.example"}})
		wantErr(t, name+" update source", err, ErrPrincipalForbidden)
		wantErr(t, name+" delete source", m.svc.DeleteMirrorSource(ctx, p, src.ID), ErrPrincipalForbidden)
		_, err = m.svc.CreateMirrorProfile(ctx, p, MirrorProfileRequest{Name: "p2"})
		wantErr(t, name+" create profile", err, ErrPrincipalForbidden)
		_, err = m.svc.UpdateMirrorProfile(ctx, p, prof.ID, MirrorProfileRequest{Name: "p2"})
		wantErr(t, name+" update profile", err, ErrPrincipalForbidden)
		wantErr(t, name+" delete profile", m.svc.DeleteMirrorProfile(ctx, p, prof.ID), ErrPrincipalForbidden)
		_, err = m.svc.PutStorageMirror(ctx, p, m.st.ID, StorageMirrorRequest{})
		wantErr(t, name+" put storage mirror", err, ErrPrincipalForbidden)
		_, err = m.svc.PutServerMirror(ctx, p, m.ai.ID, ServerMirrorRequest{ProfileID: &none})
		wantErr(t, name+" put server mirror", err, ErrPrincipalForbidden)
		wantErr(t, name+" rotate", m.svc.RotateServerMirrorKey(ctx, p, m.ai.ID), ErrPrincipalForbidden)
	}
	// Reads: types, sources and profiles are open to system and storage
	// managers only.
	readers := map[string]bool{"system": true, "owner": true, "stCM": true, "bothCM": true}
	for name, p := range m.principals() {
		var want error
		if !readers[name] {
			want = ErrPrincipalForbidden
		}
		_, err := m.svc.MirrorTypes(m.e.ctx, p)
		wantErr(t, name+" types", err, want)
		_, err = m.svc.MirrorSources(m.e.ctx, p)
		wantErr(t, name+" sources", err, want)
		_, err = m.svc.MirrorProfiles(m.e.ctx, p)
		wantErr(t, name+" profiles", err, want)
	}
}

func TestCreateSourceValidatesAgainstDescriptor(t *testing.T) {
	m := newMirrorFixture(t)
	create := func(req MirrorSourceRequest) error {
		_, err := m.svc.CreateMirrorSource(m.e.ctx, m.system, req)
		return err
	}
	base := func() MirrorSourceRequest {
		return MirrorSourceRequest{Name: "pypi", Type: "pypi", Config: map[string]string{"index_url": "https://pypi.org/simple"}}
	}
	cases := []struct {
		what string
		edit func(*MirrorSourceRequest)
		want error
	}{
		{"missing index_url", func(r *MirrorSourceRequest) { r.Config = map[string]string{} }, ErrMirrorConfigInvalid},
		{"blank index_url", func(r *MirrorSourceRequest) { r.Config["index_url"] = " " }, ErrMirrorConfigInvalid},
		{"http url", func(r *MirrorSourceRequest) { r.Config["index_url"] = "http://pypi.org/simple" }, ErrMirrorConfigInvalid},
		{"userinfo", func(r *MirrorSourceRequest) { r.Config["index_url"] = "https://u:p@pypi.org/simple" }, ErrMirrorConfigInvalid},
		{"query", func(r *MirrorSourceRequest) { r.Config["index_url"] = "https://pypi.org/simple?x=1" }, ErrMirrorConfigInvalid},
		{"bare query mark", func(r *MirrorSourceRequest) { r.Config["index_url"] = "https://pypi.org/simple?" }, ErrMirrorConfigInvalid},
		{"fragment", func(r *MirrorSourceRequest) { r.Config["index_url"] = "https://pypi.org/simple#a" }, ErrMirrorConfigInvalid},
		{"relative", func(r *MirrorSourceRequest) { r.Config["index_url"] = "/simple" }, ErrMirrorConfigInvalid},
		{"unknown config key", func(r *MirrorSourceRequest) { r.Config["mode"] = "x" }, ErrMirrorConfigInvalid},
		{"unknown type", func(r *MirrorSourceRequest) { r.Type = "apt" }, ErrMirrorTypeUnknown},
		{"redirect host with scheme", func(r *MirrorSourceRequest) { r.RedirectHosts = []string{"https://files.example"} }, ErrMirrorConfigInvalid},
		{"redirect host with port", func(r *MirrorSourceRequest) { r.RedirectHosts = []string{"files.example:443"} }, ErrMirrorConfigInvalid},
		{"redirect host blank", func(r *MirrorSourceRequest) { r.RedirectHosts = []string{""} }, ErrMirrorConfigInvalid},
		{"too many redirect hosts", func(r *MirrorSourceRequest) {
			for i := range 17 {
				r.RedirectHosts = append(r.RedirectHosts, "h"+strings.Repeat("x", i)+".example")
			}
		}, ErrMirrorConfigInvalid},
		{"variant group invalid", func(r *MirrorSourceRequest) { r.VariantGroup = "Py Torch" }, ErrMirrorConfigInvalid},
	}
	for _, c := range cases {
		req := base()
		c.edit(&req)
		wantErr(t, c.what, create(req), c.want)
	}
	// A server that no longer declares mirror_serve does not count: its type
	// is unknown.
	m.features[m.st.ID] = []string{AgentFeatureStorageRole}
	wantErr(t, "type of a server without mirror_serve", create(base()), ErrMirrorTypeUnknown)
	m.features[m.st.ID] = []string{AgentFeatureStorageRole, AgentFeatureMirrorServe}

	req := base()
	req.RedirectHosts = []string{"Files.PythonHosted.org", "files.pythonhosted.org"}
	req.VariantGroup = "pypi-main"
	dto, err := m.svc.CreateMirrorSource(m.e.ctx, m.system, req)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(dto.ID, "msrc_") || dto.Name != "pypi" || dto.Config["index_url"] != "https://pypi.org/simple" ||
		!slices.Equal(dto.RedirectHosts, []string{"files.pythonhosted.org"}) || dto.VariantGroup != "pypi-main" || len(dto.ServedBy) != 0 || dto.ServedBy == nil {
		t.Fatalf("created = %+v", dto)
	}
}

func TestSourceNameRules(t *testing.T) {
	m := newMirrorFixture(t)
	create := func(name string) error {
		_, err := m.svc.CreateMirrorSource(m.e.ctx, m.system, MirrorSourceRequest{Name: name, Type: "pypi", Config: map[string]string{"index_url": "https://pypi.org/simple"}})
		return err
	}
	for _, name := range []string{"pypi", "pytorch-cu128", "a", "0", "x-", strings.Repeat("a", 32)} {
		wantErr(t, "valid name "+name, create(name), nil)
	}
	for _, name := range []string{"", "-x", "Pypi", "a_b", "a.b", "a b", strings.Repeat("a", 33), "v1", "r", "files"} {
		wantErr(t, "invalid name "+name, create(name), ErrMirrorNameInvalid)
	}
	wantErr(t, "duplicate", create("pypi"), ErrMirrorNameTaken)
	list, err := m.svc.MirrorSources(m.e.ctx, m.system)
	if err != nil {
		t.Fatal(err)
	}
	var a MirrorSourceDTO
	for _, s := range list {
		if s.Name == "a" {
			a = s
		}
	}
	_, err = m.svc.UpdateMirrorSource(m.e.ctx, m.system, a.ID, MirrorSourceRequest{Name: "pypi", Type: "pypi", Config: map[string]string{"index_url": "https://pypi.org/simple"}})
	wantErr(t, "rename to a taken name", err, ErrMirrorNameTaken)
	_, err = m.svc.UpdateMirrorSource(m.e.ctx, m.system, a.ID, MirrorSourceRequest{Name: "files", Type: "pypi", Config: map[string]string{"index_url": "https://pypi.org/simple"}})
	wantErr(t, "rename to a reserved name", err, ErrMirrorNameInvalid)
	_, err = m.svc.UpdateMirrorSource(m.e.ctx, m.system, "msrc_missing", MirrorSourceRequest{Name: "zz", Type: "pypi", Config: map[string]string{"index_url": "https://pypi.org/simple"}})
	wantErr(t, "update unknown", err, ErrMirrorNotFound)
}

func TestProfileVariantConflict(t *testing.T) {
	m := newMirrorFixture(t)
	pypi := m.source(t, "pypi", "https://pypi.org/simple", "")
	cu126 := m.source(t, "pytorch-cu126", "https://download.pytorch.org/whl/cu126", "pytorch")
	cu128 := m.source(t, "pytorch-cu128", "https://download.pytorch.org/whl/cu128", "pytorch")
	create := func(srcs ...MirrorProfileSourceRequest) error {
		_, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{Name: "p", Target: pypiTarget(), Sources: srcs})
		return err
	}
	wantErr(t, "two of one variant group", create(
		MirrorProfileSourceRequest{SourceID: pypi.ID, Primary: true},
		MirrorProfileSourceRequest{SourceID: cu126.ID}, MirrorProfileSourceRequest{SourceID: cu128.ID},
	), ErrMirrorProfileConflict)
	wantErr(t, "a source twice", create(
		MirrorProfileSourceRequest{SourceID: pypi.ID, Primary: true}, MirrorProfileSourceRequest{SourceID: pypi.ID},
	), ErrMirrorProfileConflict)
	wantMirrorRefErr(t, "unknown profile source", create(MirrorProfileSourceRequest{SourceID: "msrc_missing", Primary: true}), "msrc_missing")
	prof := m.profile(t, "ok", MirrorProfileSourceRequest{SourceID: pypi.ID, Primary: true}, MirrorProfileSourceRequest{SourceID: cu128.ID})
	// A source update that moves pypi into the group of another source of
	// the profile is checked against the profiles that hold it.
	upd := MirrorSourceRequest{Name: "pypi", Type: "pypi", Config: map[string]string{"index_url": "https://pypi.org/simple"}, VariantGroup: "pytorch"}
	_, err := m.svc.UpdateMirrorSource(m.e.ctx, m.system, pypi.ID, upd)
	wantErr(t, "source update creating a conflict in "+prof.Name, err, ErrMirrorProfileConflict)
}

func TestProfilePrimaryRequired(t *testing.T) {
	m := newMirrorFixture(t)
	pypi := m.source(t, "pypi", "https://pypi.org/simple", "")
	cu128 := m.source(t, "pytorch-cu128", "https://download.pytorch.org/whl/cu128", "pytorch")
	create := func(srcs ...MirrorProfileSourceRequest) (MirrorProfileDTO, error) {
		return m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{Name: "p", Target: pypiTarget(), Sources: srcs})
	}
	_, err := create(MirrorProfileSourceRequest{SourceID: pypi.ID}, MirrorProfileSourceRequest{SourceID: cu128.ID})
	wantErr(t, "no primary", err, ErrMirrorProfilePrimary)
	_, err = create(MirrorProfileSourceRequest{SourceID: pypi.ID, Primary: true}, MirrorProfileSourceRequest{SourceID: cu128.ID, Primary: true})
	wantErr(t, "two primaries", err, ErrMirrorProfilePrimary)
	dto, err := create(MirrorProfileSourceRequest{SourceID: cu128.ID}, MirrorProfileSourceRequest{SourceID: pypi.ID, Primary: true})
	if err != nil {
		t.Fatal(err)
	}
	want := []MirrorProfileSourceDTO{
		{SourceID: cu128.ID, Name: "pytorch-cu128", Type: "pypi"},
		{SourceID: pypi.ID, Name: "pypi", Type: "pypi", Primary: true},
	}
	if !strings.HasPrefix(dto.ID, "mprf_") || !slices.Equal(dto.Sources, want) || dto.AssignedServers == nil || dto.Prefill == nil {
		t.Fatalf("profile = %+v", dto)
	}
	// A profile without pypi sources needs no primary.
	if _, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{Name: "empty"}); err != nil {
		t.Fatalf("empty profile: %v", err)
	}
}

func TestProfileTargetDefaults(t *testing.T) {
	m := newMirrorFixture(t)
	pypi := m.source(t, "pypi", "https://pypi.org/simple", "")
	srcs := []MirrorProfileSourceRequest{{SourceID: pypi.ID, Primary: true}}
	dto, err := m.svc.CreateMirrorProfile(m.e.ctx, m.system, MirrorProfileRequest{Name: "p", Target: pypiTarget(), Sources: srcs})
	if err != nil {
		t.Fatal(err)
	}
	if dto.Target["manylinux"] != "2_28" || dto.Target["platform"] != "linux-x86_64" || dto.Target["python_version"] != "3.12" || len(dto.Target) != 3 {
		t.Fatalf("target = %v", dto.Target)
	}
	stored, err := m.e.routes.MirrorProfiles(m.e.ctx)
	if err != nil || len(stored) != 1 || stored[0].Target["manylinux"] != "2_28" {
		t.Fatalf("stored = %+v, %v", stored, err)
	}
	bad := []map[string]string{
		{"platform": "windows-x86_64", "python_version": "3.12"},
		{"platform": "linux-x86_64"},
		{"platform": "linux-x86_64", "python_version": "3.12a"},
		{"platform": "linux-x86_64", "python_version": "3.12", "manylinux": "2_99"},
		{"platform": "linux-x86_64", "python_version": "3.12", "distro": "noble"},
	}
	for i, target := range bad {
		_, err := m.svc.UpdateMirrorProfile(m.e.ctx, m.system, dto.ID, MirrorProfileRequest{Name: "p", Target: target, Sources: srcs})
		wantErr(t, "bad target "+string(rune('0'+i)), err, ErrMirrorProfileTargetInvalid)
	}
	// Prefill entries: bounded, of the profile's types.
	prefill := func(entries ...MirrorPrefillEntryDTO) error {
		_, err := m.svc.UpdateMirrorProfile(m.e.ctx, m.system, dto.ID, MirrorProfileRequest{Name: "p", Target: pypiTarget(), Sources: srcs, Prefill: entries})
		return err
	}
	wantErr(t, "prefill of another type", prefill(MirrorPrefillEntryDTO{Type: "apt", Spec: "curl"}), ErrMirrorConfigInvalid)
	wantErr(t, "prefill spec too long", prefill(MirrorPrefillEntryDTO{Type: "pypi", Spec: strings.Repeat("a", 4097)}), ErrMirrorConfigInvalid)
	wantErr(t, "prefill spec blank", prefill(MirrorPrefillEntryDTO{Type: "pypi", Spec: " "}), ErrMirrorConfigInvalid)
	many := make([]MirrorPrefillEntryDTO, 501)
	for i := range many {
		many[i] = MirrorPrefillEntryDTO{Type: "pypi", Spec: "torch"}
	}
	wantErr(t, "too many prefill entries", prefill(many...), ErrMirrorConfigInvalid)
	wantErr(t, "500 prefill entries", prefill(many[:500]...), nil)
}

func TestDeleteSourceInUse(t *testing.T) {
	m := newMirrorFixture(t)
	inProfile := m.source(t, "pypi", "https://pypi.org/simple", "")
	served := m.source(t, "served", "https://served.example/simple", "")
	free := m.source(t, "free", "https://free.example/simple", "")
	m.profile(t, "p", MirrorProfileSourceRequest{SourceID: inProfile.ID, Primary: true})
	if _, err := m.svc.PutStorageMirror(m.e.ctx, m.system, m.st.ID, StorageMirrorRequest{Sources: []StorageMirrorSourceRequest{{SourceID: served.ID}}}); err != nil {
		t.Fatal(err)
	}
	wantErr(t, "delete profile source", m.svc.DeleteMirrorSource(m.e.ctx, m.system, inProfile.ID), ErrMirrorSourceInUse)
	wantErr(t, "delete served source", m.svc.DeleteMirrorSource(m.e.ctx, m.system, served.ID), ErrMirrorSourceInUse)
	wantErr(t, "delete free source", m.svc.DeleteMirrorSource(m.e.ctx, m.system, free.ID), nil)
	wantErr(t, "delete unknown source", m.svc.DeleteMirrorSource(m.e.ctx, m.system, free.ID), ErrMirrorNotFound)
	list, err := m.svc.MirrorSources(m.e.ctx, m.system)
	if err != nil || len(list) != 2 {
		t.Fatalf("sources = %+v, %v", list, err)
	}
	for _, s := range list {
		if s.ID == served.ID && !slices.Equal(s.ServedBy, []MirrorServedByDTO{{ServerID: m.st.ID, Name: m.st.Name}}) {
			t.Fatalf("served_by = %+v", s.ServedBy)
		}
	}
}

func TestPutStorageMirrorIssuesStorageKey(t *testing.T) {
	m := newMirrorFixture(t)
	src := m.source(t, "pypi", "https://pypi.org/simple", "")
	put := func(serverID string, req StorageMirrorRequest) (StorageMirrorDTO, error) {
		return m.svc.PutStorageMirror(m.e.ctx, m.system, serverID, req)
	}
	_, err := put(m.ai.ID, StorageMirrorRequest{})
	wantErr(t, "ai-only server", err, ErrMirrorNotStorageServer)
	_, err = put("srv_missing", StorageMirrorRequest{})
	wantErr(t, "unknown server", err, ErrServerNotFound)
	for what, req := range map[string]StorageMirrorRequest{
		"bad retention":       {Retention: "fifo"},
		"negative max bytes":  {MaxBytes: -1},
		"bad credential env":  {Sources: []StorageMirrorSourceRequest{{SourceID: src.ID, CredentialEnv: "1TOKEN"}}},
		"credential env dash": {Sources: []StorageMirrorSourceRequest{{SourceID: src.ID, CredentialEnv: "MY-TOKEN"}}},
		"negative priority":   {Sources: []StorageMirrorSourceRequest{{SourceID: src.ID, Priority: -1}}},
		"source twice":        {Sources: []StorageMirrorSourceRequest{{SourceID: src.ID}, {SourceID: src.ID}}},
	} {
		_, err := put(m.st.ID, req)
		wantErr(t, what, err, ErrMirrorConfigInvalid)
	}
	_, err = put(m.st.ID, StorageMirrorRequest{Sources: []StorageMirrorSourceRequest{{SourceID: "msrc_missing"}}})
	wantMirrorRefErr(t, "unknown served source", err, "msrc_missing")
	if _, ok := m.identity(t, m.st.ID, routing.MirrorIdentityStorage); ok {
		t.Fatal("a refused write issued a key")
	}

	dto, err := put(m.st.ID, StorageMirrorRequest{Internet: true, Retention: "lru", MaxBytes: 1 << 30, Sources: []StorageMirrorSourceRequest{{SourceID: src.ID, Priority: 5, CredentialEnv: "PYPI_TOKEN"}}})
	if err != nil {
		t.Fatal(err)
	}
	if !dto.Internet || !dto.EffectiveInternet || dto.Retention != "lru" || dto.MaxBytes != 1<<30 || dto.PeerKeyCreatedAt == nil ||
		!slices.Equal(dto.Sources, []StorageMirrorSourceDTO{{SourceID: src.ID, Name: "pypi", Type: "pypi", Priority: 5, CredentialEnv: "PYPI_TOKEN"}}) ||
		!dto.Agent.Declared || !dto.Agent.Reported || !dto.Agent.Tools["uv"] || !dto.CanManage {
		t.Fatalf("dto = %+v", dto)
	}
	id, ok := m.identity(t, m.st.ID, routing.MirrorIdentityStorage)
	if !ok {
		t.Fatal("no storage identity issued")
	}
	first := m.keyHash(t, id)
	plain, _ := m.svc.openSecret(id.KeySealed)
	raw, _ := json.Marshal(dto)
	if strings.Contains(string(raw), plain) {
		t.Fatalf("response leaks the key: %s", raw)
	}
	// A second write with sources keeps the key.
	if _, err := put(m.st.ID, StorageMirrorRequest{Sources: []StorageMirrorSourceRequest{{SourceID: src.ID}}}); err != nil {
		t.Fatal(err)
	}
	id, _ = m.identity(t, m.st.ID, routing.MirrorIdentityStorage)
	if m.keyHash(t, id) != first {
		t.Fatal("the key changed on a settings write")
	}
	// A storage manager reads the same view; an AI-side manager cannot see it.
	view, err := m.svc.StorageMirror(m.e.ctx, m.stCM, m.st.ID)
	if err != nil || !view.CanManage || len(view.Sources) != 1 {
		t.Fatalf("stCM view = %+v, %v", view, err)
	}
	_, err = m.svc.StorageMirror(m.e.ctx, m.aiCM, m.st.ID)
	wantErr(t, "aiCM storage view", err, ErrServerNotFound)
	// No source left: the key goes.
	dto, err = put(m.st.ID, StorageMirrorRequest{})
	if err != nil || dto.PeerKeyCreatedAt != nil || dto.Retention != routing.MirrorRetentionKeep {
		t.Fatalf("dto = %+v, %v", dto, err)
	}
	if _, ok := m.identity(t, m.st.ID, routing.MirrorIdentityStorage); ok {
		t.Fatal("storage identity kept without a served source")
	}
}

func TestMirrorKeyNeedsSecretKey(t *testing.T) {
	m := newMirrorFixture(t)
	src := m.source(t, "pypi", "https://pypi.org/simple", "")
	prof := m.profile(t, "p", MirrorProfileSourceRequest{SourceID: src.ID, Primary: true})
	m.svc.settingsVolatile = false // a disk store without a cipher
	_, err := m.svc.PutStorageMirror(m.e.ctx, m.system, m.st.ID, StorageMirrorRequest{Sources: []StorageMirrorSourceRequest{{SourceID: src.ID}}})
	wantErr(t, "storage key", err, ErrMirrorSecretKeyRequired)
	all, _ := m.e.routes.StorageMirrorSettingsAll(m.e.ctx)
	if len(all) != 0 {
		t.Fatalf("settings written although the key could not be sealed: %+v", all)
	}
	_, err = m.svc.PutServerMirror(m.e.ctx, m.system, m.ai.ID, ServerMirrorRequest{ProfileID: &prof.ID})
	wantErr(t, "ai key", err, ErrMirrorSecretKeyRequired)
	if _, ok := m.identity(t, m.ai.ID, routing.MirrorIdentityAI); ok {
		t.Fatal("ai identity written without a sealed key")
	}
}

func TestPutServerMirrorIssuesAIKeyAndCommands(t *testing.T) {
	m := newMirrorFixture(t)
	pypi := m.source(t, "pypi", "https://pypi.org/simple", "")
	cu128 := m.source(t, "pytorch-cu128", "https://download.pytorch.org/whl/cu128", "pytorch")
	prof := m.profile(t, "cuda", MirrorProfileSourceRequest{SourceID: pypi.ID, Primary: true}, MirrorProfileSourceRequest{SourceID: cu128.ID})
	// srv_both also serves a source: its storage identity must survive the
	// ai writes.
	if _, err := m.svc.PutStorageMirror(m.e.ctx, m.system, m.both.ID, StorageMirrorRequest{Sources: []StorageMirrorSourceRequest{{SourceID: pypi.ID}}}); err != nil {
		t.Fatal(err)
	}
	storageID, _ := m.identity(t, m.both.ID, routing.MirrorIdentityStorage)
	m.reportClient(t, m.both.ID, MirrorClientCaps{
		Port: 7480, Listening: true, KeyHeld: true, Sources: []MirrorSourceStatus{}, Config: []MirrorConfigStatus{},
		Setup: []MirrorSetupStatus{
			{Target: "native", Binary: "/usr/local/bin/op-ai-server-agent", State: "absent"},
			{Target: "wsl:Ubuntu-24.04", Binary: "/opt/op ai/op-ai-server-agent", State: "absent"},
			{Target: "wsl:NoBinary", State: "unknown"},
		},
	})

	_, err := m.svc.PutServerMirror(m.e.ctx, m.system, m.st.ID, ServerMirrorRequest{ProfileID: &prof.ID})
	wantErr(t, "storage-only server", err, ErrMirrorNotAIServer)
	missing := "mprf_missing"
	_, err = m.svc.PutServerMirror(m.e.ctx, m.system, m.both.ID, ServerMirrorRequest{ProfileID: &missing})
	wantMirrorRefErr(t, "unknown profile", err, "mprf_missing")

	dto, err := m.svc.PutServerMirror(m.e.ctx, m.system, m.both.ID, ServerMirrorRequest{ProfileID: &prof.ID, ContainerAccess: true})
	if err != nil {
		t.Fatal(err)
	}
	want := []MirrorSetupCommandDTO{
		{Target: "native", Command: "sudo /usr/local/bin/op-ai-server-agent mirror-setup --port 7480 --system-tools --pypi pypi --pypi-extra pytorch-cu128 --containers"},
		{Target: "wsl:Ubuntu-24.04", Command: "sudo '/opt/op ai/op-ai-server-agent' mirror-setup --port 7480 --system-tools --pypi pypi --pypi-extra pytorch-cu128 --containers"},
	}
	if !slices.Equal(dto.SetupCommands, want) {
		t.Fatalf("setup commands = %#v", dto.SetupCommands)
	}
	if dto.ProfileID == nil || *dto.ProfileID != prof.ID || dto.ProfileName != "cuda" || !dto.ContainerAccess || dto.KeyCreatedAt == nil || !dto.Declared || dto.Client == nil || dto.Client.Port != 7480 {
		t.Fatalf("dto = %+v", dto)
	}
	id, ok := m.identity(t, m.both.ID, routing.MirrorIdentityAI)
	if !ok || id.ProfileID != prof.ID || !id.ContainerAccess {
		t.Fatalf("ai identity = %+v, %v", id, ok)
	}
	first := m.keyHash(t, id)
	plain, _ := m.svc.openSecret(id.KeySealed)
	raw, _ := json.Marshal(dto)
	if strings.Contains(string(raw), plain) {
		t.Fatalf("response leaks the key: %s", raw)
	}
	// Without container access and with the pypi source alone, the optional
	// flags are dropped; the key stays.
	solo := m.profile(t, "solo", MirrorProfileSourceRequest{SourceID: pypi.ID, Primary: true})
	dto, err = m.svc.PutServerMirror(m.e.ctx, m.system, m.both.ID, ServerMirrorRequest{ProfileID: &solo.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(dto.SetupCommands) != 2 || dto.SetupCommands[0].Command != "sudo /usr/local/bin/op-ai-server-agent mirror-setup --port 7480 --system-tools --pypi pypi" {
		t.Fatalf("setup commands = %#v", dto.SetupCommands)
	}
	id, _ = m.identity(t, m.both.ID, routing.MirrorIdentityAI)
	if m.keyHash(t, id) != first {
		t.Fatal("reassignment changed the key")
	}
	// A server viewer reads it.
	view, err := m.svc.ServerMirror(m.e.ctx, m.aiCM, m.ai.ID)
	if err != nil || view.ProfileID != nil || len(view.SetupCommands) != 0 || view.SetupCommands == nil {
		t.Fatalf("aiCM view of an unassigned server = %+v, %v", view, err)
	}
	_, err = m.svc.ServerMirror(m.e.ctx, m.stranger, m.ai.ID)
	wantErr(t, "stranger view", err, ErrServerNotFound)
	// Unassigning removes the ai key and the commands, not the storage key.
	dto, err = m.svc.PutServerMirror(m.e.ctx, m.system, m.both.ID, ServerMirrorRequest{})
	if err != nil || dto.ProfileID != nil || dto.KeyCreatedAt != nil || len(dto.SetupCommands) != 0 {
		t.Fatalf("unassigned = %+v, %v", dto, err)
	}
	if _, ok := m.identity(t, m.both.ID, routing.MirrorIdentityAI); ok {
		t.Fatal("ai identity kept after unassigning")
	}
	if got, ok := m.identity(t, m.both.ID, routing.MirrorIdentityStorage); !ok || got.KeySealed != storageID.KeySealed {
		t.Fatalf("storage identity touched: %+v, %v", got, ok)
	}
	// Unassigning twice is fine.
	if _, err := m.svc.PutServerMirror(m.e.ctx, m.system, m.both.ID, ServerMirrorRequest{}); err != nil {
		t.Fatal(err)
	}
}

func TestRotateKeyChangesHash(t *testing.T) {
	m := newMirrorFixture(t)
	src := m.source(t, "pypi", "https://pypi.org/simple", "")
	prof := m.profile(t, "p", MirrorProfileSourceRequest{SourceID: src.ID, Primary: true})
	wantErr(t, "rotate without identities", m.svc.RotateServerMirrorKey(m.e.ctx, m.system, m.both.ID), ErrMirrorNotFound)
	wantErr(t, "rotate unknown server", m.svc.RotateServerMirrorKey(m.e.ctx, m.system, "srv_missing"), ErrServerNotFound)
	if _, err := m.svc.PutStorageMirror(m.e.ctx, m.system, m.both.ID, StorageMirrorRequest{Sources: []StorageMirrorSourceRequest{{SourceID: src.ID}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.svc.PutServerMirror(m.e.ctx, m.system, m.both.ID, ServerMirrorRequest{ProfileID: &prof.ID, ContainerAccess: true}); err != nil {
		t.Fatal(err)
	}
	aiBefore, _ := m.identity(t, m.both.ID, routing.MirrorIdentityAI)
	stBefore, _ := m.identity(t, m.both.ID, routing.MirrorIdentityStorage)
	if err := m.svc.RotateServerMirrorKey(m.e.ctx, m.system, m.both.ID); err != nil {
		t.Fatal(err)
	}
	aiAfter, _ := m.identity(t, m.both.ID, routing.MirrorIdentityAI)
	stAfter, _ := m.identity(t, m.both.ID, routing.MirrorIdentityStorage)
	if m.keyHash(t, aiBefore) == m.keyHash(t, aiAfter) || m.keyHash(t, stBefore) == m.keyHash(t, stAfter) {
		t.Fatal("rotation kept a key")
	}
	if aiAfter.ProfileID != prof.ID || !aiAfter.ContainerAccess {
		t.Fatalf("rotation changed the assignment: %+v", aiAfter)
	}
}

func TestMirrorTypesHighestVersionWins(t *testing.T) {
	m := newMirrorFixture(t)
	v2 := mirrorPypiType(2)
	v2.ConfigFields = append(v2.ConfigFields, MirrorFieldDTO{Name: "mode", Kind: "enum", Enum: []string{"a", "b"}})
	m.reportServe(t, m.both.ID, v2)
	// A newer descriptor from a server that does not declare mirror_serve
	// does not count.
	v9 := mirrorPypiType(9)
	m.features[m.ai.ID] = []string{AgentFeatureMirrorClient}
	m.reportServe(t, m.ai.ID, v9)
	types, err := m.svc.MirrorTypes(m.e.ctx, m.stCM)
	if err != nil {
		t.Fatal(err)
	}
	if len(types) != 1 || types[0].Type != "pypi" || types[0].AdapterVersion != 2 || len(types[0].ConfigFields) != 2 {
		t.Fatalf("types = %+v", types)
	}
	// The winning descriptor's fields validate sources.
	_, err = m.svc.CreateMirrorSource(m.e.ctx, m.system, MirrorSourceRequest{Name: "pypi", Type: "pypi", Config: map[string]string{"index_url": "https://pypi.org/simple", "mode": "c"}})
	wantErr(t, "v2 enum", err, ErrMirrorConfigInvalid)
	_, err = m.svc.CreateMirrorSource(m.e.ctx, m.system, MirrorSourceRequest{Name: "pypi", Type: "pypi", Config: map[string]string{"index_url": "https://pypi.org/simple", "mode": "b"}})
	wantErr(t, "v2 enum ok", err, nil)
	// A server whose features are not known yet (gateway restart) still
	// counts.
	delete(m.features, m.both.ID)
	types, _ = m.svc.MirrorTypes(m.e.ctx, m.system)
	if len(types) != 1 || types[0].AdapterVersion != 2 {
		t.Fatalf("types with unknown features = %+v", types)
	}
}

func TestRemoveStorageRoleBlockedWhileServing(t *testing.T) {
	m := newMirrorFixture(t)
	src := m.source(t, "pypi", "https://pypi.org/simple", "")
	if _, err := m.svc.PutStorageMirror(m.e.ctx, m.system, m.st.ID, StorageMirrorRequest{Sources: []StorageMirrorSourceRequest{{SourceID: src.ID}}}); err != nil {
		t.Fatal(err)
	}
	_, err := m.svc.SetServerRoles(m.e.ctx, m.system, m.st.ID, []string{routing.ServerRoleAI})
	wantErr(t, "remove storage while serving", err, ErrServerRoleInUse)
	if _, err := m.svc.PutStorageMirror(m.e.ctx, m.system, m.st.ID, StorageMirrorRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.svc.SetServerRoles(m.e.ctx, m.system, m.st.ID, []string{routing.ServerRoleAI}); err != nil {
		t.Fatalf("remove storage after serving stopped: %v", err)
	}
}

func TestMirrorWritesNotifyDocuments(t *testing.T) {
	m := newMirrorFixture(t)
	src := m.source(t, "pypi", "https://pypi.org/simple", "")
	prof := m.profile(t, "p", MirrorProfileSourceRequest{SourceID: src.ID, Primary: true})
	expect := func(what string, want ...string) {
		t.Helper()
		got := slices.Clone(m.notified)
		slices.Sort(got)
		got = slices.Compact(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("%s notified %v, want %v", what, got, want)
		}
		m.notified = nil
	}
	m.notified = nil
	_, err := m.svc.PutStorageMirror(m.e.ctx, m.system, m.st.ID, StorageMirrorRequest{Sources: []StorageMirrorSourceRequest{{SourceID: src.ID}}})
	if err != nil {
		t.Fatal(err)
	}
	expect("storage settings", m.st.ID)
	if _, err := m.svc.PutServerMirror(m.e.ctx, m.system, m.ai.ID, ServerMirrorRequest{ProfileID: &prof.ID}); err != nil {
		t.Fatal(err)
	}
	expect("profile assignment", m.ai.ID, m.st.ID)
	upd := MirrorSourceRequest{Name: "pypi", Type: "pypi", Config: map[string]string{"index_url": "https://pypi.org/simple/"}}
	if _, err := m.svc.UpdateMirrorSource(m.e.ctx, m.system, src.ID, upd); err != nil {
		t.Fatal(err)
	}
	expect("source update", m.ai.ID, m.st.ID)
	if _, err := m.svc.UpdateMirrorProfile(m.e.ctx, m.system, prof.ID, MirrorProfileRequest{Name: "p2", Target: pypiTarget(), Sources: []MirrorProfileSourceRequest{{SourceID: src.ID, Primary: true}}}); err != nil {
		t.Fatal(err)
	}
	expect("profile update", m.ai.ID, m.st.ID)
	if err := m.svc.RotateServerMirrorKey(m.e.ctx, m.system, m.ai.ID); err != nil {
		t.Fatal(err)
	}
	expect("rotation", m.ai.ID, m.st.ID)
	if _, err := m.svc.PutServerMirror(m.e.ctx, m.system, m.ai.ID, ServerMirrorRequest{}); err != nil {
		t.Fatal(err)
	}
	expect("unassignment", m.ai.ID, m.st.ID)
	if _, err := m.svc.PutStorageMirror(m.e.ctx, m.system, m.st.ID, StorageMirrorRequest{}); err != nil {
		t.Fatal(err)
	}
	expect("serving stopped", m.st.ID)
	// A failed write notifies no one.
	_, err = m.svc.PutStorageMirror(m.e.ctx, m.system, m.st.ID, StorageMirrorRequest{Retention: "fifo"})
	if !errors.Is(err, ErrMirrorConfigInvalid) {
		t.Fatal(err)
	}
	expect("refused write")
}

func TestMirrorRuntimeCapsWinOverStored(t *testing.T) {
	m := newMirrorFixture(t)
	view, err := m.svc.StorageMirror(m.e.ctx, m.system, m.st.ID)
	if err != nil || !view.Agent.Reported || !view.Agent.LocalInternet {
		t.Fatalf("stored caps view = %+v, %v", view.Agent, err)
	}
	m.svc.noteMirrorCaps(m.st.ID, &MirrorCaps{Types: []MirrorTypeDTO{mirrorPypiType(1)}, Usage: []MirrorSourceUsage{{Source: "pypi", Entries: 3, Bytes: 42}}}, nil)
	view, err = m.svc.StorageMirror(m.e.ctx, m.system, m.st.ID)
	if err != nil || view.Agent.LocalInternet || len(view.Agent.Usage) != 1 || view.Agent.Usage[0].Bytes != 42 || view.Agent.Tools == nil {
		t.Fatalf("runtime caps view = %+v, %v", view.Agent, err)
	}
	// The client block falls back to the stored copy until one is noted.
	m.reportClient(t, m.ai.ID, MirrorClientCaps{Port: 7480})
	sm, err := m.svc.ServerMirror(m.e.ctx, m.system, m.ai.ID)
	if err != nil || sm.Client == nil || sm.Client.Port != 7480 {
		t.Fatalf("stored client = %+v, %v", sm.Client, err)
	}
	m.svc.noteMirrorCaps(m.ai.ID, nil, &MirrorClientCaps{Port: 7999})
	sm, _ = m.svc.ServerMirror(m.e.ctx, m.system, m.ai.ID)
	if sm.Client == nil || sm.Client.Port != 7999 {
		t.Fatalf("runtime client = %+v", sm.Client)
	}
}

func TestRemoveAIRoleBlockedWhileProfileAssigned(t *testing.T) {
	m := newMirrorFixture(t)
	src := m.source(t, "pypi", "https://pypi.org/simple", "")
	prof := m.profile(t, "p", MirrorProfileSourceRequest{SourceID: src.ID, Primary: true})
	if _, err := m.svc.PutServerMirror(m.e.ctx, m.system, m.both.ID, ServerMirrorRequest{ProfileID: &prof.ID}); err != nil {
		t.Fatal(err)
	}
	_, err := m.svc.SetServerRoles(m.e.ctx, m.system, m.both.ID, []string{routing.ServerRoleStorage})
	wantErr(t, "remove ai while a profile is assigned", err, ErrServerRoleInUse)
	// The storage side of the same server is unaffected by the assignment.
	if _, err := m.svc.PutServerMirror(m.e.ctx, m.system, m.both.ID, ServerMirrorRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.svc.SetServerRoles(m.e.ctx, m.system, m.both.ID, []string{routing.ServerRoleStorage}); err != nil {
		t.Fatalf("remove ai after unassigning: %v", err)
	}
}
