// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"op-ai-gateway-connect/internal/fsx"
	"op-ai-gateway-connect/internal/gatewayapi"
	"op-ai-gateway-connect/internal/gwurl"
	"op-ai-gateway-connect/internal/jsonobj"
	"op-ai-gateway-connect/internal/targetutil"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"golang.org/x/text/cases"
)

// Port of CX/update_model_catalog.py:267-530: fetch /models, merge it with
// Codex's bundled catalog and the previous local catalog, validate the
// result with Codex itself and install it with a backup.

// reasoningLevels are the gateway's canonical reasoning levels in rank
// order, each with its Codex effort name and generic description.
var reasoningLevels = []struct{ name, effort, description string }{
	{"off", "none", "Kein Reasoning; direkte Antwort"},
	{"minimal", "minimal", "Minimaler Reasoning-Aufwand"},
	{"low", "low", "Weniger Reasoning-Aufwand"},
	{"medium", "medium", "Mittlerer Reasoning-Aufwand"},
	{"high", "high", "Hoher Reasoning-Aufwand"},
	{"xhigh", "xhigh", "Sehr hoher Reasoning-Aufwand"},
	{"max", "max", "Maximaler Reasoning-Aufwand"},
}

// highRank is the rank of "high", the floor of the fallback default.
const highRank = 4

// capabilityLabels lists the reported capabilities in tooltip order.
var capabilityLabels = [][2]string{
	{"vision", "Bildeingabe"},
	{"image", "Bildgenerierung"},
	{"image_edit", "Bildbearbeitung"},
	{"trained_for_tool_use", "Tool-Nutzung"},
}

const (
	fallbackContext = 32768
	localIntro      = "You are Codex, a coding agent. You and the user share one workspace; " +
		"help the user complete their requested work."
)

// FetchModels GETs <base_url>/models with the provider's credentials,
// query parameters and headers. gatewayapi.ErrUnauthorized is returned
// unchanged for HTTP 401/403.
func FetchModels(ctx context.Context, provider map[string]any, timeout time.Duration) ([]gatewayapi.Row, error) {
	endpoint, err := modelsURL(provider)
	if err != nil {
		return nil, err
	}
	header, err := providerHeaders(provider)
	if err != nil {
		return nil, err
	}
	token, err := providerToken(provider)
	if err != nil {
		return nil, err
	}
	scheme := gatewayapi.None
	if token != "" {
		scheme = gatewayapi.Bearer
	}
	client := gatewayapi.New(token, scheme, timeout)
	client.Flavor = gatewayapi.FlavorOpenAI
	client.Header = header
	rows, err := client.Rows(ctx, endpoint)
	var status *gatewayapi.StatusError
	if errors.As(err, &status) {
		return nil, &targetutil.WrappedError{Msg: fmt.Sprintf("GET /models fehlgeschlagen: HTTP %d.", status.Code), Err: err}
	}
	return rows, err
}

// modelsURL appends /models to base_url and merges the provider's
// query_params after the URL's own query, like the reference's urlencode.
func modelsURL(provider map[string]any) (string, error) {
	base, _ := provider["base_url"].(string)
	if base == "" {
		return "", targetutil.Fail("Beim Provider fehlt base_url.")
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return "", targetutil.Fail("base_url muss eine HTTP(S)-Adresse ohne eingebettete Zugangsdaten sein.")
	}
	if u.Scheme == "http" && !gwurl.IsLoopback(u.Hostname()) {
		return "", targetutil.Fail("HTTP ist nur für localhost oder eine Loopback-IP erlaubt.")
	}
	pairs := parseQuery(u.RawQuery)
	extra, err := stringMap(provider, "query_params")
	if err != nil {
		return "", err
	}
	for _, k := range sortedKeys(extra) {
		pairs = append(pairs, [2]string{k, extra[k]})
	}
	encoded := make([]string, 0, len(pairs))
	for _, p := range pairs {
		encoded = append(encoded, url.QueryEscape(p[0])+"="+url.QueryEscape(p[1]))
	}
	endpoint := u.Scheme + "://" + u.Host + strings.TrimRight(u.EscapedPath(), "/") + "/models"
	if len(encoded) > 0 {
		endpoint += "?" + strings.Join(encoded, "&")
	}
	return endpoint, nil
}

// parseQuery mirrors urllib.parse.parse_qsl(keep_blank_values=True): pairs
// in order, a name without "=" gets an empty value, '+' is a space and
// invalid percent escapes stay literal.
func parseQuery(raw string) [][2]string {
	var out [][2]string
	for part := range strings.SplitSeq(raw, "&") {
		if part == "" {
			continue
		}
		name, value, _ := strings.Cut(part, "=")
		out = append(out, [2]string{unquotePlus(name), unquotePlus(value)})
	}
	return out
}

func unquotePlus(s string) string {
	s = strings.ReplaceAll(s, "+", " ")
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]) {
			b.WriteByte(unhex(s[i+1])<<4 | unhex(s[i+2]))
			i += 2
			continue
		}
		b.WriteByte(s[i])
	}
	return strings.ToValidUTF8(b.String(), "�")
}

func isHex(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}

func unhex(c byte) byte {
	switch {
	case c <= '9':
		return c - '0'
	case c >= 'a':
		return c - 'a' + 10
	}
	return c - 'A' + 10
}

// stringMap reads provider[key] as a string-to-string table (missing or
// empty is an empty table).
func stringMap(provider map[string]any, key string) (map[string]string, error) {
	raw := provider[key]
	if !targetutil.Truthy(raw) {
		return nil, nil
	}
	table, ok := raw.(map[string]any)
	if !ok {
		return nil, targetutil.Fail(key + " muss eine Tabelle mit Zeichenketten sein.")
	}
	out := make(map[string]string, len(table))
	for k, v := range table {
		s, ok := v.(string)
		if !ok {
			return nil, targetutil.Fail(key + " muss eine Tabelle mit Zeichenketten sein.")
		}
		out[k] = s
	}
	return out, nil
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// providerHeaders collects http_headers and the resolved env_http_headers.
func providerHeaders(provider map[string]any) (http.Header, error) {
	static, err := stringMap(provider, "http_headers")
	if err != nil {
		return nil, err
	}
	fromEnv, err := stringMap(provider, "env_http_headers")
	if err != nil {
		return nil, err
	}
	header := http.Header{}
	for _, k := range sortedKeys(static) {
		header.Set(k, static[k])
	}
	for _, k := range sortedKeys(fromEnv) {
		value, ok := os.LookupEnv(fromEnv[k])
		if !ok {
			return nil, targetutil.Fail("Umgebungsvariable fehlt: " + fromEnv[k])
		}
		header.Set(k, value)
	}
	return header, nil
}

// providerToken returns the bearer token from env_key or
// experimental_bearer_token ("" for header-only providers).
func providerToken(provider map[string]any) (string, error) {
	if variable := provider["env_key"]; targetutil.Truthy(variable) {
		name, _ := variable.(string)
		token := os.Getenv(name)
		if name == "" || token == "" {
			return "", targetutil.Fail("Umgebungsvariable fehlt: " + name)
		}
		return token, nil
	}
	token, _ := provider["experimental_bearer_token"].(string)
	if token == "" && (targetutil.Truthy(provider["auth"]) || targetutil.Truthy(provider["gateway_oauth"]) ||
		targetutil.Truthy(provider["requires_openai_auth"])) {
		return "", targetutil.Fail("Diese Authentifizierung benötigt einen Credential-Helper. " +
			"Unterstützt sind env_key, experimental_bearer_token und HTTP-Header.")
	}
	return token, nil
}

var (
	reGGUF       = regexp.MustCompile(`(?i)-GGUF`)
	reDashMTP    = regexp.MustCompile(`(?i)-MTP`)
	reLoadedEnd  = regexp.MustCompile(`(?i)-loaded$`)
	reQwen       = regexp.MustCompile(`(?i)^qwen(\p{Nd}+(?:\.\p{Nd}+)?)`)
	reGPTOSS     = regexp.MustCompile(`(?i)^gpt-oss`)
	reBillions   = regexp.MustCompile(`(?i)\b(\p{Nd}+)b\b`)
	reFP8        = regexp.MustCompile(`(?i)\bfp8\b`)
	reMTPWord    = regexp.MustCompile(`(?i)\bmtp\b`)
	reBestFast   = regexp.MustCompile(`(?i)\b(?:best|fast)\b`)
	reFixEnd     = regexp.MustCompile(`(?i)-Fix$`)
	reKXL        = regexp.MustCompile(`^(Q\p{Nd}+)_K_XL$`)
	reLoadedWord = regexp.MustCompile(`(?i)\bloaded\b`)
	reGPTDigit   = regexp.MustCompile(`(?i)^gpt-\p{Nd}`)
)

// gptOSS keeps its dash in ShortName via gptOSSPlaceholder.
const (
	gptOSS            = "GPT-OSS"
	gptOSSPlaceholder = "GPT_OSS"
)

// ShortName derives a compact display name from a gateway model ID.
// preserveMTP=false reproduces the labels of older reference versions.
func ShortName(slug string, preserveMTP bool) string {
	name := slug[strings.LastIndex(slug, "/")+1:]
	base, quant, _ := strings.Cut(name, ":")
	base = reGGUF.ReplaceAllString(base, "")
	if !preserveMTP {
		base = reDashMTP.ReplaceAllString(base, "")
	}
	base = reLoadedEnd.ReplaceAllString(base, " Loaded")
	base = reQwen.ReplaceAllString(base, "Qwen ${1}")
	base = reGPTOSS.ReplaceAllString(base, gptOSS)
	base = strings.NewReplacer(gptOSS, gptOSSPlaceholder, "Flash-Next", "Flash_Next").Replace(base)
	base = strings.ReplaceAll(base, "-", " ")
	base = strings.NewReplacer(gptOSSPlaceholder, gptOSS, "Flash_Next", "Flash-Next").Replace(base)
	base = reBillions.ReplaceAllString(base, "${1}B")
	base = reFP8.ReplaceAllString(base, "FP8")
	base = reMTPWord.ReplaceAllString(base, "MTP")
	base = reBestFast.ReplaceAllStringFunc(base, func(w string) string {
		return strings.ToUpper(w[:1]) + strings.ToLower(w[1:])
	})
	if quant != "" {
		quant = reFixEnd.ReplaceAllString(quant, "")
		quant = strings.TrimPrefix(quant, "UD-")
		quant = reKXL.ReplaceAllString(quant, "${1}")
		base += " " + strings.ReplaceAll(quant, "_T", "-T")
	}
	return base
}

// models is an insertion-ordered slug -> model table (a Python dict).
type models struct {
	order []string
	bySlg map[string]*jsonobj.Object
}

func (m *models) set(slug string, model *jsonobj.Object) {
	if m.bySlg == nil {
		m.bySlg = map[string]*jsonobj.Object{}
	}
	if _, ok := m.bySlg[slug]; !ok {
		m.order = append(m.order, slug)
	}
	m.bySlg[slug] = model
}

func (m *models) get(slug string) (*jsonobj.Object, bool) {
	v, ok := m.bySlg[slug]
	return v, ok
}

// modelTable indexes a catalog's models array by slug; bad is the error
// for a malformed array or entry.
func modelTable(list []any, bad error) (*models, error) {
	table := &models{}
	for _, item := range list {
		model, ok := item.(*jsonobj.Object)
		if !ok {
			return nil, bad
		}
		slug, ok := targetutil.Get(model, "slug").(string)
		if !ok {
			return nil, bad
		}
		table.set(slug, model)
	}
	return table, nil
}

// remoteModel is one validated /models row.
type remoteModel struct {
	slug         string
	context      int64 // 0: not reported
	capabilities map[string]any
	reasoning    *remoteReasoning // nil: no levels reported
}

// remoteReasoning are a model's reasoning levels from /models: known
// canonical names in rank order and a default among them.
type remoteReasoning struct {
	levels []string
	def    string
}

func validateRows(rows []gatewayapi.Row) ([]remoteModel, error) {
	if len(rows) == 0 {
		return nil, targetutil.Fail("/models ist leer; der vorhandene Katalog bleibt erhalten.")
	}
	seen := map[string]bool{}
	out := make([]remoteModel, 0, len(rows))
	for _, row := range rows {
		m, err := validateRow(row, seen)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// validateRow validates one /models row; seen collects the slugs so far.
func validateRow(row gatewayapi.Row, seen map[string]bool) (remoteModel, error) {
	if row == nil {
		return remoteModel{}, targetutil.Fail("Ungültiger Eintrag in /models.")
	}
	slug, ok := row["id"].(string)
	if !ok || strings.TrimSpace(slug) == "" || strings.ContainsFunc(slug, func(r rune) bool { return r < 32 }) {
		return remoteModel{}, targetutil.Fail("Modell-ID fehlt oder ist ungültig.")
	}
	if seen[slug] {
		return remoteModel{}, targetutil.Fail("Doppelte Modell-ID: " + slug)
	}
	seen[slug] = true
	m := remoteModel{slug: slug}
	if v := row["context_length"]; v != nil {
		n, ok := gatewayapi.Int(row, "context_length")
		if !ok {
			return remoteModel{}, targetutil.Fail("Ungültige context_length für " + slug)
		}
		m.context = n
	}
	if v := row["capabilities"]; v != nil {
		caps, err := validCapabilities(v, slug)
		if err != nil {
			return remoteModel{}, err
		}
		m.capabilities = caps
	}
	if v := row["reasoning"]; v != nil {
		reasoning, err := validReasoning(v, slug)
		if err != nil {
			return remoteModel{}, err
		}
		m.reasoning = reasoning
	}
	return m, nil
}

// validReasoning requires an object with a string array "levels" and an
// optional string "default". Unknown level names are dropped and the rest
// put in rank order; nil means no known level remains. A default that is
// not offered becomes the first level from "high" up, else the last level.
func validReasoning(v any, slug string) (*remoteReasoning, error) {
	reasoning, ok := v.(map[string]any)
	if !ok {
		return nil, targetutil.Fail("reasoning muss ein Objekt sein: " + slug)
	}
	list, ok := reasoning["levels"].([]any)
	if !ok {
		return nil, targetutil.Fail("reasoning.levels muss eine Liste von Zeichenketten sein: " + slug)
	}
	offered := map[string]bool{}
	for _, item := range list {
		name, ok := item.(string)
		if !ok {
			return nil, targetutil.Fail("reasoning.levels muss eine Liste von Zeichenketten sein: " + slug)
		}
		offered[name] = true
	}
	def, ok := reasoning["default"].(string)
	if raw := reasoning["default"]; raw != nil && !ok {
		return nil, targetutil.Fail("reasoning.default muss eine Zeichenkette sein: " + slug)
	}
	out := &remoteReasoning{}
	fallback := ""
	for rank, level := range reasoningLevels {
		if !offered[level.name] {
			continue
		}
		out.levels = append(out.levels, level.name)
		if rank >= highRank && fallback == "" {
			fallback = level.name
		}
	}
	if len(out.levels) == 0 {
		return nil, nil
	}
	if !slices.Contains(out.levels, def) {
		def = fallback
		if def == "" {
			def = out.levels[len(out.levels)-1]
		}
	}
	out.def = def
	return out, nil
}

// validCapabilities requires an object whose known flags are booleans.
func validCapabilities(v any, slug string) (map[string]any, error) {
	caps, ok := v.(map[string]any)
	if !ok {
		return nil, targetutil.Fail("capabilities muss ein Objekt sein: " + slug)
	}
	for _, c := range capabilityLabels {
		if raw, present := caps[c[0]]; present {
			if _, isBool := raw.(bool); !isBool {
				return nil, targetutil.Fail(fmt.Sprintf("capabilities.%s muss true oder false sein: %s", c[0], slug))
			}
		}
	}
	return caps, nil
}

// localTemplate is the base entry of new local models: neutral metadata
// and the bundled coding prompt with a model-neutral first line.
func localTemplate(bundled []any) *jsonobj.Object {
	template := bundled[0].(*jsonobj.Object)
	for _, item := range bundled {
		if m := item.(*jsonobj.Object); targetutil.Get(m, "slug") == "gpt-5.5" {
			template = m
			break
		}
	}
	prompt := "You are Codex, a coding agent."
	if v, present := template.Get("base_instructions"); present {
		if s, ok := v.(string); ok {
			prompt = s
		}
	}
	if _, rest, found := strings.Cut(prompt, "\n"); found {
		prompt = localIntro + "\n" + rest
	} else {
		prompt = localIntro
	}
	truncation := &jsonobj.Object{}
	truncation.Set("mode", "tokens")
	truncation.Set("limit", 10000)
	t := &jsonobj.Object{}
	for _, kv := range []struct {
		k string
		v any
	}{
		{"base_instructions", prompt},
		{"model_messages", nil},
		{"default_reasoning_level", nil},
		{"supported_reasoning_levels", []any{}},
		{"shell_type", "shell_command"},
		{"supported_in_api", true},
		{"additional_speed_tiers", []any{}},
		{"service_tiers", []any{}},
		{"availability_nux", nil},
		{"upgrade", nil},
		{"default_reasoning_summary", "none"},
		{"support_verbosity", false},
		{"default_verbosity", nil},
		{"apply_patch_tool_type", nil},
		{"truncation_policy", truncation},
		{"effective_context_window_percent", 90},
		{"experimental_supported_tools", []any{}},
		{"input_modalities", []any{"text"}},
		{"supports_image_detail_original", false},
		{"supports_search_tool", false},
		{"use_responses_lite", false},
		{"supports_reasoning_effort_updates", false},
	} {
		t.Set(kv.k, kv.v)
	}
	return t
}

// hasMTPToken reports "mtp" (any case) not adjacent to an ASCII letter or
// digit.
func hasMTPToken(slug string) bool {
	alnum := func(c byte) bool { return c < 0x80 && (c >= '0' && c <= '9' || c|0x20 >= 'a' && c|0x20 <= 'z') }
	for i := 0; i+3 <= len(slug); i++ {
		if strings.EqualFold(slug[i:i+3], "mtp") && (i == 0 || !alnum(slug[i-1])) &&
			(i+3 == len(slug) || !alnum(slug[i+3])) {
			return true
		}
	}
	return false
}

// isGeneratedMTPName reports whether name is the label an older version
// generated for an MTP slug (optionally with a " (n)" duplicate suffix).
func isGeneratedMTPName(slug string, name any) bool {
	s, ok := name.(string)
	if !ok || !hasMTPToken(slug) {
		return false
	}
	re := regexp.MustCompile(`^(?:` + regexp.QuoteMeta(ShortName(slug, false)) + `)(?: \([2-9]\p{Nd}*\))?$`)
	return re.MatchString(s)
}

// pyInt formats a context value like Python's %d.
func pyInt(v any, slug string) (string, error) {
	switch n := v.(type) {
	case int64:
		return fmt.Sprint(n), nil
	case int:
		return fmt.Sprint(n), nil
	case bool:
		if n {
			return "1", nil
		}
		return "0", nil
	case json.Number:
		if f, ok := new(big.Float).SetString(n.String()); ok {
			i, _ := f.Int(nil)
			return i.String(), nil
		}
	}
	return "", targetutil.Fail("Ungültiges context_window für " + slug)
}

func stringList(v any) ([]any, bool) {
	list, ok := v.([]any)
	return list, ok
}

func contains(list []any, s string) bool {
	return slices.ContainsFunc(list, func(e any) bool { return e == s })
}

// BuildCatalog merges the gateway's rows with Codex's bundled catalog and
// the previous local catalog (nil: none). Bundled metadata is refreshed,
// local customisations survive, vanished models stay hidden, and visible
// models are ordered Codex routes first, then by display name.
func BuildCatalog(rows []gatewayapi.Row, bundled, existing *jsonobj.Object, providerName string) (*jsonobj.Object, []string, error) {
	if providerName == "" {
		providerName = "Gateway"
	}
	remote, err := validateRows(rows)
	if err != nil {
		return nil, nil, err
	}
	bundledList, builtins, err := bundledTable(bundled)
	if err != nil {
		return nil, nil, err
	}
	previous, err := previousTable(existing)
	if err != nil {
		return nil, nil, err
	}
	c := &catalogMerge{
		builtins: builtins, merged: hiddenBase(builtins, previous), previous: previous,
		generic: localTemplate(bundledList), providerName: providerName,
	}

	sortedRemote := slices.Clone(remote)
	sort.Slice(sortedRemote, func(i, j int) bool { return sortedRemote[i].slug < sortedRemote[j].slug })
	for index, row := range sortedRemote {
		model, err := c.mergeModel(row, index)
		if err != nil {
			return nil, nil, err
		}
		c.merged.set(row.slug, model)
	}
	uniqueDisplayNames(c.merged, sortedRemote)
	catalog := &jsonobj.Object{}
	catalog.Set("models", orderCatalogModels(c.merged, remote, builtins))
	return catalog, c.warnings, nil
}

// bundledTable validates Codex's bundled catalog and indexes its models.
func bundledTable(bundled *jsonobj.Object) ([]any, *models, error) {
	badBundled := targetutil.Fail("Codex hat keinen eingebauten Modellkatalog geliefert.")
	if bundled == nil {
		return nil, nil, badBundled
	}
	bundledList, ok := stringList(targetutil.Get(bundled, "models"))
	if !ok || len(bundledList) == 0 {
		return nil, nil, badBundled
	}
	builtins, err := modelTable(bundledList, badBundled)
	if err != nil {
		return nil, nil, err
	}
	return bundledList, builtins, nil
}

// previousTable indexes the models of the previous local catalog (nil:
// none).
func previousTable(existing *jsonobj.Object) (*models, error) {
	var previousList []any
	if existing != nil {
		if v, present := existing.Get("models"); present {
			list, ok := stringList(v)
			if !ok {
				return nil, targetutil.Fail("Der vorhandene Katalog hat kein models-Array.")
			}
			previousList = list
		}
	}
	return modelTable(previousList, targetutil.Fail("Der vorhandene Katalog enthält einen ungültigen Modelleintrag."))
}

// hiddenBase copies the bundled, then the remaining previous models, all
// hidden until a remote row lists them again.
func hiddenBase(builtins, previous *models) *models {
	merged := &models{}
	for _, slug := range builtins.order {
		merged.set(slug, jsonobj.DeepCopy(builtins.bySlg[slug]).(*jsonobj.Object))
	}
	for _, slug := range previous.order {
		if _, ok := merged.get(slug); !ok {
			merged.set(slug, jsonobj.DeepCopy(previous.bySlg[slug]).(*jsonobj.Object))
		}
	}
	for _, slug := range merged.order {
		merged.bySlg[slug].Set("visibility", "hide")
	}
	return merged
}

// uniqueDisplayNames suffixes duplicate display names " (2)", " (3)", ...
// in slug order.
func uniqueDisplayNames(merged *models, sortedRemote []remoteModel) {
	used := map[string]bool{}
	for _, row := range sortedRemote {
		model := merged.bySlg[row.slug]
		name, ok := targetutil.Get(model, "display_name").(string)
		if !ok || name == "" {
			name = row.slug
		}
		unique := name
		for suffix := 2; used[unique]; suffix++ {
			unique = fmt.Sprintf("%s (%d)", name, suffix)
		}
		model.Set("display_name", unique)
		used[unique] = true
	}
}

// catalogMerge holds the tables BuildCatalog merges remote models into and
// collects its warnings.
type catalogMerge struct {
	builtins, merged, previous *models
	// generic is the template of new local models.
	generic      *jsonobj.Object
	providerName string
	warnings     []string
}

// mergeModel builds the visible entry for one remote model.
func (c *catalogMerge) mergeModel(row remoteModel, index int) (*jsonobj.Object, error) {
	slug := row.slug
	var context any
	if row.context > 0 {
		context = row.context
	}
	var model *jsonobj.Object
	var detail string
	builtin, isBuiltin := c.builtins.get(slug)
	if isBuiltin {
		model, _ = c.merged.get(slug)
		detail, _ = targetutil.Get(model, "description").(string)
	} else {
		var err error
		if model, context, detail, err = c.localModel(row, index); err != nil {
			return nil, err
		}
	}
	restoreLoadedSuffix(model, slug)
	capabilities := mergedCapabilities(row, builtin, isBuiltin)
	applyVision(model, capabilities)
	applyReasoning(model, row.reasoning)
	detail += capabilityDetails(capabilities)
	model.Set("description", "Modell-ID: "+slug+"\n"+detail)
	model.Set("visibility", "list")
	model.Set("supported_in_api", true)
	if context != nil {
		model.Set("context_window", context)
		if row.context > 0 || !targetutil.Truthy(targetutil.Get(model, "max_context_window")) {
			model.Set("max_context_window", context)
		}
	}
	return model, nil
}

// localModel builds a non-bundled entry from the template and the previous
// entry; it returns the context to set and the description detail.
func (c *catalogMerge) localModel(row remoteModel, index int) (*jsonobj.Object, any, string, error) {
	slug := row.slug
	model := jsonobj.DeepCopy(c.generic).(*jsonobj.Object)
	if prev, ok := c.previous.get(slug); ok {
		for _, k := range prev.Keys() {
			v, _ := prev.Get(k)
			model.Set(k, jsonobj.DeepCopy(v))
		}
	}
	model.Set("slug", slug)
	previousName := targetutil.Get(model, "display_name")
	if !targetutil.Truthy(previousName) || previousName == slug || isGeneratedMTPName(slug, previousName) {
		model.Set("display_name", ShortName(slug, true))
	}
	if _, present := model.Get("priority"); !present {
		model.Set("priority", 100+index)
	}
	context, detail, err := c.localContext(model, row)
	if err != nil {
		return nil, nil, "", err
	}
	return model, context, detail, nil
}

// localContext returns the context of a local model, the reported one or
// a provisional limit (with a warning), and the description detail.
func (c *catalogMerge) localContext(model *jsonobj.Object, row remoteModel) (any, string, error) {
	if row.context > 0 {
		return row.context, fmt.Sprintf("Lokales Modell über %s. Kontext: %d Token (/v1/models).", c.providerName, row.context), nil
	}
	context := any(int64(fallbackContext))
	if cw := targetutil.Get(model, "context_window"); targetutil.Truthy(cw) {
		context = cw
	}
	n, err := pyInt(context, row.slug)
	if err != nil {
		return nil, "", err
	}
	c.warnings = append(c.warnings, fmt.Sprintf("%s: context_length fehlt; verwende %s Token.", row.slug, n))
	return context, fmt.Sprintf("Lokales Modell über %s. Kontext nicht gemeldet; vorläufiges Limit: %s Token.", c.providerName, n), nil
}

// applyReasoning writes the gateway's reasoning levels and default into
// the entry, with "off" as Codex's "none"; without reported levels the
// entry keeps its levels and default.
func applyReasoning(model *jsonobj.Object, reasoning *remoteReasoning) {
	if reasoning == nil {
		return
	}
	levels := make([]any, 0, len(reasoning.levels))
	def := ""
	for _, level := range reasoningLevels {
		if !slices.Contains(reasoning.levels, level.name) {
			continue
		}
		o := &jsonobj.Object{}
		o.Set("effort", level.effort)
		o.Set("description", level.description)
		levels = append(levels, o)
		if level.name == reasoning.def {
			def = level.effort
		}
	}
	model.Set("default_reasoning_level", def)
	model.Set("supported_reasoning_levels", levels)
	model.Set("supports_reasoning_effort_updates", true)
}

// restoreLoadedSuffix: older catalogs omitted the loaded-group suffix; keep
// custom labels while restoring that distinction once, including on later
// syncs.
func restoreLoadedSuffix(model *jsonobj.Object, slug string) {
	displayName, ok := targetutil.Get(model, "display_name").(string)
	if !ok || displayName == "" {
		displayName = ShortName(slug, true)
	}
	if strings.HasSuffix(strings.ToLower(slug), "-loaded") && !reLoadedWord.MatchString(displayName) {
		model.Set("display_name", displayName+" Loaded")
	}
}

// mergedCapabilities copies the gateway flags. Vision stays enabled for the
// known OpenAI routes, even when the gateway reports false; local routes
// follow the gateway flag.
func mergedCapabilities(row remoteModel, builtin *jsonobj.Object, isBuiltin bool) map[string]any {
	capabilities := make(map[string]any, len(row.capabilities)+1)
	for k, v := range row.capabilities {
		capabilities[k] = v
	}
	if isBuiltin {
		if mods, ok := stringList(targetutil.Get(builtin, "input_modalities")); ok && contains(mods, "image") {
			capabilities["vision"] = true
		}
	}
	return capabilities
}

// applyVision sets the image input modality from the vision flag. Reading
// images is separate from generating/editing them. Missing flags preserve
// existing metadata; local false overrides it.
func applyVision(model *jsonobj.Object, capabilities map[string]any) {
	vision, present := capabilities["vision"]
	if !present {
		return
	}
	current := []any{"text"}
	if v, present := model.Get("input_modalities"); present {
		if list, ok := stringList(v); ok {
			current = list
		}
	}
	modalities := []any{}
	for _, m := range current {
		if m != "image" {
			modalities = append(modalities, m)
		}
	}
	if vision == true {
		modalities = append(modalities, "image")
	} else {
		model.Set("supports_image_detail_original", false)
	}
	model.Set("input_modalities", modalities)
}

// capabilityDetails is the "Fähigkeiten" line of the description, "" when
// no known flag is reported.
func capabilityDetails(capabilities map[string]any) string {
	var details []string
	for _, c := range capabilityLabels {
		if v, present := capabilities[c[0]]; present {
			answer := "nein"
			if v == true {
				answer = "ja"
			}
			details = append(details, c[1]+": "+answer)
		}
	}
	if len(details) == 0 {
		return ""
	}
	return "\nFähigkeiten: " + strings.Join(details, "; ") + "."
}

// pyIntPriority returns priority when it is a JSON integer, like the
// reference's `type(...) is int`, else 999.
func pyIntPriority(v any) *big.Int {
	switch n := v.(type) {
	case int:
		return big.NewInt(int64(n))
	case int64:
		return big.NewInt(n)
	case json.Number:
		if i, ok := new(big.Int).SetString(n.String(), 10); ok {
			return i
		}
	}
	return big.NewInt(999)
}

var folder = cases.Fold()

// orderCatalogModels places Codex routes first, then other visible routes
// by display name, numbers them, and appends the hidden entries.
func orderCatalogModels(merged *models, remote []remoteModel, builtins *models) []any {
	var official, addedCodex, other []*jsonobj.Object
	for _, r := range remote {
		model := merged.bySlg[r.slug]
		_, isBuiltin := builtins.get(r.slug)
		switch {
		case isBuiltin:
			official = append(official, model)
		case reGPTDigit.MatchString(r.slug):
			addedCodex = append(addedCodex, model)
		default:
			other = append(other, model)
		}
	}
	slugOf := func(m *jsonobj.Object) string { return targetutil.Get(m, "slug").(string) }
	sort.SliceStable(official, func(i, j int) bool {
		pi, pj := pyIntPriority(targetutil.Get(official[i], "priority")), pyIntPriority(targetutil.Get(official[j], "priority"))
		if c := pi.Cmp(pj); c != 0 {
			return c < 0
		}
		return slugOf(official[i]) < slugOf(official[j])
	})
	alpha := func(list []*jsonobj.Object) {
		key := func(m *jsonobj.Object) (string, string) {
			name, ok := targetutil.Get(m, "display_name").(string)
			if !ok {
				name = slugOf(m)
			}
			return folder.String(name), folder.String(slugOf(m))
		}
		sort.SliceStable(list, func(i, j int) bool {
			ni, si := key(list[i])
			nj, sj := key(list[j])
			if ni != nj {
				return ni < nj
			}
			return si < sj
		})
	}
	alpha(addedCodex)
	alpha(other)
	ordered := slices.Concat(official, addedCodex, other)
	out := make([]any, 0, len(merged.order))
	// Codex may use either catalog order or priority in its picker. Keep both
	// aligned so newly discovered GPT routes stay above local models.
	for i, model := range ordered {
		model.Set("priority", i+1)
		out = append(out, model)
	}
	for _, slug := range merged.order {
		if model := merged.bySlg[slug]; targetutil.Get(model, "visibility") != "list" {
			out = append(out, model)
		}
	}
	return out
}

// BundledCatalog returns `codex debug models --bundled`, keeping key order
// and number literals so entries can be written back unchanged. env is the
// child environment (nil inherits). Its failures are CLI rejections.
func BundledCatalog(ctx context.Context, binary string, env []string) (*jsonobj.Object, error) {
	data, err := runCLI(ctx, binary, []string{"debug", "models", "--bundled"}, env)
	if err != nil {
		return nil, rejected(err)
	}
	catalog, err := jsonobj.DecodeObject(data)
	if err != nil {
		return nil, rejected(errInvalidJSON)
	}
	return catalog, nil
}

// visibleSlugs is the set of slugs whose visibility is "list".
func visibleSlugs(v any) (map[string]bool, bool) {
	var list []any
	switch t := v.(type) {
	case map[string]any:
		list, _ = t["models"].([]any)
	case *jsonobj.Object:
		list, _ = targetutil.Get(t, "models").([]any)
	}
	if list == nil {
		return nil, false
	}
	out := map[string]bool{}
	for _, item := range list {
		var slug, visibility any
		switch m := item.(type) {
		case map[string]any:
			slug, visibility = m["slug"], m["visibility"]
		case *jsonobj.Object:
			slug, visibility = targetutil.Get(m, "slug"), targetutil.Get(m, "visibility")
		default:
			return nil, false
		}
		s, ok := slug.(string)
		if !ok {
			return nil, false
		}
		if visibility == "list" {
			out[s] = true
		}
	}
	return out, true
}

// ValidateCatalog loads the catalog file at path with Codex and checks that
// Codex offers exactly the models the file lists as visible. env is the
// child environment (nil inherits). A failed load or a differing selection
// is a CLI rejection.
func ValidateCatalog(ctx context.Context, binary, path string, env []string) error {
	override, err := catalogOverride(path)
	if err != nil {
		return err
	}
	loaded, err := cliJSON(ctx, binary, env, "-c", override, "debug", "models")
	if err != nil {
		return rejected(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return targetutil.Translate(err, "Keine Berechtigung, den Codex-Katalog zu lesen.",
			"Der Codex-Katalog konnte nicht gelesen werden.")
	}
	expected, err := jsonobj.Decode(raw)
	if err != nil {
		return err
	}
	got, okGot := visibleSlugs(loaded)
	want, okWant := visibleSlugs(expected)
	if !okGot || !okWant || !mapsEqual(got, want) {
		return rejected(targetutil.Fail("Codex liefert nach dem Laden eine abweichende Modellauswahl."))
	}
	return nil
}

func mapsEqual(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

// InstallCatalog validates catalog with Codex in a private temporary
// directory, then replaces output if it still matches expected. The
// previous file is backed up under backups/model-catalog-sync-… next to
// output. An unchanged catalog and a dry run write nothing. env is the
// child environment of the validation (nil inherits).
func InstallCatalog(ctx context.Context, catalog *jsonobj.Object, output, binary string,
	expected fsx.Snapshot, dryRun bool, env []string,
) (fsx.ApplyResult, error) {
	encoded, err := jsonobj.Encode(catalog)
	if err != nil {
		return fsx.ApplyResult{}, targetutil.Fail("Der Modellkatalog konnte nicht kodiert werden.")
	}
	if err := validateInTemp(ctx, binary, encoded, env); err != nil {
		return fsx.ApplyResult{}, err
	}
	current, err := fsx.Read(output)
	if err != nil {
		return fsx.ApplyResult{}, translateCatalogErr(err)
	}
	if current.Exists != expected.Exists || string(current.Data) != string(expected.Data) {
		return fsx.ApplyResult{}, targetutil.Fail("Der Katalog wurde zwischenzeitlich geändert. Bitte erneut ausführen.")
	}
	res, err := fsx.Apply([]fsx.Change{{Expected: current, Data: encoded}}, fsx.ApplyOptions{
		BackupRoot: filepath.Join(filepath.Dir(output), "backups"),
		Prefix:     "model-catalog-sync-",
		StateName:  "restore-info.json",
		DryRun:     dryRun,
	})
	return res, translateCatalogErr(err)
}

// validateInTemp validates even when the target does not exist yet.
func validateInTemp(ctx context.Context, binary string, encoded []byte, env []string) error {
	dir, err := os.MkdirTemp("", "codex-catalog-check-")
	if err != nil {
		return targetutil.Translate(err, "Keine Berechtigung für ein temporäres Verzeichnis.",
			"Temporäres Verzeichnis konnte nicht angelegt werden.")
	}
	defer func() { _ = os.RemoveAll(dir) }()
	candidate := filepath.Join(dir, "models.json")
	if err := fsx.WritePrivate(candidate, encoded); err != nil {
		return targetutil.Translate(err, "Keine Berechtigung für ein temporäres Verzeichnis.",
			"Der Katalog konnte nicht zur Prüfung gespeichert werden.")
	}
	return ValidateCatalog(ctx, binary, candidate, env)
}

func translateCatalogErr(err error) error {
	return targetutil.Translate(err, "Keine Berechtigung, den Codex-Katalog zu schreiben.",
		"Der Codex-Katalog konnte nicht geschrieben werden.")
}
