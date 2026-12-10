// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Labels and chip colours of the mirror's open state enums: prefill runs and
// fills, cache deletes, the forwarder's sources, the generated client config
// and the system setup. A state a newer gateway or agent adds shows raw.

import type { BadgeStatus, MessageKey, Translation } from '../shared/types';
import { formatChatRunErrorCode } from '../shared/format';

const STATE_LABEL: Record<string, MessageKey> = {
  ok: 'mirrorStateOk',
  degraded: 'mirrorStateDegraded',
  down: 'mirrorStateDown',
  current: 'mirrorStateCurrent',
  outdated: 'mirrorStateOutdated',
  absent: 'mirrorStateAbsent',
  unknown: 'mirrorStateUnknown',
  user_owned: 'mirrorStateUserOwned',
  helper_outdated: 'mirrorStateHelperOutdated',
  pending: 'mirrorStatePending',
  written: 'mirrorStateWritten',
  unchanged: 'mirrorStateUnchanged',
  removed: 'mirrorStateRemoved',
  queued: 'mirrorStateQueued',
  resolving: 'mirrorStateResolving',
  filling: 'mirrorStateFilling',
  running: 'mirrorStateRunning',
  done: 'mirrorStateDone',
  failed: 'mirrorStateFailed',
};

const STATE_STATUS: Record<string, BadgeStatus> = {
  ok: 'active',
  current: 'active',
  written: 'active',
  unchanged: 'active',
  done: 'active',
  degraded: 'watch',
  outdated: 'watch',
  user_owned: 'watch',
  helper_outdated: 'watch',
  pending: 'watch',
  queued: 'watch',
  resolving: 'watch',
  filling: 'watch',
  running: 'watch',
  down: 'error',
  failed: 'error',
};

export function mirrorStateLabel(state: string, t: Translation): string {
  const key = STATE_LABEL[state];
  return key ? t[key] : state;
}

export function mirrorStateStatus(state: string): BadgeStatus {
  return STATE_STATUS[state] ?? 'standby';
}

// A run, fill, entry or delete code as the portal labels it ('' stays '').
export function mirrorCodeLabel(code: string, t: Translation): string {
  return code ? formatChatRunErrorCode(code, t) : '';
}

// The prefill run states that are still moving (the panel polls while one is).
export const ACTIVE_RUN_STATES: readonly string[] = ['queued', 'resolving', 'filling'];
