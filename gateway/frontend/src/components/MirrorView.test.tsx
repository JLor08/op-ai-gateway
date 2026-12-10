// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { MirrorView } from './MirrorView';
import { messages } from '../i18n';
import { PortalApiError } from '../api';
import { pypiType } from './mirror/__fixtures__/mirrorFixtures';

const t = messages.de;
afterEach(cleanup);

function api(extra: Record<string, unknown> = {}) {
  return {
    listMirrorTypes: vi.fn(async () => [pypiType]),
    listMirrorSources: vi.fn(async () => []),
    listMirrorProfiles: vi.fn(async () => []),
    createMirrorSource: vi.fn(),
    updateMirrorSource: vi.fn(),
    deleteMirrorSource: vi.fn(),
    createMirrorProfile: vi.fn(),
    updateMirrorProfile: vi.fn(),
    deleteMirrorProfile: vi.fn(),
    listMirrorPrefillRuns: vi.fn(async () => []),
    startMirrorPrefill: vi.fn(),
    ...extra,
  };
}

describe('MirrorView', () => {
  it('loads types, sources and profiles and shows both sections', async () => {
    const a = api();
    render(<MirrorView t={t} api={a as never} />);
    expect(screen.getByRole('heading', { name: t.mirrorSourcesTitle })).toBeInTheDocument();
    expect(screen.getByRole('heading', { name: t.mirrorProfilesTitle })).toBeInTheDocument();
    await waitFor(() => expect(a.listMirrorTypes).toHaveBeenCalled());
    expect(a.listMirrorSources).toHaveBeenCalled();
    expect(a.listMirrorProfiles).toHaveBeenCalled();
    // A preset of a reported type is offered.
    expect(
      await screen.findByRole('combobox', { name: t.mirrorSourceAddFromPreset }),
    ).toBeInTheDocument();
  });

  it('shows a load failure by its label', async () => {
    render(
      <MirrorView
        t={t}
        api={
          api({
            listMirrorSources: vi.fn(async () => {
              throw new PortalApiError(403, 'principal.forbidden', 'forbidden');
            }),
          }) as never
        }
      />,
    );
    expect(await screen.findByText(/^principal\.forbidden: /)).toBeInTheDocument();
  });
});

describe('mirror view registration', () => {
  it('is a nav entry at /mirror for an elevated system admin only', async () => {
    const { navItems, viewRegistry } = await import('./views');
    const item = navItems.find((i) => i.id === 'mirror');
    expect(item?.href).toBe('/mirror');
    expect(messages.de[item!.labelKey]).toBe('Mirror');
    const ctx = (isAdmin: boolean, systemAdminMode: boolean) =>
      ({ isAdmin, systemAdminMode }) as Parameters<typeof viewRegistry.mirror.gate>[0];
    expect(viewRegistry.mirror.gate(ctx(false, false))).toBe(false);
    expect(viewRegistry.mirror.gate(ctx(true, false))).toBe(false);
    expect(viewRegistry.mirror.gate(ctx(true, true))).toBe(true);
  });
});
