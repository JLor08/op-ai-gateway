// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { MirrorProfilesSection } from './MirrorProfilesSection';
import { messages } from '../i18n';
import { PortalApiError } from '../api';
import type { MirrorProfile, MirrorSource } from '../api';
import {
  aptType,
  filesType,
  hfType,
  ociType,
  pypiType,
} from './mirror/__fixtures__/mirrorFixtures';

const t = messages.de;
afterEach(cleanup);

function source(id: string, name: string, type = 'pypi'): MirrorSource {
  return {
    id,
    name,
    type,
    config: { base_url: `https://${name}.example.test/simple` },
    redirect_hosts: [],
    variant_group: '',
    sync: false,
    served_by: [],
    created_at: '2026-12-01T00:00:00Z',
    updated_at: '2026-12-01T00:00:00Z',
  };
}
const sources = [
  source('s1', 'pypi'),
  source('s2', 'pytorch-cu128'),
  source('h1', 'hf', 'huggingface'),
  source('h2', 'hf-eu', 'huggingface'),
  source('f1', 'github', 'files'),
  source('a1', 'ubuntu', 'apt'),
  source('o1', 'dockerhub', 'oci'),
];

const profile: MirrorProfile = {
  id: 'p1',
  name: 'cuda',
  target: { platform: 'linux-x86_64', python_version: '3.12', manylinux: '2_28' },
  sources: [
    { source_id: 's1', name: 'pypi', type: 'pypi', primary: true },
    { source_id: 's2', name: 'pytorch-cu128', type: 'pypi', primary: false },
  ],
  prefill: [{ type: 'pypi', spec: 'torch==2.5.1' }],
  assigned_servers: [{ server_id: 'ai1', name: 'GPU 1' }],
  created_at: '2026-12-01T00:00:00Z',
  updated_at: '2026-12-01T00:00:00Z',
};

function renderIt(profiles: MirrorProfile[] = [profile], extra: Record<string, unknown> = {}) {
  const api = {
    createMirrorProfile: vi.fn(async () => profile),
    updateMirrorProfile: vi.fn(async () => profile),
    deleteMirrorProfile: vi.fn(async () => undefined),
    listMirrorPrefillRuns: vi.fn(async () => []),
    startMirrorPrefill: vi.fn(),
    ...extra,
  };
  render(
    <MirrorProfilesSection
      t={t}
      api={api as never}
      types={[pypiType, hfType, filesType, aptType, ociType]}
      sources={sources}
      profiles={profiles}
      onChanged={vi.fn()}
    />,
  );
  return api;
}

function addSource(name: string, type = 'pypi') {
  fireEvent.mouseDown(screen.getByRole('combobox', { name: t.mirrorProfileAddSource }));
  fireEvent.click(screen.getByRole('option', { name: `${name} (${type})` }));
}

describe('MirrorProfilesSection', () => {
  it('lists the profile with its ordered sources, primary, target and servers', async () => {
    renderIt();
    const row = screen.getByRole('row', { name: /GPU 1/ });
    expect(within(row).getByText(`pypi (${t.mirrorPrimary}) → pytorch-cu128`)).toBeInTheDocument();
    expect(
      within(row).getByText('platform=linux-x86_64, python_version=3.12, manylinux=2_28'),
    ).toBeInTheDocument();
    // One prefill panel per profile.
    expect(
      await screen.findByRole('region', { name: t.mirrorPrefillPanelTitle('cuda') }),
    ).toBeInTheDocument();
  });

  it('reorders the sources with up/down and sends the new order', async () => {
    const api = renderIt();
    fireEvent.click(screen.getByRole('button', { name: t.mirrorEdit }));
    const dialog = screen.getByRole('dialog');
    fireEvent.click(within(dialog).getByRole('button', { name: t.mirrorMoveUp('pytorch-cu128') }));
    const items = within(within(dialog).getByRole('list', { name: t.mirrorColSources }))
      .getAllByRole('listitem')
      .map((li) => li.getAttribute('data-testid'));
    expect(items).toEqual(['mirror-profile-source-pytorch-cu128', 'mirror-profile-source-pypi']);
    fireEvent.click(within(dialog).getByRole('button', { name: t.mirrorSave }));
    await waitFor(() => expect(api.updateMirrorProfile).toHaveBeenCalledTimes(1));
    expect(api.updateMirrorProfile).toHaveBeenCalledWith('p1', {
      name: 'cuda',
      target: { platform: 'linux-x86_64', python_version: '3.12', manylinux: '2_28' },
      sources: [
        { source_id: 's2', primary: false },
        { source_id: 's1', primary: true },
      ],
      prefill: [{ type: 'pypi', spec: 'torch==2.5.1' }],
    });
  });

  it('keeps the primary toggle single-select', async () => {
    const api = renderIt();
    fireEvent.click(screen.getByRole('button', { name: t.mirrorEdit }));
    const dialog = screen.getByRole('dialog');
    const first = within(dialog).getByRole('checkbox', { name: t.mirrorPrimaryFor('pypi') });
    const second = within(dialog).getByRole('checkbox', {
      name: t.mirrorPrimaryFor('pytorch-cu128'),
    });
    expect(first).toBeChecked();
    expect(second).not.toBeChecked();
    fireEvent.click(second);
    expect(first).not.toBeChecked();
    expect(second).toBeChecked();
    fireEvent.click(within(dialog).getByRole('button', { name: t.mirrorSave }));
    await waitFor(() => expect(api.updateMirrorProfile).toHaveBeenCalledTimes(1));
    expect(api.updateMirrorProfile).toHaveBeenCalledWith(
      'p1',
      expect.objectContaining({
        sources: [
          { source_id: 's1', primary: false },
          { source_id: 's2', primary: true },
        ],
      }),
    );
  });

  it('renders the target fields from the descriptor with the default 2_28 and posts a new profile', async () => {
    const api = renderIt([]);
    fireEvent.click(screen.getByRole('button', { name: t.mirrorProfileAdd }));
    const dialog = screen.getByRole('dialog');
    fireEvent.change(within(dialog).getByLabelText(/^Name/), { target: { value: 'cpu' } });
    // No source yet: no target fields.
    expect(within(dialog).queryByRole('combobox', { name: /manylinux/ })).toBeNull();
    addSource('pypi');
    expect(within(dialog).getByRole('combobox', { name: /^platform/ })).toBeInTheDocument();
    expect(within(dialog).getByLabelText(/^python_version/)).toHaveValue('');
    expect(within(dialog).getByRole('combobox', { name: /manylinux/ })).toHaveTextContent('2_28');
    // The first pypi source becomes the primary.
    expect(
      within(dialog).getByRole('checkbox', { name: t.mirrorPrimaryFor('pypi') }),
    ).toBeChecked();

    fireEvent.mouseDown(within(dialog).getByRole('combobox', { name: /^platform/ }));
    fireEvent.click(screen.getByRole('option', { name: 'linux-aarch64' }));
    fireEvent.change(within(dialog).getByLabelText(/^python_version/), {
      target: { value: '3.12' },
    });
    fireEvent.click(within(dialog).getByRole('button', { name: t.mirrorPrefillAddEntry }));
    fireEvent.change(within(dialog).getByLabelText(t.mirrorPrefillSpec), {
      target: { value: ' numpy ' },
    });
    fireEvent.click(within(dialog).getByRole('button', { name: t.mirrorSave }));
    await waitFor(() => expect(api.createMirrorProfile).toHaveBeenCalledTimes(1));
    expect(api.createMirrorProfile).toHaveBeenCalledWith({
      name: 'cpu',
      target: { platform: 'linux-aarch64', python_version: '3.12', manylinux: '2_28' },
      sources: [{ source_id: 's1', primary: true }],
      prefill: [{ type: 'pypi', spec: 'numpy' }],
    });
  });

  it('keeps the rows after a removed middle prefill row, and sends no row id', async () => {
    const withThree: MirrorProfile = {
      ...profile,
      prefill: [
        { type: 'pypi', spec: 'alpha' },
        { type: 'pypi', spec: 'beta' },
        { type: 'pypi', spec: 'gamma' },
      ],
    };
    const api = renderIt([withThree]);
    fireEvent.click(screen.getByRole('button', { name: t.mirrorEdit }));
    const dialog = screen.getByRole('dialog');
    const specs = () => within(dialog).getAllByLabelText(t.mirrorPrefillSpec) as HTMLInputElement[];
    // Typed input on the last row must stay with that row.
    fireEvent.change(specs()[2], { target: { value: 'gamma==1' } });
    const [first, , last] = specs();
    fireEvent.click(within(dialog).getByRole('button', { name: t.mirrorPrefillRemoveEntry(2) }));
    expect(specs().map((i) => i.value)).toEqual(['alpha', 'gamma==1']);
    // The rows after the removed one are the same inputs, not re-used ones.
    expect(specs()[0]).toBe(first);
    expect(specs()[1]).toBe(last);
    fireEvent.click(within(dialog).getByRole('button', { name: t.mirrorSave }));
    await waitFor(() => expect(api.updateMirrorProfile).toHaveBeenCalledTimes(1));
    expect(api.updateMirrorProfile).toHaveBeenCalledWith(
      'p1',
      expect.objectContaining({
        prefill: [
          { type: 'pypi', spec: 'alpha' },
          { type: 'pypi', spec: 'gamma==1' },
        ],
      }),
    );
  });

  it('marks the first of two huggingface sources primary and offers the radio for HF only', () => {
    renderIt([]);
    fireEvent.click(screen.getByRole('button', { name: t.mirrorProfileAdd }));
    const dialog = screen.getByRole('dialog');
    addSource('hf', 'huggingface');
    addSource('hf-eu', 'huggingface');
    addSource('github', 'files');
    expect(within(dialog).getByRole('checkbox', { name: t.mirrorPrimaryFor('hf') })).toBeChecked();
    expect(
      within(dialog).getByRole('checkbox', { name: t.mirrorPrimaryFor('hf-eu') }),
    ).not.toBeChecked();
    // files carries no primary in the descriptors.
    expect(
      within(dialog).queryByRole('checkbox', { name: t.mirrorPrimaryFor('github') }),
    ).toBeNull();
  });

  it('saves a huggingface row as the formatted JSON spec and a files row likewise', async () => {
    const api = renderIt([]);
    fireEvent.click(screen.getByRole('button', { name: t.mirrorProfileAdd }));
    const dialog = screen.getByRole('dialog');
    fireEvent.change(within(dialog).getByLabelText(/^Name/), { target: { value: 'models' } });
    addSource('hf', 'huggingface');
    addSource('github', 'files');
    fireEvent.click(within(dialog).getByRole('button', { name: t.mirrorPrefillAddEntry }));
    fireEvent.change(within(dialog).getByLabelText(t.mirrorPrefillRepo), {
      target: { value: 'org/m' },
    });
    fireEvent.change(within(dialog).getByLabelText(t.mirrorPrefillRevision), {
      target: { value: 'main' },
    });
    fireEvent.change(within(dialog).getByLabelText(t.mirrorPrefillInclude, { exact: false }), {
      target: { value: '*.json, *.safetensors' },
    });
    fireEvent.click(within(dialog).getByRole('button', { name: t.mirrorPrefillAddEntry }));
    fireEvent.mouseDown(within(dialog).getAllByRole('combobox', { name: t.mirrorColType })[1]);
    fireEvent.click(screen.getByRole('option', { name: 'files' }));
    fireEvent.change(within(dialog).getByLabelText(t.mirrorPrefillUrl, { exact: false }), {
      target: { value: 'https://github.com/o/r/releases/download/v1/a.bin' },
    });
    fireEvent.click(within(dialog).getByRole('button', { name: t.mirrorSave }));
    await waitFor(() => expect(api.createMirrorProfile).toHaveBeenCalledTimes(1));
    expect(api.createMirrorProfile).toHaveBeenCalledWith({
      name: 'models',
      target: {},
      sources: [
        { source_id: 'h1', primary: true },
        { source_id: 'f1', primary: false },
      ],
      prefill: [
        {
          type: 'huggingface',
          spec: '{"repo":"org/m","repo_type":"model","revision":"main","include":["*.json","*.safetensors"],"exclude":[]}',
        },
        { type: 'files', spec: '{"url":"https://github.com/o/r/releases/download/v1/a.bin"}' },
      ],
    });
  });

  it('shows the port offset of an oci source in the editor', () => {
    const withOci: MirrorProfile = {
      ...profile,
      target: { oci_platform: 'linux/amd64' },
      sources: [
        { source_id: 'o1', name: 'dockerhub', type: 'oci', primary: false, port_offset: 1 },
      ],
      prefill: [{ type: 'oci', spec: 'ubuntu:24.04' }],
    };
    renderIt([withOci]);
    fireEvent.click(screen.getByRole('button', { name: t.mirrorEdit }));
    const dialog = screen.getByRole('dialog');
    expect(dialog.textContent).toContain(t.mirrorProfilePortOffset(1));
    expect(within(dialog).getByText(t.mirrorPrefillOciPlatform('linux/amd64'))).toBeTruthy();
  });

  it('fills the oci platform from the descriptor default, not a literal', async () => {
    const api = renderIt([]);
    fireEvent.click(screen.getByRole('button', { name: t.mirrorProfileAdd }));
    const dialog = screen.getByRole('dialog');
    fireEvent.change(within(dialog).getByLabelText(/^Name/), { target: { value: 'imgs' } });
    addSource('dockerhub', 'oci');
    fireEvent.click(within(dialog).getByRole('button', { name: t.mirrorPrefillAddEntry }));
    expect(within(dialog).getByText(t.mirrorPrefillOciPlatform('linux/amd64'))).toBeTruthy();
    expect(api.createMirrorProfile).not.toHaveBeenCalled();
  });

  it('saves an apt row as a plain spec', async () => {
    const api = renderIt([]);
    fireEvent.click(screen.getByRole('button', { name: t.mirrorProfileAdd }));
    const dialog = screen.getByRole('dialog');
    fireEvent.change(within(dialog).getByLabelText(/^Name/), { target: { value: 'debs' } });
    addSource('ubuntu', 'apt');
    fireEvent.change(within(dialog).getByLabelText(/^codename/), { target: { value: 'noble' } });
    fireEvent.click(within(dialog).getByRole('button', { name: t.mirrorPrefillAddEntry }));
    fireEvent.change(within(dialog).getByLabelText(t.mirrorPrefillAptPackage), {
      target: { value: 'curl' },
    });
    fireEvent.click(within(dialog).getByRole('button', { name: t.mirrorSave }));
    await waitFor(() => expect(api.createMirrorProfile).toHaveBeenCalledTimes(1));
    expect(api.createMirrorProfile).toHaveBeenCalledWith(
      expect.objectContaining({ prefill: [{ type: 'apt', spec: 'curl' }] }),
    );
  });

  it('surfaces the gateway refusal of an uncovered files entry', async () => {
    const api = renderIt([], {
      createMirrorProfile: vi.fn(async () => {
        throw new PortalApiError(
          400,
          'mirror.invalid',
          'files entry 1 is not below a files source',
        );
      }),
    });
    fireEvent.click(screen.getByRole('button', { name: t.mirrorProfileAdd }));
    const dialog = screen.getByRole('dialog');
    fireEvent.change(within(dialog).getByLabelText(/^Name/), { target: { value: 'x' } });
    addSource('github', 'files');
    fireEvent.click(within(dialog).getByRole('button', { name: t.mirrorPrefillAddEntry }));
    fireEvent.change(within(dialog).getByLabelText(t.mirrorPrefillUrl, { exact: false }), {
      target: { value: 'https://elsewhere.example.test/a.bin' },
    });
    fireEvent.click(within(dialog).getByRole('button', { name: t.mirrorSave }));
    expect(
      await within(dialog).findByText(/files entry 1 is not below a files source/),
    ).toBeInTheDocument();
    expect(api.createMirrorProfile).toHaveBeenCalledWith(
      expect.objectContaining({
        prefill: [{ type: 'files', spec: '{"url":"https://elsewhere.example.test/a.bin"}' }],
      }),
    );
  });

  it('resets the spec when the entry type changes', async () => {
    const api = renderIt([]);
    fireEvent.click(screen.getByRole('button', { name: t.mirrorProfileAdd }));
    const dialog = screen.getByRole('dialog');
    fireEvent.change(within(dialog).getByLabelText(/^Name/), { target: { value: 'x' } });
    addSource('pypi');
    addSource('hf', 'huggingface');
    fireEvent.click(within(dialog).getByRole('button', { name: t.mirrorPrefillAddEntry }));
    fireEvent.change(within(dialog).getByLabelText(t.mirrorPrefillSpec), {
      target: { value: 'numpy' },
    });
    fireEvent.mouseDown(within(dialog).getByRole('combobox', { name: t.mirrorColType }));
    fireEvent.click(screen.getByRole('option', { name: 'huggingface' }));
    expect(within(dialog).getByLabelText(t.mirrorPrefillRepo)).toHaveValue('');
    fireEvent.click(within(dialog).getByRole('button', { name: t.mirrorSave }));
    await waitFor(() => expect(api.createMirrorProfile).toHaveBeenCalledTimes(1));
    // The reset row is blank, so it is dropped rather than sent as 'numpy'.
    expect(api.createMirrorProfile).toHaveBeenCalledWith(expect.objectContaining({ prefill: [] }));
  });
});
