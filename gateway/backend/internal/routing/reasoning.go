package routing

import (
	"errors"
	"slices"
	"strings"
	"time"
)

// ReasoningSetting is the reasoning levels a model mapping offers. Empty
// Levels means "no reasoning".
type ReasoningSetting struct {
	Levels    []string
	Default   string
	Source    string
	CheckedAt time.Time
}

// ReasoningLevelOrder is the canonical level order, lowest first.
var ReasoningLevelOrder = []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}

// ReasoningValidationError is a validation failure carrying a German,
// user-facing message (a typed error because staticcheck ST1005 forbids
// capitalised error strings).
type ReasoningValidationError struct{ Message string }

func (e *ReasoningValidationError) Error() string { return e.Message }

var (
	ErrReasoningLevelInvalid   = &ReasoningValidationError{"Unbekannte Reasoning-Stufe."}
	ErrReasoningLevelOrder     = &ReasoningValidationError{"Reasoning-Stufen müssen eindeutig und in der Reihenfolge aus, minimal, niedrig, mittel, hoch, sehr hoch, maximal stehen."}
	ErrReasoningDefaultInvalid = &ReasoningValidationError{"Der Standard muss eine der Reasoning-Stufen sein (ohne Stufen bleibt er leer)."}
	ErrReasoningOffOnly        = &ReasoningValidationError{"„Aus“ darf nicht die einzige Reasoning-Stufe sein."}
)

// ErrReasoningSourceInvalid rejects a reasoning row whose source is neither
// CapabilitySourceManual nor CapabilitySourceLlamaCppProps. Sources are set by
// the gateway itself (the mapping API and the /props probe), never by a
// client, so this is a programming error rather than a user-facing one.
var ErrReasoningSourceInvalid = errors.New("routing: reasoning source must be manual or llama_cpp_props")

// ValidateReasoningSource checks a reasoning row's source before a store
// writes it: manual or llama_cpp_props, nothing else (the rank guard would
// otherwise rank an unknown source lowest and store it silently).
func ValidateReasoningSource(source string) error {
	switch source {
	case CapabilitySourceManual, CapabilitySourceLlamaCppProps:
		return nil
	}
	return ErrReasoningSourceInvalid
}

// reasoningRank returns the canonical rank of a level, or -1 if unknown.
func reasoningRank(level string) int {
	return slices.Index(ReasoningLevelOrder, level)
}

// NormalizeReasoningLevel trims, lowercases and applies the aliases none and
// disabled (both off). It returns false for unknown values.
func NormalizeReasoningLevel(s string) (string, bool) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "none" || s == "disabled" {
		s = "off"
	}
	if reasoningRank(s) < 0 {
		return "", false
	}
	return s, true
}

// ValidateReasoningSetting checks that levels are canonical, unique and in
// canonical order, off is not the only level, a non-empty default is one of
// the levels, and empty levels come with an empty default. An empty default
// with levels is valid: it means "no default", so a request without an
// effort sends none and the backend's own default applies.
func ValidateReasoningSetting(rs ReasoningSetting) error {
	if len(rs.Levels) == 0 {
		if rs.Default != "" {
			return ErrReasoningDefaultInvalid
		}
		return nil
	}
	prev := -1
	for _, l := range rs.Levels {
		r := reasoningRank(l)
		if r < 0 {
			return ErrReasoningLevelInvalid
		}
		if r <= prev {
			return ErrReasoningLevelOrder
		}
		prev = r
	}
	if len(rs.Levels) == 1 && rs.Levels[0] == "off" {
		return ErrReasoningOffOnly
	}
	if rs.Default != "" && !slices.Contains(rs.Levels, rs.Default) {
		return ErrReasoningDefaultInvalid
	}
	return nil
}

// MapReasoningLevel maps a requested level onto the offered levels: an exact
// match is used as is; off without an off level becomes the lowest level;
// otherwise the nearest level by rank (off excluded), the higher one on a tie.
// ok is false when levels is empty or requested is unknown or empty.
func MapReasoningLevel(requested string, levels []string) (string, bool) {
	if len(levels) == 0 {
		return "", false
	}
	req, ok := NormalizeReasoningLevel(requested)
	if !ok {
		return "", false
	}
	if slices.Contains(levels, req) {
		return req, true
	}
	lowest := lowestOfferedLevel(levels)
	best := nearestOfferedLevel(reasoningRank(req), levels)
	if req == "off" || best == "" {
		return lowest, lowest != ""
	}
	return best, true
}

// lowestOfferedLevel is the lowest-ranked known level in levels, "" when none.
func lowestOfferedLevel(levels []string) string {
	lowest, lowestRank := "", len(ReasoningLevelOrder)
	for _, l := range levels {
		if r := reasoningRank(l); r >= 0 && r < lowestRank {
			lowest, lowestRank = l, r
		}
	}
	return lowest
}

// nearestOfferedLevel is the level in levels (off excluded) whose rank is
// closest to reqRank, the higher one on a tie; "" when none qualifies.
func nearestOfferedLevel(reqRank int, levels []string) string {
	best, bestDist, bestRank := "", len(ReasoningLevelOrder)+1, -1
	for _, l := range levels {
		r := reasoningRank(l)
		if r < 0 || l == "off" {
			continue
		}
		d := r - reqRank
		if d < 0 {
			d = -d
		}
		if d < bestDist || (d == bestDist && r > bestRank) {
			best, bestDist, bestRank = l, d, r
		}
	}
	return best
}

// ResolveReasoningLevel is the level a covered mapping is sent for a request:
// the requested level mapped onto rs.Levels (MapReasoningLevel) when it is a
// known level; otherwise -- nothing requested, or an unknown string, which
// counts as no request -- the mapping's default, when it has one. ok is false
// when rs has no levels, or nothing applies (no usable request and no
// default): the gateway then sends no effort and the backend's own default
// applies.
func ResolveReasoningLevel(requested string, rs ReasoningSetting) (string, bool) {
	if len(rs.Levels) == 0 {
		return "", false
	}
	if applied, ok := MapReasoningLevel(requested, rs.Levels); ok {
		return applied, true
	}
	if rs.Default == "" {
		return "", false
	}
	return MapReasoningLevel(rs.Default, rs.Levels)
}

// ReasoningLogLevel is a requested effort as it may be logged: the canonical
// level, "unset" for none, and "unknown" for anything else -- never the raw
// client string, which is unbounded and client-controlled.
func ReasoningLogLevel(requested string) string {
	if strings.TrimSpace(requested) == "" {
		return "unset"
	}
	if level, ok := NormalizeReasoningLevel(requested); ok {
		return level
	}
	return "unknown"
}

// IntersectReasoning folds settings (ordered by mapping ID by the caller)
// into the levels all of them offer. It returns false if any entry has empty
// levels or the intersection is empty. The default is the common default when
// all agree and it is non-empty; otherwise the first entry's default mapped
// onto the intersection (nearest level, MapReasoningLevel), or none when the
// first entry has no default.
func IntersectReasoning(settings []ReasoningSetting) (ReasoningSetting, bool) {
	if len(settings) == 0 {
		return ReasoningSetting{}, false
	}
	inter := SortReasoningLevels(settings[0].Levels)
	agree := true
	for _, s := range settings {
		if len(s.Levels) == 0 {
			return ReasoningSetting{}, false
		}
		inter = slices.DeleteFunc(inter, func(l string) bool { return !slices.Contains(s.Levels, l) })
		if s.Default != settings[0].Default {
			agree = false
		}
	}
	if len(inter) == 0 {
		return ReasoningSetting{}, false
	}
	def := settings[0].Default
	if def != "" && (!agree || !slices.Contains(inter, def)) {
		def, _ = MapReasoningLevel(def, inter)
	}
	return ReasoningSetting{Levels: inter, Default: def}, true
}

// SortReasoningLevels returns levels in canonical order, deduplicated, with
// unknown names dropped.
func SortReasoningLevels(levels []string) []string {
	out := make([]string, 0, len(levels))
	for _, l := range ReasoningLevelOrder {
		if slices.Contains(levels, l) {
			out = append(out, l)
		}
	}
	return out
}

// KindUsesChatTemplateKwargs reports whether an effective upstream kind --
// an application type, or a server_agent mapping's effective runtime spec
// type -- is a covered reasoning backend, one whose mappings carry reasoning
// levels: llama.cpp, vLLM, llama-swap, which fronts llama-server (or vLLM) and
// forwards the kwargs, and Strata. The first three read
// chat_template_kwargs.reasoning_effort; Strata reads the top-level
// reasoning_effort on its chat path and the client's own field on /v1/messages
// and /v1/responses (KindRewritesEffortInPlace). The comparison is exact
// string equality; it relies on RuntimeSpecTypeLlamaCpp, RuntimeSpecTypeVLLM
// and RuntimeSpecTypeStrata spelling the same strings as ProviderLlamaCPP,
// ProviderVLLM and ProviderStrata.
func KindUsesChatTemplateKwargs(kind string) bool {
	switch kind {
	case ProviderLlamaCPP, ProviderVLLM, ProviderLlamaSwap, ProviderStrata:
		return true
	}
	return false
}

// ReasoningSourceBuiltin is the source of a built-in reasoning setting
// (BuiltinReasoningForKind). It is a READ vocabulary only: the portal reports
// it on a mapping without a row, and ValidateReasoningSource refuses it, so
// no store ever holds it.
const ReasoningSourceBuiltin = "builtin"

// strataReasoningLevels are the levels Strata documents for every model it
// serves (docs/DETAILS.md "Thinking levels" at the pinned
// Niko1221/Strata@c6f6427: reasoning_effort none, low, medium or high; none is
// the gateway's off). Its /props, where it answers at all (the desktop app's
// LAN share answers 404), reports no reasoning_effort_levels, so they cannot
// be probed.
var strataReasoningLevels = []string{"off", "low", "medium", "high"}

// BuiltinReasoningForKind is the reasoning setting a covered mapping of kind
// has when no row is on file: Strata's documented levels with NO default
// (Strata applies its own: the model's, or the run config's
// reasoning_effort), source ReasoningSourceBuiltin. Every other kind has none,
// so its missing row keeps meaning "unknown" (fail-closed). A row -- manual,
// or probed -- always replaces it. Without it, Strata joining the covered set
// would drop every effort a client sends it, since a covered mapping without
// levels drops the effort. The levels are a fresh slice on every call.
func BuiltinReasoningForKind(kind string) (ReasoningSetting, bool) {
	if kind != ProviderStrata {
		return ReasoningSetting{}, false
	}
	return ReasoningSetting{Levels: slices.Clone(strataReasoningLevels), Source: ReasoningSourceBuiltin}, true
}

// KindRequestAlias is a requested effort as a mapping of kind reads it, before
// it is mapped onto the levels (ResolveReasoningLevel): for Strata a requested
// minimal is off, because Strata groups none and minimal as one level (no
// thinking; its Responses API takes "none/minimal" as one value at the pinned
// Niko1221/Strata@c6f6427), and before Strata was covered a client's minimal
// reached it verbatim and meant no thinking. The general mapping rule would
// make it low. Every other kind and every other value is returned as given.
// The translate path and native passthrough both apply it, so they agree.
func KindRequestAlias(kind, requested string) string {
	if kind != ProviderStrata {
		return requested
	}
	if level, ok := NormalizeReasoningLevel(requested); ok && level == "minimal" {
		return "off"
	}
	return requested
}

// KindRewritesEffortInPlace reports whether a native passthrough body to an
// effective upstream kind gets its resolved reasoning level written back into
// the client's own field instead of chat_template_kwargs: Strata only, whose
// /v1/messages reads output_config.effort and thinking and whose /v1/responses
// reads reasoning.effort (its kwargs support there is undocumented). Exact
// equality, relying on RuntimeSpecTypeStrata spelling the same string as
// ProviderStrata.
func KindRewritesEffortInPlace(kind string) bool {
	return kind == ProviderStrata
}

// KindTakesTopLevelNoneForOff reports whether an effective upstream kind gets
// the top-level reasoning_effort "none" beside
// chat_template_kwargs.enable_thinking=false when off is sent: llama.cpp only.
// llama.cpp's server turns a top-level none into enable_thinking=false and,
// for a template that lists none among its levels (Qwen 4), also sets the
// kwargs reasoning_effort to none, the off case such a template renders
// (tools/server/server-common.cpp). vLLM validates reasoning_effort against
// its own enum, and llama-swap may front vLLM, so both get the kwargs alone.
// Exact equality, relying on RuntimeSpecTypeLlamaCpp spelling the same string
// as ProviderLlamaCPP.
func KindTakesTopLevelNoneForOff(kind string) bool {
	return kind == ProviderLlamaCPP
}

// EffectiveMappingKind is a mapping's effective upstream kind, the string
// KindUsesChatTemplateKwargs is asked about: the effective runtime spec type
// of a server_agent mapping (the zero spec, i.e. custom, when it has no spec
// row -- as Resolver.targetFrom resolves it), the application type otherwise.
// The app-health /props probe and the portal mapping API both decide by it
// whether a mapping carries reasoning levels.
func EffectiveMappingKind(app Application, spec RuntimeSpec) string {
	if app.Type == ProviderServerAgent {
		return string(EffectiveRuntimeSpecType(spec))
	}
	return app.Type
}
