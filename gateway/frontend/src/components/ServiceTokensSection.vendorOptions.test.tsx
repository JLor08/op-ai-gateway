// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { ServiceTokensSection } from './ServiceTokensSection';
import { ToastProvider } from './shared/ToastProvider';
import { messages } from '../i18n';
import type { PortalService, VendorAccount } from '../api';

afterEach(cleanup);

it('reloads usable options for a changed service and ignores an older identity response', async () => {
  const t = messages.en;
  let finishOld!: (result: { data: VendorAccount[] }) => void;
  const oldResponse = new Promise<{ data: VendorAccount[] }>((resolve) => {
    finishOld = resolve;
  });
  const account = (id: string, name: string) =>
    ({ id, name, is_owner: false, share_level: '', shared_by: '' }) as VendorAccount;
  const api = {
    serviceTokens: vi.fn(async () => ({ data: [] })),
    createServiceToken: vi.fn(),
    deleteServiceToken: vi.fn(),
    rotateServiceToken: vi.fn(),
    updateServiceToken: vi.fn(),
    usableVendorAccounts: vi.fn((id?: string) =>
      id === 'svc_old'
        ? oldResponse
        : Promise.resolve({ data: [account('new', 'New service provider')] }),
    ),
    vendorAccounts: vi.fn(async () => ({ data: [account('management', 'Management only')] })),
  };
  const view = (id: string) => (
    <ToastProvider>
      <ServiceTokensSection
        t={t}
        api={api}
        service={{ id } as PortalService}
        models={[]}
        vendorAccountsEnabled
      />
    </ToastProvider>
  );
  const { rerender } = render(view('svc_old'));
  fireEvent.click(screen.getByRole('button', { name: t.serviceTokenCreate }));
  await waitFor(() => expect(api.usableVendorAccounts).toHaveBeenCalledWith('svc_old'));
  rerender(view('svc_new'));
  expect(await screen.findByRole('checkbox', { name: 'New service provider' })).toBeInTheDocument();
  await act(async () => {
    finishOld({ data: [account('old', 'Old service provider')] });
  });
  expect(screen.queryByRole('checkbox', { name: 'Old service provider' })).not.toBeInTheDocument();
  expect(screen.getByRole('checkbox', { name: 'New service provider' })).toBeInTheDocument();
  expect(api.vendorAccounts).not.toHaveBeenCalled();
});

it('clears loaded previous-service options while loading another service, including on failure', async () => {
  const t = messages.en;
  let failNext!: (error: Error) => void;
  const nextResponse = new Promise<{ data: VendorAccount[] }>((_resolve, reject) => {
    failNext = reject;
  });
  const previous = {
    id: 'previous',
    name: 'Previous service provider',
    share_level: '',
    is_owner: false,
    shared_by: '',
  } as VendorAccount;
  const api = {
    serviceTokens: vi.fn(async () => ({ data: [] })),
    createServiceToken: vi.fn(),
    deleteServiceToken: vi.fn(),
    rotateServiceToken: vi.fn(),
    updateServiceToken: vi.fn(),
    usableVendorAccounts: vi.fn((id?: string) =>
      id === 'svc_old' ? Promise.resolve({ data: [previous] }) : nextResponse,
    ),
    vendorAccounts: vi.fn(async () => ({ data: [previous] })),
  };
  const view = (id: string) => (
    <ToastProvider>
      <ServiceTokensSection
        t={t}
        api={api}
        service={{ id } as PortalService}
        models={[]}
        vendorAccountsEnabled
      />
    </ToastProvider>
  );
  const { rerender } = render(view('svc_old'));
  fireEvent.click(screen.getByRole('button', { name: t.serviceTokenCreate }));
  expect(await screen.findByRole('checkbox', { name: previous.name })).toBeInTheDocument();
  rerender(view('svc_new'));
  await waitFor(() => expect(api.usableVendorAccounts).toHaveBeenCalledWith('svc_new'));
  expect(screen.queryByRole('checkbox', { name: previous.name })).not.toBeInTheDocument();
  await act(async () => {
    failNext(new Error('offline'));
  });
  expect(screen.queryByRole('checkbox', { name: previous.name })).not.toBeInTheDocument();
  expect(api.vendorAccounts).not.toHaveBeenCalled();
});
