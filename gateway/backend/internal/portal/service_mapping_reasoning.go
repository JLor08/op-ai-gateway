// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/routing"
	"time"
)

// The three modes of MappingReasoningInput.Mode, the mapping form's
// "Reasoning-Stufen" select.
const (
	// MappingReasoningModeAuto deletes the mapping's reasoning row, so the
	// app-health /props probe's value (or unknown) applies again.
	MappingReasoningModeAuto = "auto"
	// MappingReasoningModeLevels stores the stated levels and the optional
	// default as a manual row, which no probe overwrites.
	MappingReasoningModeLevels = "levels"
	// MappingReasoningModeNone stores a manual row with empty levels: an
	// explicit "kein Reasoning" that no probe overwrites.
	MappingReasoningModeNone = "none"
)

var (
	// ErrMappingReasoningUnsupportedKind rejects mode levels or none on a
	// mapping whose effective upstream kind (routing.EffectiveMappingKind) does
	// not read chat_template_kwargs (routing.KindUsesChatTemplateKwargs). The
	// gateway never sends a reasoning level to such a mapping, so a stored
	// setting would be inert and the form would claim an effect that does not
	// exist.
	ErrMappingReasoningUnsupportedKind = errors.New("mapping.reasoning_unsupported_kind")
	// ErrMappingReasoningModeInvalid rejects a mode outside auto, levels and
	// none, the empty string included. It is a routing.ReasoningValidationError
	// so it answers the same 400 mapping.reasoning_invalid, with a German
	// message, as the store's own validation sentinels.
	ErrMappingReasoningModeInvalid = &routing.ReasoningValidationError{Message: "Unbekannter Reasoning-Modus (erlaubt: auto, levels, none)."}
	// ErrMappingReasoningLevelsRequired rejects mode levels without a level.
	// Empty levels are a valid row (that is mode none), so the validator
	// cannot refuse it; the mode says the caller meant something else.
	ErrMappingReasoningLevelsRequired = &routing.ReasoningValidationError{Message: "Für „Stufen festlegen“ muss mindestens eine Reasoning-Stufe gewählt sein."}
)

// MappingReasoningInput is the reasoning half of a mapping create or update.
// Absent (nil) leaves the stored row as it is. Levels and Default are read for
// mode levels only; they must be canonical names, unique and in canonical order
// (routing.ValidateReasoningSetting). Default is optional: empty means "no
// default" (a request naming no effort sends none), otherwise it must be one
// of the levels.
type MappingReasoningInput struct {
	Mode    string   `json:"mode"`
	Levels  []string `json:"levels,omitempty"`
	Default string   `json:"default,omitempty"`
}

// MappingReasoningDTO is a mapping's stored reasoning row as the portal reads
// it: Levels in canonical order (an empty array is an explicit "no reasoning"),
// Default ("" when Levels is empty or no default is set), Source (manual or
// llama_cpp_props; builtin for a covered mapping without a row whose kind has
// a built-in setting, routing.BuiltinReasoningForKind, which is never stored)
// and CheckedAt. A probed row's CheckedAt moves only when the probed result
// changes, so it is when the levels were detected, not when they were last
// checked.
type MappingReasoningDTO struct {
	Levels    []string   `json:"levels"`
	Default   string     `json:"default"`
	Source    string     `json:"source"`
	CheckedAt *time.Time `json:"checked_at,omitempty"`
}

// mappingReasoningIntent is a validated MappingReasoningInput: either clear
// the row (mode auto) or write setting as a manual row.
type mappingReasoningIntent struct {
	clear   bool
	setting routing.ReasoningSetting
}

// normalizeMappingReasoning validates in for a mapping of the effective kind
// and returns what to write, or nil when in is nil (leave the row alone).
//
// Mode auto (delete the row) is accepted on every kind: clearing is always
// safe, and it is the only way to remove a row left behind after a mapping's
// kind changed away from a covered one. Levels and none write a row, so on an
// uncovered kind they are ErrMappingReasoningUnsupportedKind -- the gateway
// never sends such a mapping a level, and a stored setting would be inert.
func normalizeMappingReasoning(in *MappingReasoningInput, kind string, now time.Time) (*mappingReasoningIntent, error) {
	if in == nil {
		return nil, nil
	}
	if in.Mode == MappingReasoningModeAuto {
		return &mappingReasoningIntent{clear: true}, nil
	}
	if in.Mode != MappingReasoningModeLevels && in.Mode != MappingReasoningModeNone {
		return nil, ErrMappingReasoningModeInvalid
	}
	if !routing.KindUsesChatTemplateKwargs(kind) {
		return nil, ErrMappingReasoningUnsupportedKind
	}
	switch in.Mode {
	case MappingReasoningModeNone:
		return &mappingReasoningIntent{setting: routing.ReasoningSetting{
			Levels: []string{}, Source: routing.CapabilitySourceManual, CheckedAt: now,
		}}, nil
	case MappingReasoningModeLevels:
		if len(in.Levels) == 0 {
			return nil, ErrMappingReasoningLevelsRequired
		}
		rs := routing.ReasoningSetting{
			Levels:    append([]string{}, in.Levels...),
			Default:   in.Default,
			Source:    routing.CapabilitySourceManual,
			CheckedAt: now,
		}
		if err := routing.ValidateReasoningSetting(rs); err != nil {
			return nil, err
		}
		return &mappingReasoningIntent{setting: rs}, nil
	default:
		return nil, ErrMappingReasoningModeInvalid
	}
}

// mappingReasoningKind is a stored mapping's effective upstream kind. Only a
// server_agent mapping needs its runtime spec read; a failed read is returned
// rather than guessed, so a reasoning input is never accepted or refused on a
// kind the store did not confirm.
func (s *Service) mappingReasoningKind(ctx context.Context, app routing.Application, mappingID string) (string, error) {
	if app.Type != routing.ProviderServerAgent {
		return routing.EffectiveMappingKind(app, routing.RuntimeSpec{}), nil
	}
	spec, _, err := s.routes.RuntimeSpecByMapping(ctx, mappingID)
	if err != nil {
		return "", err
	}
	return routing.EffectiveMappingKind(app, spec), nil
}

// applyMappingReasoning writes a validated intent: a delete for mode auto, a
// manual upsert otherwise (rank 3, so it replaces a probed row).
func (s *Service) applyMappingReasoning(ctx context.Context, mappingID string, intent *mappingReasoningIntent) error {
	if intent.clear {
		return s.routes.DeleteMappingReasoning(ctx, mappingID)
	}
	return s.routes.UpsertMappingReasoning(ctx, mappingID, intent.setting)
}

// withBuiltinMappingReasoning is the ModelMappingDTO.Reasoning a mapping of the
// effective kind reports: dto when a row is on file, else the kind's built-in
// setting (routing.BuiltinReasoningForKind, source builtin, no checked_at),
// else nil. kind is mappingFlavorMarkers.DecisionsKind, the effective upstream
// kind the DTO is already built from (the runtime spec type for a server_agent
// mapping with a spec, the application type otherwise; a failed spec read
// leaves it empty, so no built-in setting is guessed).
func withBuiltinMappingReasoning(dto *MappingReasoningDTO, kind string) *MappingReasoningDTO {
	if dto != nil {
		return dto
	}
	rs, ok := routing.BuiltinReasoningForKind(kind)
	return mappingReasoningDTO(rs, ok)
}

// mappingReasoningDTO is ModelMappingDTO.Reasoning: nil without a row, else the
// row with Levels always an array (never null) and CheckedAt omitted when zero.
func mappingReasoningDTO(rs routing.ReasoningSetting, ok bool) *MappingReasoningDTO {
	if !ok {
		return nil
	}
	dto := &MappingReasoningDTO{
		Levels:  append([]string{}, rs.Levels...),
		Default: rs.Default,
		Source:  rs.Source,
	}
	if !rs.CheckedAt.IsZero() {
		at := rs.CheckedAt
		dto.CheckedAt = &at
	}
	return dto
}
