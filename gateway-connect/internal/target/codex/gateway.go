// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"op-ai-gateway-connect/internal/fsx"
	"op-ai-gateway-connect/internal/gwurl"
	"op-ai-gateway-connect/internal/jsonobj"
	"op-ai-gateway-connect/internal/target"
	"op-ai-gateway-connect/internal/targetutil"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Files in CODEX_HOME and the backup layout (port of CX/setup_gateway.py).
const (
	configFile       = "config.toml"
	catalogFile      = "model_catalog-local.json"
	switchStateFile  = "gateway-switch-state.json"
	backupPrefix     = "gateway-setup-"
	restoreInfoFile  = "restore-info.json"
	appServerTimeout = 30 * time.Second
	preferredModel   = "qwen3.8-best-loaded"
	modeOpenAI       = "openai"
	modeGateway      = "gateway"
)

// modeKeys are the settings kept separately for the account and the
// gateway mode; contextKeys among them are integers.
var (
	modeKeys = []string{
		"model_provider", "model", "model_catalog_json", "model_reasoning_effort",
		"review_model", "model_context_window", "model_auto_compact_token_limit",
	}
	contextKeys  = []string{"model_context_window", "model_auto_compact_token_limit"}
	reProviderID = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)
	reIntLiteral = regexp.MustCompile(`^-?(0|[1-9][0-9]*)$`)
)

const (
	msgBrokenState   = "Ungültige gateway-switch-state.json; private Sicherung wiederherstellen."
	msgProviderID    = "Eigene Provider-ID aus Buchstaben, Ziffern, _ und - verwenden."
	msgBadToken      = "Ungültiger Gateway-Token."
	msgNoModels      = "Der vorhandene Katalog hat kein models-Array."
	msgModelMissing  = "Das gewünschte Standardmodell ist nicht in /models enthalten."
	msgNoActive      = "Der aktive Provider ist kein eingerichtetes Gateway oder OpenAI-Account."
	msgNoGateway     = "Kein Gateway gespeichert. Zuerst „Gateway einrichten“ ausführen."
	msgNoAccountMode = "Keine früheren Account-Einstellungen gespeichert; OpenAI-Standardeinstellungen werden verwendet."
	msgProviderGone  = "Der gespeicherte Gateway-Provider fehlt; Gateway erneut einrichten."
	msgSwitchBlocked = "Profil oder verwaltete Vorgaben verhindern die Umschaltung; keine Dateien geändert."
	msgSetupBlocked  = "Profil oder verwaltete Vorgaben überschreiben die Gateway-Einstellungen."
	msgNoProvider    = "Kein model_provider konfiguriert. Gateway in config.toml einrichten oder --provider angeben."
	msgLoginHint     = "Falls noch keine Anmeldung besteht, nach dem Neustart in Codex mit dem Account anmelden."
	redacted         = "[VERBORGEN]"
)

// German user-facing messages containing "Konfiguration", which misspell
// mistakes for a misspelt English word.
//
//nolint:misspell // German text
const (
	msgNotAccepted = "Codex hat die Konfiguration nicht übernommen; verwaltete Vorgaben prüfen."
	msgChanged     = "Konfiguration oder Katalog wurde zwischenzeitlich geändert; erneut starten."
	msgNoHome      = "Noch keine Codex-Konfiguration vorhanden. Zuerst Gateway einrichten."
	msgTokenStored = "Der Token ist lokal in config.toml gespeichert; Konfiguration und Sicherungen nicht weitergeben."
	msgPermission  = "Keine Berechtigung für die Codex-Konfiguration; Dateirechte prüfen."
	msgFileFailed  = "Die Codex-Konfiguration konnte nicht gelesen oder geschrieben werden."
	// msgStageLeftover names a staging home that could not be removed.
	msgStageLeftover = "Temporäres Verzeichnis konnte nicht entfernt werden: %s (enthält eine Kopie der Codex-Konfiguration mit Token); bitte löschen."
)

// beforeInstallWrite is a test hook passed to fsx.Apply.
var beforeInstallWrite func(path string) error

// --- small helpers on decoded JSON (Python dict semantics) ---

func object(v any) *jsonobj.Object {
	o, _ := v.(*jsonobj.Object)
	return o
}

// field is o.get(key) (nil for a missing key or a nil object).
func field(o *jsonobj.Object, key string) any {
	if o == nil {
		return nil
	}
	v, _ := o.Get(key)
	return v
}

// fieldOr is o.get(key, def): def only when the key is absent.
func fieldOr(o *jsonobj.Object, key string, def any) any {
	if o == nil {
		return def
	}
	if v, present := o.Get(key); present {
		return v
	}
	return def
}

// table is o.get(key) as an object (empty when absent or not an object).
func table(o *jsonobj.Object, key string) *jsonobj.Object {
	if t := object(field(o, key)); t != nil {
		return t
	}
	return &jsonobj.Object{}
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func list(v any) []any {
	l, _ := v.([]any)
	return l
}

func reservedProvider(id string) bool {
	return id == modeOpenAI || id == "ollama" || id == "lmstudio"
}

// plain converts objects to Go maps (for FetchModels and sorted encoding).
func plain(v any) any {
	switch t := v.(type) {
	case *jsonobj.Object:
		if t == nil {
			return nil
		}
		out := make(map[string]any, t.Len())
		for _, k := range t.Keys() {
			e, _ := t.Get(k)
			out[k] = plain(e)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = plain(e)
		}
		return out
	}
	return v
}

// sortedJSON prepares v for json.dumps(..., sort_keys=True).
func sortedJSON(v any) any { return plain(v) }

// --- Codex configuration state (config/read with layers) ---

// userLayer is the main config.toml layer (type user, no profile).
func userLayer(state *jsonobj.Object) *jsonobj.Object {
	for _, l := range list(field(state, "layers")) {
		layer := object(l)
		name := object(field(layer, "name"))
		if field(name, "type") == "user" && !targetutil.Truthy(field(name, "profile")) {
			return layer
		}
	}
	return nil
}

func userConfig(state *jsonobj.Object) *jsonobj.Object {
	if layer := userLayer(state); layer != nil {
		return table(layer, "config")
	}
	return &jsonobj.Object{}
}

// modeSettings are the mode keys the user layer sets.
func modeSettings(state *jsonobj.Object) *jsonobj.Object {
	raw := userConfig(state)
	out := &jsonobj.Object{}
	for _, k := range modeKeys {
		if v := field(raw, k); v != nil {
			out.Set(k, jsonobj.DeepCopy(v))
		}
	}
	return out
}

// unmaskedCatalog is the model_catalog_json of the highest enabled layer
// that is not a session flag (the bootstrap override).
func unmaskedCatalog(state *jsonobj.Object) any {
	var value any
	for _, l := range list(field(state, "layers")) {
		layer := object(l)
		if targetutil.Truthy(field(layer, "disabledReason")) || field(object(field(layer, "name")), "type") == "sessionFlags" {
			continue
		}
		if v := field(table(layer, "config"), "model_catalog_json"); v != nil {
			value = v
		}
	}
	return value
}

// isGatewayProvider: a custom provider with a base URL on the Responses
// API that does not use the OpenAI login.
func isGatewayProvider(config *jsonobj.Object, id string) bool {
	if id == "ollama" || id == "lmstudio" {
		return false
	}
	settings := table(table(config, "model_providers"), id)
	return targetutil.Truthy(field(settings, "base_url")) &&
		fieldOr(settings, "wire_api", "responses") == "responses" &&
		!targetutil.Truthy(field(settings, "requires_openai_auth"))
}

// --- switch state (no credentials; providers stay in config.toml) ---

func defaultSwitchState() *jsonobj.Object {
	saved := &jsonobj.Object{}
	saved.Set("version", 1)
	account := &jsonobj.Object{}
	account.Set("model_provider", modeOpenAI)
	saved.Set(modeOpenAI, account)
	saved.Set(modeGateway, nil)
	return saved
}

// loadSwitchState reads gateway-switch-state.json; a missing file is the
// default state with OpenAI's defaults and no gateway.
func loadSwitchState(s fsx.Snapshot) (*jsonobj.Object, error) {
	if !s.Exists {
		return defaultSwitchState(), nil
	}
	saved, err := jsonobj.DecodeObject(s.Data)
	if err != nil || !jsonobj.Equal(field(saved, "version"), 1) {
		return nil, targetutil.Fail(msgBrokenState)
	}
	for _, mode := range []string{modeOpenAI, modeGateway} {
		raw, present := saved.Get(mode)
		if !present {
			return nil, targetutil.Fail(msgBrokenState)
		}
		if mode == modeGateway && raw == nil {
			continue
		}
		if !validModeSnapshot(mode, object(raw)) {
			return nil, targetutil.Fail(msgBrokenState)
		}
	}
	return saved, nil
}

func validModeSnapshot(mode string, snapshot *jsonobj.Object) bool {
	if snapshot == nil {
		return false
	}
	for _, k := range snapshot.Keys() {
		v, _ := snapshot.Get(k)
		switch {
		case !slices.Contains(modeKeys, k):
			return false
		case slices.Contains(contextKeys, k):
			if n, ok := v.(json.Number); !ok || !reIntLiteral.MatchString(n.String()) {
				return false
			}
		default:
			s, ok := v.(string)
			if !ok || strings.TrimSpace(s) == "" {
				return false
			}
		}
	}
	provider, _ := fieldOr(snapshot, "model_provider", modeOpenAI).(string)
	if mode == modeOpenAI {
		return provider == modeOpenAI
	}
	return !reservedProvider(provider) && reProviderID.MatchString(provider)
}

// rememberMode stores the active mode's current settings in saved and
// returns it ("" when the active provider is neither).
func rememberMode(saved, state *jsonobj.Object) string {
	config := object(field(state, "config"))
	raw := field(config, "model_provider")
	if !targetutil.Truthy(raw) {
		raw = modeOpenAI
	}
	provider, ok := raw.(string)
	if !ok {
		return ""
	}
	if provider == modeOpenAI {
		saved.Set(modeOpenAI, modeSettings(state))
		return modeOpenAI
	}
	if isGatewayProvider(config, provider) {
		snapshot := modeSettings(state)
		snapshot.Set("model_provider", provider)
		saved.Set(modeGateway, snapshot)
		return modeGateway
	}
	return ""
}

func encodeSwitchState(saved *jsonobj.Object) ([]byte, error) {
	return jsonobj.Encode(sortedJSON(saved))
}

// --- provider rules ---

type origin struct {
	scheme, host string
	port         int
}

// originOf is the reference's (scheme, hostname, port) of a URL; ok is
// false where urlsplit would fail.
func originOf(raw string) (origin, bool) {
	u, err := url.Parse(raw)
	if err != nil {
		return origin{}, false
	}
	o := origin{scheme: strings.ToLower(u.Scheme), host: strings.ToLower(u.Hostname())}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n > 65535 {
			return origin{}, false
		}
		o.port = n
	}
	if o.port == 0 {
		o.port = 80
		if o.scheme == "https" {
			o.port = 443
		}
	}
	return o, true
}

// gatewayProvider builds the provider entry: existing options stay in
// their order, competing authentication goes, and after an origin change
// no old header or query value (possibly credentials) is kept.
func gatewayProvider(existing *jsonobj.Object, base, token string) *jsonobj.Object {
	provider := &jsonobj.Object{}
	if existing != nil {
		for _, k := range existing.Keys() {
			if v, _ := existing.Get(k); v != nil {
				provider.Set(k, jsonobj.DeepCopy(v))
			}
		}
	}
	oldOrigin, okOld := originOf(str(field(provider, "base_url")))
	newOrigin, okNew := originOf(base)
	if okOld != okNew || oldOrigin != newOrigin {
		for _, k := range []string{"query_params", "http_headers", "env_http_headers"} {
			provider.Delete(k)
		}
	}
	for _, k := range []string{"env_key", "env_key_instructions", "auth", "gateway_oauth"} {
		provider.Delete(k)
	}
	for _, k := range []string{"http_headers", "env_http_headers"} {
		headers := object(field(provider, k))
		if headers == nil {
			continue
		}
		kept := &jsonobj.Object{}
		for _, name := range headers.Keys() {
			switch strings.ToLower(name) {
			case "authorization", "x-api-key", "api-key":
			default:
				v, _ := headers.Get(name)
				kept.Set(name, v)
			}
		}
		provider.Set(k, kept)
	}
	provider.Set("name", gwurl.CodexProviderName(base))
	provider.Set("base_url", base)
	provider.Set("experimental_bearer_token", token)
	provider.Set("wire_api", "responses")
	provider.Set("requires_openai_auth", false)
	return provider
}

// chooseProvider picks the provider ID: an explicit one, else the active
// gateway, else the domain name (with a free _N suffix when that ID is
// taken by another address).
func chooseProvider(config *jsonobj.Object, requested, base string) (string, error) {
	providers := object(field(config, "model_providers"))
	if providers == nil {
		providers = &jsonobj.Object{}
	}
	current, _ := field(config, "model_provider").(string)
	active := table(providers, current)
	var chosen string
	switch {
	case requested != "":
		chosen = requested
	case current != "" && !reservedProvider(current) && reProviderID.MatchString(current) &&
		targetutil.Truthy(field(active, "base_url")) && fieldOr(active, "wire_api", "responses") == "responses":
		chosen = current
	default:
		stem := gwurl.CodexProviderName(base)
		chosen = stem
		for suffix := 2; ; suffix++ {
			v, taken := providers.Get(chosen)
			if !taken {
				break
			}
			existing := object(v)
			if strings.TrimRight(str(field(existing, "base_url")), "/") == strings.TrimRight(base, "/") &&
				fieldOr(existing, "wire_api", "responses") == "responses" {
				break
			}
			chosen = fmt.Sprintf("%s_%d", stem, suffix)
		}
	}
	if !reProviderID.MatchString(chosen) || reservedProvider(chosen) {
		return "", targetutil.Fail(msgProviderID)
	}
	return chosen, nil
}

func validToken(token string) bool {
	return token != "" && !strings.ContainsFunc(token, func(r rune) bool { return unicode.IsSpace(r) || r < 32 })
}

// --- staging home and installation ---

// stage is a private temporary CODEX_HOME in which Codex reads and edits
// a copy of config.toml.
type stage struct {
	dir string
	env []string
}

// removeAll removes a staging home; tests replace it to make removal fail.
var removeAll = os.RemoveAll

// newStage creates an empty private staging home. The returned cleanup
// removes it and reports a directory it could not remove: once
// copyConfig ran, that directory holds a copy of config.toml with the
// token, so the caller must warn about it.
func newStage(prefix string) (*stage, func() error, error) {
	dir, err := os.MkdirTemp("", prefix)
	if err != nil {
		return nil, func() error { return nil }, err
	}
	cleanup := func() error {
		if err := removeAll(dir); err != nil {
			return targetutil.Fail(fmt.Sprintf(msgStageLeftover, dir))
		}
		return nil
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err == nil {
		err = fsx.SecurePath(resolved, true)
	}
	if err != nil {
		// Nothing was copied yet; a leftover holds no configuration.
		_ = cleanup()
		return nil, func() error { return nil }, err
	}
	return &stage{dir: resolved, env: codexEnv(resolved)}, cleanup, nil
}

// closeStage runs cleanup and adds its leftover warning to *warnings.
func closeStage(cleanup func() error, warnings *[]string) {
	if err := cleanup(); err != nil {
		*warnings = append(*warnings, err.Error())
	}
}

// copyConfig copies config.toml (empty when absent) into the stage.
func (s *stage) copyConfig(config fsx.Snapshot) error {
	return fsx.WritePrivate(s.path(configFile), config.Data)
}

func (s *stage) path(name string) string { return filepath.Join(s.dir, name) }

// writeJSON stores v privately in the stage and returns its path.
func (s *stage) writeJSON(name string, v any) (string, error) {
	data, err := jsonobj.Encode(v)
	if err != nil {
		return "", err
	}
	p := s.path(name)
	return p, fsx.WritePrivate(p, data)
}

func (s *stage) readConfig(ctx context.Context, binary, bootstrap string, layers bool) (*jsonobj.Object, error) {
	return appServer(ctx, binary, bootstrap, "config/read", map[string]any{"includeLayers": layers}, appServerTimeout, s.env)
}

type edit struct {
	key   string
	value any
}

// writeConfig lets Codex apply the edits to the staged config.toml and
// returns the configuration it reads afterwards.
func (s *stage) writeConfig(ctx context.Context, binary, bootstrap string, state *jsonobj.Object, edits []edit) (*jsonobj.Object, error) {
	list := make([]any, 0, len(edits))
	for _, e := range edits {
		list = append(list, map[string]any{"keyPath": e.key, "value": e.value, "mergeStrategy": "replace"})
	}
	result, err := appServer(ctx, binary, bootstrap, "config/batchWrite", map[string]any{
		"edits": list, "filePath": s.path(configFile), "expectedVersion": field(userLayer(state), "version"),
	}, appServerTimeout, s.env)
	if err != nil {
		return nil, err
	}
	overridden := object(field(result, "overriddenMetadata"))
	layerName := object(field(object(field(overridden, "overridingLayer")), "name"))
	bootstrapOverride := field(result, "status") == "okOverridden" &&
		field(layerName, "type") == "sessionFlags" && field(overridden, "effectiveValue") == bootstrap
	if field(result, "status") != "ok" && !bootstrapOverride {
		return nil, targetutil.Fail(msgNotAccepted)
	}
	return s.readConfig(ctx, binary, bootstrap, true)
}

// install writes the changes in order (catalog, switch state, config) after
// checking that no file changed since it was read, with a private backup
// under CODEX_HOME/backups/gateway-setup-….
func install(home string, changes []fsx.Change, dryRun bool, now func() time.Time) (fsx.ApplyResult, error) {
	for _, c := range changes {
		if err := c.Expected.Check(); err != nil {
			return fsx.ApplyResult{}, installErr(err)
		}
	}
	res, err := fsx.Apply(changes, fsx.ApplyOptions{
		BackupRoot: filepath.Join(home, "backups"), Prefix: backupPrefix, StateName: restoreInfoFile,
		DryRun: dryRun, Now: now, BeforeWrite: beforeInstallWrite,
	})
	return res, installErr(err)
}

func installErr(err error) error {
	if errors.Is(err, fsx.ErrConcurrentEdit) {
		return targetutil.Fail(msgChanged)
	}
	return err
}

// redact hides the token in a message (the reference's [VERBORGEN]).
func redact(err error, token string) error {
	if err == nil || token == "" || !strings.Contains(err.Error(), token) {
		return err
	}
	return &targetutil.WrappedError{Msg: strings.ReplaceAll(err.Error(), token, redacted), Err: err}
}

func finalErr(err error, token string) error {
	return redact(targetutil.Translate(err, msgPermission, msgFileFailed), token)
}

// --- setup (port of run_setup) ---

type setupRun struct {
	env        target.Env
	opts       target.Options
	binary     string
	home       string
	base       string
	token      string
	providerID string
	model      string
}

type setupOutcome struct {
	provider, model string
	visible         int
	applied         fsx.ApplyResult
	notices         []string
	// leftover holds the warning for a staging home that could not be
	// removed; it is set on success and on failure.
	leftover []string
}

func runSetup(ctx context.Context, r setupRun) (out setupOutcome, err error) {
	configPath, catalogPath, switchPath := filepath.Join(r.home, configFile),
		filepath.Join(r.home, catalogFile), filepath.Join(r.home, switchStateFile)
	catalogSnap, err := targetutil.Snapshot(catalogPath)
	if err != nil {
		return setupOutcome{}, err
	}
	switchSnap, err := targetutil.Snapshot(switchPath)
	if err != nil {
		return setupOutcome{}, err
	}
	configSnap, err := targetutil.Snapshot(configPath)
	if err != nil {
		return setupOutcome{}, err
	}
	saved, err := loadSwitchState(switchSnap)
	if err != nil {
		return setupOutcome{}, err
	}
	previous := newEmptyCatalog()
	if len(catalogSnap.Data) > 0 {
		if previous, err = decodeCatalog(catalogSnap.Data); err != nil {
			return setupOutcome{}, err
		}
	}
	st, cleanup, err := newStage("codex-gateway-setup-")
	if err != nil {
		return setupOutcome{}, err
	}
	defer closeStage(cleanup, &out.leftover)
	// Bundled metadata first, in the still empty stage: the copied config
	// may name a catalog that does not exist yet on a new installation.
	bundled, err := BundledCatalog(ctx, r.binary, st.env)
	if err != nil {
		return setupOutcome{}, err
	}
	if err := st.copyConfig(configSnap); err != nil {
		return setupOutcome{}, err
	}
	bootstrap, err := st.writeJSON("bootstrap-models.json", bundled)
	if err != nil {
		return setupOutcome{}, err
	}
	state, err := st.readConfig(ctx, r.binary, bootstrap, true)
	if err != nil {
		return setupOutcome{}, err
	}
	config := table(state, "config")
	outgoing := rememberMode(saved, state)
	priorGateway := object(field(saved, modeGateway))
	selection := jsonobj.DeepCopy(config).(*jsonobj.Object)
	if outgoing == modeOpenAI && priorGateway != nil {
		selection.Set("model_provider", field(priorGateway, "model_provider"))
	}
	providerID, err := chooseProvider(selection, r.providerID, r.base)
	if err != nil {
		return setupOutcome{}, err
	}
	provider := gatewayProvider(object(field(table(config, "model_providers"), providerID)), r.base, r.token)
	rows, err := FetchModels(ctx, plain(provider).(map[string]any), r.opts.Timeout)
	if err != nil {
		return setupOutcome{}, err
	}
	catalog, notices, err := BuildCatalog(rows, bundled, previous, providerID)
	if err != nil {
		return setupOutcome{}, err
	}
	visible, byID := selectableModels(catalog)
	if priorGateway == nil {
		priorGateway = &jsonobj.Object{}
	}
	preferred := config
	if outgoing == modeOpenAI {
		preferred = priorGateway
	}
	selected := r.model
	if pm, ok := field(preferred, "model").(string); selected == "" && ok && byID[pm] != nil {
		selected = pm
	}
	if selected == "" {
		selected = defaultModel(visible, byID)
	}
	chosen := byID[selected]
	if chosen == nil {
		return setupOutcome{}, targetutil.Fail(msgModelMissing)
	}
	encoded, err := jsonobj.Encode(catalog)
	if err != nil {
		return setupOutcome{}, err
	}
	candidate := st.path("validated-models.json")
	if err := fsx.WritePrivate(candidate, encoded); err != nil {
		return setupOutcome{}, err
	}
	if err := ValidateCatalog(ctx, r.binary, candidate, st.env); err != nil {
		return setupOutcome{}, err
	}
	effort := field(preferred, "model_reasoning_effort")
	if s, ok := effort.(string); !ok || !supportsEffort(chosen, s) {
		effort = field(chosen, "default_reasoning_level")
	}
	edits := []edit{
		{"model_providers." + providerID, provider},
		{"model_provider", providerID},
		{"model", selected},
		{"model_catalog_json", catalogPath},
		{"model_reasoning_effort", effort},
	}
	if outgoing == modeOpenAI {
		for _, k := range []string{"review_model", "model_context_window", "model_auto_compact_token_limit"} {
			edits = append(edits, edit{k, field(priorGateway, k)})
		}
	}
	verification, err := st.writeConfig(ctx, r.binary, candidate, state, edits)
	if err != nil {
		return setupOutcome{}, err
	}
	if !setupVerified(verification, providerID, provider, catalogPath, edits) {
		return setupOutcome{}, targetutil.Fail(msgSetupBlocked)
	}
	saved.Set(modeGateway, modeSettings(verification))
	candidateConfig, err := os.ReadFile(st.path(configFile))
	if err != nil {
		return setupOutcome{}, err
	}
	stateData, err := encodeSwitchState(saved)
	if err != nil {
		return setupOutcome{}, err
	}
	applied, err := install(r.home, []fsx.Change{
		{Expected: catalogSnap, Data: encoded},
		{Expected: switchSnap, Data: stateData},
		{Expected: configSnap, Data: candidateConfig},
	}, r.opts.DryRun, r.env.Now)
	if err != nil {
		return setupOutcome{}, err
	}
	return setupOutcome{provider: providerID, model: selected, visible: len(visible), applied: applied, notices: notices}, nil
}

func newEmptyCatalog() *jsonobj.Object {
	c := &jsonobj.Object{}
	c.Set("models", []any{})
	return c
}

// decodeCatalog parses an existing catalog, which must be an object with a
// models array.
func decodeCatalog(data []byte) (*jsonobj.Object, error) {
	v, err := jsonobj.Decode(data)
	if err != nil {
		return nil, err
	}
	catalog := object(v)
	if _, ok := field(catalog, "models").([]any); !ok {
		return nil, targetutil.Fail(msgNoModels)
	}
	return catalog, nil
}

// selectableModels lists the catalog's selectable models in catalog order.
func selectableModels(catalog *jsonobj.Object) ([]*jsonobj.Object, map[string]*jsonobj.Object) {
	var visible []*jsonobj.Object
	byID := map[string]*jsonobj.Object{}
	for _, m := range list(field(catalog, "models")) {
		model := object(m)
		if field(model, "visibility") != "list" {
			continue
		}
		visible = append(visible, model)
		byID[str(field(model, "slug"))] = model
	}
	return visible, byID
}

// defaultModel prefers qwen3.8-best-loaded, else the model with the lowest
// (priority, slug).
func defaultModel(visible []*jsonobj.Object, byID map[string]*jsonobj.Object) string {
	if byID[preferredModel] != nil {
		return preferredModel
	}
	best, bestPriority := "", (*big.Int)(nil)
	for _, m := range visible {
		slug := str(field(m, "slug"))
		p := big.NewInt(999)
		if v, present := m.Get("priority"); present {
			p = pyIntPriority(v)
		}
		if bestPriority == nil || p.Cmp(bestPriority) < 0 || p.Cmp(bestPriority) == 0 && slug < best {
			best, bestPriority = slug, p
		}
	}
	return best
}

func supportsEffort(model *jsonobj.Object, effort string) bool {
	for _, level := range list(field(model, "supported_reasoning_levels")) {
		if field(object(level), "effort") == effort {
			return true
		}
	}
	return false
}

// setupVerified checks that Codex now effectively uses exactly what setup
// wrote: no profile, managed layer or remaining helper overrides it.
func setupVerified(state *jsonobj.Object, providerID string, provider *jsonobj.Object, catalogPath string, edits []edit) bool {
	verified := table(state, "config")
	written := userConfig(state)
	actual := table(table(verified, "model_providers"), providerID)
	if field(verified, "model_provider") != providerID {
		return false
	}
	for _, e := range edits {
		switch e.key {
		case "model", "model_reasoning_effort", "review_model", "model_context_window", "model_auto_compact_token_limit":
			if !jsonobj.Equal(field(verified, e.key), e.value) {
				return false
			}
		}
	}
	for _, k := range provider.Keys() {
		v, _ := provider.Get(k)
		if !jsonobj.Equal(field(actual, k), v) {
			return false
		}
	}
	for _, k := range []string{"env_key", "auth", "gateway_oauth"} {
		if targetutil.Truthy(field(actual, k)) {
			return false
		}
	}
	return jsonobj.Equal(field(table(written, "model_providers"), providerID), provider) &&
		field(written, "model_catalog_json") == catalogPath && unmaskedCatalog(state) == catalogPath
}

// --- switching (port of switch_gateway) ---

type switchOutcome struct {
	applied  fsx.ApplyResult
	warnings []string
	leftover []string // see setupOutcome.leftover
}

func switchGateway(ctx context.Context, env target.Env, binary, home string, on, dryRun bool) (out switchOutcome, err error) {
	configPath, switchPath := filepath.Join(home, configFile), filepath.Join(home, switchStateFile)
	switchSnap, err := targetutil.Snapshot(switchPath)
	if err != nil {
		return switchOutcome{}, err
	}
	configSnap, err := targetutil.Snapshot(configPath)
	if err != nil {
		return switchOutcome{}, err
	}
	saved, err := loadSwitchState(switchSnap)
	if err != nil {
		return switchOutcome{}, err
	}
	var warnings []string
	st, cleanup, err := newStage("codex-gateway-switch-")
	if err != nil {
		return switchOutcome{}, err
	}
	defer closeStage(cleanup, &out.leftover)
	// Bundled metadata first, in the still empty stage, as in setup.
	bundled, err := BundledCatalog(ctx, binary, st.env)
	if err != nil {
		return switchOutcome{}, err
	}
	if err := st.copyConfig(configSnap); err != nil {
		return switchOutcome{}, err
	}
	bootstrap, err := st.writeJSON("models.json", bundled)
	if err != nil {
		return switchOutcome{}, err
	}
	state, err := st.readConfig(ctx, binary, bootstrap, true)
	if err != nil {
		return switchOutcome{}, err
	}
	outgoing := rememberMode(saved, state)
	if outgoing == "" {
		return switchOutcome{}, targetutil.Fail(msgNoActive)
	}
	mode := modeOpenAI
	if on {
		mode = modeGateway
	}
	wanted := object(field(saved, mode))
	if wanted == nil {
		return switchOutcome{}, targetutil.Fail(msgNoGateway)
	}
	if !switchSnap.Exists && outgoing == modeGateway && !on {
		warnings = append(warnings, msgNoAccountMode)
	}
	provider := str(fieldOr(wanted, "model_provider", modeOpenAI))
	if on {
		configured := table(table(table(state, "config"), "model_providers"), provider)
		if !targetutil.Truthy(field(configured, "base_url")) || targetutil.Truthy(field(configured, "requires_openai_auth")) {
			return switchOutcome{}, targetutil.Fail(msgProviderGone)
		}
	}
	// Only the target mode's catalog must load: switching off also repairs
	// an active gateway whose catalog was removed or broke.
	if catalog := str(field(wanted, "model_catalog_json")); catalog != "" {
		catalog = targetutil.ExpandUser(env, catalog)
		if !filepath.IsAbs(catalog) {
			catalog = filepath.Join(home, catalog)
		}
		if err := ValidateCatalog(ctx, binary, catalog, st.env); err != nil {
			return switchOutcome{}, err
		}
	}
	edits := make([]edit, 0, len(modeKeys))
	for _, k := range modeKeys {
		edits = append(edits, edit{k, field(wanted, k)})
	}
	verification, err := st.writeConfig(ctx, binary, bootstrap, state, edits)
	if err != nil {
		return switchOutcome{}, err
	}
	if !switchVerified(verification, wanted, provider) {
		return switchOutcome{}, targetutil.Fail(msgSwitchBlocked)
	}
	candidateConfig, err := os.ReadFile(st.path(configFile))
	if err != nil {
		return switchOutcome{}, err
	}
	stateData, err := encodeSwitchState(saved)
	if err != nil {
		return switchOutcome{}, err
	}
	// No credential is duplicated in the switch state; providers stay in TOML.
	applied, err := install(home, []fsx.Change{
		{Expected: switchSnap, Data: stateData},
		{Expected: configSnap, Data: candidateConfig},
	}, dryRun, env.Now)
	if err != nil {
		return switchOutcome{}, err
	}
	return switchOutcome{applied: applied, warnings: warnings}, nil
}

func switchVerified(state, wanted *jsonobj.Object, provider string) bool {
	verified := table(state, "config")
	if !jsonobj.Equal(modeSettings(state), wanted) || !jsonobj.Equal(unmaskedCatalog(state), field(wanted, "model_catalog_json")) {
		return false
	}
	active := field(verified, "model_provider")
	if !targetutil.Truthy(active) {
		active = modeOpenAI
	}
	if active != provider {
		return false
	}
	for _, k := range modeKeys {
		if k != "model_provider" && k != "model_catalog_json" && !jsonobj.Equal(field(verified, k), field(wanted, k)) {
			return false
		}
	}
	return true
}

// --- catalog update (port of update_gateway_catalog + updater main) ---

type updateOutcome struct {
	applied  fsx.ApplyResult
	lines    []string
	notices  []string
	leftover []string // see setupOutcome.leftover
}

func updateCatalog(ctx context.Context, binary, home, explicit, output string, o target.Options) (out updateOutcome, err error) {
	if fi, err := os.Stat(home); err != nil || !fi.IsDir() {
		return updateOutcome{}, targetutil.Fail(msgNoHome)
	}
	fallback := ""
	if explicit == "" {
		switchSnap, err := targetutil.Snapshot(filepath.Join(home, switchStateFile))
		if err != nil {
			return updateOutcome{}, err
		}
		saved, err := loadSwitchState(switchSnap)
		if err != nil {
			return updateOutcome{}, err
		}
		fallback = str(field(object(field(saved, modeGateway)), "model_provider"))
	}
	// Codex's read-only commands may create logs and databases: they run
	// in a private staging home, so even a dry run leaves CODEX_HOME as is.
	configSnap, err := targetutil.Snapshot(filepath.Join(home, configFile))
	if err != nil {
		return updateOutcome{}, err
	}
	st, cleanup, err := newStage("codex-gateway-update-")
	if err != nil {
		return updateOutcome{}, err
	}
	defer closeStage(cleanup, &out.leftover)
	// The reference stages config.toml before the bundled read here.
	if err := st.copyConfig(configSnap); err != nil {
		return updateOutcome{}, err
	}
	bundled, err := BundledCatalog(ctx, binary, st.env)
	if err != nil {
		return updateOutcome{}, err
	}
	bootstrap, err := st.writeJSON("models.json", bundled)
	if err != nil {
		return updateOutcome{}, err
	}
	state, err := st.readConfig(ctx, binary, bootstrap, false)
	if err != nil {
		return updateOutcome{}, err
	}
	config := table(state, "config")
	name := any(explicit)
	if explicit == "" {
		// In account mode the saved gateway is updated; an active custom
		// provider still takes precedence.
		name = field(config, "model_provider")
		if (name == nil || name == modeOpenAI) && fallback != "" {
			name = fallback
		}
	}
	providerName, _ := name.(string)
	if strings.TrimSpace(providerName) == "" {
		return updateOutcome{}, targetutil.Fail(msgNoProvider)
	}
	raw := field(table(config, "model_providers"), providerName)
	provider := object(raw)
	if !targetutil.Truthy(raw) || provider == nil {
		return updateOutcome{}, targetutil.Fail("Provider nicht gefunden: " + providerName)
	}
	outputSnap, err := fsx.Read(output)
	if err != nil {
		return updateOutcome{}, err
	}
	previous := newEmptyCatalog()
	if outputSnap.Exists {
		if previous, err = decodeCatalog(outputSnap.Data); err != nil {
			return updateOutcome{}, err
		}
	}
	rows, err := FetchModels(ctx, plain(provider).(map[string]any), o.Timeout)
	if err != nil {
		return updateOutcome{}, err
	}
	catalog, notices, err := BuildCatalog(rows, bundled, previous, providerName)
	if err != nil {
		return updateOutcome{}, err
	}
	applied, err := InstallCatalog(ctx, catalog, output, binary, outputSnap, o.DryRun, st.env)
	if err != nil {
		return updateOutcome{}, err
	}
	return updateOutcome{applied: applied, lines: updateSummary(catalog, previous, o.DryRun), notices: notices}, nil
}

// updateSummary is the updater's report: counts, image input and context
// changes.
func updateSummary(catalog, previous *jsonobj.Object, dryRun bool) []string {
	all := list(field(catalog, "models"))
	visible, _ := selectableModels(catalog)
	prior := map[string]*jsonobj.Object{}
	for _, m := range list(field(previous, "models")) {
		if model := object(m); model != nil {
			prior[str(field(model, "slug"))] = model
		}
	}
	label := "Katalog geprüft"
	if dryRun {
		label = "Vorschau geprüft"
	}
	lines := []string{fmt.Sprintf("%s: %d sichtbare Modelle, %d ausgeblendete Einträge.", label, len(visible), len(all)-len(visible))}
	withImages, priorImages := map[string]bool{}, map[string]bool{}
	for _, m := range visible {
		if slices.Contains(list(field(m, "input_modalities")), any("image")) {
			withImages[str(field(m, "slug"))] = true
		}
	}
	for slug, m := range prior {
		if field(m, "visibility") == "list" && slices.Contains(list(field(m, "input_modalities")), any("image")) {
			priorImages[slug] = true
		}
	}
	added, removed := 0, 0
	for s := range withImages {
		if !priorImages[s] {
			added++
		}
	}
	for s := range priorImages {
		if !withImages[s] {
			removed++
		}
	}
	lines = append(lines, fmt.Sprintf("Bildeingabe: %d Modelle (neu: %d, entfernt: %d).", len(withImages), added, removed))
	for _, m := range visible {
		before := field(prior[str(field(m, "slug"))], "context_window")
		after := field(m, "context_window")
		if !jsonobj.Equal(before, after) {
			shown := "neu"
			if targetutil.Truthy(before) {
				shown = pyStr(before)
			}
			lines = append(lines, fmt.Sprintf("  Kontext %s: %s -> %s", pyStr(field(m, "display_name")), shown, pyStr(after)))
		}
	}
	return lines
}

// pyStr formats a JSON scalar like Python's %s.
func pyStr(v any) string {
	switch t := v.(type) {
	case nil:
		return "None"
	case string:
		return t
	case bool:
		if t {
			return "True"
		}
		return "False"
	}
	return fmt.Sprint(v)
}
