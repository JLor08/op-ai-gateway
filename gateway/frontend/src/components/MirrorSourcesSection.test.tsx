// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { MirrorSourcesSection } from './MirrorSourcesSection';
import { messages } from '../i18n';
import { PortalApiError, type MirrorSource } from '../api';
import { filesType, pypiType } from './mirror/__fixtures__/mirrorFixtures';

const t = messages.de;
afterEach(cleanup);

const existing: MirrorSource = {
  id: 'msrc_1',
  name: 'pypi',
  type: 'pypi',
  config: { base_url: 'https://pypi.org/simple' },
  redirect_hosts: ['files.pythonhosted.org'],
  variant_group: '',
  sync: true,
  served_by: [{ server_id: 'st1', name: 'Store A', priority: 2 }],
  created_at: '2026-12-01T00:00:00Z',
  updated_at: '2026-12-01T00:00:00Z',
};

function renderIt(extra: Record<string, unknown> = {}, sources: MirrorSource[] = []) {
  const api = {
    createMirrorSource: vi.fn(async () => existing),
    updateMirrorSource: vi.fn(async () => existing),
    deleteMirrorSource: vi.fn(async () => undefined),
    ...extra,
  };
  const onChanged = vi.fn();
  render(
    <MirrorSourcesSection
      t={t}
      api={api as never}
      types={[pypiType, filesType]}
      sources={sources}
      onChanged={onChanged}
    />,
  );
  return { api, onChanged };
}

function choosePreset(label: string) {
  fireEvent.mouseDown(screen.getByRole('combobox', { name: t.mirrorSourceAddFromPreset }));
  fireEvent.click(screen.getByRole('option', { name: label }));
}

describe('MirrorSourcesSection', () => {
  it('lists name, type, upstream, served by and the sync flag read-only', () => {
    renderIt({}, [existing]);
    const row = screen.getByRole('row', { name: /Store A/ });
    expect(within(row).getByText('https://pypi.org/simple')).toBeInTheDocument();
    expect(within(row).getByText('Store A (2)')).toBeInTheDocument();
    expect(within(row).getByText(t.mirrorYes)).toBeInTheDocument();
    expect(within(row).queryByRole('checkbox')).toBeNull();
  });

  it('fills the form from a preset and posts the exact body', async () => {
    const { api, onChanged } = renderIt();
    choosePreset('pytorch-cu128 (pypi)');
    const dialog = screen.getByRole('dialog');
    expect(within(dialog).getByLabelText(/^Name/)).toHaveValue('pytorch-cu128');
    expect(within(dialog).getByLabelText(/^base_url/)).toHaveValue(
      'https://download.pytorch.org/whl/cu128',
    );
    expect(within(dialog).getByLabelText(t.mirrorSourceRedirectHosts)).toHaveValue(
      'download.pytorch.org',
    );
    expect(within(dialog).getByLabelText(t.mirrorSourceVariantGroup)).toHaveValue('pytorch');
    fireEvent.click(within(dialog).getByRole('button', { name: t.mirrorSave }));
    await waitFor(() => expect(api.createMirrorSource).toHaveBeenCalledTimes(1));
    expect(api.createMirrorSource).toHaveBeenCalledWith({
      name: 'pytorch-cu128',
      type: 'pypi',
      config: { base_url: 'https://download.pytorch.org/whl/cu128' },
      redirect_hosts: ['download.pytorch.org'],
      variant_group: 'pytorch',
      sync: false,
    });
    await waitFor(() => expect(onChanged).toHaveBeenCalled());
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  });

  it('shows the mirror.name_taken label in the dialog', async () => {
    renderIt({
      createMirrorSource: vi.fn(async () => {
        throw new PortalApiError(409, 'mirror.name_taken', 'taken');
      }),
    });
    choosePreset('pypi (pypi)');
    fireEvent.click(screen.getByRole('button', { name: t.mirrorSave }));
    expect(
      await within(screen.getByRole('dialog')).findByText(
        `mirror.name_taken: ${t.errorMirrorNameTaken}`,
      ),
    ).toBeInTheDocument();
  });

  it('edits a source with PUT, keeping its sync flag', async () => {
    const { api } = renderIt({}, [existing]);
    fireEvent.click(screen.getByRole('button', { name: t.mirrorEdit }));
    const dialog = screen.getByRole('dialog');
    fireEvent.change(within(dialog).getByLabelText(t.mirrorSourceRedirectHosts), {
      target: { value: 'files.pythonhosted.org, mirror.example.test' },
    });
    fireEvent.click(within(dialog).getByRole('button', { name: t.mirrorSave }));
    await waitFor(() => expect(api.updateMirrorSource).toHaveBeenCalledTimes(1));
    expect(api.updateMirrorSource).toHaveBeenCalledWith('msrc_1', {
      name: 'pypi',
      type: 'pypi',
      config: { base_url: 'https://pypi.org/simple' },
      redirect_hosts: ['files.pythonhosted.org', 'mirror.example.test'],
      variant_group: '',
      sync: true,
    });
  });

  it('deletes after confirmation and shows a refusal', async () => {
    const { api } = renderIt(
      {
        deleteMirrorSource: vi.fn(async () => {
          throw new PortalApiError(409, 'mirror.source_in_use', 'in use');
        }),
      },
      [existing],
    );
    fireEvent.click(screen.getByRole('button', { name: t.mirrorDelete }));
    fireEvent.click(
      within(screen.getByRole('dialog')).getByRole('button', { name: t.mirrorDelete }),
    );
    await waitFor(() => expect(api.deleteMirrorSource).toHaveBeenCalledWith('msrc_1'));
    expect(
      await screen.findByText(`mirror.source_in_use: ${t.errorMirrorSourceInUse}`),
    ).toBeInTheDocument();
  });

  it('shows the unverified note for the files type only', () => {
    renderIt();
    fireEvent.click(screen.getByRole('button', { name: t.mirrorSourceAdd }));
    const dialog = screen.getByRole('dialog');
    expect(within(dialog).queryByText(t.mirrorUnverifiedTypeNote)).toBeNull();
    fireEvent.mouseDown(within(dialog).getByRole('combobox', { name: t.mirrorColType }));
    fireEvent.click(screen.getByRole('option', { name: 'files' }));
    expect(within(dialog).getByRole('status')).toHaveTextContent(t.mirrorUnverifiedTypeNote);
  });
});
