// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import type { ReasoningLevel } from '../../api';
import type { Translation } from './types';

/**
 * The canonical reasoning levels, lowest first. A HAND-COPY of
 * `routing.ReasoningLevelOrder` (gateway/backend/internal/routing/reasoning.go),
 * which is the authority: routing.TestReasoningPortalHandCopiesMatch reads this
 * literal and fails the Go suite when the two differ.
 */
export const reasoningLevelOrder: readonly ReasoningLevel[] = [
  'off',
  'minimal',
  'low',
  'medium',
  'high',
  'xhigh',
  'max',
];

/**
 * The effective upstream kinds that carry reasoning levels. A HAND-COPY of
 * `routing.KindUsesChatTemplateKwargs`, pinned by the same Go test. The kind is
 * an application `type`, or a server_agent mapping's runtime spec
 * `effective_type` (the two vocabularies spell these three alike).
 */
const reasoningLevelKinds: ReadonlySet<string> = new Set(['llama_cpp', 'vllm', 'llama_swap']);

/** Whether a mapping of this effective kind takes reasoning levels. */
export function kindTakesReasoningLevels(kind: string | undefined): boolean {
  return kind !== undefined && reasoningLevelKinds.has(kind);
}

/** The translated label of one level (Aus, Minimal, … Maximal). */
export function reasoningLevelLabel(level: ReasoningLevel, t: Translation): string {
  switch (level) {
    case 'off':
      return t.reasoningLevelOff;
    case 'minimal':
      return t.reasoningLevelMinimal;
    case 'low':
      return t.reasoningLevelLow;
    case 'medium':
      return t.reasoningLevelMedium;
    case 'high':
      return t.reasoningLevelHigh;
    case 'xhigh':
      return t.reasoningLevelXhigh;
    case 'max':
      return t.reasoningLevelMax;
  }
}

/** `levels` in canonical order, deduplicated. */
export function sortReasoningLevels(levels: readonly ReasoningLevel[]): ReasoningLevel[] {
  return reasoningLevelOrder.filter((l) => levels.includes(l));
}

/**
 * The default the form proposes for a set of levels: the highest level other
 * than off up to high, else the lowest level other than off, else '' -- the
 * rule `routing.ProbedReasoningDefault` applies to probed levels, so a level
 * set the operator ticks gets the default a probe would have given it. Never
 * off, which would turn thinking off by default.
 */
export function suggestedReasoningDefault(levels: readonly ReasoningLevel[]): ReasoningLevel | '' {
  const candidates = sortReasoningLevels(levels).filter((l) => l !== 'off');
  const upToHigh = candidates.filter(
    (l) => reasoningLevelOrder.indexOf(l) <= reasoningLevelOrder.indexOf('high'),
  );
  if (upToHigh.length > 0) return upToHigh[upToHigh.length - 1];
  return candidates[0] ?? '';
}
