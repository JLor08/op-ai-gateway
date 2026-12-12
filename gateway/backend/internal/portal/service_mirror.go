// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// Bounds and fixed values of the mirror's portal objects.
const (
	maxMirrorRedirectHosts    = 16
	maxMirrorPrefillEntries   = 500
	maxMirrorPrefillSpecBytes = 4 << 10
	maxMirrorPrefillListBytes = 256 << 10
	maxMirrorFieldValueBytes  = 2048
	maxMirrorProfileNameRunes = 64
	maxMirrorCredentialEnvLen = 128
)

var (
	mirrorSourceNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	// mirrorCredentialEnvRE keeps a source credential inside its own
	// namespace, so the gateway can never name the agent's own secrets
	// (OP_AGENT_*) or storage_hf_token_env's variable; the agent enforces the
	// same prefix.
	mirrorCredentialEnvRE = regexp.MustCompile(`^OP_MIRROR_CRED_[A-Za-z0-9_]+$`)
	mirrorHostLabelRE     = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	// mirrorReservedNames are the first path segments the storage listener
	// and the internal endpoint use themselves.
	mirrorReservedNames = []string{"v1", "r", "files"}
)

// mirrorRuntime is the mirror's volatile state on the Service. writeMu
// serializes the config writes (sources, profiles, settings, identities and
// the role-removal check), so an in-use check and the write it guards
// cannot interleave with another write. mu guards the agents' latest mirror
// capability blocks (Ruling 11: client status and live usage are in memory),
// which win over the stored copies, and the unreadable source configs already
// logged. prefillMu serializes the prefill runs' and cache deletes' state
// changes (starts, report ingestion, reconciliation); it may be taken under
// writeMu, never the other way round.
type mirrorRuntime struct {
	writeMu   sync.Mutex
	prefillMu sync.Mutex

	mu     sync.Mutex
	serve  map[string]MirrorCaps
	client map[string]MirrorClientCaps
	// badConfig holds, per source id whose stored config cannot be decoded,
	// the SHA-256 of that config as last logged (logUnreadableMirrorConfigs).
	badConfig map[string][sha256.Size]byte
	// prefillPaths holds, per resolving prefill run, the artifact path count
	// of its last running report (guarded by prefillMu; dropped when the run
	// leaves resolving): a report whose count grew is progress.
	prefillPaths map[string]int
}

// noteMirrorCaps records the agent's latest mirror (serve) and mirror_client
// blocks; a nil block leaves the previous one. The cache keeps deep copies:
// nothing a caller holds shares memory with it.
func (s *Service) noteMirrorCaps(serverID string, serve *MirrorCaps, client *MirrorClientCaps) {
	s.mirror.mu.Lock()
	defer s.mirror.mu.Unlock()
	if serve != nil {
		if s.mirror.serve == nil {
			s.mirror.serve = map[string]MirrorCaps{}
		}
		s.mirror.serve[serverID] = cloneMirrorCaps(*serve)
	}
	if client != nil {
		if s.mirror.client == nil {
			s.mirror.client = map[string]MirrorClientCaps{}
		}
		s.mirror.client[serverID] = cloneMirrorClientCaps(*client)
	}
}

// mirrorCapsOf returns the server's mirror blocks: the in-memory ones, else
// the stored copies (after a gateway restart, before the first report). A
// block never reported, or stored unreadable, is nil. A cached block is
// returned as a deep copy, so no DTO or descriptor built from it shares memory
// with the cache.
func (s *Service) mirrorCapsOf(ctx context.Context, serverID string) (*MirrorCaps, *MirrorClientCaps, error) {
	s.mirror.mu.Lock()
	serve, haveServe := s.mirror.serve[serverID]
	client, haveClient := s.mirror.client[serverID]
	s.mirror.mu.Unlock()
	outServe := cachedMirrorCaps(serve, haveServe, cloneMirrorCaps)
	outClient := cachedMirrorCaps(client, haveClient, cloneMirrorClientCaps)
	if haveServe && haveClient {
		return outServe, outClient, nil
	}
	caps, ok, err := s.routes.TransferCapabilities(ctx, serverID)
	if err != nil || !ok {
		return outServe, outClient, err
	}
	if !haveServe && caps.MirrorJSON != "" {
		outServe = decodeStoredMirrorCaps[MirrorCaps](serverID, caps.MirrorJSON, "mirror capabilities")
	}
	if !haveClient && caps.MirrorClientJSON != "" {
		outClient = decodeStoredMirrorCaps[MirrorClientCaps](serverID, caps.MirrorClientJSON, "mirror client capabilities")
	}
	return outServe, outClient, nil
}

// cachedMirrorCaps returns a deep copy of a cached block, nil when there is
// none.
func cachedMirrorCaps[T any](v T, have bool, clone func(T) T) *T {
	if !have {
		return nil
	}
	v = clone(v)
	return &v
}

// decodeStoredMirrorCaps reads a stored block; one that is unreadable is
// logged and reads as none.
func decodeStoredMirrorCaps[T any](serverID, raw, what string) *T {
	var v T
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		slog.Warn("mirror: stored "+what+" unreadable", "server_id", serverID, "err", err)
		return nil
	}
	return &v
}

// cloneMirrorField deep-copies a field descriptor.
func cloneMirrorField(f MirrorFieldDTO) MirrorFieldDTO {
	f.Enum = slices.Clone(f.Enum)
	return f
}

// cloneMirrorType deep-copies a type descriptor.
func cloneMirrorType(t MirrorTypeDTO) MirrorTypeDTO {
	t.ConfigFields = cloneMirrorFields(t.ConfigFields)
	t.TargetFields = cloneMirrorFields(t.TargetFields)
	if t.Presets != nil {
		presets := make([]MirrorPresetDTO, len(t.Presets))
		for i, p := range t.Presets {
			p.Config = maps.Clone(p.Config)
			p.RedirectHosts = slices.Clone(p.RedirectHosts)
			presets[i] = p
		}
		t.Presets = presets
	}
	return t
}

func cloneMirrorFields(in []MirrorFieldDTO) []MirrorFieldDTO {
	if in == nil {
		return nil
	}
	out := make([]MirrorFieldDTO, len(in))
	for i, f := range in {
		out[i] = cloneMirrorField(f)
	}
	return out
}

// cloneMirrorCaps deep-copies a serve capability block.
func cloneMirrorCaps(c MirrorCaps) MirrorCaps {
	if c.Types != nil {
		types := make([]MirrorTypeDTO, len(c.Types))
		for i, t := range c.Types {
			types[i] = cloneMirrorType(t)
		}
		c.Types = types
	}
	c.Tools = maps.Clone(c.Tools)
	c.Usage = slices.Clone(c.Usage)
	return c
}

// cloneMirrorClientCaps deep-copies a client capability block.
func cloneMirrorClientCaps(c MirrorClientCaps) MirrorClientCaps {
	c.Sources = slices.Clone(c.Sources)
	if c.Config != nil {
		cfg := make([]MirrorConfigStatus, len(c.Config))
		for i, st := range c.Config {
			st.Files = slices.Clone(st.Files)
			cfg[i] = st
		}
		c.Config = cfg
	}
	if c.Setup != nil {
		setup := make([]MirrorSetupStatus, len(c.Setup))
		for i, st := range c.Setup {
			st.Flags = slices.Clone(st.Flags)
			setup[i] = st
		}
		c.Setup = setup
	}
	return c
}

// mirrorTypeUnion is the union of the source-type descriptors the storage
// servers report, the highest adapter_version per type (Ruling 5). A server
// counts while it carries the storage role and has not been heard to lack
// mirror_serve: one whose features are not known yet (a gateway restart)
// keeps its stored descriptors, so a restart does not make types unknown.
func (s *Service) mirrorTypeUnion(ctx context.Context) (map[string]MirrorTypeDTO, error) {
	servers, err := s.routes.AIServers(ctx)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(servers, func(a, b routing.AIServer) int { return strings.Compare(a.ID, b.ID) })
	out := map[string]MirrorTypeDTO{}
	for _, srv := range servers {
		types, err := s.mirrorServerTypes(ctx, srv)
		if err != nil {
			return nil, err
		}
		for _, t := range types {
			if t.Type == "" {
				continue
			}
			if cur, ok := out[t.Type]; !ok || t.AdapterVersion > cur.AdapterVersion {
				out[t.Type] = normalizeMirrorType(t)
			}
		}
	}
	return out, nil
}

// mirrorServerTypes returns the type descriptors srv contributes to the
// union: none for a server without the storage role or known to lack
// mirror_serve, or one that never reported.
func (s *Service) mirrorServerTypes(ctx context.Context, srv routing.AIServer) ([]MirrorTypeDTO, error) {
	if !srv.HasRole(routing.ServerRoleStorage) {
		return nil, nil
	}
	if s.agentFeatures != nil && s.agentFeatures.Known(srv.ID) && !s.agentFeatures.Has(srv.ID, AgentFeatureMirrorServe) {
		return nil, nil
	}
	serve, _, err := s.mirrorCapsOf(ctx, srv.ID)
	if err != nil || serve == nil {
		return nil, err
	}
	return serve.Types, nil
}

// normalizeMirrorType gives a descriptor's lists non-nil values. A pypi
// descriptor of adapter version 1 is the descriptor of 0.30.0 agents, which
// predates the primary flag: pypi was the primary type then.
func normalizeMirrorType(t MirrorTypeDTO) MirrorTypeDTO {
	if t.Type == mirrorPrefillUVType && t.AdapterVersion < 2 {
		t.Primary = true
	}
	if t.ConfigFields == nil {
		t.ConfigFields = []MirrorFieldDTO{}
	}
	if t.TargetFields == nil {
		t.TargetFields = []MirrorFieldDTO{}
	}
	if t.Presets == nil {
		t.Presets = []MirrorPresetDTO{}
	}
	return t
}

// authorizeMirrorRead admits system scope and anyone who manages at least
// one storage server (they serve the sources, run prefills and delete cache
// entries); everyone else is ErrPrincipalForbidden.
func (s *Service) authorizeMirrorRead(ctx context.Context, p auth.Token) error {
	if isSystem(p) {
		return nil
	}
	servers, err := s.storageManagedServers(ctx, p)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(servers, func(srv routing.AIServer) bool { return srv.HasRole(routing.ServerRoleStorage) }) {
		return nil
	}
	return ErrPrincipalForbidden
}

// mirrorServerView names the servers a mirror read may show. System scope
// sees every server; anyone else only the servers they may view
// (authorizeServerView, or a storage server visible to them, the storage
// catalog's rule), so a manager of one storage server learns neither the ids
// nor the names of servers they cannot see (the portal's no-leak rule).
type mirrorServerView struct {
	names   map[string]string
	visible func(id string) bool
}

// shows reports whether the caller may see server id.
func (v mirrorServerView) shows(id string) bool { return v.visible(id) }

// ref returns the id and name to show for server id: both blank for a server
// the caller may not see.
func (v mirrorServerView) ref(id string) (string, string) {
	if id == "" || !v.visible(id) {
		return "", ""
	}
	return id, v.names[id]
}

// allServersView shows every server under its name (system scope, and the
// write paths, which are system scope only).
func allServersView(names map[string]string) mirrorServerView {
	return mirrorServerView{names: names, visible: func(string) bool { return true }}
}

// mirrorServerViewOf builds p's view over names. A non-system caller's
// visibility is decided per server on first use and remembered for the call;
// an access read that fails hides the server (fail closed).
func (s *Service) mirrorServerViewOf(ctx context.Context, p auth.Token, names map[string]string) (mirrorServerView, error) {
	if isSystem(p) {
		return allServersView(names), nil
	}
	storageVisible, err := s.StorageVisibleServerIDs(ctx, p)
	if err != nil {
		return mirrorServerView{}, err
	}
	memo := map[string]bool{}
	visible := func(id string) bool {
		if v, ok := memo[id]; ok {
			return v
		}
		v := storageVisible[id]
		if !v {
			_, err := s.authorizeServerView(ctx, p, id)
			if err != nil && !errors.Is(err, ErrServerNotFound) {
				slog.Warn("mirror: server access read failed; hiding the server", "server_id", id, "err", err)
			}
			v = err == nil
		}
		memo[id] = v
		return v
	}
	return mirrorServerView{names: names, visible: visible}, nil
}

// mirrorState is one read of the mirror's persisted desired state.
type mirrorState struct {
	sources    []routing.MirrorSource
	byID       map[string]routing.MirrorSource
	profiles   []routing.MirrorProfile
	settings   []routing.StorageMirrorSettings
	identities []routing.MirrorIdentity
}

func (s *Service) loadMirrorState(ctx context.Context) (mirrorState, error) {
	var st mirrorState
	var err error
	if st.sources, err = s.routes.MirrorSources(ctx); err != nil {
		return st, err
	}
	if st.profiles, err = s.routes.MirrorProfiles(ctx); err != nil {
		return st, err
	}
	if st.settings, err = s.routes.StorageMirrorSettingsAll(ctx); err != nil {
		return st, err
	}
	if st.identities, err = s.routes.MirrorIdentities(ctx); err != nil {
		return st, err
	}
	st.byID = make(map[string]routing.MirrorSource, len(st.sources))
	for _, src := range st.sources {
		st.byID[src.ID] = src
	}
	return st, nil
}

// serverIDs are the servers whose transfer document the mirror shapes: every
// server holding a mirror identity or serving a source.
func (st mirrorState) serverIDs() map[string]bool {
	out := map[string]bool{}
	for _, id := range st.identities {
		out[id.ServerID] = true
	}
	for _, set := range st.settings {
		if len(set.Sources) > 0 {
			out[set.ServerID] = true
		}
	}
	return out
}

func (st mirrorState) identity(serverID, kind string) (routing.MirrorIdentity, bool) {
	for _, id := range st.identities {
		if id.ServerID == serverID && id.Kind == kind {
			return id, true
		}
	}
	return routing.MirrorIdentity{}, false
}

func (st mirrorState) settingsOf(serverID string) (routing.StorageMirrorSettings, bool) {
	for _, set := range st.settings {
		if set.ServerID == serverID {
			return set, true
		}
	}
	return routing.StorageMirrorSettings{}, false
}

func (st mirrorState) profile(id string) (routing.MirrorProfile, bool) {
	for _, p := range st.profiles {
		if p.ID == id {
			return p, true
		}
	}
	return routing.MirrorProfile{}, false
}

// sourceInUse reports whether a profile or a storage server references the
// source.
func (st mirrorState) sourceInUse(id string) bool {
	for _, p := range st.profiles {
		if slices.ContainsFunc(p.Sources, func(ps routing.MirrorProfileSource) bool { return ps.SourceID == id }) {
			return true
		}
	}
	for _, set := range st.settings {
		if slices.ContainsFunc(set.Sources, func(ss routing.StorageMirrorSource) bool { return ss.SourceID == id }) {
			return true
		}
	}
	return false
}

// mirrorPartialError marks a write error that came after an earlier store
// write of the same write had already landed (partialMirrorWrite).
type mirrorPartialError struct{ err error }

func (e mirrorPartialError) Error() string { return e.err.Error() }
func (e mirrorPartialError) Unwrap() error { return e.err }

// partialMirrorWrite wraps an error a write function returns after one of its
// store writes already landed, so mirrorWrite still publishes the documents
// that write may have changed.
func partialMirrorWrite(err error) error {
	if err == nil {
		return nil
	}
	return mirrorPartialError{err: err}
}

// mirrorWrite runs one config write under writeMu with the state read under
// it. After a successful write it publishes the transfer document of every
// server the mirror shaped before or shapes after the write, plus extra (the
// hook runs outside the lock), and reconciles the active prefill runs. A
// failed write publishes nothing, unless fn
// marked its error partial (partialMirrorWrite): part of the write is stored
// then, so the same set is published and the inner error is returned.
func (s *Service) mirrorWrite(ctx context.Context, fn func(st mirrorState) (extra []string, err error)) error {
	s.mirror.writeMu.Lock()
	before, err := s.loadMirrorState(ctx)
	if err != nil {
		s.mirror.writeMu.Unlock()
		return err
	}
	extra, err := fn(before)
	var partial mirrorPartialError
	if errors.As(err, &partial) {
		err = partial.err
	} else if err != nil {
		s.mirror.writeMu.Unlock()
		return err
	}
	after, afterErr := s.loadMirrorState(ctx)
	s.mirror.writeMu.Unlock()
	ids := before.serverIDs()
	if afterErr == nil {
		maps.Copy(ids, after.serverIDs())
	} else {
		slog.Warn("mirror: state read after a write failed; publishing the servers known before it", "err", afterErr)
	}
	for _, id := range extra {
		ids[id] = true
	}
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		s.transferDocumentChanged(id)
	}
	// A config write can cost a prefill run its resolver or a fill its
	// source.
	s.reconcileMirrorPrefill(ctx)
	// Served sources and profile assignments decide who may reach whom.
	s.reconcileMirrorPoliciesAsync()
	return err
}

// mirrorStoreErr maps the store's mirror sentinels onto the portal's.
func mirrorStoreErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, routing.ErrMirrorNotFound):
		return ErrMirrorNotFound
	case errors.Is(err, routing.ErrMirrorNameTaken):
		return ErrMirrorNameTaken
	case errors.Is(err, store.ErrNotFound):
		return ErrServerNotFound
	}
	return err
}

// serverNames maps every server id to its name, for the DTOs.
func (s *Service) serverNames(ctx context.Context) (map[string]string, error) {
	servers, err := s.routes.AIServers(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(servers))
	for _, srv := range servers {
		out[srv.ID] = srv.Name
	}
	return out, nil
}

// ---- validation ----

// validMirrorSourceName is the wire-name rule minus the reserved names.
func validMirrorSourceName(name string) bool {
	return mirrorSourceNameRE.MatchString(name) && !slices.Contains(mirrorReservedNames, name)
}

// validMirrorHost reports a bare DNS host name: lower case, no scheme, port,
// path or userinfo.
func validMirrorHost(h string) bool {
	if h == "" || len(h) > 253 {
		return false
	}
	for label := range strings.SplitSeq(h, ".") {
		if !mirrorHostLabelRE.MatchString(label) {
			return false
		}
	}
	return true
}

// validMirrorRedirectHost reports a redirect host: a bare host name
// (validMirrorHost) or a wildcard "*.<domain>" whose domain is one with at
// least two labels. The agent's wildcard matches one or more labels before
// the domain, never the domain itself, and never a one-label domain.
func validMirrorRedirectHost(h string) bool {
	domain, wild := strings.CutPrefix(h, "*.")
	if !wild {
		return validMirrorHost(h)
	}
	return validMirrorHost(domain) && strings.Contains(domain, ".")
}

// normalizeMirrorHosts lower-cases and checks redirect hosts
// (validMirrorRedirectHost), dropping repeats; the list reads back non-nil.
func normalizeMirrorHosts(in []string) ([]string, error) {
	if len(in) > maxMirrorRedirectHosts {
		return nil, fmt.Errorf("%w: more than %d redirect hosts", ErrMirrorConfigInvalid, maxMirrorRedirectHosts)
	}
	out := make([]string, 0, len(in))
	for _, raw := range in {
		h := strings.ToLower(strings.TrimSpace(raw))
		if !validMirrorRedirectHost(h) {
			return nil, fmt.Errorf("%w: redirect host %q is not a bare host name or *.<domain>", ErrMirrorConfigInvalid, raw)
		}
		if !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	return out, nil
}

// checkMirrorHTTPSURL accepts an absolute https URL with a host and no
// userinfo, query or fragment. net/url hides a bare "?" or "#", so the raw
// text is screened for them too.
func checkMirrorHTTPSURL(v string) error {
	u, err := url.Parse(v)
	if err != nil || strings.ContainsAny(v, "?# ") || u.Scheme != "https" || u.Hostname() == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("not an absolute https URL without userinfo, query or fragment")
	}
	return nil
}

// checkMirrorFieldValue checks one non-empty value against one field
// descriptor. An unknown kind or an unusable pattern fails closed.
func checkMirrorFieldValue(f MirrorFieldDTO, v string) error {
	if len(v) > maxMirrorFieldValueBytes || !utf8.ValidString(v) ||
		strings.ContainsFunc(v, unicode.IsControl) {
		return errors.New("value too long or not printable text")
	}
	switch f.Kind {
	case "string":
		return nil
	case "url":
		return checkMirrorHTTPSURL(v)
	case "host_list":
		for h := range strings.SplitSeq(v, ",") {
			if !validMirrorHost(strings.TrimSpace(h)) {
				return errors.New("not a comma-separated list of bare host names")
			}
		}
		return nil
	case "enum":
		if !slices.Contains(f.Enum, v) {
			return errors.New("not one of the allowed values")
		}
		return nil
	case "pattern":
		re, err := regexp.Compile(`^(?:` + f.Pattern + `)$`)
		if err != nil {
			return errors.New("the type's pattern is unusable")
		}
		if !re.MatchString(v) {
			return errors.New("does not match the pattern")
		}
		return nil
	}
	return fmt.Errorf("unknown field kind %q", f.Kind)
}

// checkMirrorFields checks values against field descriptors: an unknown
// key, a missing required field or a value a descriptor refuses is an error.
// A name may carry several descriptors (the target fields of several types);
// the value must pass each, and it is required when any requires it. Blank
// values count as absent. With fillDefaults an absent field takes its first
// non-empty default. The result is non-nil.
func checkMirrorFields(fields []MirrorFieldDTO, values map[string]string, fillDefaults bool) (map[string]string, error) {
	byName := map[string][]MirrorFieldDTO{}
	var order []string
	for _, f := range fields {
		if _, ok := byName[f.Name]; !ok {
			order = append(order, f.Name)
		}
		byName[f.Name] = append(byName[f.Name], f)
	}
	out := map[string]string{}
	for _, k := range slices.Sorted(maps.Keys(values)) {
		if _, ok := byName[k]; !ok {
			return nil, fmt.Errorf("unknown field %q", k)
		}
		if v := strings.TrimSpace(values[k]); v != "" {
			out[k] = v
		}
	}
	for _, name := range order {
		if err := checkMirrorFieldGroup(name, byName[name], out, fillDefaults); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// checkMirrorFieldGroup checks the value of one field name against all its
// descriptors, defs. With fillDefaults an absent value takes the first
// non-empty default and is stored in out.
func checkMirrorFieldGroup(name string, defs []MirrorFieldDTO, out map[string]string, fillDefaults bool) error {
	v, ok := out[name]
	if !ok && fillDefaults {
		if i := slices.IndexFunc(defs, func(f MirrorFieldDTO) bool { return f.Default != "" }); i >= 0 {
			v, ok = defs[i].Default, true
			out[name] = v
		}
	}
	if !ok {
		if slices.ContainsFunc(defs, func(f MirrorFieldDTO) bool { return f.Required }) {
			return fmt.Errorf("field %q is required", name)
		}
		return nil
	}
	for _, f := range defs {
		if err := checkMirrorFieldValue(f, v); err != nil {
			return fmt.Errorf("field %q: %w", name, err)
		}
	}
	return nil
}

// validateMirrorSource checks a source request against the type union and
// returns the source to store (without id and times).
func validateMirrorSource(req MirrorSourceRequest, types map[string]MirrorTypeDTO) (routing.MirrorSource, error) {
	name := strings.TrimSpace(req.Name)
	if !validMirrorSourceName(name) {
		return routing.MirrorSource{}, fmt.Errorf("%w: %q", ErrMirrorNameInvalid, req.Name)
	}
	typ, ok := types[req.Type]
	if !ok {
		return routing.MirrorSource{}, fmt.Errorf("%w: %q", ErrMirrorTypeUnknown, req.Type)
	}
	config, err := checkMirrorFields(typ.ConfigFields, req.Config, false)
	if err == nil {
		err = checkMirrorSourceConfigRule(req.Type, config)
	}
	if err != nil {
		return routing.MirrorSource{}, fmt.Errorf("%w: %w", ErrMirrorConfigInvalid, err)
	}
	hosts, err := normalizeMirrorHosts(req.RedirectHosts)
	if err != nil {
		return routing.MirrorSource{}, err
	}
	group := strings.TrimSpace(req.VariantGroup)
	if group != "" && !mirrorSourceNameRE.MatchString(group) {
		return routing.MirrorSource{}, fmt.Errorf("%w: variant group %q", ErrMirrorConfigInvalid, req.VariantGroup)
	}
	raw, err := json.Marshal(config)
	if err != nil {
		return routing.MirrorSource{}, err
	}
	return routing.MirrorSource{
		Name: name, Type: req.Type, ConfigJSON: string(raw), RedirectHosts: hosts,
		VariantGroup: group, Sync: req.Sync,
	}, nil
}

// mirrorSourceConfigRules hold the config rules of a type beyond its
// descriptor's fields: an apt base URL must not hold a comma, because the
// setup command lists the profile's apt sources as NAME=URL pairs separated
// by commas.
var mirrorSourceConfigRules = map[string]func(config map[string]string) error{
	mirrorAptType: func(config map[string]string) error {
		if strings.Contains(config[mirrorBaseURLField], ",") {
			return fmt.Errorf("field %q holds a comma", mirrorBaseURLField)
		}
		return nil
	},
}

// checkMirrorSourceConfigRule applies the type's config rule, if it has one.
func checkMirrorSourceConfigRule(typ string, config map[string]string) error {
	if rule, ok := mirrorSourceConfigRules[typ]; ok {
		return rule(config)
	}
	return nil
}

// mirrorProfileRules hold the rules a type sets on the configs of a
// profile's sources of that type (in profile order): apt and oci allow at
// most maxMirrorSetupListSources sources (mirror-setup's --apt and --oci
// limits), and oci at most one source with library_prefix "true" -- Docker
// Hub's, which the resolver and the client's daemon.json mirror pick by that
// flag.
var mirrorProfileRules = map[string]func(configs []map[string]string) error{
	mirrorAptType: func(configs []map[string]string) error {
		return checkMirrorSetupListCap(mirrorAptType, configs)
	},
	mirrorOCIType: func(configs []map[string]string) error {
		if err := checkMirrorSetupListCap(mirrorOCIType, configs); err != nil {
			return err
		}
		hubs := 0
		for _, cfg := range configs {
			if cfg[mirrorOCILibraryPrefixField] == "true" {
				hubs++
			}
		}
		if hubs > 1 {
			return errors.New("two Docker Hub sources (library_prefix) in one profile")
		}
		return nil
	},
}

// checkMirrorSetupListCap refuses more than maxMirrorSetupListSources
// sources of typ in one profile: the setup command could not list them all.
func checkMirrorSetupListCap(typ string, configs []map[string]string) error {
	if len(configs) > maxMirrorSetupListSources {
		return fmt.Errorf("more than %d %s sources in one profile (the mirror-setup limit)", maxMirrorSetupListSources, typ)
	}
	return nil
}

// checkMirrorProfileRules applies mirrorProfileRules to the profile's
// types, in first-use order; a refusal is ErrMirrorProfileConflict.
func checkMirrorProfileRules(typeOrder []string, configs map[string][]map[string]string) error {
	for _, t := range typeOrder {
		rule, ok := mirrorProfileRules[t]
		if !ok {
			continue
		}
		if err := rule(configs[t]); err != nil {
			return fmt.Errorf("%w: %w", ErrMirrorProfileConflict, err)
		}
	}
	return nil
}

// validateMirrorProfileSources checks a profile's source list: the sources
// exist, none twice, at most one per variant group, and for every type whose
// descriptor in types sets primary, exactly one primary source of that type
// when the profile holds any; a primary on a type whose descriptor does not
// set it is refused, and the per-type rules (mirrorProfileRules) must hold.
// A type types does not know is not checked here
// (validateMirrorTarget refuses it on a profile write; a recheck after a
// source write keeps a profile whose type no storage server reports right
// now). It returns the links and the profile's types in first-use order.
func validateMirrorProfileSources(in []MirrorProfileSourceRequest, sources map[string]routing.MirrorSource, types map[string]MirrorTypeDTO) ([]routing.MirrorProfileSource, []string, error) {
	links := make([]routing.MirrorProfileSource, 0, len(in))
	chk := profileSourceCheck{seen: map[string]bool{}, groups: map[string]bool{}, primaries: map[string]int{}, types: types}
	for _, ps := range in {
		src, ok := sources[ps.SourceID]
		if !ok {
			return nil, nil, fmt.Errorf("%w: profile source %q does not exist", ErrMirrorConfigInvalid, ps.SourceID)
		}
		if err := chk.add(ps, src); err != nil {
			return nil, nil, err
		}
		// No port offset yet: assignMirrorPortOffsets assigns them.
		links = append(links, routing.MirrorProfileSource{SourceID: src.ID, Primary: ps.Primary, PortOffset: -1})
	}
	for _, t := range chk.typeOrder {
		if n := chk.primaries[t]; types[t].Primary && n != 1 {
			return nil, nil, fmt.Errorf("%w: %d primary %s sources, want exactly one", ErrMirrorProfilePrimary, n, t)
		}
	}
	if err := checkMirrorProfileRules(chk.typeOrder, mirrorProfileConfigs(links, sources)); err != nil {
		return nil, nil, err
	}
	return links, chk.typeOrder, nil
}

// profileSourceCheck accumulates what validateMirrorProfileSources checks
// across a profile's sources.
type profileSourceCheck struct {
	typeOrder []string // the profile's types in first-use order
	seen      map[string]bool
	groups    map[string]bool
	primaries map[string]int // sources marked primary, per type
	types     map[string]MirrorTypeDTO
}

// add checks one source of the profile against those before it.
func (c *profileSourceCheck) add(ps MirrorProfileSourceRequest, src routing.MirrorSource) error {
	if c.seen[src.ID] {
		return fmt.Errorf("%w: source %q listed twice", ErrMirrorProfileConflict, src.Name)
	}
	c.seen[src.ID] = true
	if src.VariantGroup != "" {
		if c.groups[src.VariantGroup] {
			return fmt.Errorf("%w: two sources of variant group %q", ErrMirrorProfileConflict, src.VariantGroup)
		}
		c.groups[src.VariantGroup] = true
	}
	if ps.Primary {
		if typ, known := c.types[src.Type]; known && !typ.Primary {
			return fmt.Errorf("%w: a %s source cannot be primary", ErrMirrorProfilePrimary, src.Type)
		}
		c.primaries[src.Type]++
	}
	if !slices.Contains(c.typeOrder, src.Type) {
		c.typeOrder = append(c.typeOrder, src.Type)
	}
	return nil
}

// validateMirrorTarget checks a target against the target fields of the
// profile's types, defaults filled.
func validateMirrorTarget(target map[string]string, typeOrder []string, types map[string]MirrorTypeDTO) (map[string]string, error) {
	var fields []MirrorFieldDTO
	for _, t := range typeOrder {
		typ, ok := types[t]
		if !ok {
			return nil, fmt.Errorf("%w: %q", ErrMirrorTypeUnknown, t)
		}
		fields = append(fields, typ.TargetFields...)
	}
	out, err := checkMirrorFields(fields, target, true)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrMirrorProfileTargetInvalid, err)
	}
	return out, nil
}

// validateMirrorPrefill checks the prefill list: at most 500 entries, each
// of one of the profile's types with a non-blank spec of printable text. A
// type with a checker (mirrorPrefillSpecCheckers) must pass it and has its
// canonical spec stored; any other type stores the trimmed spec. Each stored
// spec is at most 4 KiB and the stored specs total at most 256 KiB. An entry
// of a type with a coverage rule (mirrorPrefillCoverage) must also be covered
// by the configs of the profile's sources of its type (configs, by type), as
// the resolver matches it.
func validateMirrorPrefill(in []MirrorPrefillEntryDTO, typeOrder []string, configs map[string][]map[string]string) ([]routing.MirrorPrefillEntry, error) {
	if len(in) > maxMirrorPrefillEntries {
		return nil, fmt.Errorf("%w: more than %d prefill entries", ErrMirrorConfigInvalid, maxMirrorPrefillEntries)
	}
	out := make([]routing.MirrorPrefillEntry, 0, len(in))
	total := 0
	for i, e := range in {
		if !slices.Contains(typeOrder, e.Type) {
			return nil, fmt.Errorf("%w: prefill entry %d has type %q, not one of the profile's", ErrMirrorConfigInvalid, i, e.Type)
		}
		spec, subject, err := canonicalMirrorPrefillSpec(i, e)
		if err != nil {
			return nil, err
		}
		if covered, ok := mirrorPrefillCoverage[e.Type]; ok && !covered(subject, configs[e.Type]) {
			return nil, fmt.Errorf("%w: prefill entry %d: no %s source of the profile covers %s", ErrMirrorConfigInvalid, i, e.Type, mirrorPrefillCoverageSubject[e.Type])
		}
		if total += len(spec); total > maxMirrorPrefillListBytes {
			// The list travels whole in the resolver's transfer document,
			// which must stay inside one agent frame.
			return nil, fmt.Errorf("%w: prefill specs total more than %d bytes", ErrMirrorConfigInvalid, maxMirrorPrefillListBytes)
		}
		out = append(out, routing.MirrorPrefillEntry{Type: e.Type, Spec: spec})
	}
	return out, nil
}

// canonicalMirrorPrefillSpec returns the spec to store for entry i: the
// type's canonical spec (mirrorPrefillSpecCheckers), else the trimmed spec,
// at most 4 KiB either way, and the subject its coverage rule reads (the
// checker's, else the spec). A raw spec longer than the whole list's bound
// is refused before any parsing. A JSON-typed spec (mirrorPrefillJSONSpecs)
// is compacted first, so the whitespace of a formatted object passes the
// printable-text check; a raw control character inside a JSON string is no
// JSON and stays refused.
func canonicalMirrorPrefillSpec(i int, e MirrorPrefillEntryDTO) (spec, subject string, err error) {
	spec = strings.TrimSpace(e.Spec)
	if mirrorPrefillJSONSpecs[e.Type] && len(spec) <= maxMirrorPrefillListBytes {
		var b bytes.Buffer
		if json.Compact(&b, []byte(spec)) == nil {
			spec = b.String()
		}
	}
	if spec == "" || len(spec) > maxMirrorPrefillListBytes || !utf8.ValidString(spec) || strings.ContainsFunc(spec, unicode.IsControl) {
		// A control character (a newline above all) could smuggle a
		// second requirement line or a uv option into the resolver's
		// input.
		return "", "", fmt.Errorf("%w: prefill entry %d spec is blank, too long or not printable text", ErrMirrorConfigInvalid, i)
	}
	subject = spec
	if check, ok := mirrorPrefillSpecCheckers[e.Type]; ok {
		canonical, subj, reason := check(spec)
		if reason != "" {
			return "", "", fmt.Errorf("%w: prefill entry %d spec refused: %s", ErrMirrorConfigInvalid, i, reason)
		}
		spec, subject = canonical, subj
	}
	if len(spec) > maxMirrorPrefillSpecBytes {
		return "", "", fmt.Errorf("%w: prefill entry %d spec is longer than %d bytes", ErrMirrorConfigInvalid, i, maxMirrorPrefillSpecBytes)
	}
	return spec, subject, nil
}

// mirrorProfileConfigs are the decoded configs of the sources among links,
// by type, in profile order (a source whose stored config is unreadable has
// none), for the prefill coverage rules (mirrorPrefillCoverage).
func mirrorProfileConfigs(links []routing.MirrorProfileSource, sources map[string]routing.MirrorSource) map[string][]map[string]string {
	out := map[string][]map[string]string{}
	for _, ps := range links {
		src, ok := sources[ps.SourceID]
		if !ok {
			continue
		}
		if cfg, err := decodeMirrorSourceConfig(src); err == nil {
			out[src.Type] = append(out[src.Type], cfg)
		}
	}
	return out
}

// validateMirrorProfile checks a profile request and returns the profile to
// store (without id and times).
func validateMirrorProfile(req MirrorProfileRequest, sources map[string]routing.MirrorSource, types map[string]MirrorTypeDTO) (routing.MirrorProfile, error) {
	name := strings.TrimSpace(req.Name)
	if name == "" || utf8.RuneCountInString(name) > maxMirrorProfileNameRunes || !utf8.ValidString(name) || strings.ContainsFunc(name, unicode.IsControl) {
		return routing.MirrorProfile{}, fmt.Errorf("%w: profile name", ErrMirrorNameInvalid)
	}
	links, typeOrder, err := validateMirrorProfileSources(req.Sources, sources, types)
	if err != nil {
		return routing.MirrorProfile{}, err
	}
	target, err := validateMirrorTarget(req.Target, typeOrder, types)
	if err != nil {
		return routing.MirrorProfile{}, err
	}
	prefill, err := validateMirrorPrefill(req.Prefill, typeOrder, mirrorProfileConfigs(links, sources))
	if err != nil {
		return routing.MirrorProfile{}, err
	}
	return routing.MirrorProfile{Name: name, Target: target, Sources: links, Prefill: prefill}, nil
}

func profilePrefillDTOs(p routing.MirrorProfile) []MirrorPrefillEntryDTO {
	out := make([]MirrorPrefillEntryDTO, 0, len(p.Prefill))
	for _, e := range p.Prefill {
		out = append(out, MirrorPrefillEntryDTO(e))
	}
	return out
}

func profileSourceRequests(p routing.MirrorProfile) []MirrorProfileSourceRequest {
	out := make([]MirrorProfileSourceRequest, 0, len(p.Sources))
	for _, ps := range p.Sources {
		out = append(out, MirrorProfileSourceRequest{SourceID: ps.SourceID, Primary: ps.Primary})
	}
	return out
}

// assignMirrorPortOffsets gives next's sources their port offsets: a source
// whose type has an own port (OwnPort) keeps its offset from prev (matched by
// source id, at any position) and a new one takes the lowest offset >= 0 no
// other source of next holds; every other source gets -1. A source of a type
// types does not know right now keeps its offset from prev (-1 when new): its
// port rule cannot be told. The offsets next carries are ignored. Order and
// primary flags are kept; the result is a new slice.
func assignMirrorPortOffsets(prev, next []routing.MirrorProfileSource, sources map[string]routing.MirrorSource, types map[string]MirrorTypeDTO) []routing.MirrorProfileSource {
	held := make(map[string]int, len(prev))
	for _, ps := range prev {
		held[ps.SourceID] = ps.PortOffset
	}
	out := make([]routing.MirrorProfileSource, len(next))
	taken := map[int]bool{}
	var fresh []int // indexes of own-port sources without an offset
	for i, ps := range next {
		ps.PortOffset = -1
		typ, known := types[sources[ps.SourceID].Type]
		old, had := held[ps.SourceID]
		switch {
		case had && old >= 0 && (!known || typ.OwnPort):
			ps.PortOffset = old
			taken[old] = true
		case known && typ.OwnPort:
			fresh = append(fresh, i)
		}
		out[i] = ps
	}
	offset := 0
	for _, i := range fresh {
		for taken[offset] {
			offset++
		}
		out[i].PortOffset = offset
		taken[offset] = true
	}
	return out
}

// ---- DTOs ----

func mirrorSourceConfig(src routing.MirrorSource) map[string]string {
	out := map[string]string{}
	if src.ConfigJSON != "" {
		if err := json.Unmarshal([]byte(src.ConfigJSON), &out); err != nil {
			slog.Warn("mirror: stored source config unreadable", "source_id", src.ID, "err", err)
			return map[string]string{}
		}
	}
	return out
}

// mirrorSourceDTO lists the servers serving src that view shows; the others
// are left out.
func mirrorSourceDTO(src routing.MirrorSource, st mirrorState, view mirrorServerView) MirrorSourceDTO {
	served := []MirrorServedByDTO{}
	for _, set := range st.settings {
		for _, ss := range set.Sources {
			if ss.SourceID == src.ID && view.shows(set.ServerID) {
				served = append(served, MirrorServedByDTO{ServerID: set.ServerID, Name: view.names[set.ServerID], Priority: ss.Priority})
			}
		}
	}
	slices.SortFunc(served, func(a, b MirrorServedByDTO) int {
		return cmp.Or(cmp.Compare(a.Priority, b.Priority), strings.Compare(a.ServerID, b.ServerID))
	})
	hosts := src.RedirectHosts
	if hosts == nil {
		hosts = []string{}
	}
	return MirrorSourceDTO{
		ID: src.ID, Name: src.Name, Type: src.Type, Config: mirrorSourceConfig(src), RedirectHosts: hosts,
		VariantGroup: src.VariantGroup, Sync: src.Sync, ServedBy: served, CreatedAt: src.CreatedAt, UpdatedAt: src.UpdatedAt,
	}
}

// mirrorProfileDTO lists the assigned servers view shows; the others are
// left out.
func mirrorProfileDTO(p routing.MirrorProfile, st mirrorState, view mirrorServerView) MirrorProfileDTO {
	dto := MirrorProfileDTO{
		ID: p.ID, Name: p.Name, Target: p.Target, Sources: make([]MirrorProfileSourceDTO, 0, len(p.Sources)),
		Prefill: make([]MirrorPrefillEntryDTO, 0, len(p.Prefill)), AssignedServers: []MirrorServerRefDTO{},
		CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt,
	}
	if dto.Target == nil {
		dto.Target = map[string]string{}
	}
	for _, ps := range p.Sources {
		src := st.byID[ps.SourceID]
		item := MirrorProfileSourceDTO{SourceID: ps.SourceID, Name: src.Name, Type: src.Type, Primary: ps.Primary}
		if ps.PortOffset >= 0 {
			offset := ps.PortOffset
			item.PortOffset = &offset
		}
		dto.Sources = append(dto.Sources, item)
	}
	for _, e := range p.Prefill {
		dto.Prefill = append(dto.Prefill, MirrorPrefillEntryDTO(e))
	}
	for _, id := range st.identities {
		if id.Kind == routing.MirrorIdentityAI && id.ProfileID == p.ID && view.shows(id.ServerID) {
			dto.AssignedServers = append(dto.AssignedServers, MirrorServerRefDTO{ServerID: id.ServerID, Name: view.names[id.ServerID]})
		}
	}
	return dto
}

// mirrorSourceByID reads one source as a DTO.
func (s *Service) mirrorSourceByID(ctx context.Context, id string) (MirrorSourceDTO, error) {
	st, err := s.loadMirrorState(ctx)
	if err != nil {
		return MirrorSourceDTO{}, err
	}
	src, ok := st.byID[id]
	if !ok {
		return MirrorSourceDTO{}, ErrMirrorNotFound
	}
	names, err := s.serverNames(ctx)
	if err != nil {
		return MirrorSourceDTO{}, err
	}
	return mirrorSourceDTO(src, st, allServersView(names)), nil
}

// mirrorProfileByID reads one profile as a DTO.
func (s *Service) mirrorProfileByID(ctx context.Context, id string) (MirrorProfileDTO, error) {
	st, err := s.loadMirrorState(ctx)
	if err != nil {
		return MirrorProfileDTO{}, err
	}
	p, ok := st.profile(id)
	if !ok {
		return MirrorProfileDTO{}, ErrMirrorNotFound
	}
	names, err := s.serverNames(ctx)
	if err != nil {
		return MirrorProfileDTO{}, err
	}
	return mirrorProfileDTO(p, st, allServersView(names)), nil
}

// ---- service methods ----

// MirrorTypes lists the source types the storage servers report, the highest
// adapter_version per type, by type name. System scope or a storage manager.
func (s *Service) MirrorTypes(ctx context.Context, p auth.Token) ([]MirrorTypeDTO, error) {
	if err := s.authorizeMirrorRead(ctx, p); err != nil {
		return nil, err
	}
	types, err := s.mirrorTypeUnion(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]MirrorTypeDTO, 0, len(types))
	for _, name := range slices.Sorted(maps.Keys(types)) {
		out = append(out, types[name])
	}
	return out, nil
}

// MirrorSources lists every source by name, with the servers serving it.
// System scope or a storage manager.
func (s *Service) MirrorSources(ctx context.Context, p auth.Token) ([]MirrorSourceDTO, error) {
	if err := s.authorizeMirrorRead(ctx, p); err != nil {
		return nil, err
	}
	st, err := s.loadMirrorState(ctx)
	if err != nil {
		return nil, err
	}
	names, err := s.serverNames(ctx)
	if err != nil {
		return nil, err
	}
	view, err := s.mirrorServerViewOf(ctx, p, names)
	if err != nil {
		return nil, err
	}
	out := make([]MirrorSourceDTO, 0, len(st.sources))
	for _, src := range st.sources {
		out = append(out, mirrorSourceDTO(src, st, view))
	}
	return out, nil
}

// CreateMirrorSource adds a source (system scope only), validated against the
// reported descriptor of its type.
func (s *Service) CreateMirrorSource(ctx context.Context, p auth.Token, req MirrorSourceRequest) (MirrorSourceDTO, error) {
	if !isSystem(p) {
		return MirrorSourceDTO{}, ErrPrincipalForbidden
	}
	id := "msrc_" + compactRandomHex(16)
	err := s.mirrorWrite(ctx, func(mirrorState) ([]string, error) {
		types, err := s.mirrorTypeUnion(ctx)
		if err != nil {
			return nil, err
		}
		src, err := validateMirrorSource(req, types)
		if err != nil {
			return nil, err
		}
		now := s.clock().UTC()
		src.ID, src.CreatedAt, src.UpdatedAt = id, now, now
		return nil, mirrorStoreErr(s.routes.CreateMirrorSource(ctx, src))
	})
	if err != nil {
		return MirrorSourceDTO{}, err
	}
	return s.mirrorSourceByID(ctx, id)
}

// UpdateMirrorSource replaces a source (system scope only). The profiles
// holding it are checked again with the new source in place: its variant
// group and type must keep them free of conflicts and primary errors, a
// changed type must accept their targets and leave their prefill entries of
// a type the profile still holds, and a changed type or files config must
// leave their files entries covered (recheckSourceProfiles,
// mirrorPrefillCoverage).
func (s *Service) UpdateMirrorSource(ctx context.Context, p auth.Token, id string, req MirrorSourceRequest) (MirrorSourceDTO, error) {
	if !isSystem(p) {
		return MirrorSourceDTO{}, ErrPrincipalForbidden
	}
	err := s.mirrorWrite(ctx, func(st mirrorState) ([]string, error) {
		cur, ok := st.byID[id]
		if !ok {
			return nil, ErrMirrorNotFound
		}
		types, err := s.mirrorTypeUnion(ctx)
		if err != nil {
			return nil, err
		}
		src, err := validateMirrorSource(req, types)
		if err != nil {
			return nil, err
		}
		src.ID, src.CreatedAt, src.UpdatedAt = id, cur.CreatedAt, s.clock().UTC()
		if err := checkOwnPortTypeChange(cur, src, st.profiles, types); err != nil {
			return nil, err
		}
		next := maps.Clone(st.byID)
		next[id] = src
		if err := recheckSourceProfiles(st.profiles, next, id, sourceChange(cur, src), types); err != nil {
			return nil, err
		}
		if err := s.routes.UpdateMirrorSource(ctx, src); err != nil {
			return nil, mirrorStoreErr(err)
		}
		// The source is stored: a profile write failing from here on is a
		// partial write.
		return nil, partialMirrorWrite(s.reassignSourceProfileOffsets(ctx, st.profiles, next, id, types, src.UpdatedAt))
	})
	if err != nil {
		return MirrorSourceDTO{}, err
	}
	return s.mirrorSourceByID(ctx, id)
}

// checkOwnPortTypeChange refuses a type change of a source between a type
// with an own port and one without while a profile holds it: the profile's
// port offsets (and the clients' listeners and setup) would no longer fit
// the source. A held link with an offset counts as an own-port type even
// when no storage server reports the current type right now.
func checkOwnPortTypeChange(cur, next routing.MirrorSource, profiles []routing.MirrorProfile, types map[string]MirrorTypeDTO) error {
	if cur.Type == next.Type {
		return nil
	}
	for _, prof := range profiles {
		i := slices.IndexFunc(prof.Sources, func(ps routing.MirrorProfileSource) bool { return ps.SourceID == cur.ID })
		if i < 0 {
			continue
		}
		if was := types[cur.Type].OwnPort || prof.Sources[i].PortOffset >= 0; was != types[next.Type].OwnPort {
			return fmt.Errorf("%w: profile %q holds source %q, which cannot change between a type with an own port and one without",
				ErrMirrorProfileConflict, prof.Name, cur.Name)
		}
	}
	return nil
}

// reassignSourceProfileOffsets assigns the port offsets of the profiles
// holding source id again with the sources in next (the source recheck
// path) and stores each profile whose offsets changed -- one written while
// the type of one of its sources was not known to have an own port.
func (s *Service) reassignSourceProfileOffsets(ctx context.Context, profiles []routing.MirrorProfile, next map[string]routing.MirrorSource, id string, types map[string]MirrorTypeDTO, now time.Time) error {
	for _, prof := range profiles {
		if !slices.ContainsFunc(prof.Sources, func(ps routing.MirrorProfileSource) bool { return ps.SourceID == id }) {
			continue
		}
		links := assignMirrorPortOffsets(prof.Sources, prof.Sources, next, types)
		if slices.Equal(links, prof.Sources) {
			continue
		}
		prof.Sources, prof.UpdatedAt = links, now
		if err := s.routes.UpdateMirrorProfile(ctx, prof); err != nil {
			return mirrorStoreErr(err)
		}
	}
	return nil
}

// mirrorSourceChange is what a source write changed that its profiles
// depend on beyond their source list: its type (the profiles' targets and
// prefill types), and the config of a source whose type has a prefill
// coverage rule (mirrorPrefillCoverage).
type mirrorSourceChange struct{ typ, coverageConfig bool }

func sourceChange(cur, next routing.MirrorSource) mirrorSourceChange {
	_, covers := mirrorPrefillCoverage[next.Type]
	return mirrorSourceChange{
		typ:            cur.Type != next.Type,
		coverageConfig: covers && cur.ConfigJSON != next.ConfigJSON,
	}
}

// recheckSourceProfiles checks the profiles that hold source id again with
// the source's new state in next. A changed type must also leave each
// profile's target valid for its types; a changed type or coverage config
// must leave its prefill entries valid (of a type it still holds, covered by
// its sources of their type).
func recheckSourceProfiles(profiles []routing.MirrorProfile, next map[string]routing.MirrorSource, id string, change mirrorSourceChange, types map[string]MirrorTypeDTO) error {
	for _, prof := range profiles {
		if !slices.ContainsFunc(prof.Sources, func(ps routing.MirrorProfileSource) bool { return ps.SourceID == id }) {
			continue
		}
		if err := recheckSourceProfile(prof, next, change, types); err != nil {
			return fmt.Errorf("profile %q: %w", prof.Name, err)
		}
	}
	return nil
}

// recheckSourceProfile is recheckSourceProfiles for one profile.
func recheckSourceProfile(prof routing.MirrorProfile, next map[string]routing.MirrorSource, change mirrorSourceChange, types map[string]MirrorTypeDTO) error {
	_, typeOrder, err := validateMirrorProfileSources(profileSourceRequests(prof), next, types)
	if err != nil {
		return err
	}
	if change.typ {
		if _, err := validateMirrorTarget(prof.Target, typeOrder, types); err != nil {
			return err
		}
	}
	if change.typ || change.coverageConfig {
		_, err = validateMirrorPrefill(profilePrefillDTOs(prof), typeOrder, mirrorProfileConfigs(prof.Sources, next))
	}
	return err
}

// DeleteMirrorSource removes a source (system scope only); one a profile or
// a storage server references is ErrMirrorSourceInUse.
func (s *Service) DeleteMirrorSource(ctx context.Context, p auth.Token, id string) error {
	if !isSystem(p) {
		return ErrPrincipalForbidden
	}
	return s.mirrorWrite(ctx, func(st mirrorState) ([]string, error) {
		if _, ok := st.byID[id]; !ok {
			return nil, ErrMirrorNotFound
		}
		if st.sourceInUse(id) {
			return nil, ErrMirrorSourceInUse
		}
		return nil, mirrorStoreErr(s.routes.DeleteMirrorSource(ctx, id))
	})
}

// MirrorProfiles lists every profile by name, with its sources, target,
// prefill list and the servers it is assigned to. System scope or a storage
// manager.
func (s *Service) MirrorProfiles(ctx context.Context, p auth.Token) ([]MirrorProfileDTO, error) {
	if err := s.authorizeMirrorRead(ctx, p); err != nil {
		return nil, err
	}
	st, err := s.loadMirrorState(ctx)
	if err != nil {
		return nil, err
	}
	names, err := s.serverNames(ctx)
	if err != nil {
		return nil, err
	}
	view, err := s.mirrorServerViewOf(ctx, p, names)
	if err != nil {
		return nil, err
	}
	out := make([]MirrorProfileDTO, 0, len(st.profiles))
	for _, prof := range st.profiles {
		out = append(out, mirrorProfileDTO(prof, st, view))
	}
	return out, nil
}

// CreateMirrorProfile adds a profile (system scope only).
func (s *Service) CreateMirrorProfile(ctx context.Context, p auth.Token, req MirrorProfileRequest) (MirrorProfileDTO, error) {
	if !isSystem(p) {
		return MirrorProfileDTO{}, ErrPrincipalForbidden
	}
	id := "mprf_" + compactRandomHex(16)
	err := s.mirrorWrite(ctx, func(st mirrorState) ([]string, error) {
		types, err := s.mirrorTypeUnion(ctx)
		if err != nil {
			return nil, err
		}
		prof, err := validateMirrorProfile(req, st.byID, types)
		if err != nil {
			return nil, err
		}
		prof.Sources = assignMirrorPortOffsets(nil, prof.Sources, st.byID, types)
		now := s.clock().UTC()
		prof.ID, prof.CreatedAt, prof.UpdatedAt = id, now, now
		return nil, mirrorStoreErr(s.routes.CreateMirrorProfile(ctx, prof))
	})
	if err != nil {
		return MirrorProfileDTO{}, err
	}
	return s.mirrorProfileByID(ctx, id)
}

// UpdateMirrorProfile replaces a profile (system scope only). A change of
// what the profile prefills restarts prefill: an active run of the profile is
// superseded and, while the list is not empty, a run starts
// (restartMirrorPrefill) whose trigger names the change (prefillRestartTrigger).
func (s *Service) UpdateMirrorProfile(ctx context.Context, p auth.Token, id string, req MirrorProfileRequest) (MirrorProfileDTO, error) {
	if !isSystem(p) {
		return MirrorProfileDTO{}, ErrPrincipalForbidden
	}
	err := s.mirrorWrite(ctx, func(st mirrorState) ([]string, error) {
		cur, ok := st.profile(id)
		if !ok {
			return nil, ErrMirrorNotFound
		}
		types, err := s.mirrorTypeUnion(ctx)
		if err != nil {
			return nil, err
		}
		prof, err := validateMirrorProfile(req, st.byID, types)
		if err != nil {
			return nil, err
		}
		prof.Sources = assignMirrorPortOffsets(cur.Sources, prof.Sources, st.byID, types)
		prof.ID, prof.CreatedAt, prof.UpdatedAt = id, cur.CreatedAt, s.clock().UTC()
		if err := s.routes.UpdateMirrorProfile(ctx, prof); err != nil {
			return nil, mirrorStoreErr(err)
		}
		trigger := prefillRestartTrigger(cur, prof)
		if trigger == "" {
			return nil, nil
		}
		// The profile is stored: a prefill failure from here on is a
		// partial write.
		extra, err := s.restartMirrorPrefill(ctx, prof.ID, trigger)
		return extra, partialMirrorWrite(err)
	})
	if err != nil {
		return MirrorProfileDTO{}, err
	}
	return s.mirrorProfileByID(ctx, id)
}

// prefillRestartTrigger names what changed between two versions of a profile
// that prefill depends on: the list (entries or order) first, then the
// target, then the sources (set, order or primary). "" means nothing did.
// A run resolves the list for the target from the sources, so a run started
// before such a change no longer matches the profile.
func prefillRestartTrigger(cur, next routing.MirrorProfile) string {
	switch {
	case !slices.Equal(cur.Prefill, next.Prefill):
		return routing.MirrorPrefillTriggerListChanged
	case !maps.Equal(cur.Target, next.Target):
		return routing.MirrorPrefillTriggerTargetChanged
	case !slices.EqualFunc(cur.Sources, next.Sources, sameMirrorProfileSource):
		return routing.MirrorPrefillTriggerSourcesChanged
	}
	return ""
}

// sameMirrorProfileSource compares two profile sources by id and primary
// flag: a port offset is no prefill input (offsets follow the source set).
func sameMirrorProfileSource(a, b routing.MirrorProfileSource) bool {
	return a.SourceID == b.SourceID && a.Primary == b.Primary
}

// DeleteMirrorProfile removes a profile (system scope only); one assigned to
// a server is ErrMirrorProfileInUse.
func (s *Service) DeleteMirrorProfile(ctx context.Context, p auth.Token, id string) error {
	if !isSystem(p) {
		return ErrPrincipalForbidden
	}
	return s.mirrorWrite(ctx, func(st mirrorState) ([]string, error) {
		if _, ok := st.profile(id); !ok {
			return nil, ErrMirrorNotFound
		}
		if slices.ContainsFunc(st.identities, func(i routing.MirrorIdentity) bool {
			return i.Kind == routing.MirrorIdentityAI && i.ProfileID == id
		}) {
			return nil, ErrMirrorProfileInUse
		}
		return nil, mirrorStoreErr(s.routes.DeleteMirrorProfile(ctx, id))
	})
}
