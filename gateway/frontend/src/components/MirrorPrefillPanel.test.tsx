// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { MirrorPrefillPanel } from './MirrorPrefillPanel';
import { messages } from '../i18n';
import { PortalApiError, type MirrorPrefillRun } from '../api';

const t = messages.de;
afterEach(cleanup);

function run(over: Partial<MirrorPrefillRun> = {}): MirrorPrefillRun {
  return {
    id: 'run1',
    profile_id: 'p1',
    resolver_server_id: 'st1',
    resolver_name: 'Store A',
    state: 'done',
    code: '',
    trigger_kind: 'manual',
    created_at: '2026-12-09T10:00:00Z',
    started_at: '2026-12-09T10:00:01Z',
    finished_at: '2026-12-09T10:05:00Z',
    results: [
      { position: 0, type: 'pypi', spec: 'torch', state: 'ok', code: '', message: '' },
      {
        position: 1,
        type: 'pypi',
        spec: 'legacy-pkg',
        state: 'failed',
        code: 'mirror.prefill_no_wheel',
        message: 'no wheel for legacy-pkg',
      },
    ],
    failed_entries: 1,
    fills: [
      {
        server_id: 'st2',
        name: 'Store B',
        source: 'pypi',
        holder_server_id: 'st1',
        paths: 40,
        state: 'running',
        done: 12,
        failed: 3,
        code: '',
      },
    ],
    ...over,
  };
}

const entries = [
  { type: 'pypi', spec: 'torch' },
  { type: 'pypi', spec: 'legacy-pkg' },
];

function renderIt(
  api: Record<string, unknown>,
  pollSleep?: (ms: number, signal: AbortSignal) => Promise<void>,
) {
  render(
    <MirrorPrefillPanel
      t={t}
      api={api as never}
      profileId="p1"
      profileName="cuda"
      entries={entries}
      pollSleep={pollSleep}
    />,
  );
}

describe('MirrorPrefillPanel', () => {
  it('shows the failed entries, each entry outcome and the fill progress', async () => {
    renderIt({ listMirrorPrefillRuns: vi.fn(async () => [run()]), startMirrorPrefill: vi.fn() });
    expect(await screen.findByText(t.mirrorPrefillFailedEntries(1))).toBeInTheDocument();
    const results = screen.getByRole('table', { name: t.mirrorPrefillEntries });
    const failedRow = within(results).getByRole('row', { name: /legacy-pkg/ });
    expect(
      within(failedRow).getByText(`${t.errorMirrorPrefillNoWheel} — no wheel for legacy-pkg`),
    ).toBeInTheDocument();
    const fills = screen.getByRole('table', { name: t.mirrorPrefillFills });
    expect(within(fills).getByText('Store B')).toBeInTheDocument();
    expect(within(fills).getByText(t.mirrorPrefillFillCounts(12, 40, 3))).toBeInTheDocument();
    expect(screen.getByText(new RegExp(t.mirrorPrefillResolver('Store A')))).toBeInTheDocument();
  });

  it.each([
    ['list_changed', t.mirrorPrefillTriggerListChanged],
    ['target_changed', t.mirrorPrefillTriggerTargetChanged],
    ['sources_changed', t.mirrorPrefillTriggerSourcesChanged],
    ['manual', t.mirrorPrefillTriggerManual],
  ])('names the %s trigger', async (kind, label) => {
    renderIt({
      listMirrorPrefillRuns: vi.fn(async () => [run({ trigger_kind: kind })]),
      startMirrorPrefill: vi.fn(),
    });
    expect(await screen.findByText(new RegExp(label))).toBeInTheDocument();
  });

  it('reloads the runs when the profile changes, showing the run the edit started', async () => {
    const list = vi
      .fn()
      .mockResolvedValueOnce([run({ id: 'old', state: 'done' })])
      .mockResolvedValueOnce([
        run({
          id: 'new',
          state: 'done',
          trigger_kind: 'list_changed',
          created_at: '2026-12-10T10:00:00Z',
        }),
        run({ id: 'old', state: 'done' }),
      ]);
    const api = { listMirrorPrefillRuns: list, startMirrorPrefill: vi.fn() };
    const props = { t, api: api as never, profileId: 'p1', profileName: 'cuda', entries };
    const { rerender } = render(<MirrorPrefillPanel {...props} revision="2026-12-09T10:00:00Z" />);
    expect(await screen.findByTestId('mirror-prefill-run-old')).toBeInTheDocument();
    rerender(<MirrorPrefillPanel {...props} revision="2026-12-10T10:00:00Z" />);
    expect(await screen.findByTestId('mirror-prefill-run-new')).toBeInTheDocument();
    expect(list).toHaveBeenCalledTimes(2);
  });

  it('shows a server the caller may not see as not visible, keeping its progress', async () => {
    const hidden = {
      server_id: '',
      name: '',
      source: 'pypi',
      holder_server_id: '',
      paths: 5,
      state: 'done' as const,
      done: 5,
      failed: 0,
      code: '',
    };
    renderIt({
      listMirrorPrefillRuns: vi.fn(async () => [
        run({ resolver_server_id: '', resolver_name: '', fills: [hidden, { ...hidden, done: 4 }] }),
      ]),
      startMirrorPrefill: vi.fn(),
    });
    const fills = await screen.findByRole('table', { name: t.mirrorPrefillFills });
    expect(within(fills).getAllByText(t.mirrorServerHidden)).toHaveLength(2);
    expect(within(fills).getByText(t.mirrorPrefillFillCounts(4, 5, 0))).toBeInTheDocument();
    expect(screen.queryByText(/aufgelöst von/)).toBeNull();
  });

  it('names each result by the spec stored with it, not by the current list', async () => {
    // The profile's list was edited after the run: position 0 is now numpy.
    render(
      <MirrorPrefillPanel
        t={t}
        api={
          {
            listMirrorPrefillRuns: vi.fn(async () => [run()]),
            startMirrorPrefill: vi.fn(),
          } as never
        }
        profileId="p1"
        profileName="cuda"
        entries={[{ type: 'pypi', spec: 'numpy' }]}
      />,
    );
    const results = await screen.findByRole('table', { name: t.mirrorPrefillEntries });
    expect(within(results).getByText('pypi: torch')).toBeInTheDocument();
    expect(within(results).getByText('pypi: legacy-pkg')).toBeInTheDocument();
    expect(within(results).queryByText(/numpy/)).toBeNull();
  });

  it('falls back to the position for a result without a stored spec', async () => {
    renderIt({
      listMirrorPrefillRuns: vi.fn(async () => [
        run({
          results: [{ position: 4, type: '', spec: '', state: 'failed', code: '', message: '' }],
          fills: [],
        }),
      ]),
      startMirrorPrefill: vi.fn(),
    });
    const results = await screen.findByRole('table', { name: t.mirrorPrefillEntries });
    expect(within(results).getByText('#5')).toBeInTheDocument();
  });

  it('counts one failed entry in the singular', () => {
    expect(messages.de.mirrorPrefillFailedEntries(1)).toBe('1 Eintrag fehlgeschlagen');
    expect(messages.de.mirrorPrefillFailedEntries(2)).toBe('2 Einträge fehlgeschlagen');
    expect(messages.en.mirrorPrefillFailedEntries(1)).toBe('1 entry failed');
    expect(messages.en.mirrorPrefillFailedEntries(2)).toBe('2 entries failed');
  });

  it('labels a failed run by its code', async () => {
    renderIt({
      listMirrorPrefillRuns: vi.fn(async () => [
        run({
          state: 'failed',
          code: 'mirror.prefill_stalled',
          results: [],
          fills: [],
          failed_entries: 0,
        }),
      ]),
      startMirrorPrefill: vi.fn(),
    });
    expect(await screen.findByText(t.errorMirrorPrefillStalled)).toBeInTheDocument();
  });

  it('posts on "Run prefill" and reloads the runs', async () => {
    const list = vi.fn(async () => [] as MirrorPrefillRun[]);
    const start = vi.fn(async () => run({ state: 'done' }));
    renderIt({ listMirrorPrefillRuns: list, startMirrorPrefill: start });
    expect(await screen.findByText(t.mirrorPrefillNoRuns)).toBeInTheDocument();
    list.mockResolvedValue([run({ state: 'done', fills: [] })]);
    fireEvent.click(screen.getByRole('button', { name: t.mirrorPrefillRun }));
    await waitFor(() => expect(start).toHaveBeenCalledWith('p1'));
    await waitFor(() => expect(list).toHaveBeenCalledTimes(2));
  });

  it('shows the mirror.prefill_running refusal', async () => {
    renderIt({
      listMirrorPrefillRuns: vi.fn(async () => []),
      startMirrorPrefill: vi.fn(async () => {
        throw new PortalApiError(409, 'mirror.prefill_running', 'running');
      }),
    });
    fireEvent.click(await screen.findByRole('button', { name: t.mirrorPrefillRun }));
    expect(
      await screen.findByText(`mirror.prefill_running: ${t.errorMirrorPrefillRunning}`),
    ).toBeInTheDocument();
  });

  it('reloads while a run is active, through the injected wait', async () => {
    let calls = 0;
    const list = vi.fn(async () => {
      calls++;
      return [run({ state: calls === 1 ? 'filling' : 'done' })];
    });
    // The first wait ends at once; a later one only ends with its signal, so
    // the loop cannot spin.
    let waits = 0;
    const sleep = vi.fn(
      (_ms: number, signal: AbortSignal) =>
        new Promise<void>((resolve, reject) => {
          if (waits++ === 0) {
            resolve();
            return;
          }
          signal.addEventListener('abort', () => reject(new Error('aborted')), { once: true });
        }),
    );
    renderIt({ listMirrorPrefillRuns: list, startMirrorPrefill: vi.fn() }, sleep);
    await waitFor(() => expect(list).toHaveBeenCalledTimes(2));
    expect(sleep).toHaveBeenCalled();
    expect(await screen.findByText(t.mirrorStateDone)).toBeInTheDocument();
  });
});
