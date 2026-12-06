package routing

import (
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
// canonical order, the default is one of them, off is not the only level, and
// empty levels come with an empty default.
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
	if !slices.Contains(rs.Levels, rs.Default) {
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
	lowest, lowestRank := "", len(ReasoningLevelOrder)
	best, bestDist, bestRank := "", len(ReasoningLevelOrder)+1, -1
	reqRank := reasoningRank(req)
	for _, l := range levels {
		r := reasoningRank(l)
		if r < 0 {
			continue
		}
		if r < lowestRank {
			lowest, lowestRank = l, r
		}
		if l == "off" {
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
	if req == "off" || best == "" {
		return lowest, lowest != ""
	}
	return best, true
}

// ProbedReasoningDefault picks the default for probed levels: the template
// default if offered (off only when the template itself says so), else the
// highest non-off level up to high, else the lowest non-off level. It never
// derives off, which would silently disable thinking by default.
func ProbedReasoningDefault(levels []string, templateDefault string) string {
	if len(levels) == 0 {
		return ""
	}
	if templateDefault != "" && slices.Contains(levels, templateDefault) {
		return templateDefault
	}
	highRank := reasoningRank("high")
	best, bestRank := "", -1
	lowest, lowestRank := "", len(ReasoningLevelOrder)
	for _, l := range levels {
		r := reasoningRank(l)
		if r < 0 {
			continue
		}
		if l == "off" {
			continue
		}
		if r <= highRank && r > bestRank {
			best, bestRank = l, r
		}
		if r < lowestRank {
			lowest, lowestRank = l, r
		}
	}
	if best != "" {
		return best
	}
	return lowest
}

// IntersectReasoning folds settings (ordered by mapping ID by the caller)
// into the levels all of them offer. It returns false if any entry has empty
// levels or the intersection is empty. The default is the common default when
// all agree, else the intersection level nearest to the first entry's default.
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
	if !agree || !slices.Contains(inter, def) {
		if m, ok := MapReasoningLevel(settings[0].Default, inter); ok {
			def = m
		} else {
			def = ProbedReasoningDefault(inter, "")
		}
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
// type -- reads chat_template_kwargs.reasoning_effort: llama.cpp, vLLM, and
// llama-swap, which fronts llama-server (or vLLM) and forwards the kwargs.
// These are the kinds that carry reasoning levels. The comparison is exact
// string equality; it relies on RuntimeSpecTypeLlamaCpp and
// RuntimeSpecTypeVLLM spelling the same strings as ProviderLlamaCPP and
// ProviderVLLM.
func KindUsesChatTemplateKwargs(kind string) bool {
	switch kind {
	case ProviderLlamaCPP, ProviderVLLM, ProviderLlamaSwap:
		return true
	}
	return false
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
