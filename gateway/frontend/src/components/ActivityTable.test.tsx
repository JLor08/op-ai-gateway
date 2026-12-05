// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { ActivityTable } from './ActivityTable';
import { ACTIVITY_COLUMNS, type ColumnId } from './activityColumns';
import { messages, type Locale } from '../i18n';
import type { UsageEvent } from '../api';

// Default-visible columns now INCLUDE the "owner" column (scope-gating happens in
// the Activity view, not in this table). Column visibility here is driven purely
// by which ColumnDefs are passed in.
// compare_cost is gated by the Activity view (only while a compare model is set), so the
// default set leaves it out; the compare-cost tests below add it back.
const defaultColumns = ACTIVITY_COLUMNS.filter((c) => c.defaultVisible && c.id !== 'compare_cost');
// An "own-scope"-style column set: the Activity view drops the owner column.
const ownColumns = defaultColumns.filter((c) => c.id !== 'owner');
// Include the (default-hidden) server_name column for the render smoke test.
const columnsWithServer = ACTIVITY_COLUMNS.filter(
  (c) => (c.defaultVisible && c.id !== 'compare_cost') || c.id === 'server_name',
);

function makeRow(overrides: Partial<UsageEvent> = {}): UsageEvent {
  return {
    id: 'req_1',
    user_id: 'usr_1',
    token_id: 'tok_1',
    api_flavor: 'portal_chat',
    model: 'qwen-coder',
    provider: 'mock',
    host: 'mock-host',
    input_tokens: 2,
    output_tokens: 6,
    total_tokens: 8,
    latency_ms: 14,
    status: 'success',
    created_at: '2026-07-10T12:01:00Z',
    cached_tokens: 0,
    prompt_per_second: 12.5,
    tokens_per_second: 40,
    http_status: 200,
    content_type: 'application/json',
    req_path: '/v1/chat/completions',
    provider_model: 'qwen2.5',
    requested_model: 'qwen-coder',
    stream: true,
    token_name: 'Dev Token',
    server_name: 'GPU 1',
    ...overrides,
  } as UsageEvent;
}

afterEach(cleanup);

for (const locale of ['de', 'en'] as readonly Locale[]) {
  const t = messages[locale];

  function renderTable(overrides: Partial<React.ComponentProps<typeof ActivityTable>> = {}) {
    const onSort = vi.fn();
    const onPageChange = vi.fn();
    const onLimitChange = vi.fn();
    const onView = vi.fn();
    const props: React.ComponentProps<typeof ActivityTable> = {
      t,
      rows: [makeRow()],
      columns: defaultColumns,
      ownerDisplay: 'name',
      sort: 'created_at',
      order: 'desc',
      onSort,
      page: 1,
      limit: 25,
      total: 100,
      onPageChange,
      onLimitChange,
      isEmpty: false,
      emptyLabel: t.activityEmpty,
      onView,
      // Backend-driven search + per-column filters (all controlled, server-side).
      q: '',
      onQChange: vi.fn(),
      textFilters: {},
      onTextFilter: vi.fn(),
      filterStatus: '',
      onFilterStatus: vi.fn(),
      filterStream: '',
      onFilterStream: vi.fn(),
      numericFilters: {},
      onNumericFilter: vi.fn(),
      timeFrom: '',
      timeTo: '',
      onTimeFilter: vi.fn(),
      timeDisplay: 'absolute',
      costUnit: 'eur_cent',
      currencyFactor: 1,
      onOpenColumns: vi.fn(),
      onReorderColumn: vi.fn(),
      ...overrides,
    };
    render(<ActivityTable {...props} />);
    return { onSort, onPageChange, onLimitChange, onView };
  }

  describe(`ActivityTable [${locale}]`, () => {
    describe('compare_cost column', () => {
      const compareColumns = [
        ...defaultColumns,
        ACTIVITY_COLUMNS.find((c) => c.id === 'compare_cost')!,
      ];

      it('names the compare model in its header', () => {
        renderTable({ columns: compareColumns, compareModel: 'gpt-4o' });
        expect(
          screen.getByRole('columnheader', { name: t.activityColCompareCostModel('gpt-4o') }),
        ).toBeInTheDocument();
      });

      it('renders the USD value as-is without a factor, with ≈ when estimated', () => {
        renderTable({
          columns: compareColumns,
          compareModel: 'gpt-4o',
          currencyFactor: 0,
          rows: [
            makeRow({ id: 'a', compare_cost_usd: 0.5 }),
            makeRow({ id: 'b', compare_cost_usd: 0.25, compare_cost_estimated: true }),
          ],
        });
        expect(screen.getByText('$ 0.5000')).toBeInTheDocument();
        expect(screen.getByText('≈ $ 0.2500')).toBeInTheDocument();
      });

      it('converts to the cost unit with a factor', () => {
        renderTable({
          columns: compareColumns,
          compareModel: 'gpt-4o',
          costUnit: 'eur',
          currencyFactor: 2,
          rows: [makeRow({ compare_cost_usd: 1 })],
        });
        expect(screen.getByText('€ 0.5000')).toBeInTheDocument();
      });

      it('renders an em dash when the row has no compare value', () => {
        renderTable({
          columns: compareColumns,
          compareModel: 'gpt-4o',
          rows: [makeRow({ id: 'a' }), makeRow({ id: 'b', compare_cost_usd: null })],
        });
        const col = compareColumns.findIndex((c) => c.id === 'compare_cost');
        for (const row of screen.getAllByRole('row').slice(1)) {
          expect(within(row).getAllByRole('cell')[col]).toHaveTextContent('—');
        }
      });
    });

    it('marks a decision row answered by emulation with the Emulated badge', () => {
      renderTable({ rows: [makeRow({ decision_emulated: true })] });
      expect(screen.getByText(t.usageDecisionEmulated)).toBeInTheDocument();
    });

    it('shows no Emulated badge on an ordinary row', () => {
      renderTable({ rows: [makeRow()] });
      expect(screen.queryByText(t.usageDecisionEmulated)).toBeNull();
    });

    it('renders the default column headers and a data row', () => {
      renderTable({
        columns: columnsWithServer,
        rows: [makeRow({ requested_model: 'gpt-oss-20b' })],
      });
      const table = screen.getByRole('table');
      // Headers may contain an inline filter icon, so match on the label substring.
      expect(
        within(table).getByRole('columnheader', { name: new RegExp(t.tableModel) }),
      ).toBeInTheDocument();
      expect(
        within(table).getByRole('columnheader', { name: new RegExp(t.tableRequestedModel) }),
      ).toBeInTheDocument();
      expect(
        within(table).getByRole('columnheader', { name: new RegExp(t.tableStatus) }),
      ).toBeInTheDocument();
      // The latency column relabelled from "Latenz" to "Dauer" (activityColDuration).
      expect(
        within(table).getByRole('columnheader', { name: new RegExp(t.activityColDuration) }),
      ).toBeInTheDocument();
      expect(within(table).getByRole('cell', { name: 'qwen-coder' })).toBeInTheDocument();
      expect(within(table).getByRole('cell', { name: 'gpt-oss-20b' })).toBeInTheDocument();
      expect(within(table).getByRole('cell', { name: 'GPU 1' })).toBeInTheDocument();
      expect(within(table).getByRole('cell', { name: '14 ms' })).toBeInTheDocument();
    });

    describe('vendor cost in the cost column', () => {
      it('renders energy + vendor cost with an API-equivalent tooltip', () => {
        renderTable({
          costUnit: 'eur',
          columns: ACTIVITY_COLUMNS.filter((c) => c.id === 'cost_eur'),
          rows: [
            makeRow({
              cost_eur: 0,
              vendor_cost: 0.009091,
              vendor_cost_unit: 'EUR',
              vendor_cost_method: 'api_price',
              api_equiv_usd: 0.01,
            }),
          ],
        });
        const cell = screen.getByText('€ 0.0091');
        expect(cell.closest('[aria-label]')?.getAttribute('aria-label')).toContain(
          locale === 'de' ? 'API-Gegenwert: $ 0.0100' : 'API-equivalent: $ 0.0100',
        );
      });

      it('renders an unpriced vendor row as a dash with the override hint', () => {
        renderTable({
          costUnit: 'eur',
          columns: ACTIVITY_COLUMNS.filter((c) => c.id === 'cost_eur'),
          rows: [makeRow({ model: 'gpt-x', cost_eur: 0, vendor_cost_method: 'none' })],
        });
        const hint =
          locale === 'de'
            ? 'Kein Preis für Modell gpt-x — Override in den Systemeinstellungen anlegen'
            : 'No price for model gpt-x — add an override in the system settings';
        expect(screen.getByLabelText(hint)).toHaveTextContent('—');
      });
    });

    describe('Server cell for vendor-account rows (#182)', () => {
      const ACCOUNT_ID = 'va_0123456789abcdef0123456789abcdef';
      // A vendor row has NO server_name/host: the Server cell attributes it to the
      // vendor account instead of leaving it blank.
      const vendorRow = (overrides: Partial<UsageEvent> = {}) =>
        makeRow({
          server_name: '',
          host: '',
          provider: 'vendor_openai',
          account_id: ACCOUNT_ID,
          account_name: 'Work key',
          ...overrides,
        });

      it('shows "<vendor> · <account name>" when the name is resolved', () => {
        renderTable({ columns: columnsWithServer, rows: [vendorRow()] });
        expect(
          within(screen.getByRole('table')).getByRole('cell', {
            name: `${t.vendorOpenAI} · Work key`,
          }),
        ).toBeInTheDocument();
      });

      it('shows the short account id with the full id as title when the name is not resolved', () => {
        renderTable({ columns: columnsWithServer, rows: [vendorRow({ account_name: undefined })] });
        const cell = within(screen.getByRole('table')).getByRole('cell', {
          name: `${t.vendorOpenAI} · va_01234567…`,
        });
        expect(cell.querySelector('[title]')).toHaveAttribute('title', ACCOUNT_ID);
        expect(cell).not.toHaveTextContent(ACCOUNT_ID);
      });

      it('shows the OpenAI label for the subscription provider and the Anthropic label for vendor_anthropic', () => {
        renderTable({
          columns: columnsWithServer,
          rows: [
            vendorRow({
              id: 'r_sub',
              provider: 'vendor_openai_subscription',
              account_name: 'Seat',
            }),
            vendorRow({ id: 'r_ant', provider: 'vendor_anthropic', account_name: 'Claude' }),
          ],
        });
        const table = screen.getByRole('table');
        expect(
          within(table).getByRole('cell', { name: `${t.vendorOpenAI} · Seat` }),
        ).toBeInTheDocument();
        expect(
          within(table).getByRole('cell', { name: `${t.vendorAnthropic} · Claude` }),
        ).toBeInTheDocument();
      });

      it('leaves a self-hosted row unchanged (server_name, no title)', () => {
        renderTable({ columns: columnsWithServer, rows: [makeRow()] });
        const cell = within(screen.getByRole('table')).getByRole('cell', { name: 'GPU 1' });
        expect(cell.querySelector('[title]')).toBeNull();
      });
    });

    it('renders an em dash for a legacy row with no recorded requested_model', () => {
      renderTable({
        columns: columnsWithServer,
        rows: [makeRow({ requested_model: '' })],
      });
      const table = screen.getByRole('table');
      expect(within(table).getByRole('cell', { name: '—' })).toBeInTheDocument();
      // The empty requested_model must never fall back to displaying `model`: the
      // model cell text ('qwen-coder') should appear exactly once (its own column).
      expect(within(table).getAllByRole('cell', { name: 'qwen-coder' })).toHaveLength(1);
    });

    it('emits the column id from a sort-header click', () => {
      const { onSort } = renderTable();
      // The sort label button's accessible name is just the column label.
      fireEvent.click(screen.getByRole('button', { name: t.activityColDuration }));
      expect(onSort).toHaveBeenCalledWith('latency_ms');
    });

    it('reflects the active sort column/direction on the header', () => {
      renderTable({ sort: 'latency_ms', order: 'asc' });
      // MUI marks the active TableSortLabel with aria-sort on the header cell.
      const header = screen.getByRole('columnheader', { name: new RegExp(t.activityColDuration) });
      expect(header).toHaveAttribute('aria-sort', 'ascending');
    });

    it('maps MUI 0-based next-page to a 1-based page', () => {
      const { onPageChange } = renderTable();
      fireEvent.click(screen.getByRole('button', { name: t.activityNextPage }));
      expect(onPageChange).toHaveBeenCalledWith(2);
    });

    it('emits the new limit from the rows-per-page select', () => {
      const { onLimitChange } = renderTable();
      fireEvent.change(screen.getByLabelText(t.activityRowsPerPage), { target: { value: '50' } });
      expect(onLimitChange).toHaveBeenCalledWith(50);
    });

    it('shows the empty label as a single spanning row', () => {
      renderTable({ rows: [], isEmpty: true, emptyLabel: t.activityEmpty });
      expect(screen.getByRole('cell', { name: t.activityEmpty })).toBeInTheDocument();
    });

    it('colors a successful request (http 200) with the success chip', () => {
      renderTable({ rows: [makeRow({ status: 'success', http_status: 200 })] });
      expect(screen.getByText('200').closest('[data-status]')).toHaveAttribute(
        'data-status',
        'active',
      );
    });

    it('colors a mid-stream error (status=error, http 200) as an error via the predicate', () => {
      renderTable({ rows: [makeRow({ status: 'error', http_status: 200 })] });
      // combined predicate wins over the raw http_status: standby = error styling
      expect(screen.getByText('200').closest('[data-status]')).toHaveAttribute(
        'data-status',
        'standby',
      );
    });

    it('renders the owner column (as passed in) respecting the name display', () => {
      // Owner is a normal column now; the all-scope view includes it in `columns`.
      renderTable({
        columns: defaultColumns,
        ownerDisplay: 'name',
        rows: [makeRow({ user_id: 'usr_42', user_name: 'Alice Admin' })],
      });
      expect(
        screen.getByRole('columnheader', { name: new RegExp(t.activityColOwner) }),
      ).toBeInTheDocument();
      expect(screen.getByRole('cell', { name: 'Alice Admin' })).toBeInTheDocument();
      // §6a: the visible label is the user label (activityColOwner), not the
      // owner/table-owner label (tableOwners): "Benutzer" not "Besitzer" in de,
      // "User" not "Owners" in en.
      expect(
        screen.getByRole('columnheader', { name: new RegExp(t.activityColOwner) }),
      ).toBeInTheDocument();
      expect(
        screen.queryByRole('columnheader', { name: new RegExp(t.tableOwners) }),
      ).not.toBeInTheDocument();
    });

    it('omits the owner column when it is not in the column set (own-scope view)', () => {
      renderTable({ columns: ownColumns });
      expect(
        screen.queryByRole('columnheader', { name: new RegExp(t.activityColOwner) }),
      ).not.toBeInTheDocument();
    });

    it('shows the raw user_id when the owner display is id', () => {
      renderTable({
        columns: defaultColumns,
        ownerDisplay: 'id',
        rows: [makeRow({ user_id: 'usr_42', user_name: 'Alice Admin' })],
      });
      expect(screen.getByRole('cell', { name: 'usr_42' })).toBeInTheDocument();
      expect(screen.queryByRole('cell', { name: 'Alice Admin' })).not.toBeInTheDocument();
    });

    it('shows a View action only when the row has a capture and calls onView', () => {
      const { onView } = renderTable({ rows: [makeRow({ id: 'req_cap', has_capture: true })] });
      const view = screen.getByRole('button', { name: t.activityColView });
      fireEvent.click(view);
      expect(onView).toHaveBeenCalledWith(expect.objectContaining({ id: 'req_cap' }));
    });

    it('hides the View action when the row has no capture', () => {
      renderTable({ rows: [makeRow({ has_capture: false })] });
      expect(screen.queryByRole('button', { name: t.activityColView })).not.toBeInTheDocument();
      // the column header is still present
      expect(screen.getByRole('columnheader', { name: t.activityColView })).toBeInTheDocument();
    });

    it('renders a non-interactive lock indicator for a locked capture (no View, no click handler)', () => {
      const { onView } = renderTable({
        rows: [makeRow({ has_capture: false, capture_locked: true })],
      });
      // No View button for a locked (secret, not-owned) capture.
      expect(screen.queryByRole('button', { name: t.activityColView })).not.toBeInTheDocument();
      // The lock is a non-interactive element (not a button), labelled for a11y.
      const lock = screen.getByLabelText(t.captureLocked);
      expect(lock.tagName).not.toBe('BUTTON');
      expect(lock.closest('button')).toBeNull();
      // Clicking it must not open the dialog.
      fireEvent.click(lock);
      expect(onView).not.toHaveBeenCalled();
    });

    it('prefers the View button over the lock when a row is both viewable and (defensively) locked', () => {
      const { onView } = renderTable({
        rows: [makeRow({ has_capture: true, capture_locked: true })],
      });
      expect(screen.queryByLabelText(t.captureLocked)).not.toBeInTheDocument();
      fireEvent.click(screen.getByRole('button', { name: t.activityColView }));
      expect(onView).toHaveBeenCalled();
    });

    it('renders neither View nor lock when a row is neither viewable nor locked', () => {
      renderTable({ rows: [makeRow({ has_capture: false, capture_locked: false })] });
      expect(screen.queryByRole('button', { name: t.activityColView })).not.toBeInTheDocument();
      expect(screen.queryByLabelText(t.captureLocked)).not.toBeInTheDocument();
    });

    it('shows the session label in the token column for a no-token (chat) row', () => {
      // token_id === "" marks a token-less chat request; the backend fills
      // token_name with the user's display name, which must NOT leak here.
      renderTable({ rows: [makeRow({ token_id: '', token_name: 'Alice Admin' })] });
      expect(screen.getByRole('cell', { name: t.activityActiveSession })).toBeInTheDocument();
      expect(screen.queryByRole('cell', { name: 'Alice Admin' })).not.toBeInTheDocument();
    });

    it('shows the raw token name in the token column for a real-token row', () => {
      renderTable({ rows: [makeRow({ token_id: 'tok_1', token_name: 'Dev Token' })] });
      expect(screen.getByRole('cell', { name: 'Dev Token' })).toBeInTheDocument();
      expect(screen.queryByRole('cell', { name: t.activityActiveSession })).not.toBeInTheDocument();
    });

    describe('session + agent columns', () => {
      const sessionColumns = ACTIVITY_COLUMNS.filter(
        (c) =>
          (c.defaultVisible && c.id !== 'compare_cost') ||
          c.id === 'session' ||
          c.id === 'agent_id',
      );

      it('renders the source chip + short id, with the full id in the title', () => {
        renderTable({
          columns: sessionColumns,
          rows: [makeRow({ session_id: 'thread_x', session_source: 'codex' })],
        });
        const span = screen.getByTitle('thread_x');
        expect(span.textContent).toContain('codex');
        expect(span.textContent).toContain('thread_x');
      });

      it('truncates a long session id in the cell but keeps the full id in the title', () => {
        const longId = 'thread_abcdefghijklmnop';
        renderTable({
          columns: sessionColumns,
          rows: [makeRow({ session_id: longId, session_source: 'claude-code' })],
        });
        const span = screen.getByTitle(longId);
        expect(span.textContent).toContain('…');
        expect(span.textContent).not.toContain(longId);
        expect(span.getAttribute('title')).toBe(longId);
      });

      it('renders an em dash in the session column for a row without a session', () => {
        renderTable({
          columns: sessionColumns,
          rows: [
            makeRow({ session_id: undefined, session_source: undefined, agent_id: undefined }),
          ],
        });
        // Both the session and agent columns render "—"; there are two such cells.
        expect(screen.getAllByRole('cell', { name: '—' }).length).toBeGreaterThanOrEqual(2);
      });

      it('renders the agent id when present', () => {
        renderTable({ columns: sessionColumns, rows: [makeRow({ agent_id: 'agent-7' })] });
        expect(screen.getByRole('cell', { name: 'agent-7' })).toBeInTheDocument();
      });

      it('exposes a text filter on both the session and agent column headers', () => {
        renderTable({ columns: sessionColumns });
        expect(
          screen.getByRole('button', { name: `${t.listFilter}: ${t.activityColSession}` }),
        ).toBeInTheDocument();
        expect(
          screen.getByRole('button', { name: `${t.listFilter}: ${t.activityColAgent}` }),
        ).toBeInTheDocument();
      });
    });

    describe('service column (Phase 1 service accounts)', () => {
      const serviceColumns = ACTIVITY_COLUMNS.filter(
        (c) => (c.defaultVisible && c.id !== 'compare_cost') || c.id === 'service_name',
      );

      it('renders the service name when present', () => {
        renderTable({
          columns: serviceColumns,
          rows: [makeRow({ service_name: 'Nightly Batch' })],
        });
        expect(screen.getByRole('cell', { name: 'Nightly Batch' })).toBeInTheDocument();
      });

      it('renders an em dash when the row carries no service attribution', () => {
        renderTable({ columns: serviceColumns, rows: [makeRow({ service_name: undefined })] });
        expect(screen.getByRole('cell', { name: '—' })).toBeInTheDocument();
      });

      it('exposes a text filter on the service column header', () => {
        renderTable({ columns: serviceColumns });
        expect(
          screen.getByRole('button', { name: `${t.listFilter}: ${t.activityColService}` }),
        ).toBeInTheDocument();
      });
    });

    describe('energy_wh cell of a cluster request', () => {
      const energyColumns = ACTIVITY_COLUMNS.filter(
        (c) => (c.defaultVisible && c.id !== 'compare_cost') || c.id === 'energy_wh',
      );

      it('lists every host with its cost in a keyboard-reachable tooltip, hidden members by number', async () => {
        renderTable({
          columns: energyColumns,
          costUnit: 'eur_cent',
          currencyFactor: 1,
          rows: [
            makeRow({
              energy_wh: 7.913,
              energy_parts: [
                {
                  role: 'head',
                  server_name: 'GPU 1',
                  energy_wh: 3.1,
                  marginal_wh: 1.6,
                  energy_source: 'measured',
                  cost: 0.0008,
                },
                {
                  role: 'member',
                  member: 1,
                  energy_wh: 2.4,
                  marginal_wh: 1.4,
                  energy_source: 'estimated',
                  cost: 0.0005,
                },
                {
                  role: 'member',
                  member: 2,
                  server_name: 'Box B',
                  energy_wh: 2.413,
                  marginal_wh: 1.5,
                  energy_source: 'measured',
                  cost: 0.0003,
                },
              ],
            }),
          ],
        });
        const total = screen.getByTestId('energy-parts-req_1');
        expect(total).toHaveTextContent('7.913');
        expect(total.getAttribute('tabindex')).toBe('0');
        expect(total).toHaveAttribute('role', 'button');
        expect(total).toHaveAccessibleName(t.activityEnergyPartsLabel('7.913'));
        fireEvent.keyDown(document.body, { key: 'Tab' });
        act(() => total.focus());
        const tip = await screen.findByRole('tooltip');
        expect(tip).toHaveTextContent(t.activityEnergyPartsTitle);
        expect(tip).toHaveTextContent('GPU 1: 3.100 Wh');
        expect(tip).toHaveTextContent('0.0800 ct');
        expect(tip).toHaveTextContent(`${t.activityEnergyPartMember(1)}: 2.400 Wh`);
        expect(tip).toHaveTextContent(`${t.activityEnergyPartMember(1)}: 2.400 Wh · 0.0500 ct`);
        expect(tip).toHaveTextContent('Box B: 2.413 Wh');
        expect(tip).toHaveTextContent('0.0300 ct');
        // The source is the energy-source column's chip, with the same help.
        const chip = within(tip).getByText('estimated');
        fireEvent.mouseOver(chip);
        expect(await screen.findByText(t.energySourceHelpEstimated)).toBeInTheDocument();
        expect(total).toHaveAccessibleDescription(expect.stringContaining('Box B'));
      });

      it('keeps a single-host row a plain number', () => {
        renderTable({ columns: energyColumns, rows: [makeRow({ energy_wh: 2.5 })] });
        expect(screen.queryByTestId('energy-parts-req_1')).toBeNull();
        expect(screen.getByRole('cell', { name: '2.500' })).toBeInTheDocument();
      });
    });

    describe('energy_marginal_wh cell of a cluster request', () => {
      const marginalColumns = ACTIVITY_COLUMNS.filter(
        (c) => (c.defaultVisible && c.id !== 'compare_cost') || c.id === 'energy_marginal_wh',
      );

      it('lists the marginal energy of every host in the same keyboard-reachable tooltip', async () => {
        renderTable({
          columns: marginalColumns,
          rows: [
            makeRow({
              energy_wh: 7.913,
              energy_marginal_wh: 4.5,
              energy_parts: [
                {
                  role: 'head',
                  server_name: 'GPU 1',
                  energy_wh: 3.1,
                  marginal_wh: 1.6,
                  energy_source: 'measured',
                  cost: 0.0008,
                },
                {
                  role: 'member',
                  member: 1,
                  energy_wh: 2.4,
                  marginal_wh: 1.4,
                  energy_source: 'estimated',
                  cost: 0.0005,
                },
                {
                  role: 'member',
                  member: 2,
                  server_name: 'Box B',
                  energy_wh: 2.413,
                  marginal_wh: 1.5,
                  energy_source: 'measured',
                  cost: 0.0003,
                },
              ],
            }),
          ],
        });
        const total = screen.getByTestId('energy-marginal-parts-req_1');
        expect(total).toHaveTextContent('4.500');
        expect(total.getAttribute('tabindex')).toBe('0');
        expect(total).toHaveAttribute('role', 'button');
        expect(total).toHaveAccessibleName(t.activityEnergyMarginalPartsLabel('4.500'));
        fireEvent.keyDown(document.body, { key: 'Tab' });
        act(() => total.focus());
        const tip = await screen.findByRole('tooltip');
        expect(tip).toHaveTextContent(t.activityEnergyMarginalPartsTitle);
        expect(tip).toHaveTextContent('GPU 1: 1.600 Wh');
        expect(tip).toHaveTextContent(`${t.activityEnergyPartMember(1)}: 1.400 Wh`);
        expect(tip).toHaveTextContent('Box B: 1.500 Wh');
        // Cost is priced on the whole draw, so the marginal view shows none.
        expect(tip).not.toHaveTextContent('ct');
        expect(within(tip).getByText('estimated')).toBeInTheDocument();
      });

      it('keeps a single-host row a plain number', () => {
        renderTable({ columns: marginalColumns, rows: [makeRow({ energy_marginal_wh: 1.25 })] });
        expect(screen.queryByTestId('energy-marginal-parts-req_1')).toBeNull();
        expect(screen.getByRole('cell', { name: '1.250' })).toBeInTheDocument();
      });
    });

    describe('cost_eur column (currency-unit selector, T5)', () => {
      const costColumns = [...defaultColumns, ACTIVITY_COLUMNS.find((c) => c.id === 'cost_eur')!];

      it('renders a sub-cent cost via formatCost in eur_cent (4 decimals, not rounded away)', () => {
        renderTable({
          columns: costColumns,
          rows: [makeRow({ cost_eur: 0.0003 })],
          costUnit: 'eur_cent',
          currencyFactor: 1,
        });
        expect(screen.getByRole('cell', { name: '0.0300 ct' })).toBeInTheDocument();
      });

      it('renders the cost in USD when costUnit is usd, converted by the given factor', () => {
        renderTable({
          columns: costColumns,
          rows: [makeRow({ cost_eur: 0.0003 })],
          costUnit: 'usd',
          currencyFactor: 2,
        });
        expect(screen.getByRole('cell', { name: '$ 0.0006' })).toBeInTheDocument();
      });

      it('renders an em dash for a zero cost', () => {
        renderTable({ columns: costColumns, rows: [makeRow({ cost_eur: 0 })] });
        expect(screen.getByRole('cell', { name: '—' })).toBeInTheDocument();
      });

      it('renders an em dash when cost_eur is undefined', () => {
        renderTable({ columns: costColumns, rows: [makeRow({ cost_eur: undefined })] });
        expect(screen.getByRole('cell', { name: '—' })).toBeInTheDocument();
      });

      it('exposes a numeric range filter on the column header', () => {
        renderTable({ columns: costColumns });
        expect(
          screen.getByRole('button', { name: `${t.listFilter}: ${t.activityColCostEur}` }),
        ).toBeInTheDocument();
      });
    });

    describe('tokens_per_second / prompt_per_second (never-measured convention)', () => {
      const speedColumns = ACTIVITY_COLUMNS.filter(
        (c) =>
          (c.defaultVisible && c.id !== 'compare_cost') ||
          c.id === 'prompt_per_second' ||
          c.id === 'tokens_per_second',
      );

      it('renders an em dash, not 0.0, for a never-measured completed row', () => {
        renderTable({
          columns: speedColumns,
          rows: [makeRow({ prompt_per_second: 0, tokens_per_second: 0 })],
        });
        // Both columns render the shared em-dash; there are two such cells.
        expect(screen.getAllByRole('cell', { name: '—' })).toHaveLength(2);
        expect(screen.queryByRole('cell', { name: '0.0' })).not.toBeInTheDocument();
      });

      it('renders the measured rate with one decimal, like its sibling energy/cost cells', () => {
        renderTable({
          columns: speedColumns,
          rows: [makeRow({ prompt_per_second: 12.5, tokens_per_second: 40 })],
        });
        expect(screen.getByRole('cell', { name: '12.5' })).toBeInTheDocument();
        expect(screen.getByRole('cell', { name: '40.0' })).toBeInTheDocument();
      });
    });

    describe('billable unit (#70): a not-applicable is never a zero', () => {
      // Every column visible, so the billing pair and the token cells are all in the DOM.
      const allColumns = ACTIVITY_COLUMNS;
      // The data cells render in `allColumns` order, so a column id maps to a
      // cell INDEX -- which is what makes "this particular cell is an em dash"
      // assertable instead of "some cell on the row is".
      const cellFor = (row: HTMLElement, id: ColumnId) =>
        within(row).getAllByRole('cell')[allColumns.findIndex((c) => c.id === id)];

      it('renders an em dash for every token cell of a non-token row', () => {
        // A non-token row's token columns are 0 because tokens do not APPLY.
        // Printing "0" five times would make a not-applicable indistinguishable
        // from a token-metered request whose upstream reported no usage object.
        renderTable({
          rows: [
            makeRow({
              billing_unit: 'image',
              billing_quantity: 3,
              input_tokens: 0,
              output_tokens: 0,
              total_tokens: 0,
              cached_tokens: 0,
              cache_write_tokens: 0,
              prompt_per_second: 0,
              tokens_per_second: 0,
            }),
          ],
          columns: allColumns,
        });

        const row = screen.getAllByRole('row')[1];
        // Each of the five token cells specifically -- an em dash, not a bare 0.
        for (const id of [
          'total_tokens',
          'input_tokens',
          'output_tokens',
          'cached_tokens',
          'cache_write_tokens',
        ] as const) {
          expect(cellFor(row, id)).toHaveTextContent('\u2014');
        }
        expect(within(row).getByText('image')).toBeInTheDocument();
        expect(within(row).getByText('3')).toBeInTheDocument();
        expect(within(row).queryByText('0')).not.toBeInTheDocument();
      });

      it('renders token cells as numbers for a token-metered row', () => {
        renderTable({
          rows: [
            makeRow({ billing_unit: '', total_tokens: 30, input_tokens: 10, output_tokens: 20 }),
          ],
          columns: allColumns,
        });

        const row = screen.getAllByRole('row')[1];
        expect(within(row).getByText('30')).toBeInTheDocument();
        expect(within(row).getByText('10')).toBeInTheDocument();
        expect(within(row).getByText('20')).toBeInTheDocument();
      });

      it('explains a known energy source in a tooltip and invents none for an unknown value', async () => {
        renderTable({
          rows: [
            makeRow({ id: 'req_m', energy_source: 'measured' }),
            makeRow({ id: 'req_u', energy_source: 'unpriceable' }),
            makeRow({ id: 'req_x', energy_source: 'future_tier' }),
          ],
          columns: allColumns,
        });

        // The chip label is ALWAYS the raw wire value -- including the unknown one.
        expect(screen.getByText('measured')).toBeInTheDocument();
        expect(screen.getByText('unpriceable')).toBeInTheDocument();
        expect(screen.getByText('future_tier')).toBeInTheDocument();

        // An unknown value gets no tooltip at all: a wrong explanation is worse
        // than none. Asserted FIRST, while no tooltip has been opened yet, so a
        // still-open sibling tooltip cannot mask the absence.
        //
        // The delay is LOAD-BEARING, and a waitFor here would not be: an absence
        // assertion satisfies waitFor on its very first poll, at t=0, before
        // MUI's enterDelay could have mounted anything -- so it passes even when
        // the code DOES open a tooltip. Only waiting past the enter delay makes
        // the absence mean something.
        fireEvent.mouseOver(screen.getByText('future_tier'));
        await new Promise((resolve) => setTimeout(resolve, 400));
        expect(screen.queryByRole('tooltip')).not.toBeInTheDocument();

        // A known value gets its explanation on hover; MUI renders the Tooltip
        // content into a portal, so wait for it.
        fireEvent.mouseOver(screen.getByText('unpriceable'));
        expect(await screen.findByText(t.energySourceHelpUnpriceable)).toBeInTheDocument();
      });

      it('renders the billing pair as an em dash on a token-metered row', () => {
        renderTable({ rows: [makeRow()], columns: allColumns });
        const row = screen.getAllByRole('row')[1];
        // No producer writes a unit yet, so today every row reads "—/—" here.
        expect(cellFor(row, 'billing_unit')).toHaveTextContent('\u2014');
        expect(cellFor(row, 'billing_quantity')).toHaveTextContent('\u2014');
      });

      it('keys the quantity cell on the UNIT, so a measured zero reads as 0', () => {
        // Both directions of the one column that IS the measure. Guarding on the
        // VALUE instead would collapse them: a FAILED image request legitimately
        // has quantity 0, and it must not read like a request tokens do not
        // apply to. Every recordUsage error path passes a zero provider.Response,
        // so this is the common case for a non-token row, not a corner one.
        renderTable({
          rows: [
            makeRow({ id: 'req_tok', billing_unit: '', billing_quantity: 0 }),
            makeRow({ id: 'req_img', billing_unit: 'image', billing_quantity: 0 }),
          ],
          columns: allColumns,
        });

        const tokenRow = screen.getAllByRole('row')[1];
        const imageRow = screen.getAllByRole('row')[2];
        expect(cellFor(tokenRow, 'billing_quantity')).toHaveTextContent('\u2014');
        expect(cellFor(imageRow, 'billing_quantity')).toHaveTextContent('0');
        expect(cellFor(imageRow, 'billing_quantity')).not.toHaveTextContent('\u2014');
      });
    });
  });
}
