// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { StatTiles, formatEnergyWh } from './StatTiles';
import { SettingsMenu } from './SettingsMenu';
import {
  DEFAULT_TILE_ORDER,
  DEFAULT_HIDDEN_TILES,
  ACTIVITY_TILES,
  type TileId,
} from './activityTiles';
import { formatCost } from '../currency';
import { messages, type Locale } from '../i18n';
import type { StatTotals } from '../api';

// Default props threaded to every render() call below unless a test overrides them.
// hidden=[] shows every tile so the base label/count assertions stay meaningful;
// individual tests override `hidden`/`order` to exercise the new behaviour.
const defaultCostProps = { costUnit: 'eur_cent' as const, currencyFactor: 1 };
const showAll = { order: DEFAULT_TILE_ORDER, hidden: [] as TileId[] };

// Scope an assertion to ONE tile. StatTile renders its card as
// <Paper component="article">, so the label's closest <article> is exactly that
// tile -- `closest('div')` would escape to the surrounding tile GRID and make a
// per-tile assertion a page-wide one.
const tileFor = (label: string) => screen.getByText(label).closest('article') as HTMLElement;

const totals: StatTotals = {
  total_requests: 42,
  error_count: 3,
  cached_tokens: 111,
  cache_write_tokens: 55,
  input_tokens: 250,
  output_tokens: 900,
};

const totalsWithEnergy: StatTotals = {
  ...totals,
  total_energy_wh: 1500,
  total_cost_eur: 0.5,
};

afterEach(cleanup);

for (const locale of ['de', 'en'] as readonly Locale[]) {
  const t = messages[locale];

  describe(`StatTiles [${locale}]`, () => {
    it('renders all labelled totals when nothing is hidden', () => {
      render(<StatTiles t={t} totals={totals} {...showAll} {...defaultCostProps} />);
      for (const label of [
        t.activityTotalRequests,
        t.activityErrorCount,
        t.activityCachedTokens,
        t.activityCacheWriteTokens,
        t.activityInputTokens,
        t.activityOutputTokens,
      ]) {
        expect(screen.getByText(label)).toBeInTheDocument();
      }
      expect(screen.getByText('42')).toBeInTheDocument();
      expect(screen.getByText('3')).toBeInTheDocument();
      expect(screen.getByText('55')).toBeInTheDocument();
      expect(screen.getByText('111')).toBeInTheDocument();
      expect(screen.getByText('250')).toBeInTheDocument();
      expect(screen.getByText('900')).toBeInTheDocument();
    });

    it('renders exactly eight tiles and no running-connections tile without runningCount', () => {
      render(<StatTiles t={t} totals={totals} {...showAll} {...defaultCostProps} />);
      expect(screen.getAllByRole('article')).toHaveLength(8);
      expect(screen.queryByText(t.activityActiveTitle)).not.toBeInTheDocument();
    });

    it('prepends a leading running-connections tile when runningCount is provided', () => {
      render(
        <StatTiles t={t} totals={totals} runningCount={4} {...showAll} {...defaultCostProps} />,
      );
      const tiles = screen.getAllByRole('article');
      expect(tiles).toHaveLength(9);
      // The running-connections tile leads the row (first in DEFAULT_TILE_ORDER).
      expect(within(tiles[0]).getByText(t.activityActiveTitle)).toBeInTheDocument();
      expect(within(tiles[0]).getByText('4')).toBeInTheDocument();
    });

    it('renders the running-connections tile even at a zero count', () => {
      render(
        <StatTiles t={t} totals={totals} runningCount={0} {...showAll} {...defaultCostProps} />,
      );
      const tiles = screen.getAllByRole('article');
      expect(tiles).toHaveLength(9);
      expect(within(tiles[0]).getByText(t.activityActiveTitle)).toBeInTheDocument();
      expect(within(tiles[0]).getByText('0')).toBeInTheDocument();
    });

    describe('visibility (default-hidden Cache-Write) + order', () => {
      it('hides the cache_write_tokens tile with the default hidden set', () => {
        render(
          <StatTiles
            t={t}
            totals={totals}
            order={DEFAULT_TILE_ORDER}
            hidden={DEFAULT_HIDDEN_TILES}
            {...defaultCostProps}
          />,
        );
        // Cache-Write is the only default-hidden tile.
        expect(screen.queryByText(t.activityCacheWriteTokens)).not.toBeInTheDocument();
        // The other totals still render.
        expect(screen.getByText(t.activityTotalRequests)).toBeInTheDocument();
        expect(screen.getByText(t.activityInputTokens)).toBeInTheDocument();
        // No runningCount -> running skipped; 8 catalogue tiles minus cache_write = 7.
        expect(screen.getAllByRole('article')).toHaveLength(7);
      });

      it('renders the cache_write_tokens tile once removed from hidden', () => {
        render(
          <StatTiles
            t={t}
            totals={totals}
            order={DEFAULT_TILE_ORDER}
            hidden={[]}
            {...defaultCostProps}
          />,
        );
        expect(screen.getByText(t.activityCacheWriteTokens)).toBeInTheDocument();
        expect(screen.getByText('55')).toBeInTheDocument();
      });

      it('respects the given tile order', () => {
        // Put cost first, then input, then total_requests; the rest hidden.
        render(
          <StatTiles
            t={t}
            totals={totalsWithEnergy}
            order={['cost', 'input_tokens', 'total_requests'] as TileId[]}
            hidden={[] as TileId[]}
            {...defaultCostProps}
          />,
        );
        const tiles = screen.getAllByRole('article');
        expect(tiles).toHaveLength(3);
        expect(within(tiles[0]).getByText(t.activityCostTile)).toBeInTheDocument();
        expect(within(tiles[1]).getByText(t.activityInputTokens)).toBeInTheDocument();
        expect(within(tiles[2]).getByText(t.activityTotalRequests)).toBeInTheDocument();
      });

      it('uses a responsive auto-fit grid', () => {
        render(<StatTiles t={t} totals={totals} {...showAll} {...defaultCostProps} />);
        const section = screen.getByLabelText(t.activityStatsLabel);
        expect(section).toHaveStyle({
          gridTemplateColumns: 'repeat(auto-fit, minmax(160px, 1fr))',
        });
      });
    });

    describe('energy + cost tiles (P3 T2 / currency-unit selector T5)', () => {
      it('renders a total-energy tile in Wh and a total-cost tile via formatCost', () => {
        render(<StatTiles t={t} totals={totalsWithEnergy} {...showAll} {...defaultCostProps} />);
        expect(screen.getByText(t.activityEnergyTile)).toBeInTheDocument();
        expect(screen.getByText(t.activityCostTile)).toBeInTheDocument();
        expect(screen.getByText(formatEnergyWh(1500))).toBeInTheDocument();
        expect(screen.getByText(formatCost(0.5, 'eur_cent', 1))).toBeInTheDocument();
      });

      it('renders the cost tile in the given unit/factor (e.g. eur)', () => {
        render(
          <StatTiles
            t={t}
            totals={totalsWithEnergy}
            {...showAll}
            costUnit="eur"
            currencyFactor={1}
          />,
        );
        expect(screen.getByText('€ 0.5000')).toBeInTheDocument();
        expect(screen.getByText(formatCost(0.5, 'eur', 1))).toBeInTheDocument();
      });

      it('adds vendor EUR cost to the cost tile with a breakdown tooltip and a USD suffix', () => {
        render(
          <StatTiles
            t={t}
            totals={{
              ...totalsWithEnergy,
              total_vendor_cost_eur: 0.25,
              total_vendor_cost_usd: 0.03,
            }}
            {...showAll}
            costUnit="eur"
            currencyFactor={1}
          />,
        );
        const tile = tileFor(t.activityCostTile);
        expect(within(tile).getByText('€ 0.7500 + $ 0.0300')).toBeInTheDocument();
        const tip =
          locale === 'de'
            ? 'Strom € 0.5000 · Anbieter € 0.2500 + $ 0.0300'
            : 'Energy € 0.5000 · Providers € 0.2500 + $ 0.0300';
        expect(within(tile).getByLabelText(tip)).toBeInTheDocument();
      });

      it('marks the cost tile and its tooltip with "≈" when the vendor cost is an estimate', () => {
        render(
          <StatTiles
            t={t}
            totals={{
              ...totalsWithEnergy,
              total_vendor_cost_eur: 0.25,
              total_vendor_cost_usd: 0.03,
              total_vendor_cost_estimated: true,
            }}
            {...showAll}
            costUnit="eur"
            currencyFactor={1}
          />,
        );
        const tile = tileFor(t.activityCostTile);
        expect(within(tile).getByText('≈ € 0.7500 + $ 0.0300')).toBeInTheDocument();
        const tip =
          locale === 'de'
            ? 'Strom € 0.5000 · Anbieter ≈ € 0.2500 + $ 0.0300'
            : 'Energy € 0.5000 · Providers ≈ € 0.2500 + $ 0.0300';
        expect(within(tile).getByLabelText(tip)).toBeInTheDocument();
      });

      it('has no "≈" on an exact (api-key) vendor cost', () => {
        render(
          <StatTiles
            t={t}
            totals={{
              ...totalsWithEnergy,
              total_vendor_cost_eur: 0.25,
              total_vendor_cost_estimated: false,
            }}
            {...showAll}
            costUnit="eur"
            currencyFactor={1}
          />,
        );
        const tile = tileFor(t.activityCostTile);
        expect(within(tile).getByText('€ 0.7500')).toBeInTheDocument();
        expect(within(tile).queryByText(/≈/)).toBeNull();
        expect(
          within(tile).getByText('€ 0.7500').closest('[aria-label]')?.getAttribute('aria-label'),
        ).not.toContain('≈');
      });

      it('notes requests left out for lack of a price in the cost tile tooltip', () => {
        render(
          <StatTiles
            t={t}
            totals={{ ...totalsWithEnergy, vendor_unpriced_requests: 4 }}
            {...showAll}
            costUnit="eur"
            currencyFactor={1}
          />,
        );
        const note =
          locale === 'de'
            ? '4 Anfragen ohne Preis nicht enthalten'
            : '4 requests without a price not included';
        const el = within(tileFor(t.activityCostTile)).getByText('€ 0.5000');
        expect(el.closest('[aria-label]')?.getAttribute('aria-label')).toContain(note);
      });

      it('has no suffix when there is no USD vendor cost', () => {
        render(
          <StatTiles
            t={t}
            totals={{ ...totalsWithEnergy, total_vendor_cost_eur: 0.25 }}
            {...showAll}
            costUnit="eur"
            currencyFactor={1}
          />,
        );
        expect(within(tileFor(t.activityCostTile)).getByText('€ 0.7500')).toBeInTheDocument();
      });

      it('formats energy in kWh once at or above 1000 Wh', () => {
        expect(formatEnergyWh(999)).toBe('999.0 Wh');
        expect(formatEnergyWh(1000)).toBe('1.00 kWh');
        expect(formatEnergyWh(2500)).toBe('2.50 kWh');
      });

      it('defaults both the energy and the cost tile to an em dash when the totals omit them', () => {
        render(<StatTiles t={t} totals={totals} {...showAll} {...defaultCostProps} />);
        // An absent energy total is UNKNOWN, not zero. It now matches
        // formatCost's long-standing 0/undefined convention instead of
        // contradicting it. Assert per TILE rather than counting em dashes, so
        // this stays as specific as the assertion it replaces.
        expect(formatEnergyWh(0)).toBe('—');
        expect(within(tileFor(t.activityEnergyTile)).getByText('—')).toBeInTheDocument();
        // total_cost_eur is undefined -> formatCost renders "—" (0/undefined convention).
        expect(within(tileFor(t.activityCostTile)).getByText('—')).toBeInTheDocument();
      });

      it('dashes the token tiles when nothing in the population is token-metered', async () => {
        render(
          <StatTiles
            t={t}
            totals={{ ...totals, total_requests: 10, non_token_requests: 10 }}
            {...showAll}
            {...defaultCostProps}
          />,
        );
        // Assert per tile, not by counting em dashes on the page.
        for (const label of [
          t.activityCachedTokens,
          t.activityCacheWriteTokens,
          t.activityInputTokens,
          t.activityOutputTokens,
        ]) {
          expect(within(tileFor(label)).getByText('—')).toBeInTheDocument();
        }
        // A tile has the least context of any surface, so the dash must say why
        // it is a dash -- the glyph on its own was never the requirement.
        fireEvent.mouseOver(within(tileFor(t.activityInputTokens)).getByText('—'));
        expect(await screen.findByText(t.activityNotTokenMetered)).toBeInTheDocument();
      });

      it('marks the token tiles when the population is mixed', async () => {
        render(
          <StatTiles
            t={t}
            totals={{ ...totals, total_requests: 10, non_token_requests: 4, input_tokens: 100 }}
            {...showAll}
            {...defaultCostProps}
          />,
        );
        expect(within(tileFor(t.activityInputTokens)).getByText('100*')).toBeInTheDocument();
        // And the marker explains itself, naming the count it excludes.
        fireEvent.mouseOver(within(tileFor(t.activityInputTokens)).getByText('100*'));
        expect(await screen.findByText(t.activityMixedUnitsHint(4))).toBeInTheDocument();
      });
    });
  });

  // The reconcileHiddenTiles crash-safety guard that used to live in
  // activityTiles.ts is now the generic reconcileHiddenIds in
  // shared/useColumnSettings.ts (see useColumnSettings.test.tsx for its coverage).

  describe(`SettingsMenu [${locale}]`, () => {
    const items = ACTIVITY_TILES.map((x) => ({
      id: x.id,
      label: t[x.labelKey as keyof typeof t] as string,
    }));
    const menuProps = {
      items,
      hidden: [] as string[],
      order: DEFAULT_TILE_ORDER as string[],
      buttonLabel: t.activityTilesButton,
      title: t.activityTilesTitle,
      resetLabel: t.listColumnsReset,
      moveLeftLabel: t.listColumnMoveLeft,
      moveRightLabel: t.listColumnMoveRight,
    };

    it('toggles an item and resets via the menu', () => {
      const onToggle = vi.fn();
      const onReorder = vi.fn();
      const onReset = vi.fn();
      render(
        <SettingsMenu {...menuProps} onToggle={onToggle} onReorder={onReorder} onReset={onReset} />,
      );

      // Menu is closed until the trigger button is clicked.
      expect(screen.queryByText(t.activityTilesTitle)).not.toBeInTheDocument();
      fireEvent.click(screen.getByLabelText(t.activityTilesButton));
      expect(screen.getByText(t.activityTilesTitle)).toBeInTheDocument();

      // Toggling the Cache-Write checkbox calls onToggle with its id.
      fireEvent.click(screen.getByLabelText(t.activityCacheWriteTokens));
      expect(onToggle).toHaveBeenCalledWith('cache_write_tokens');

      fireEvent.click(screen.getByText(t.listColumnsReset));
      expect(onReset).toHaveBeenCalledTimes(1);
    });
  });
}
