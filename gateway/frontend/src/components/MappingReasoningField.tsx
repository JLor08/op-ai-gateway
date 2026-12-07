// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { Box, Checkbox, FormControlLabel, Typography } from '@mui/material';
import type {
  MappingReasoning,
  MappingReasoningInput,
  PortalModelMapping,
  ReasoningLevel,
} from '../api';
import type { Translation } from './shared/types';
import { formatDate } from './shared/format';
import { SelectField } from './shared/SelectField';
import {
  builtinReasoningLevels,
  reasoningLevelLabel,
  reasoningLevelOrder,
  sortReasoningLevels,
} from './shared/reasoningLevels';

/**
 * What the "Reasoning-Stufen" field edits: the mode and, for 'levels', the set
 * and the optional default ('' = "Wie Vorlage (nicht gesetzt)": a request
 * naming no level then sends none, and the backend's own default applies).
 */
export type ReasoningFormState = {
  mode: MappingReasoningInput['mode'];
  levels: ReasoningLevel[];
  default: ReasoningLevel | '';
};

/**
 * The reasoning the field shows: the mapping's row as the API reports it
 * (which on a Strata mapping without a stored row is already the built-in
 * setting, source 'builtin'), else -- on create, before any row exists -- the
 * kind's built-in setting from the hand-copy, else undefined.
 */
function effectiveReasoning(
  row: PortalModelMapping | null,
  kind: string | undefined,
): MappingReasoning | undefined {
  if (row?.reasoning) return row.reasoning;
  const levels = builtinReasoningLevels(kind);
  return levels ? { levels, default: '', source: 'builtin' } : undefined;
}

/**
 * The field's seed from the mapping's stored reasoning row (or the kind's
 * built-in setting when there is none, see effectiveReasoning): no row is
 * 'auto'; a manual row is 'none' when its levels are empty and 'levels'
 * otherwise; a probed row, or a Strata mapping's built-in setting (source
 * 'builtin', never stored), is 'auto' (that value applies), with its levels
 * pre-filled so switching to "Stufen festlegen" starts from them.
 */
export function reasoningFormSeed(
  row: PortalModelMapping | null,
  kind?: string,
): ReasoningFormState {
  const stored = effectiveReasoning(row, kind);
  if (!stored) return { mode: 'auto', levels: [], default: '' };
  const levels = sortReasoningLevels(stored.levels);
  if (stored.source === 'manual') {
    if (levels.length === 0) return { mode: 'none', levels: [], default: '' };
    return { mode: 'levels', levels, default: stored.default };
  }
  return { mode: 'auto', levels, default: stored.default };
}

/** The request field a state stands for; levels/default ride along for 'levels' only. */
export function reasoningInputFor(state: ReasoningFormState): MappingReasoningInput {
  if (state.mode !== 'levels') return { mode: state.mode };
  const input: MappingReasoningInput = {
    mode: 'levels',
    levels: sortReasoningLevels(state.levels),
  };
  if (state.default !== '') input.default = state.default;
  return input;
}

/**
 * Whether the operator changed the field from its seed. Compared as the
 * request each would send, so ticking a level off and on again, or a
 * pre-filled set left alone under 'auto', sends nothing -- the same
 * changed-only rule as `capability_verdicts`.
 */
export function reasoningChanged(state: ReasoningFormState, seed: ReasoningFormState): boolean {
  return JSON.stringify(reasoningInputFor(state)) !== JSON.stringify(reasoningInputFor(seed));
}

/** Mode 'levels' with "Aus" as the only ticked level, which the backend refuses. */
function reasoningOffOnly(state: ReasoningFormState): boolean {
  return state.mode === 'levels' && state.levels.length === 1 && state.levels[0] === 'off';
}

/**
 * Mode 'levels' with nothing ticked, or with "Aus" alone
 * (routing.ErrReasoningOffOnly): the form refuses to save it.
 */
export function reasoningIncomplete(state: ReasoningFormState): boolean {
  return (state.mode === 'levels' && state.levels.length === 0) || reasoningOffOnly(state);
}

/**
 * The source hint under the mode select, from the STORED row rather than the
 * current choice: "automatisch erkannt (llama.cpp) · erkannt am <date>" for a
 * probed row (its checked_at moves only when the probed levels change),
 * "manuell" for a manual row, „Strata-Standard“ for a Strata mapping's
 * built-in setting, and what to do when nothing is on file.
 */
function sourceHint(stored: MappingReasoning | undefined, t: Translation): string {
  if (!stored) return t.mappingReasoningUnknownHint;
  if (stored.source === 'manual') return t.mappingReasoningSourceManual;
  if (stored.source === 'builtin') return t.mappingReasoningSourceBuiltin;
  return t.mappingReasoningSourceProbed(formatDate(stored.checked_at, '—'));
}

/** The levels, labelled, with the default marked. */
function levelLabels(levels: readonly ReasoningLevel[], def: string, t: Translation): string {
  return sortReasoningLevels(levels)
    .map((l) => {
      const label = reasoningLevelLabel(l, t);
      return l === def ? t.mappingReasoningDefaultMark(label) : label;
    })
    .join(', ');
}

/** The probed or built-in levels under "automatisch". */
function detectedText(stored: MappingReasoning | undefined, t: Translation): string {
  if (stored?.source === 'builtin') {
    return t.mappingReasoningBuiltinLevels(levelLabels(stored.levels, stored.default, t));
  }
  if (!stored || stored.levels.length === 0) return t.mappingReasoningDetectedNone;
  return t.mappingReasoningDetected(levelLabels(stored.levels, stored.default, t));
}

/**
 * The mapping form's "Reasoning-Stufen" field: a mode select (automatisch /
 * Stufen festlegen / kein Reasoning) and, for "Stufen festlegen", a checkbox
 * per canonical level plus a default select offering "Wie Vorlage (nicht
 * gesetzt)" and the ticked levels.
 * Controlled: the form holds the state and its seed, and sends `reasoning`
 * only when `reasoningChanged` says so.
 */
export function MappingReasoningField({
  t,
  row,
  kind,
  value,
  onChange,
}: Readonly<{
  t: Translation;
  row: PortalModelMapping | null;
  /** The mapping's effective kind, for the built-in setting on create. */
  kind?: string;
  value: ReasoningFormState;
  onChange: (next: ReasoningFormState) => void;
}>) {
  function toggleLevel(level: ReasoningLevel, checked: boolean) {
    const levels = sortReasoningLevels(
      checked ? [...value.levels, level] : value.levels.filter((l) => l !== level),
    );
    // Keep the default while it is still ticked; otherwise fall back to
    // "Wie Vorlage", never to a guessed level.
    const keep = value.default !== '' && levels.includes(value.default);
    onChange({ ...value, levels, default: keep ? value.default : '' });
  }

  function changeMode(mode: ReasoningFormState['mode']) {
    // Entering "Stufen festlegen" starts from "Wie Vorlage": a default is
    // what the gateway sends for every request naming no level, so it is
    // only ever the operator's explicit choice.
    if (mode === 'levels' && value.mode !== 'levels') {
      onChange({ ...value, mode, default: '' });
      return;
    }
    onChange({ ...value, mode });
  }

  const shown = effectiveReasoning(row, kind);
  const autoSource = shown?.source;
  const showDetected =
    value.mode === 'auto' && (autoSource === 'llama_cpp_props' || autoSource === 'builtin');
  return (
    <Box sx={{ display: 'grid', gap: 1 }}>
      <SelectField
        id="mapping-reasoning-mode"
        label={t.mappingReasoning}
        value={value.mode}
        onChange={(e) => changeMode(e.target.value as ReasoningFormState['mode'])}
        helperText={sourceHint(shown, t)}
      >
        <option value="auto">{t.mappingReasoningModeAuto}</option>
        <option value="levels">{t.mappingReasoningModeLevels}</option>
        <option value="none">{t.mappingReasoningModeNone}</option>
      </SelectField>
      {showDetected && (
        <Typography variant="caption" color="text.secondary">
          {detectedText(shown, t)}
        </Typography>
      )}
      {value.mode === 'levels' && (
        <>
          <Box role="group" aria-label={t.mappingReasoningLevels}>
            <Typography variant="caption" color="text.secondary" component="p">
              {t.mappingReasoningLevels}
            </Typography>
            {reasoningLevelOrder.map((level) => (
              <FormControlLabel
                key={level}
                control={
                  <Checkbox
                    checked={value.levels.includes(level)}
                    onChange={(e) => toggleLevel(level, e.target.checked)}
                  />
                }
                label={reasoningLevelLabel(level, t)}
              />
            ))}
            {value.levels.length === 0 && (
              <Typography variant="caption" color="error" component="p">
                {t.mappingReasoningLevelsRequired}
              </Typography>
            )}
            {reasoningOffOnly(value) && (
              <Typography variant="caption" color="error" component="p">
                {t.mappingReasoningOffOnly}
              </Typography>
            )}
          </Box>
          {value.levels.length > 0 && (
            <SelectField
              id="mapping-reasoning-default"
              label={t.mappingReasoningDefault}
              value={value.default}
              onChange={(e) =>
                onChange({ ...value, default: e.target.value as ReasoningLevel | '' })
              }
              helperText={t.mappingReasoningDefaultHint}
            >
              <option value="">{t.mappingReasoningDefaultUnset}</option>
              {value.levels.map((level) => (
                <option value={level} key={level}>
                  {reasoningLevelLabel(level, t)}
                </option>
              ))}
            </SelectField>
          )}
        </>
      )}
    </Box>
  );
}
