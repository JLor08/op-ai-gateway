// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ServerMirrorSection } from './ServerMirrorSection';
import { messages } from '../i18n';
import type { MirrorProfile, ServerMirror } from '../api';

const t = messages.de;

const server = { id: 'ai1', name: 'GPU 1' };
// The gateway's rendering, quoted for the shell: shown and copied verbatim.
const nativeCommand =
  "sudo '/opt/op ai/op-ai-server-agent' mirror-setup --port 7480 --system-tools --pypi pypi --containers";

// The agent's container environment: the host's, with the bridge address.
const containerEnvLines = [
  'OP_MIRROR_URL=http://172.17.0.1:7480/',
  'OP_MIRROR_PYPI_URL=http://172.17.0.1:7480/pypi/',
  'OP_MIRROR_PIP_INDEX_URL=http://172.17.0.1:7480/pypi/simple/',
  'OP_MIRROR_CA_FILE=',
  'PIP_INDEX_URL=http://172.17.0.1:7480/pypi/simple/',
  'PIP_EXTRA_INDEX_URL=http://172.17.0.1:7480/pytorch-cu128/simple/',
  'UV_DEFAULT_INDEX=http://172.17.0.1:7480/pypi/simple/',
  'UV_INDEX=pytorch-cu128=http://172.17.0.1:7480/pytorch-cu128/simple/',
  'UV_INDEX_STRATEGY=unsafe-best-match',
  'OP_MIRROR_HUGGINGFACE_URL=http://172.17.0.1:7480/huggingface/',
  'OP_MIRROR_FILES_URL=http://172.17.0.1:7480/files/',
  'HF_ENDPOINT=http://172.17.0.1:7480/huggingface/',
  'HF_HUB_DISABLE_XET=1',
];

function mirror(over: Partial<ServerMirror> = {}): ServerMirror {
  return {
    server_id: 'ai1',
    profile_id: 'p1',
    profile_name: 'cuda',
    container_access: true,
    key_created_at: '2026-12-01T00:00:00Z',
    declared: true,
    client: {
      port: 7480,
      listening: true,
      container_access: true,
      bridge_addr: '172.17.0.1',
      container_env: containerEnvLines,
      key_held: true,
      sources: [{ name: 'pypi', state: 'ok', active_server_id: 'st1' }],
      config: [
        {
          target: 'native',
          state: 'user_owned',
          files: [{ name: 'pip.conf', state: 'user_owned' }],
        },
      ],
      setup: [
        {
          target: 'native',
          binary: '/opt/op ai/op-ai-server-agent',
          state: 'outdated',
          port: 7480,
          system_tools: true,
          containers: false,
        },
        {
          target: 'wsl:Ubuntu-24.04',
          binary: '/usr/local/bin/op-ai-server-agent',
          state: 'current',
          port: 7480,
          system_tools: true,
          containers: true,
        },
      ],
    },
    setup_commands: [{ target: 'native', command: nativeCommand }],
    no_network_path: [],
    ...over,
  };
}

const profiles: MirrorProfile[] = [
  {
    id: 'p1',
    name: 'cuda',
    target: {},
    sources: [],
    prefill: [],
    assigned_servers: [],
    created_at: '2026-12-01T00:00:00Z',
    updated_at: '2026-12-01T00:00:00Z',
  },
  {
    id: 'p2',
    name: 'cpu',
    target: {},
    sources: [],
    prefill: [],
    assigned_servers: [],
    created_at: '2026-12-01T00:00:00Z',
    updated_at: '2026-12-01T00:00:00Z',
  },
];

function renderIt(m: ServerMirror, isSystemAdmin = false, extra: Record<string, unknown> = {}) {
  const api = {
    getServerMirror: vi.fn(async () => m),
    putServerMirror: vi.fn(async () => m),
    rotateServerMirrorKey: vi.fn(async () => undefined),
    listMirrorProfiles: vi.fn(async () => profiles),
    ...extra,
  };
  render(
    <ServerMirrorSection t={t} api={api as never} server={server} isSystemAdmin={isSystemAdmin} />,
  );
  return api;
}

const writeText = vi.fn(async () => undefined);
beforeEach(() => {
  writeText.mockClear();
  Object.defineProperty(navigator, 'clipboard', {
    value: { writeText },
    configurable: true,
  });
});
afterEach(cleanup);

describe('ServerMirrorSection', () => {
  it('shows the setup command exactly as the gateway gives it and copies it', async () => {
    renderIt(mirror());
    const cmd = await screen.findByTestId('server-mirror-command-native');
    expect(cmd.textContent).toBe(nativeCommand);
    fireEvent.click(screen.getByRole('button', { name: t.mirrorCopyCommand('native') }));
    expect(writeText).toHaveBeenCalledWith(nativeCommand);
  });

  it('shows a source port and the label of its code', async () => {
    const base = mirror();
    renderIt({
      ...base,
      client: {
        ...base.client!,
        sources: [{ name: 'ghcr', state: 'down', port: 7482, code: 'mirror.port_unavailable' }],
      },
    });
    const sources = await screen.findByRole('table', { name: t.mirrorServerSources });
    expect(within(sources).getByText('7482')).toBeInTheDocument();
    expect(within(sources).getByText(t.errorMirrorPortUnavailable)).toBeInTheDocument();
  });

  it('highlights an outdated setup only', async () => {
    renderIt(mirror());
    const outdated = await screen.findByTestId('server-mirror-setup-native');
    expect(outdated).toHaveAttribute('data-outdated', 'true');
    expect(within(outdated).getByText(t.mirrorServerSetupOutdated)).toBeInTheDocument();
    expect(screen.getByTestId('server-mirror-setup-wsl:Ubuntu-24.04')).not.toHaveAttribute(
      'data-outdated',
    );
  });

  it('shows the agent container env, extras and uv settings included, only with container access', async () => {
    renderIt(mirror());
    const block = await screen.findByTestId('server-mirror-container-env');
    expect(block.textContent).toBe(containerEnvLines.join('\n'));
    for (const name of [
      'PIP_EXTRA_INDEX_URL=',
      'UV_INDEX=',
      'UV_INDEX_STRATEGY=unsafe-best-match',
    ]) {
      expect(block).toHaveTextContent(name);
    }
    cleanup();
    renderIt(mirror({ container_access: false }));
    await screen.findByTestId('server-mirror-command-native');
    expect(screen.queryByTestId('server-mirror-container-env')).toBeNull();
  });

  it('shows per-source and per-target state and the sources without a network path', async () => {
    renderIt(mirror({ no_network_path: ['pytorch-cu128'] }));
    const sources = await screen.findByRole('table', { name: t.mirrorServerSources });
    expect(within(sources).getByText(t.mirrorStateOk)).toBeInTheDocument();
    const config = screen.getByRole('table', { name: t.mirrorServerConfig });
    expect(within(config).getByText(`pip.conf: ${t.mirrorStateUserOwned}`)).toBeInTheDocument();
    expect(screen.getByText(`pytorch-cu128: ${t.errorMirrorNoNetworkPath}`)).toBeInTheDocument();
  });

  it('shows a non-admin the assignment read-only, without the rotate control', async () => {
    const api = renderIt(mirror());
    expect(await screen.findByTestId('server-mirror-assignment')).toHaveTextContent('cuda');
    expect(screen.queryByRole('combobox', { name: t.mirrorServerProfile })).toBeNull();
    expect(screen.queryByRole('button', { name: t.mirrorServerRotateKey })).toBeNull();
    expect(api.listMirrorProfiles).not.toHaveBeenCalled();
  });

  it('shows the read key as unknown while the agent never reported', async () => {
    renderIt(mirror({ client: null }));
    await screen.findByTestId('server-mirror-assignment');
    expect(screen.getByText(t.mirrorStateUnknown)).toBeInTheDocument();
    expect(screen.queryByText(t.mirrorNo)).toBeNull();
  });

  it('shows an error when the profile list fails to load', async () => {
    renderIt(mirror(), true, {
      listMirrorProfiles: vi.fn(async () => {
        throw new Error('boom');
      }),
    });
    expect(await screen.findByText(/boom/)).toHaveTextContent(t.mirrorListLoadFailed('').trim());
  });

  it('lets an admin assign a profile and rotate the key', async () => {
    const api = renderIt(mirror(), true);
    await waitFor(() => expect(api.listMirrorProfiles).toHaveBeenCalled());
    fireEvent.mouseDown(await screen.findByRole('combobox', { name: t.mirrorServerProfile }));
    fireEvent.click(await screen.findByRole('option', { name: 'cpu' }));
    fireEvent.click(screen.getByRole('checkbox', { name: t.mirrorServerContainerAccess }));
    fireEvent.click(screen.getByRole('button', { name: t.mirrorSave }));
    await waitFor(() =>
      expect(api.putServerMirror).toHaveBeenCalledWith('ai1', {
        profile_id: 'p2',
        container_access: false,
      }),
    );

    fireEvent.click(await screen.findByRole('button', { name: t.mirrorServerRotateKey }));
    const dialog = screen.getByRole('dialog');
    fireEvent.click(within(dialog).getByRole('button', { name: t.mirrorServerRotateKey }));
    await waitFor(() => expect(api.rotateServerMirrorKey).toHaveBeenCalledWith('ai1'));
  });

  it('unassigns with a null profile', async () => {
    const api = renderIt(mirror(), true);
    fireEvent.mouseDown(await screen.findByRole('combobox', { name: t.mirrorServerProfile }));
    fireEvent.click(await screen.findByRole('option', { name: t.mirrorServerNoProfile }));
    fireEvent.click(screen.getByRole('button', { name: t.mirrorSave }));
    await waitFor(() =>
      expect(api.putServerMirror).toHaveBeenCalledWith('ai1', {
        profile_id: null,
        container_access: false,
      }),
    );
  });
});
