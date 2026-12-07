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
 * `effective_type` (the two vocabularies spell these alike).
 */
const reasoningLevelKinds: ReadonlySet<string> = new Set([
  'llama_cpp',
  'vllm',
  'llama_swap',
  'strata',
]);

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
