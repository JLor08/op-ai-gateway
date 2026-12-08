// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it, vi } from 'vitest';
import { createPortalApi } from '../api';

function jsonResponse(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('serversApi storage-server routes', () => {
  it('listStorageServers GETs /api/portal/storage-servers', async () => {
    const fetcher = vi.fn().mockResolvedValue(jsonResponse({ data: [] }));
    await createPortalApi(fetcher).listStorageServers();
    expect(fetcher.mock.calls[0][0]).toBe('/api/portal/storage-servers');
  });

  it('setServerRoles PUTs {roles} to /roles', async () => {
    const fetcher = vi.fn().mockResolvedValue(jsonResponse({ id: 'srv/1', roles: ['storage'] }));
    await createPortalApi(fetcher).setServerRoles('srv/1', ['storage']);
    const [url, init] = fetcher.mock.calls[0];
    expect(url).toBe('/api/portal/servers/srv%2F1/roles');
    expect(init.method).toBe('PUT');
    expect(JSON.parse(init.body)).toEqual({ roles: ['storage'] });
  });

  it('serverAdminGroupCandidates passes roles as a comma list, and omits the query for ai only', async () => {
    const fetcher = vi.fn().mockImplementation(async () => jsonResponse({ data: [] }));
    const api = createPortalApi(fetcher);
    await api.serverAdminGroupCandidates(['ai', 'storage']);
    await api.serverAdminGroupCandidates(['storage']);
    await api.serverAdminGroupCandidates(['ai']);
    await api.serverAdminGroupCandidates();
    expect(fetcher.mock.calls.map((c) => c[0])).toEqual([
      '/api/portal/server-admin-group-candidates?roles=ai%2Cstorage',
      '/api/portal/server-admin-group-candidates?roles=storage',
      '/api/portal/server-admin-group-candidates',
      '/api/portal/server-admin-group-candidates',
    ]);
  });
});
