// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { VendorAccountsView } from './VendorAccountsView';
import { ToastProvider } from './shared/ToastProvider';
import { messages, type Locale } from '../i18n';
import { PortalApiError } from '../api';
import { DEVICE_POLL_INTERVAL_MS, DEVICE_POLL_TIMEOUT_MS } from './VendorDeviceConnect';
import type {
  CreateVendorAccountRequest,
  UpdateVendorAccountRequest,
  VendorAccount,
  VendorAccountModel,
  VendorAccountUsage,
  VendorAccountUsageRefresh,
  VendorConnectionCheck,
  VendorModelsRefresh,
} from '../api';
import type { MessageKey, PortalApi } from './shared/types';

function makeVendorAccount(overrides: Partial<VendorAccount> = {}): VendorAccount {
  return {
    id: 'va_1',
    vendor: 'openai',
    auth_type: 'api_key',
    name: 'Work OpenAI',
    status: 'active',
    model_prefix: '',
    base_url: '',
    api_key_set: true,
    subscription_connected: false,
    models: [],
    created_at: '2026-09-01T12:00:00Z',
    updated_at: '2026-09-01T12:00:00Z',
    share_level: 'none',
    admin_groups: [],
    system_group_id: '',
    system_group_name: '',
    is_owner: true,
    shared_by: '',
    share_usage_with_members: false,
    decision_emulation: false,
    ...overrides,
  };
}

const AUTHORIZE_URL = 'https://claude.ai/oauth/authorize?client_id=x&state=s1';
const DEVICE_URL = 'https://auth.example/codex/device';
const DEVICE_CODE = 'ABCD-EFGH';

// A subscription account that has not been connected yet.
const SUBSCRIPTION: Partial<VendorAccount> = {
  id: 'va_sub',
  vendor: 'anthropic',
  auth_type: 'subscription',
  name: 'Team Claude Max',
  api_key_set: false,
  subscription_connected: false,
};

// A connected OpenAI subscription: one kind of account the gateway can actively ask
// for its usage (the refresh button and the on-view refresh); a connected Anthropic
// subscription and an OpenRouter or Kilo api key are the others.
const OPENAI_SUBSCRIPTION: Partial<VendorAccount> = {
  id: 'va_oai_sub',
  vendor: 'openai',
  auth_type: 'subscription',
  name: 'ChatGPT Plus',
  api_key_set: false,
  subscription_connected: true,
};

// A rate-limit snapshot as the single-account GET returns it. The 5-hour window
// resets in 2 h 14 min (plus 30 s of slack, so the countdown still reads 14 min
// after the test's own latency); the weekly one in 3 d 4 h.
function makeUsage(overrides: Partial<VendorAccountUsage> = {}): VendorAccountUsage {
  const now = Date.now();
  return {
    five_hour_pct: 42,
    five_hour_reset_at: new Date(now + (2 * 60 + 14) * 60_000 + 30_000).toISOString(),
    weekly_pct: 7,
    weekly_reset_at: new Date(now + (3 * 24 + 4) * 3_600_000 + 30_000).toISOString(),
    credit_balance: '',
    spend_unit: '',
    spend_limit: '',
    spend_used: '',
    spend_remaining: '',
    spend_used_pct: -1,
    spend_reset_at: null,
    credit_status: '',
    updated_at: new Date(now - 5 * 60_000).toISOString(),
    ...overrides,
  };
}

// The credential-check verdict as POST .../check answers it. The detail is the
// token-free ENGLISH status phrase the backend sends whatever the portal locale.
function makeCheck(overrides: Partial<VendorConnectionCheck> = {}): VendorConnectionCheck {
  return {
    status: 'valid',
    detail: 'the vendor accepted the credential',
    checked_at: '2026-10-08T10:00:00Z',
    ...overrides,
  };
}

// A promise a test settles by hand, to hold a call in flight.
function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

// The models of an account with the prefix "chatgpt/": the second one carries no
// display name (the vendor supplied none).
const PREFIXED_MODELS: VendorAccountModel[] = [
  {
    gateway_model: 'chatgpt/gpt-6-luna',
    upstream_model: 'gpt-6-luna',
    api_flavor: 'openai_responses',
    display_name: 'GPT-6 Luna',
  },
  {
    gateway_model: 'chatgpt/gpt-6-sol',
    upstream_model: 'gpt-6-sol',
    api_flavor: 'openai_responses',
    display_name: '',
  },
];

// The usage-refresh answer as POST .../usage/refresh gives it. The detail is the
// token-free ENGLISH phrase the backend sends whatever the portal locale.
function makeUsageRefresh(
  status: VendorAccountUsageRefresh['refresh']['status'] = 'ok',
  usage: VendorAccountUsage | null = null,
): VendorAccountUsageRefresh {
  return { usage, refresh: { status, detail: 'raw English detail' } };
}

// The models-refresh outcome as POST .../models/refresh answers it. The detail is
// the token-free ENGLISH phrase the backend sends whatever the portal locale.
function makeRefresh(overrides: Partial<VendorModelsRefresh> = {}): VendorModelsRefresh {
  return { status: 'ok', discovered: 3, detail: 'discovered 3 models', ...overrides };
}

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.restoreAllMocks();
});

for (const locale of ['de', 'en'] as readonly Locale[]) {
  const t = messages[locale];
  // The retired "no data yet" placeholder of a limit the vendor does not report.
  const noData = locale === 'de' ? 'Noch keine Daten' : 'No data yet';

  function renderView(
    opts: {
      accounts?: VendorAccount[];
      createVendorAccount?: PortalApi['createVendorAccount'];
      updateVendorAccount?: PortalApi['updateVendorAccount'];
      deleteVendorAccount?: PortalApi['deleteVendorAccount'];
      connectVendorAccountImport?: PortalApi['connectVendorAccountImport'];
      beginVendorAccountConnect?: PortalApi['beginVendorAccountConnect'];
      completeVendorAccountConnect?: PortalApi['completeVendorAccountConnect'];
      beginVendorAccountDeviceConnect?: PortalApi['beginVendorAccountDeviceConnect'];
      pollVendorAccountDeviceConnect?: PortalApi['pollVendorAccountDeviceConnect'];
      vendorAccount?: PortalApi['vendorAccount'];
      testConnection?: PortalApi['testConnection'];
      refreshModels?: PortalApi['refreshModels'];
      refreshUsage?: PortalApi['refreshUsage'];
      // The vendor_subscriptions_enabled switch as the shell reads it; omitted =
      // the prop's own default (on).
      subscriptionsEnabled?: boolean;
    } = {},
  ) {
    const accounts = opts.accounts ?? [makeVendorAccount()];
    const fakeApi = {
      vendorAccounts: vi.fn(async () => ({ data: accounts })),
      usableVendorAccounts: vi.fn(async () => ({ data: [] })),
      createVendorAccount: vi.fn<PortalApi['createVendorAccount']>(
        opts.createVendorAccount ??
          (async (body: CreateVendorAccountRequest) =>
            makeVendorAccount({
              id: 'va_created',
              vendor: body.vendor as VendorAccount['vendor'],
              auth_type: body.auth_type as VendorAccount['auth_type'],
              name: body.name,
              api_key_set: Boolean(body.api_key),
            })),
      ),
      updateVendorAccount: vi.fn<PortalApi['updateVendorAccount']>(
        opts.updateVendorAccount ??
          (async (id: string, body: UpdateVendorAccountRequest) =>
            makeVendorAccount({
              id,
              name: body.name ?? accounts[0].name,
              status: (body.status as VendorAccount['status']) ?? accounts[0].status,
              api_key_set: body.api_key === '' ? false : accounts[0].api_key_set || !!body.api_key,
            })),
      ),
      deleteVendorAccount: vi.fn<PortalApi['deleteVendorAccount']>(
        opts.deleteVendorAccount ?? (async () => ({ ok: true })),
      ),
      // The connect calls answer the credential-free DTO, connected and active
      // (what the backend's persistVendorTokens writes).
      connectVendorAccountImport: vi.fn<PortalApi['connectVendorAccountImport']>(
        opts.connectVendorAccountImport ??
          (async (id: string) =>
            makeVendorAccount({
              ...SUBSCRIPTION,
              id,
              api_key_set: false,
              subscription_connected: true,
            })),
      ),
      beginVendorAccountConnect: vi.fn<PortalApi['beginVendorAccountConnect']>(
        opts.beginVendorAccountConnect ?? (async () => ({ authorize_url: AUTHORIZE_URL })),
      ),
      completeVendorAccountConnect: vi.fn<PortalApi['completeVendorAccountConnect']>(
        opts.completeVendorAccountConnect ??
          (async (id: string) =>
            makeVendorAccount({
              ...SUBSCRIPTION,
              id,
              api_key_set: false,
              subscription_connected: true,
            })),
      ),
      // Device code: begin shows a pairing code, the poll is pending until a test
      // says otherwise, and the post-connect re-read answers the account as the
      // backend stores it after a connect (connected + active).
      beginVendorAccountDeviceConnect: vi.fn<PortalApi['beginVendorAccountDeviceConnect']>(
        opts.beginVendorAccountDeviceConnect ??
          (async () => ({ user_code: DEVICE_CODE, verification_url: DEVICE_URL })),
      ),
      pollVendorAccountDeviceConnect: vi.fn<PortalApi['pollVendorAccountDeviceConnect']>(
        opts.pollVendorAccountDeviceConnect ?? (async () => ({ connected: false })),
      ),
      vendorAccount: vi.fn<PortalApi['vendorAccount']>(
        opts.vendorAccount ??
          (async (id: string) =>
            makeVendorAccount({
              ...(accounts.find((a) => a.id === id) ?? accounts[0]),
              api_key_set: false,
              subscription_connected: true,
              status: 'active',
            })),
      ),
      testConnection: vi.fn<PortalApi['testConnection']>(
        opts.testConnection ?? (async () => makeCheck()),
      ),
      refreshModels: vi.fn<PortalApi['refreshModels']>(
        opts.refreshModels ??
          (async (id: string) => ({
            account: makeVendorAccount({ id }),
            refresh: makeRefresh(),
          })),
      ),
      // The on-view refresh defaults to the TTL skipping the vendor ("fresh"), which
      // leaves the stored snapshot as it is.
      refreshUsage: vi.fn<PortalApi['refreshUsage']>(
        opts.refreshUsage ?? (async () => makeUsageRefresh('fresh')),
      ),
      // The sharing calls (#183): these suites run as a plain owner of personal
      // accounts, who is never offered them (VendorAccountsView.sharing.test.tsx
      // covers the share area), so the stubs only satisfy the view's api type.
      setVendorAccountShareLevel: vi.fn<PortalApi['setVendorAccountShareLevel']>(async (id) =>
        makeVendorAccount({ id }),
      ),
      setVendorAccountShareUsage: vi.fn<PortalApi['setVendorAccountShareUsage']>(async (id) =>
        makeVendorAccount({ id }),
      ),
      setVendorAccountAdminGroups: vi.fn<PortalApi['setVendorAccountAdminGroups']>(async (id) =>
        makeVendorAccount({ id }),
      ),
      setVendorAccountDecisionEmulation: vi.fn<PortalApi['setVendorAccountDecisionEmulation']>(
        async (id, enabled) => ({
          ...(accounts.find((a) => a.id === id) ?? accounts[0]),
          decision_emulation: enabled,
        }),
      ),
      vendorAccountAdminGroupCandidates: vi.fn<PortalApi['vendorAccountAdminGroupCandidates']>(
        async () => [],
      ),
      // The owner's resource-group link: only a shared account's owner is offered
      // it, so these suites never reach it either.
      vendorAccountResourceGroups: vi.fn<PortalApi['vendorAccountResourceGroups']>(async () => []),
      joinVendorAccountResourceGroup: vi.fn<PortalApi['joinVendorAccountResourceGroup']>(
        async () => ({ ok: true }),
      ),
      // The Groups section below the list reads the groups; none by default.
      vendorAccountGroups: vi.fn<PortalApi['vendorAccountGroups']>(async () => ({ groups: [] })),
      createVendorAccountGroup: vi.fn<PortalApi['createVendorAccountGroup']>(),
      updateVendorAccountGroup: vi.fn<PortalApi['updateVendorAccountGroup']>(),
      deleteVendorAccountGroup: vi.fn<PortalApi['deleteVendorAccountGroup']>(),
      setVendorAccountGroupMembers: vi.fn<PortalApi['setVendorAccountGroupMembers']>(),
      // The cost panels (price form + costs report) of an operable account.
      getVendorAccountPrice: vi.fn<PortalApi['getVendorAccountPrice']>(async () => ({
        current: null,
        history: [],
        usd_convertible: true,
        auto_usage_refresh: false,
      })),
      setVendorAccountPrice: vi.fn<PortalApi['setVendorAccountPrice']>(),
      getVendorAccountLimits: vi.fn<PortalApi['getVendorAccountLimits']>(async () => ({
        per_user: null,
        total: null,
        users: [],
      })),
      setVendorAccountLimits: vi.fn<PortalApi['setVendorAccountLimits']>(),
      myVendorLimits: vi.fn<PortalApi['myVendorLimits']>(async () => []),
      getVendorAccountCosts: vi.fn<PortalApi['getVendorAccountCosts']>(async () => ({ rows: [] })),
      leaveVendorAccountResourceGroup: vi.fn<PortalApi['leaveVendorAccountResourceGroup']>(
        async () => ({ ok: true }),
      ),
    };
    const view = render(
      <ToastProvider>
        <VendorAccountsView
          t={t}
          api={fakeApi}
          isAdmin={false}
          sharingEnabled
          {...(opts.subscriptionsEnabled === undefined
            ? {}
            : { subscriptionsEnabled: opts.subscriptionsEnabled })}
        />
      </ToastProvider>,
    );
    return { fakeApi, ...view };
  }

  describe(`VendorAccountsView list [${locale}]`, () => {
    it('renders vendor, authentication, name, status and credential columns', async () => {
      renderView({
        accounts: [
          makeVendorAccount({
            vendor: 'anthropic',
            name: 'Team Claude',
            status: 'disabled',
            api_key_set: false,
          }),
        ],
      });

      await screen.findByText('Team Claude');
      const row = screen.getByText('Team Claude').closest('tr')!;
      expect(within(row).getByText(t.vendorAnthropic)).toBeInTheDocument();
      expect(within(row).getByText(t.vendorAuthApiKey)).toBeInTheDocument();
      expect(within(row).getByText(t.statusDisabled)).toBeInTheDocument();
      expect(within(row).getByText(t.vendorAccountCredentialMissing)).toBeInTheDocument();
    });

    it('shows a stored credential as stored and never renders any secret', async () => {
      renderView();

      await screen.findByText('Work OpenAI');
      const row = screen.getByText('Work OpenAI').closest('tr')!;
      expect(within(row).getByText(t.vendorAccountCredentialSet)).toBeInTheDocument();
    });

    it('labels a system-managed needs_reconnect account instead of showing it as active', async () => {
      renderView({
        accounts: [makeVendorAccount({ name: 'Sub', status: 'needs_reconnect' })],
      });

      await screen.findByText('Sub');
      const row = screen.getByText('Sub').closest('tr')!;
      expect(within(row).getByText(t.vendorAccountStatusNeedsReconnect)).toBeInTheDocument();
      expect(within(row).queryByText(t.statusActive)).not.toBeInTheDocument();
    });

    describe('with vendor_subscriptions_enabled off', () => {
      const subscriptionAccount = () =>
        makeVendorAccount({ ...SUBSCRIPTION, subscription_connected: true });

      it('flags every subscription account as unusable and shows it inactive, still listed', async () => {
        renderView({
          accounts: [
            subscriptionAccount(),
            makeVendorAccount({ ...SUBSCRIPTION, id: 'va_sub2', name: 'Second Claude' }),
          ],
          subscriptionsEnabled: false,
        });

        await screen.findByText('Team Claude Max');
        for (const name of ['Team Claude Max', 'Second Claude']) {
          const row = screen.getByText(name).closest('tr')!;
          expect(within(row).getByText(t.vendorAccountSubscriptionsDisabledNotice)).toBeVisible();
          // Visibly inactive: the muted (standby) disabled chip, never the stored
          // "active" one.
          expect(within(row).getByText(t.statusDisabled)).toHaveAttribute('data-status', 'standby');
          expect(within(row).queryByText(t.statusActive)).not.toBeInTheDocument();
        }
      });

      it('never flags an api_key account, which the switch does not touch', async () => {
        renderView({
          accounts: [subscriptionAccount(), makeVendorAccount({ name: 'Plain Key' })],
          subscriptionsEnabled: false,
        });

        await screen.findByText('Plain Key');
        const row = screen.getByText('Plain Key').closest('tr')!;
        expect(
          within(row).queryByText(t.vendorAccountSubscriptionsDisabledNotice),
        ).not.toBeInTheDocument();
        expect(within(row).getByText(t.statusActive)).toHaveAttribute('data-status', 'active');
        expect(screen.getAllByText(t.vendorAccountSubscriptionsDisabledNotice)).toHaveLength(1);
      });

      // The status column's filter matches what the cell shows: a blocked
      // subscription account reads "Disabled", so the "Disabled" filter finds it
      // and the "Active" filter does not (the stored status is still "active").
      it('filters the status column on the displayed status of a blocked account', async () => {
        renderView({
          accounts: [
            subscriptionAccount(),
            makeVendorAccount({ id: 'va_plain_a', name: 'Plain Active' }),
            makeVendorAccount({ id: 'va_plain_d', name: 'Plain Disabled', status: 'disabled' }),
          ],
          subscriptionsEnabled: false,
        });

        await screen.findByText('Plain Active');
        fireEvent.click(screen.getByRole('button', { name: `${t.listFilter}: ${t.tableStatus}` }));

        fireEvent.click(await screen.findByRole('checkbox', { name: t.statusDisabled }));
        expect(screen.getByText('Team Claude Max')).toBeInTheDocument();
        expect(screen.getByText('Plain Disabled')).toBeInTheDocument();
        expect(screen.queryByText('Plain Active')).not.toBeInTheDocument();

        fireEvent.click(screen.getByRole('checkbox', { name: t.statusDisabled }));
        fireEvent.click(screen.getByRole('checkbox', { name: t.statusActive }));
        expect(screen.getByText('Plain Active')).toBeInTheDocument();
        expect(screen.queryByText('Team Claude Max')).not.toBeInTheDocument();
        expect(screen.queryByText('Plain Disabled')).not.toBeInTheDocument();
      });

      // needs_reconnect is not "active", so the switch changes nothing about it:
      // the reconnect hint stays visible (not masked as "Disabled") and the
      // filter finds it under its own status.
      it('keeps a blocked needs_reconnect account labelled and filterable as such', async () => {
        renderView({
          accounts: [
            makeVendorAccount({ ...SUBSCRIPTION, status: 'needs_reconnect' }),
            makeVendorAccount({ id: 'va_plain_a', name: 'Plain Active' }),
          ],
          subscriptionsEnabled: false,
        });

        await screen.findByText('Plain Active');
        const row = screen.getByText('Team Claude Max').closest('tr')!;
        expect(within(row).getByText(t.vendorAccountStatusNeedsReconnect)).toBeInTheDocument();
        expect(within(row).queryByText(t.statusDisabled)).not.toBeInTheDocument();

        fireEvent.click(screen.getByRole('button', { name: `${t.listFilter}: ${t.tableStatus}` }));
        fireEvent.click(
          await screen.findByRole('checkbox', { name: t.vendorAccountStatusNeedsReconnect }),
        );
        expect(screen.getByText('Team Claude Max')).toBeInTheDocument();
        expect(screen.queryByText('Plain Active')).not.toBeInTheDocument();
      });

      it('repeats the notice on the subscription account detail view', async () => {
        renderView({ accounts: [subscriptionAccount()], subscriptionsEnabled: false });

        fireEvent.click(await screen.findByRole('button', { name: t.modelDetailsAction }));
        await screen.findByText(t.vendorAccountSettingsTitle);
        expect(screen.getByText(t.vendorAccountSubscriptionsDisabledNotice)).toBeVisible();
      });

      it('keeps the notice off an api_key account detail view', async () => {
        renderView({ accounts: [makeVendorAccount()], subscriptionsEnabled: false });

        fireEvent.click(await screen.findByRole('button', { name: t.modelDetailsAction }));
        await screen.findByText(t.vendorAccountSettingsTitle);
        expect(
          screen.queryByText(t.vendorAccountSubscriptionsDisabledNotice),
        ).not.toBeInTheDocument();
      });
    });

    describe('with vendor_subscriptions_enabled on', () => {
      it.each([
        ['explicitly on', true],
        ['left to the default', undefined],
      ])('shows no notice and the stored status (%s)', async (_label, subscriptionsEnabled) => {
        renderView({
          accounts: [makeVendorAccount({ ...SUBSCRIPTION, subscription_connected: true })],
          subscriptionsEnabled,
        });

        await screen.findByText('Team Claude Max');
        const row = screen.getByText('Team Claude Max').closest('tr')!;
        expect(
          screen.queryByText(t.vendorAccountSubscriptionsDisabledNotice),
        ).not.toBeInTheDocument();
        expect(within(row).getByText(t.statusActive)).toHaveAttribute('data-status', 'active');
      });
    });

    it('offers the create action to every user (no role gate)', async () => {
      renderView();
      expect(
        await screen.findByRole('button', { name: t.vendorAccountCreate }),
      ).toBeInTheDocument();
    });
  });

  describe(`VendorAccountsView create form [${locale}]`, () => {
    async function openCreate() {
      fireEvent.click(await screen.findByRole('button', { name: t.vendorAccountCreate }));
      await screen.findByLabelText(t.vendorAccountApiKeyLabel);
    }

    it('creates an api_key account, sends the key once, and never shows it', async () => {
      const { fakeApi, container } = renderView({ accounts: [] });
      await openCreate();

      // Write-only secret: a masked, non-autofilled input.
      const keyInput = screen.getByLabelText(t.vendorAccountApiKeyLabel);
      expect(keyInput).toHaveAttribute('type', 'password');
      expect(keyInput).toHaveAttribute('autocomplete', 'new-password');

      fireEvent.change(screen.getByLabelText(t.vendorAccountNameLabel), {
        target: { value: 'Work' },
      });
      fireEvent.change(keyInput, { target: { value: 'sk-test-123' } });
      fireEvent.click(screen.getByRole('button', { name: t.vendorAccountCreate }));

      await waitFor(() => expect(fakeApi.createVendorAccount).toHaveBeenCalledTimes(1));
      // M2 UI scope: vendor + the api-key path only; the account is api_key.
      expect(fakeApi.createVendorAccount).toHaveBeenCalledWith({
        vendor: 'openai',
        auth_type: 'api_key',
        name: 'Work',
        api_key: 'sk-test-123',
        share_usage_with_members: true,
      });

      // Back on the list with the new account; the key is nowhere in the DOM.
      expect(await screen.findByText('Work')).toBeInTheDocument();
      expect(container.innerHTML).not.toContain('sk-test-123');
      expect(screen.queryByDisplayValue('sk-test-123')).not.toBeInTheDocument();
    });

    it('offers the usage-sharing checkbox ticked and sends the choice', async () => {
      const { fakeApi } = renderView({ accounts: [] });
      await openCreate();

      const box = screen.getByLabelText(t.vendorAccountShareUsageLabel);
      expect(box).toBeChecked();
      fireEvent.change(screen.getByLabelText(t.vendorAccountNameLabel), {
        target: { value: 'Quiet' },
      });
      fireEvent.change(screen.getByLabelText(t.vendorAccountApiKeyLabel), {
        target: { value: 'sk-quiet' },
      });
      fireEvent.click(box);
      expect(box).not.toBeChecked();
      fireEvent.click(screen.getByRole('button', { name: t.vendorAccountCreate }));

      await waitFor(() => expect(fakeApi.createVendorAccount).toHaveBeenCalledTimes(1));
      expect(fakeApi.createVendorAccount.mock.calls[0][0]).toMatchObject({
        share_usage_with_members: false,
      });
    });

    it('submits the chosen vendor', async () => {
      const { fakeApi } = renderView({ accounts: [] });
      await openCreate();

      fireEvent.mouseDown(screen.getByLabelText(t.vendorAccountVendorLabel));
      fireEvent.click(await screen.findByRole('option', { name: t.vendorAnthropic }));
      fireEvent.change(screen.getByLabelText(t.vendorAccountNameLabel), {
        target: { value: 'Claude' },
      });
      fireEvent.change(screen.getByLabelText(t.vendorAccountApiKeyLabel), {
        target: { value: 'sk-ant-1' },
      });
      fireEvent.click(screen.getByRole('button', { name: t.vendorAccountCreate }));

      await waitFor(() => expect(fakeApi.createVendorAccount).toHaveBeenCalledTimes(1));
      expect(fakeApi.createVendorAccount.mock.calls[0][0]).toMatchObject({
        vendor: 'anthropic',
        auth_type: 'api_key',
      });
    });

    it('offers an authentication choice that defaults to api key, with the key field', async () => {
      renderView({ accounts: [] });
      await openCreate();

      expect(screen.getByLabelText(t.vendorAccountAuthTypeLabel)).toHaveTextContent(
        t.vendorAuthApiKey,
      );
      expect(document.getElementById('vendor-account-api-key')).toBeInTheDocument();
      expect(screen.queryByText(t.vendorAccountSubscriptionCreateNote)).not.toBeInTheDocument();
    });

    async function chooseAuthType(optionName: string) {
      fireEvent.mouseDown(screen.getByLabelText(t.vendorAccountAuthTypeLabel));
      fireEvent.click(await screen.findByRole('option', { name: optionName }));
      // The menu closes with a transition, and until it is gone from the DOM (it
      // leaves the accessibility tree earlier, so a plain queryByRole misses it) it
      // still carries the select's label: wait it out entirely, or under load the
      // next label query finds two matches.
      await waitFor(() => expect(screen.queryByRole('listbox', { hidden: true })).toBeNull());
    }
    const chooseSubscription = () => chooseAuthType(t.vendorAuthSubscription);

    it('creates a subscription account with no key field, then opens its detail to connect', async () => {
      const { fakeApi } = renderView({ accounts: [] });
      await openCreate();

      await chooseSubscription();
      // No key field for a subscription account, only the note that explains why.
      expect(document.getElementById('vendor-account-api-key')).not.toBeInTheDocument();
      expect(screen.getByText(t.vendorAccountSubscriptionCreateNote)).toBeInTheDocument();

      fireEvent.change(screen.getByLabelText(t.vendorAccountNameLabel), {
        target: { value: 'Team Claude Max' },
      });
      fireEvent.click(screen.getByRole('button', { name: t.vendorAccountCreate }));

      await waitFor(() => expect(fakeApi.createVendorAccount).toHaveBeenCalledTimes(1));
      // A disconnected subscription account: no api_key at all (not even "").
      expect(fakeApi.createVendorAccount).toHaveBeenCalledWith({
        vendor: 'openai',
        auth_type: 'subscription',
        name: 'Team Claude Max',
        share_usage_with_members: true,
      });
      expect('api_key' in fakeApi.createVendorAccount.mock.calls[0][0]).toBe(false);

      // Straight to the detail view of the new account, not yet connected.
      expect(await screen.findByText(t.vendorConnectTitle)).toBeInTheDocument();
      expect(screen.getByText(t.vendorConnectStatusNotConnected)).toBeInTheDocument();
      expect(screen.getByLabelText(t.vendorAccountNameLabel)).toHaveValue('Team Claude Max');
    });

    it('does not carry a typed key into a subscription account and back', async () => {
      renderView({ accounts: [] });
      await openCreate();
      fireEvent.change(document.getElementById('vendor-account-api-key')!, {
        target: { value: 'sk-leftover' },
      });

      await chooseSubscription();
      await chooseAuthType(t.vendorAuthApiKey);

      expect(document.getElementById('vendor-account-api-key')).toHaveValue('');
    });

    // While vendor_subscriptions_enabled is off a subscription create is refused
    // with 409 vendor_accounts.subscriptions_disabled, so the form must not offer it.
    describe('with vendor_subscriptions_enabled off', () => {
      const off = { subscriptionsEnabled: false };

      async function subscriptionOption() {
        fireEvent.mouseDown(screen.getByLabelText(t.vendorAccountAuthTypeLabel));
        return screen.findByRole('option', { name: t.vendorAuthSubscription });
      }

      it('disables the Subscription option, still offers api key, and says why inline', async () => {
        renderView({ accounts: [], ...off });
        await openCreate();

        // The reason is visible without opening the menu.
        expect(screen.getByText(t.vendorAccountSubscriptionsUnavailableNote)).toBeVisible();
        expect(await subscriptionOption()).toHaveAttribute('aria-disabled', 'true');
        expect(screen.getByRole('option', { name: t.vendorAuthApiKey })).not.toHaveAttribute(
          'aria-disabled',
        );
      });

      it('defaults to api key, with the key field', async () => {
        renderView({ accounts: [], ...off });
        await openCreate();

        expect(screen.getByLabelText(t.vendorAccountAuthTypeLabel)).toHaveTextContent(
          t.vendorAuthApiKey,
        );
        expect(document.getElementById('vendor-account-api-key')).toBeInTheDocument();
        expect(screen.queryByText(t.vendorAccountSubscriptionCreateNote)).not.toBeInTheDocument();
      });

      it('cannot be submitted as a subscription, even if the disabled option is clicked anyway', async () => {
        const { fakeApi } = renderView({ accounts: [], ...off });
        await openCreate();

        fireEvent.click(await subscriptionOption());
        // A disabled option is inert, so the menu may still be open: Escape closes it
        // (and is a no-op if it is already closed) before the form is read again.
        fireEvent.keyDown(document.activeElement ?? document.body, { key: 'Escape' });
        await waitFor(() => expect(screen.queryByRole('listbox', { hidden: true })).toBeNull());
        // Still an api_key form: the key field stays, the subscription note never shows.
        expect(screen.getByLabelText(t.vendorAccountAuthTypeLabel)).toHaveTextContent(
          t.vendorAuthApiKey,
        );
        expect(document.getElementById('vendor-account-api-key')).toBeInTheDocument();
        expect(screen.queryByText(t.vendorAccountSubscriptionCreateNote)).not.toBeInTheDocument();

        fireEvent.change(screen.getByLabelText(t.vendorAccountNameLabel), {
          target: { value: 'Work' },
        });
        fireEvent.change(screen.getByLabelText(t.vendorAccountApiKeyLabel), {
          target: { value: 'sk-test-123' },
        });
        fireEvent.click(screen.getByRole('button', { name: t.vendorAccountCreate }));

        await waitFor(() => expect(fakeApi.createVendorAccount).toHaveBeenCalledTimes(1));
        expect(fakeApi.createVendorAccount).toHaveBeenCalledWith({
          vendor: 'openai',
          auth_type: 'api_key',
          name: 'Work',
          api_key: 'sk-test-123',
          share_usage_with_members: true,
        });
      });

      // The switch can turn off while the form is open (the shell re-reads it): a
      // Subscription choice made before then must not survive into the submit.
      it('falls back to api key when the switch turns off with Subscription already chosen', async () => {
        const { fakeApi, rerender } = renderView({ accounts: [] });
        await openCreate();
        await chooseSubscription();
        expect(screen.getByText(t.vendorAccountSubscriptionCreateNote)).toBeInTheDocument();

        rerender(
          <ToastProvider>
            <VendorAccountsView
              t={t}
              api={fakeApi}
              isAdmin={false}
              sharingEnabled
              subscriptionsEnabled={false}
            />
          </ToastProvider>,
        );

        expect(screen.getByLabelText(t.vendorAccountAuthTypeLabel)).toHaveTextContent(
          t.vendorAuthApiKey,
        );
        expect(screen.queryByText(t.vendorAccountSubscriptionCreateNote)).not.toBeInTheDocument();
        fireEvent.change(screen.getByLabelText(t.vendorAccountNameLabel), {
          target: { value: 'Work' },
        });
        fireEvent.change(screen.getByLabelText(t.vendorAccountApiKeyLabel), {
          target: { value: 'sk-test-123' },
        });
        fireEvent.click(screen.getByRole('button', { name: t.vendorAccountCreate }));

        await waitFor(() => expect(fakeApi.createVendorAccount).toHaveBeenCalledTimes(1));
        expect(fakeApi.createVendorAccount.mock.calls[0][0]).toMatchObject({
          auth_type: 'api_key',
          api_key: 'sk-test-123',
        });
      });

      it('shows no reason on a configurable-root vendor, which has no authentication choice', async () => {
        renderView({ accounts: [], ...off });
        await openCreate();

        fireEvent.mouseDown(screen.getByLabelText(t.vendorAccountVendorLabel));
        fireEvent.click(await screen.findByRole('option', { name: t.vendorXAI }));
        await waitFor(() => expect(screen.queryByRole('listbox', { hidden: true })).toBeNull());

        expect(screen.queryByLabelText(t.vendorAccountAuthTypeLabel)).not.toBeInTheDocument();
        expect(
          screen.queryByText(t.vendorAccountSubscriptionsUnavailableNote),
        ).not.toBeInTheDocument();
      });
    });

    describe('with vendor_subscriptions_enabled on', () => {
      it.each([
        ['explicitly on', { subscriptionsEnabled: true }],
        ['left to the default', {}],
      ])('keeps the Subscription option selectable, with no reason (%s)', async (_label, opts) => {
        renderView({ accounts: [], ...opts });
        await openCreate();

        expect(
          screen.queryByText(t.vendorAccountSubscriptionsUnavailableNote),
        ).not.toBeInTheDocument();
        fireEvent.mouseDown(screen.getByLabelText(t.vendorAccountAuthTypeLabel));
        const option = await screen.findByRole('option', { name: t.vendorAuthSubscription });
        expect(option).not.toHaveAttribute('aria-disabled');

        fireEvent.click(option);
        await waitFor(() => expect(screen.queryByRole('listbox', { hidden: true })).toBeNull());
        expect(screen.getByText(t.vendorAccountSubscriptionCreateNote)).toBeInTheDocument();
        expect(document.getElementById('vendor-account-api-key')).not.toBeInTheDocument();
      });
    });

    it('does not keep a typed key when the form is cancelled and reopened', async () => {
      renderView({ accounts: [] });
      await openCreate();
      fireEvent.change(screen.getByLabelText(t.vendorAccountApiKeyLabel), {
        target: { value: 'sk-leftover' },
      });
      fireEvent.click(screen.getByRole('button', { name: t.cancel }));
      await openCreate();

      expect(screen.getByLabelText(t.vendorAccountApiKeyLabel)).toHaveValue('');
    });

    it('surfaces a refused create as a localized toast and stays on the form', async () => {
      const createVendorAccount = vi.fn(async () => {
        throw new PortalApiError(
          400,
          'vendor_account.api_key_key_required',
          'an encryption key is required',
        );
      });
      renderView({ accounts: [], createVendorAccount });
      await openCreate();

      fireEvent.change(screen.getByLabelText(t.vendorAccountNameLabel), {
        target: { value: 'Work' },
      });
      fireEvent.change(screen.getByLabelText(t.vendorAccountApiKeyLabel), {
        target: { value: 'sk-test-123' },
      });
      fireEvent.click(screen.getByRole('button', { name: t.vendorAccountCreate }));

      expect(
        await screen.findByText(
          `vendor_account.api_key_key_required: ${t.errorVendorAccountApiKeyKeyRequired}`,
        ),
      ).toBeInTheDocument();
      expect(screen.getByLabelText(t.vendorAccountApiKeyLabel)).toBeInTheDocument();
    });
  });

  describe(`VendorAccountsView detail [${locale}]`, () => {
    async function openDetail() {
      fireEvent.click(await screen.findByRole('button', { name: t.modelDetailsAction }));
      await screen.findByText(t.vendorAccountSettingsTitle);
    }

    it('marks a stored key with the set placeholder and never echoes it', async () => {
      renderView();
      await openDetail();

      const keyInput = screen.getByLabelText(t.vendorAccountApiKeyLabel);
      expect(keyInput).toHaveAttribute('placeholder', t.vendorAccountApiKeySetPlaceholder);
      expect(keyInput).toHaveValue('');
      expect(screen.getByRole('button', { name: t.vendorAccountApiKeyClear })).toBeInTheDocument();
    });

    it('shows no set placeholder and no clear button when no key is stored', async () => {
      renderView({ accounts: [makeVendorAccount({ api_key_set: false })] });
      await openDetail();

      expect(screen.getByLabelText(t.vendorAccountApiKeyLabel)).not.toHaveAttribute('placeholder');
      expect(
        screen.queryByRole('button', { name: t.vendorAccountApiKeyClear }),
      ).not.toBeInTheDocument();
    });

    it('shows vendor and authentication as read-only (immutable) fields', async () => {
      renderView();
      await openDetail();

      expect(screen.getByLabelText(t.vendorAccountVendorLabel)).toHaveValue(t.vendorOpenAI);
      expect(screen.getByLabelText(t.vendorAccountAuthTypeLabel)).toHaveValue(t.vendorAuthApiKey);
    });

    it('keeps the stored key when saving a rename (api_key omitted from the PATCH)', async () => {
      const { fakeApi } = renderView();
      await openDetail();

      fireEvent.change(screen.getByLabelText(t.vendorAccountNameLabel), {
        target: { value: 'Renamed' },
      });
      fireEvent.click(screen.getByRole('button', { name: t.save }));

      await waitFor(() => expect(fakeApi.updateVendorAccount).toHaveBeenCalledTimes(1));
      const [id, body] = fakeApi.updateVendorAccount.mock.calls[0];
      expect(id).toBe('va_1');
      // The prefix always rides along (the backend re-labels the models on any
      // request that carries one); an account without one sends the empty string.
      expect(body).toEqual({ name: 'Renamed', status: 'active', model_prefix: '' });
      expect('api_key' in body).toBe(false);
    });

    it('sends a changed status', async () => {
      const { fakeApi } = renderView();
      await openDetail();

      fireEvent.mouseDown(screen.getByLabelText(t.vendorAccountStatusLabel));
      fireEvent.click(await screen.findByRole('option', { name: t.statusDisabled }));
      fireEvent.click(screen.getByRole('button', { name: t.save }));

      await waitFor(() => expect(fakeApi.updateVendorAccount).toHaveBeenCalledTimes(1));
      expect(fakeApi.updateVendorAccount.mock.calls[0][1]).toEqual({
        name: 'Work OpenAI',
        status: 'disabled',
        model_prefix: '',
      });
    });

    it('replaces the key when a new one is typed, then resets the field', async () => {
      const { fakeApi, container } = renderView();
      await openDetail();

      fireEvent.change(screen.getByLabelText(t.vendorAccountApiKeyLabel), {
        target: { value: 'sk-rotated' },
      });
      fireEvent.click(screen.getByRole('button', { name: t.save }));

      await waitFor(() => expect(fakeApi.updateVendorAccount).toHaveBeenCalledTimes(1));
      expect(fakeApi.updateVendorAccount.mock.calls[0][1]).toMatchObject({
        api_key: 'sk-rotated',
      });
      await waitFor(() =>
        expect(screen.getByLabelText(t.vendorAccountApiKeyLabel)).toHaveValue(''),
      );
      expect(container.innerHTML).not.toContain('sk-rotated');
    });

    it('clears the key with the exact empty string once Save commits the Clear', async () => {
      const { fakeApi } = renderView();
      await openDetail();

      fireEvent.click(screen.getByRole('button', { name: t.vendorAccountApiKeyClear }));
      // Pending clear: the set placeholder and the clear button are gone, but
      // nothing has been sent yet.
      expect(screen.getByLabelText(t.vendorAccountApiKeyLabel)).not.toHaveAttribute('placeholder');
      expect(
        screen.queryByRole('button', { name: t.vendorAccountApiKeyClear }),
      ).not.toBeInTheDocument();
      expect(fakeApi.updateVendorAccount).not.toHaveBeenCalled();

      fireEvent.click(screen.getByRole('button', { name: t.save }));

      await waitFor(() => expect(fakeApi.updateVendorAccount).toHaveBeenCalledTimes(1));
      expect(fakeApi.updateVendorAccount.mock.calls[0][1]).toMatchObject({ api_key: '' });
    });

    it('lets a system-managed needs_reconnect status ride along unchanged', async () => {
      const account = makeVendorAccount({ status: 'needs_reconnect' });
      const { fakeApi } = renderView({ accounts: [account] });
      await openDetail();

      fireEvent.click(screen.getByRole('button', { name: t.save }));

      await waitFor(() => expect(fakeApi.updateVendorAccount).toHaveBeenCalledTimes(1));
      expect(fakeApi.updateVendorAccount.mock.calls[0][1].status).toBe('needs_reconnect');
    });

    it('surfaces a refused save as a localized toast', async () => {
      const updateVendorAccount = vi.fn(async () => {
        throw new PortalApiError(400, 'vendor_account.api_key_invalid', 'raw server text');
      });
      renderView({ updateVendorAccount });
      await openDetail();

      fireEvent.change(screen.getByLabelText(t.vendorAccountApiKeyLabel), {
        target: { value: '   ' },
      });
      fireEvent.click(screen.getByRole('button', { name: t.save }));

      expect(
        await screen.findByText(
          `vendor_account.api_key_invalid: ${t.errorVendorAccountApiKeyInvalid}`,
        ),
      ).toBeInTheDocument();
    });

    it('deletes the account after confirmation and returns to the list', async () => {
      const { fakeApi } = renderView();
      await openDetail();

      fireEvent.click(screen.getByRole('button', { name: t.vendorAccountActionDelete }));
      const dialog = within(await screen.findByRole('dialog'));
      expect(dialog.getByText(t.vendorAccountDeleteConfirm)).toBeInTheDocument();
      expect(fakeApi.deleteVendorAccount).not.toHaveBeenCalled();
      fireEvent.click(dialog.getByRole('button', { name: t.vendorAccountActionDelete }));

      await waitFor(() => expect(fakeApi.deleteVendorAccount).toHaveBeenCalledWith('va_1'));
      // Back on the list, and the deleted row is gone.
      expect(
        await screen.findByRole('button', { name: t.vendorAccountCreate }),
      ).toBeInTheDocument();
      expect(screen.queryByText('Work OpenAI')).not.toBeInTheDocument();
    });
  });

  describe(`VendorAccountsView subscription connect [${locale}]`, () => {
    function renderSubscription(
      overrides: Partial<VendorAccount> = {},
      opts: Parameters<typeof renderView>[0] = {},
    ) {
      return renderView({
        ...opts,
        accounts: [makeVendorAccount({ ...SUBSCRIPTION, ...overrides })],
      });
    }

    async function openDetail() {
      fireEvent.click(await screen.findByRole('button', { name: t.modelDetailsAction }));
      await screen.findByText(t.vendorAccountSettingsTitle);
    }

    const refusal = (code: string) => async () => {
      throw new PortalApiError(400, code, 'raw server text');
    };

    describe('connection state', () => {
      it('offers no connect panel and keeps the key field on an api_key account', async () => {
        renderView();
        await openDetail();

        expect(screen.queryByText(t.vendorConnectTitle)).not.toBeInTheDocument();
        expect(screen.getByLabelText(t.vendorAccountApiKeyLabel)).toBeInTheDocument();
      });

      it('shows a disconnected subscription as not connected, with both methods and no key field', async () => {
        renderSubscription();
        await openDetail();

        expect(screen.getByText(t.vendorConnectTitle)).toBeInTheDocument();
        expect(screen.getByText(t.vendorConnectStatusNotConnected)).toHaveAttribute(
          'data-status',
          'standby',
        );
        expect(screen.queryByText(t.vendorConnectReconnectNote)).not.toBeInTheDocument();
        // Method 1: browser sign-in; method 2: token import.
        expect(screen.getByRole('button', { name: t.vendorConnectBeginAction })).toBeEnabled();
        expect(screen.getByLabelText(t.vendorConnectAccessTokenLabel)).toBeInTheDocument();
        // A subscription account has no api key to rotate.
        expect(document.getElementById('vendor-account-detail-api-key')).not.toBeInTheDocument();
        expect(screen.getByLabelText(t.vendorAccountAuthTypeLabel)).toHaveValue(
          t.vendorAuthSubscription,
        );
      });

      it('shows a connected subscription as connected and says that connecting again replaces it', async () => {
        renderSubscription({ subscription_connected: true });
        await openDetail();

        expect(screen.getByText(t.vendorConnectStatusConnected)).toHaveAttribute(
          'data-status',
          'active',
        );
        expect(screen.queryByText(t.vendorConnectStatusNotConnected)).not.toBeInTheDocument();
        expect(screen.getByText(t.vendorConnectReconnectNote)).toBeInTheDocument();
      });

      it('flags a connected subscription the gateway can no longer renew', async () => {
        renderSubscription({ subscription_connected: true, status: 'needs_reconnect' });
        await openDetail();

        const chip = screen
          .getAllByText(t.vendorAccountStatusNeedsReconnect)
          .find((el) => el.getAttribute('data-status') === 'watch');
        expect(chip).toBeDefined();
        expect(screen.getByText(t.vendorConnectNeedsReconnectNote)).toBeInTheDocument();
        expect(screen.queryByText(t.vendorConnectReconnectNote)).not.toBeInTheDocument();
      });
    });

    // While vendor_subscriptions_enabled is off every connect flow is refused with
    // 409 vendor_accounts.subscriptions_disabled, so the detail view must not offer
    // one; owner management (rename, status, delete) is unaffected.
    describe('with vendor_subscriptions_enabled off', () => {
      const off = { subscriptionsEnabled: false };

      // Every affordance of the connect panel, whichever of its three methods.
      function expectNoConnectAffordance() {
        expect(screen.queryByText(t.vendorConnectTitle)).not.toBeInTheDocument();
        expect(screen.queryByRole('button', { name: t.vendorConnectBeginAction })).toBeNull();
        expect(screen.queryByRole('button', { name: t.vendorConnectBeginAgainAction })).toBeNull();
        expect(
          screen.queryByRole('button', { name: t.vendorConnectDeviceStartAction }),
        ).not.toBeInTheDocument();
        expect(screen.queryByText(t.vendorConnectDeviceTitle)).not.toBeInTheDocument();
        expect(screen.queryByLabelText(t.vendorConnectAccessTokenLabel)).not.toBeInTheDocument();
      }

      it('keeps the notice but offers no connect panel for a disconnected subscription', async () => {
        renderSubscription({}, off);
        await openDetail();

        expect(screen.getByText(t.vendorAccountSubscriptionsDisabledNotice)).toBeVisible();
        expectNoConnectAffordance();
      });

      it('offers no reconnect for a connected subscription either', async () => {
        renderSubscription({ subscription_connected: true }, off);
        await openDetail();

        expect(screen.getByText(t.vendorAccountSubscriptionsDisabledNotice)).toBeVisible();
        expect(screen.queryByText(t.vendorConnectReconnectNote)).not.toBeInTheDocument();
        expectNoConnectAffordance();
      });

      it('offers no device connect for an OpenAI subscription', async () => {
        renderSubscription({ vendor: 'openai', subscription_connected: true }, off);
        await openDetail();

        expect(screen.getByText(t.vendorAccountSubscriptionsDisabledNotice)).toBeVisible();
        expectNoConnectAffordance();
      });

      it('offers no reconnect for a subscription that needs one', async () => {
        renderSubscription({ subscription_connected: true, status: 'needs_reconnect' }, off);
        await openDetail();

        expect(screen.queryByText(t.vendorConnectNeedsReconnectNote)).not.toBeInTheDocument();
        expectNoConnectAffordance();
      });

      it('leaves rename, status and delete available', async () => {
        renderSubscription({ subscription_connected: true }, off);
        await openDetail();

        expect(screen.getByLabelText(t.vendorAccountNameLabel)).toBeEnabled();
        expect(screen.getByLabelText(t.vendorAccountStatusLabel)).toBeInTheDocument();
        expect(screen.getByRole('button', { name: t.save })).toBeEnabled();
        expect(screen.getByRole('button', { name: t.vendorAccountActionDelete })).toBeEnabled();
      });

      it('does not touch an api_key account, which never has a connect panel', async () => {
        renderView({ accounts: [makeVendorAccount()], ...off });
        await openDetail();

        expect(
          screen.queryByText(t.vendorAccountSubscriptionsDisabledNotice),
        ).not.toBeInTheDocument();
        expect(screen.getByLabelText(t.vendorAccountApiKeyLabel)).toBeInTheDocument();
        expect(screen.getByRole('button', { name: t.save })).toBeEnabled();
        expectNoConnectAffordance();
      });
    });

    describe('with vendor_subscriptions_enabled on', () => {
      it.each([
        ['explicitly on', { subscriptionsEnabled: true }],
        ['left to the default', {}],
      ])('still offers every connect method (%s)', async (_label, opts) => {
        renderSubscription({ vendor: 'openai' }, opts);
        await openDetail();

        expect(
          screen.queryByText(t.vendorAccountSubscriptionsDisabledNotice),
        ).not.toBeInTheDocument();
        expect(screen.getByText(t.vendorConnectTitle)).toBeInTheDocument();
        expect(screen.getByRole('button', { name: t.vendorConnectBeginAction })).toBeEnabled();
        expect(
          screen.getByRole('button', { name: t.vendorConnectDeviceStartAction }),
        ).toBeEnabled();
        expect(screen.getByLabelText(t.vendorConnectAccessTokenLabel)).toBeInTheDocument();
      });

      it('still offers reconnecting a connected subscription', async () => {
        renderSubscription({ subscription_connected: true }, { subscriptionsEnabled: true });
        await openDetail();

        expect(screen.getByText(t.vendorConnectReconnectNote)).toBeInTheDocument();
        expect(screen.getByRole('button', { name: t.vendorConnectBeginAction })).toBeEnabled();
      });
    });

    describe('token import', () => {
      const ACCESS = 'at-secret-access';
      const REFRESH = 'rt-secret-refresh';

      function fillAccess(value = ACCESS) {
        fireEvent.change(screen.getByLabelText(t.vendorConnectAccessTokenLabel), {
          target: { value },
        });
      }

      it('masks the token fields and keeps the import disabled until an access token is typed', async () => {
        renderSubscription();
        await openDetail();

        for (const label of [t.vendorConnectAccessTokenLabel, t.vendorConnectRefreshTokenLabel]) {
          const input = screen.getByLabelText(label);
          expect(input).toHaveAttribute('type', 'password');
          expect(input).toHaveAttribute('autocomplete', 'new-password');
          expect(input).toHaveValue('');
        }
        const importButton = screen.getByRole('button', { name: t.vendorConnectImportAction });
        expect(importButton).toBeDisabled();
        fillAccess();
        expect(importButton).toBeEnabled();
      });

      it('sends the tokens and expiry, shows connected, and never renders a token', async () => {
        const { fakeApi, container } = renderSubscription();
        await openDetail();

        fillAccess();
        fireEvent.change(screen.getByLabelText(t.vendorConnectRefreshTokenLabel), {
          target: { value: `  ${REFRESH}  ` },
        });
        fireEvent.change(screen.getByLabelText(t.vendorConnectExpiresAtLabel), {
          target: { value: '2026-10-08T10:30' },
        });
        fireEvent.click(screen.getByRole('button', { name: t.vendorConnectImportAction }));

        await waitFor(() => expect(fakeApi.connectVendorAccountImport).toHaveBeenCalledTimes(1));
        // The local wall-clock time of the field goes out as an RFC 3339 instant.
        expect(fakeApi.connectVendorAccountImport).toHaveBeenCalledWith('va_sub', {
          access_token: ACCESS,
          refresh_token: REFRESH,
          expires_at: new Date('2026-10-08T10:30').toISOString(),
        });

        // Connected now, and the success toast says so.
        expect(await screen.findByText(t.vendorConnectStatusConnected)).toHaveAttribute(
          'data-status',
          'active',
        );
        expect(screen.getByText(t.vendorConnectSuccess)).toBeInTheDocument();
        // Write-only: the inputs are emptied and no token is anywhere in the DOM.
        expect(screen.getByLabelText(t.vendorConnectAccessTokenLabel)).toHaveValue('');
        expect(screen.getByLabelText(t.vendorConnectRefreshTokenLabel)).toHaveValue('');
        expect(screen.getByLabelText(t.vendorConnectExpiresAtLabel)).toHaveValue('');
        expect(container.innerHTML).not.toContain(ACCESS);
        expect(container.innerHTML).not.toContain(REFRESH);
        expect(screen.queryByDisplayValue(ACCESS)).not.toBeInTheDocument();
      });

      it('sends only the access token when the optional fields are left empty', async () => {
        const { fakeApi } = renderSubscription();
        await openDetail();

        fillAccess();
        fireEvent.click(screen.getByRole('button', { name: t.vendorConnectImportAction }));

        await waitFor(() => expect(fakeApi.connectVendorAccountImport).toHaveBeenCalledTimes(1));
        const body = fakeApi.connectVendorAccountImport.mock.calls[0][1];
        expect(body).toEqual({ access_token: ACCESS });
        expect('refresh_token' in body).toBe(false);
        expect('expires_at' in body).toBe(false);
      });

      it('lists the connected account as stored after an import', async () => {
        renderSubscription();
        await openDetail();
        fillAccess();
        fireEvent.click(screen.getByRole('button', { name: t.vendorConnectImportAction }));
        await screen.findByText(t.vendorConnectStatusConnected);

        fireEvent.click(screen.getByRole('button', { name: t.providers }));
        const row = (await screen.findByText('Team Claude Max')).closest('tr')!;
        expect(within(row).getByText(t.vendorAccountCredentialSet)).toBeInTheDocument();
      });

      it('re-seeds the status select from the connected account but keeps an unsaved rename', async () => {
        renderSubscription({ status: 'needs_reconnect', subscription_connected: true });
        await openDetail();
        fireEvent.change(screen.getByLabelText(t.vendorAccountNameLabel), {
          target: { value: 'Renamed, not saved' },
        });
        fillAccess();
        fireEvent.click(screen.getByRole('button', { name: t.vendorConnectImportAction }));

        // The import answered active (a connect clears needs_reconnect).
        await screen.findByText(t.vendorConnectStatusConnected);
        expect(screen.getByLabelText(t.vendorAccountStatusLabel)).toHaveTextContent(t.statusActive);
        expect(screen.getByLabelText(t.vendorAccountNameLabel)).toHaveValue('Renamed, not saved');
      });

      // A connect is async: the user can leave the detail view while it is still
      // in flight. When it then completes it must refresh the list, but never
      // re-open its own account over wherever the user went (a later Save would
      // PATCH the wrong account's name and status).
      describe('when the connect resolves after the user navigated away', () => {
        function startSlowImport() {
          let resolveImport!: (account: VendorAccount) => void;
          const pending = new Promise<VendorAccount>((resolve) => {
            resolveImport = resolve;
          });
          const view = renderView({
            accounts: [
              makeVendorAccount({ ...SUBSCRIPTION }),
              makeVendorAccount({ id: 'va_other', name: 'Other OpenAI', status: 'disabled' }),
            ],
            connectVendorAccountImport: () => pending,
          });
          const connected = () =>
            makeVendorAccount({ ...SUBSCRIPTION, status: 'active', subscription_connected: true });
          return { ...view, resolveImport, connected };
        }

        async function openRow(name: string) {
          const row = (await screen.findByText(name)).closest('tr')!;
          fireEvent.click(within(row).getByRole('button', { name: t.modelDetailsAction }));
          await screen.findByText(t.vendorAccountSettingsTitle);
        }

        async function beginImportThenLeave() {
          const started = startSlowImport();
          await openRow('Team Claude Max');
          fillAccess();
          fireEvent.click(screen.getByRole('button', { name: t.vendorConnectImportAction }));
          await waitFor(() =>
            expect(started.fakeApi.connectVendorAccountImport).toHaveBeenCalledTimes(1),
          );
          fireEvent.click(screen.getByRole('button', { name: t.providers }));
          return started;
        }

        it('stays on the list and still refreshes the account in it', async () => {
          const { resolveImport, connected } = await beginImportThenLeave();
          await screen.findByText('Other OpenAI');

          await act(async () => resolveImport(connected()));
          await screen.findByText(t.vendorConnectSuccess);

          expect(screen.queryByText(t.vendorAccountSettingsTitle)).not.toBeInTheDocument();
          const row = screen.getByText('Team Claude Max').closest('tr')!;
          expect(within(row).getByText(t.vendorAccountCredentialSet)).toBeInTheDocument();
        });

        it("does not re-seed another account's detail view, so a later Save patches the right account", async () => {
          const { fakeApi, resolveImport, connected } = await beginImportThenLeave();
          await openRow('Other OpenAI');
          expect(screen.getByLabelText(t.vendorAccountStatusLabel)).toHaveTextContent(
            t.statusDisabled,
          );

          await act(async () => resolveImport(connected()));
          await screen.findByText(t.vendorConnectSuccess);

          // Still the other account: its own name and status, not the connected one's.
          expect(screen.getByLabelText(t.vendorAccountNameLabel)).toHaveValue('Other OpenAI');
          expect(screen.getByLabelText(t.vendorAccountStatusLabel)).toHaveTextContent(
            t.statusDisabled,
          );
          fireEvent.click(screen.getByRole('button', { name: t.save }));
          await waitFor(() => expect(fakeApi.updateVendorAccount).toHaveBeenCalledTimes(1));
          expect(fakeApi.updateVendorAccount.mock.calls[0][0]).toBe('va_other');

          // ... while the connected account was still refreshed in the list.
          fireEvent.click(screen.getByRole('button', { name: t.providers }));
          const row = (await screen.findByText('Team Claude Max')).closest('tr')!;
          expect(within(row).getByText(t.vendorAccountCredentialSet)).toBeInTheDocument();
        });
      });

      it('shows a refused import as a localized toast and keeps what was typed', async () => {
        const { fakeApi } = renderSubscription(
          {},
          {
            connectVendorAccountImport: refusal('vendor_account.connect_key_required'),
          },
        );
        await openDetail();

        fillAccess();
        fireEvent.click(screen.getByRole('button', { name: t.vendorConnectImportAction }));

        expect(
          await screen.findByText(
            `vendor_account.connect_key_required: ${t.errorVendorAccountConnectKeyRequired}`,
          ),
        ).toBeInTheDocument();
        expect(fakeApi.connectVendorAccountImport).toHaveBeenCalledTimes(1);
        expect(screen.getByLabelText(t.vendorConnectAccessTokenLabel)).toHaveValue(ACCESS);
        expect(screen.getByText(t.vendorConnectStatusNotConnected)).toBeInTheDocument();
      });
    });

    // The file picker beside the manual paste: the credential file is read and
    // parsed IN THE BROWSER (parseCredentialFile), the right fields are filled in
    // and the same import is submitted. The raw file never reaches the API.
    describe('file import', () => {
      // base64url of a JSON object: one segment of a JWT.
      const b64url = (value: unknown) =>
        btoa(JSON.stringify(value)).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
      const EXP_SECONDS = 1790000000;
      const EXP_RFC3339 = '2026-09-21T14:13:20.000Z';
      const CODEX_ACCESS = `${b64url({ alg: 'none' })}.${b64url({ exp: EXP_SECONDS })}.sig`;
      const CODEX_REFRESH = 'rt-codex-refresh';
      // Fields of the raw file that must never reach the API.
      const ID_TOKEN = 'idtoken-never-sent';
      const ACCOUNT_ID = 'acct-never-sent';

      const codexFile = (overrides: Record<string, unknown> = {}) => ({
        OPENAI_API_KEY: null,
        tokens: {
          id_token: ID_TOKEN,
          access_token: CODEX_ACCESS,
          refresh_token: CODEX_REFRESH,
          account_id: ACCOUNT_ID,
          ...overrides,
        },
        last_refresh: '2026-09-11T10:00:00Z',
      });

      const CLAUDE_ACCESS = 'sk-ant-oat01-claude-access';
      const CLAUDE_REFRESH = 'sk-ant-ort01-claude-refresh';
      const claudeFile = (overrides: Record<string, unknown> = {}) => ({
        claudeAiOauth: {
          accessToken: CLAUDE_ACCESS,
          refreshToken: CLAUDE_REFRESH,
          expiresAt: EXP_SECONDS * 1000,
          scopes: ['user:inference'],
          subscriptionType: 'max',
          ...overrides,
        },
      });

      const fileOf = (name: string, content: unknown) =>
        new File([typeof content === 'string' ? content : JSON.stringify(content)], name, {
          type: 'application/json',
        });

      const picker = () => screen.getByLabelText(t.vendorConnectFileAction);
      function upload(file: File) {
        fireEvent.change(picker(), { target: { files: [file] } });
      }
      it('offers the picker beside the manual paste, with a note that nothing is uploaded', async () => {
        renderSubscription();
        await openDetail();

        expect(screen.getByRole('button', { name: t.vendorConnectFileAction })).toBeEnabled();
        expect(picker()).toHaveAttribute('type', 'file');
        expect(screen.getByText(t.vendorConnectFileNote)).toBeInTheDocument();
        // The manual fields stay as the fallback.
        expect(screen.getByLabelText(t.vendorConnectAccessTokenLabel)).toBeInTheDocument();
      });

      it('imports a Codex auth.json with the access token, never the id_token or the raw file', async () => {
        const { fakeApi, container } = renderSubscription({ vendor: 'openai' });
        await openDetail();

        upload(fileOf('auth.json', codexFile()));

        await waitFor(() => expect(fakeApi.connectVendorAccountImport).toHaveBeenCalledTimes(1));
        expect(fakeApi.connectVendorAccountImport).toHaveBeenCalledWith('va_sub', {
          access_token: CODEX_ACCESS,
          refresh_token: CODEX_REFRESH,
          // The access token's own exp claim, as an RFC 3339 instant.
          expires_at: EXP_RFC3339,
        });
        // Only those three fields: nothing else of the raw file is submitted.
        const sent = JSON.stringify(fakeApi.connectVendorAccountImport.mock.calls);
        for (const secret of [ID_TOKEN, ACCOUNT_ID, 'OPENAI_API_KEY', 'last_refresh', 'tokens']) {
          expect(sent).not.toContain(secret);
        }

        // Connected, success toast, and the write-only fields emptied again.
        expect(await screen.findByText(t.vendorConnectStatusConnected)).toHaveAttribute(
          'data-status',
          'active',
        );
        expect(screen.getByText(t.vendorConnectSuccess)).toBeInTheDocument();
        expect(screen.getByLabelText(t.vendorConnectAccessTokenLabel)).toHaveValue('');
        expect(screen.getByLabelText(t.vendorConnectRefreshTokenLabel)).toHaveValue('');
        expect(screen.getByLabelText(t.vendorConnectExpiresAtLabel)).toHaveValue('');
        expect(container.innerHTML).not.toContain(CODEX_ACCESS);
        expect(container.innerHTML).not.toContain(CODEX_REFRESH);
      });

      it('imports a Claude Code .credentials.json with its millisecond expiry', async () => {
        const { fakeApi } = renderSubscription();
        await openDetail();

        upload(fileOf('.credentials.json', claudeFile()));

        await waitFor(() => expect(fakeApi.connectVendorAccountImport).toHaveBeenCalledTimes(1));
        expect(fakeApi.connectVendorAccountImport).toHaveBeenCalledWith('va_sub', {
          access_token: CLAUDE_ACCESS,
          refresh_token: CLAUDE_REFRESH,
          expires_at: EXP_RFC3339,
        });
        const sent = JSON.stringify(fakeApi.connectVendorAccountImport.mock.calls);
        for (const raw of ['claudeAiOauth', 'subscriptionType', 'scopes', 'user:inference']) {
          expect(sent).not.toContain(raw);
        }
        expect(await screen.findByText(t.vendorConnectSuccess)).toBeInTheDocument();
      });

      it('sends only the access token when the file holds nothing else', async () => {
        const { fakeApi } = renderSubscription();
        await openDetail();

        upload(fileOf('.credentials.json', { claudeAiOauth: { accessToken: CLAUDE_ACCESS } }));

        await waitFor(() => expect(fakeApi.connectVendorAccountImport).toHaveBeenCalledTimes(1));
        expect(fakeApi.connectVendorAccountImport.mock.calls[0][1]).toEqual({
          access_token: CLAUDE_ACCESS,
        });
      });

      it('fills the visible fields with what was extracted while the import is in flight', async () => {
        let resolveImport!: (account: VendorAccount) => void;
        const pending = new Promise<VendorAccount>((resolve) => {
          resolveImport = resolve;
        });
        const { fakeApi } = renderSubscription({}, { connectVendorAccountImport: () => pending });
        await openDetail();

        upload(fileOf('.credentials.json', claudeFile()));

        // The extracted tokens and expiry are shown (masked / as a local time) ...
        await waitFor(() =>
          expect(screen.getByLabelText(t.vendorConnectAccessTokenLabel)).toHaveValue(CLAUDE_ACCESS),
        );
        expect(screen.getByLabelText(t.vendorConnectRefreshTokenLabel)).toHaveValue(CLAUDE_REFRESH);
        const expiry = new Date(EXP_RFC3339);
        const pad = (n: number) => String(n).padStart(2, '0');
        expect(screen.getByLabelText(t.vendorConnectExpiresAtLabel)).toHaveValue(
          `${expiry.getFullYear()}-${pad(expiry.getMonth() + 1)}-${pad(expiry.getDate())}` +
            `T${pad(expiry.getHours())}:${pad(expiry.getMinutes())}`,
        );
        expect(screen.getByLabelText(t.vendorConnectAccessTokenLabel)).toHaveAttribute(
          'type',
          'password',
        );
        // ... the picker is busy-disabled meanwhile, and the SAME import was submitted.
        expect(screen.getByRole('button', { name: t.vendorConnectFileAction })).toBeDisabled();
        expect(fakeApi.connectVendorAccountImport).toHaveBeenCalledTimes(1);

        await act(async () =>
          resolveImport(
            makeVendorAccount({ ...SUBSCRIPTION, status: 'active', subscription_connected: true }),
          ),
        );
        await screen.findByText(t.vendorConnectSuccess);
        expect(screen.getByLabelText(t.vendorConnectAccessTokenLabel)).toHaveValue('');
      });

      it('rejects a Codex file that has only an id_token, inline, without calling the API', async () => {
        const { fakeApi } = renderSubscription({ vendor: 'openai' });
        await openDetail();

        upload(
          fileOf('auth.json', {
            OPENAI_API_KEY: null,
            tokens: { id_token: ID_TOKEN, refresh_token: CODEX_REFRESH },
          }),
        );

        expect(
          await screen.findByText(t.vendorConnectFileErrorCodexIdTokenOnly),
        ).toBeInTheDocument();
        expect(fakeApi.connectVendorAccountImport).not.toHaveBeenCalled();
        // The id_token is not dropped into the form either, and no token is rendered.
        expect(screen.getByLabelText(t.vendorConnectAccessTokenLabel)).toHaveValue('');
        expect(screen.getByLabelText(t.vendorConnectRefreshTokenLabel)).toHaveValue('');
        expect(document.body.innerHTML).not.toContain(ID_TOKEN);
        expect(screen.getByRole('button', { name: t.vendorConnectImportAction })).toBeDisabled();
      });

      // Every parser error code has its own localized text. The ambiguous case needs
      // a file name that does not say which of its two shapes to use.
      const PARSE_ERRORS: (readonly [string, string, unknown, MessageKey])[] = [
        ['not_json', 'credentials.json', '{ not json', 'vendorConnectFileErrorNotJson'],
        ['not_object', 'credentials.json', '[1, 2]', 'vendorConnectFileErrorNotObject'],
        [
          'unrecognised',
          'credentials.json',
          { hello: 'world' },
          'vendorConnectFileErrorUnrecognised',
        ],
        [
          'ambiguous',
          'credentials-copy.json',
          { ...claudeFile(), ...codexFile() },
          'vendorConnectFileErrorAmbiguous',
        ],
        [
          'claude_no_access_token',
          'credentials.json',
          { claudeAiOauth: { refreshToken: CLAUDE_REFRESH } },
          'vendorConnectFileErrorClaudeNoAccessToken',
        ],
        [
          'codex_id_token_only',
          'credentials.json',
          { tokens: { id_token: ID_TOKEN } },
          'vendorConnectFileErrorCodexIdTokenOnly',
        ],
        [
          'codex_no_access_token',
          'credentials.json',
          { OPENAI_API_KEY: 'sk-never-sent', tokens: null },
          'vendorConnectFileErrorCodexNoAccessToken',
        ],
      ];

      it.each(PARSE_ERRORS)(
        'shows the localized message for the %s parse error',
        async (_code, name, content, key) => {
          const { fakeApi } = renderSubscription();
          await openDetail();

          upload(fileOf(name, content));

          expect(await screen.findByText(t[key])).toBeInTheDocument();
          expect(fakeApi.connectVendorAccountImport).not.toHaveBeenCalled();
          expect(document.body.innerHTML).not.toContain('sk-never-sent');
        },
      );

      it('rejects a file for the other vendor, naming both, without calling the API', async () => {
        // A Codex file on an Anthropic account ...
        const first = renderSubscription();
        await openDetail();
        upload(fileOf('auth.json', codexFile()));
        expect(
          await screen.findByText(
            t.vendorConnectFileVendorMismatch(t.vendorOpenAI, t.vendorAnthropic),
          ),
        ).toBeInTheDocument();
        expect(first.fakeApi.connectVendorAccountImport).not.toHaveBeenCalled();
        expect(screen.getByLabelText(t.vendorConnectAccessTokenLabel)).toHaveValue('');
        cleanup();

        // ... and a Claude Code file on an OpenAI account.
        const second = renderSubscription({ vendor: 'openai' });
        await openDetail();
        upload(fileOf('.credentials.json', claudeFile()));
        expect(
          await screen.findByText(
            t.vendorConnectFileVendorMismatch(t.vendorAnthropic, t.vendorOpenAI),
          ),
        ).toBeInTheDocument();
        expect(second.fakeApi.connectVendorAccountImport).not.toHaveBeenCalled();
      });

      it('rejects an oversized file before reading it', async () => {
        const read = vi.spyOn(FileReader.prototype, 'readAsText');
        const { fakeApi } = renderSubscription();
        await openDetail();

        upload(new File([new Uint8Array(1024 * 1024 + 1)], 'auth.json'));

        expect(await screen.findByText(t.vendorConnectFileTooLarge)).toBeInTheDocument();
        expect(read).not.toHaveBeenCalled();
        expect(fakeApi.connectVendorAccountImport).not.toHaveBeenCalled();
      });

      it('accepts a file at the size cap', async () => {
        const { fakeApi } = renderSubscription();
        await openDetail();
        // Valid JSON padded to exactly 1 MiB: the cap is inclusive.
        const json = JSON.stringify(claudeFile({ padding: '' }));
        const padded = json.slice(0, -1) + ' '.repeat(1024 * 1024 - json.length) + '}';
        expect(padded).toHaveLength(1024 * 1024);

        upload(fileOf('.credentials.json', padded));

        await waitFor(() => expect(fakeApi.connectVendorAccountImport).toHaveBeenCalledTimes(1));
      });

      it('says so when the browser cannot read the file', async () => {
        vi.spyOn(FileReader.prototype, 'readAsText').mockImplementation(function (
          this: FileReader,
        ) {
          queueMicrotask(() => this.dispatchEvent(new ProgressEvent('error')));
        });
        const { fakeApi } = renderSubscription();
        await openDetail();

        upload(fileOf('.credentials.json', claudeFile()));

        expect(await screen.findByText(t.vendorConnectFileReadFailed)).toBeInTheDocument();
        expect(fakeApi.connectVendorAccountImport).not.toHaveBeenCalled();
        expect(screen.getByRole('button', { name: t.vendorConnectFileAction })).toBeEnabled();
      });

      it('clears an earlier file error when the next file is chosen', async () => {
        const { fakeApi } = renderSubscription();
        await openDetail();

        upload(fileOf('credentials.json', '{ not json'));
        await screen.findByText(t.vendorConnectFileErrorNotJson);

        upload(fileOf('.credentials.json', claudeFile()));
        await waitFor(() => expect(fakeApi.connectVendorAccountImport).toHaveBeenCalledTimes(1));
        expect(screen.queryByText(t.vendorConnectFileErrorNotJson)).not.toBeInTheDocument();
      });

      it('shows the vendor rejecting the credentials as a localized toast and keeps the fields', async () => {
        const { fakeApi } = renderSubscription(
          {},
          { connectVendorAccountImport: refusal('vendor_account.connect_invalid_credentials') },
        );
        await openDetail();

        upload(fileOf('.credentials.json', claudeFile()));

        expect(
          await screen.findByText(
            `vendor_account.connect_invalid_credentials: ${t.errorVendorAccountConnectInvalidCredentials}`,
          ),
        ).toBeInTheDocument();
        expect(fakeApi.connectVendorAccountImport).toHaveBeenCalledTimes(1);
        // What was extracted stays visible, and the account stays not connected.
        expect(screen.getByLabelText(t.vendorConnectAccessTokenLabel)).toHaveValue(CLAUDE_ACCESS);
        expect(screen.getByText(t.vendorConnectStatusNotConnected)).toBeInTheDocument();
        expect(screen.getByRole('button', { name: t.vendorConnectFileAction })).toBeEnabled();
      });

      it('shows the same localized message when a pasted token is rejected', async () => {
        renderSubscription(
          {},
          { connectVendorAccountImport: refusal('vendor_account.connect_invalid_credentials') },
        );
        await openDetail();

        fireEvent.change(screen.getByLabelText(t.vendorConnectAccessTokenLabel), {
          target: { value: 'dead-token' },
        });
        fireEvent.click(screen.getByRole('button', { name: t.vendorConnectImportAction }));

        expect(
          await screen.findByText(
            `vendor_account.connect_invalid_credentials: ${t.errorVendorAccountConnectInvalidCredentials}`,
          ),
        ).toBeInTheDocument();
      });
    });

    describe('browser sign-in', () => {
      it('hides the open and paste steps until the connect has begun', async () => {
        renderSubscription();
        await openDetail();

        expect(screen.queryByRole('button', { name: t.vendorConnectOpenLogin })).toBeNull();
        expect(screen.queryByLabelText(t.vendorConnectCodeLabel)).toBeNull();
        expect(screen.queryByRole('button', { name: t.vendorConnectCompleteAction })).toBeNull();
      });

      it('begins, opens the sign-in URL in a new tab on its own click, then completes with the pasted code', async () => {
        const open = vi.spyOn(window, 'open').mockReturnValue(null);
        const { fakeApi } = renderSubscription();
        await openDetail();

        fireEvent.click(screen.getByRole('button', { name: t.vendorConnectBeginAction }));
        await waitFor(() =>
          expect(fakeApi.beginVendorAccountConnect).toHaveBeenCalledWith('va_sub'),
        );

        // Two clear steps: open the sign-in, then paste the code. Begin itself
        // opens nothing (a popup after an async call would be blocked).
        expect(open).not.toHaveBeenCalled();
        expect(await screen.findByText(t.vendorConnectStepOpen)).toBeInTheDocument();
        expect(screen.getByText(t.vendorConnectStepPaste)).toBeInTheDocument();
        // The begin button is now a restart.
        expect(screen.queryByRole('button', { name: t.vendorConnectBeginAction })).toBeNull();
        expect(
          screen.getByRole('button', { name: t.vendorConnectBeginAgainAction }),
        ).toBeInTheDocument();

        fireEvent.click(screen.getByRole('button', { name: t.vendorConnectOpenLogin }));
        expect(open).toHaveBeenCalledTimes(1);
        expect(open).toHaveBeenCalledWith(AUTHORIZE_URL, '_blank', 'noopener');

        // Nothing to complete until something is pasted.
        const complete = screen.getByRole('button', { name: t.vendorConnectCompleteAction });
        expect(complete).toBeDisabled();
        fireEvent.change(screen.getByLabelText(t.vendorConnectCodeLabel), {
          target: { value: '  abc123#state-1  ' },
        });
        expect(complete).toBeEnabled();
        fireEvent.click(complete);

        await waitFor(() => expect(fakeApi.completeVendorAccountConnect).toHaveBeenCalledTimes(1));
        expect(fakeApi.completeVendorAccountConnect).toHaveBeenCalledWith(
          'va_sub',
          'abc123#state-1',
        );

        // Connected; the flow's steps and the pasted code are gone.
        expect(await screen.findByText(t.vendorConnectStatusConnected)).toBeInTheDocument();
        expect(screen.getByText(t.vendorConnectSuccess)).toBeInTheDocument();
        expect(screen.queryByLabelText(t.vendorConnectCodeLabel)).toBeNull();
        expect(screen.queryByRole('button', { name: t.vendorConnectOpenLogin })).toBeNull();
        expect(
          screen.getByRole('button', { name: t.vendorConnectBeginAction }),
        ).toBeInTheDocument();
      });

      it('passes a pasted callback URL through untouched for the backend to parse', async () => {
        const { fakeApi } = renderSubscription({}, {});
        await openDetail();
        fireEvent.click(screen.getByRole('button', { name: t.vendorConnectBeginAction }));
        const field = await screen.findByLabelText(t.vendorConnectCodeLabel);

        const callback = 'http://localhost:1455/auth/callback?code=xyz&state=s1';
        fireEvent.change(field, { target: { value: callback } });
        fireEvent.click(screen.getByRole('button', { name: t.vendorConnectCompleteAction }));

        await waitFor(() => expect(fakeApi.completeVendorAccountConnect).toHaveBeenCalledTimes(1));
        expect(fakeApi.completeVendorAccountConnect).toHaveBeenCalledWith('va_sub', callback);
      });

      it('keeps the form and the pasted code after a rejected code so the user can retry', async () => {
        let attempts = 0;
        const completeVendorAccountConnect = vi.fn<PortalApi['completeVendorAccountConnect']>(
          async (id) => {
            attempts += 1;
            if (attempts === 1) {
              throw new PortalApiError(400, 'vendor_account.connect_rejected', 'raw server text');
            }
            return makeVendorAccount({
              ...SUBSCRIPTION,
              id,
              api_key_set: false,
              subscription_connected: true,
            });
          },
        );
        renderSubscription({}, { completeVendorAccountConnect });
        await openDetail();
        fireEvent.click(screen.getByRole('button', { name: t.vendorConnectBeginAction }));
        const field = await screen.findByLabelText(t.vendorConnectCodeLabel);
        fireEvent.change(field, { target: { value: 'typo-code' } });
        fireEvent.click(screen.getByRole('button', { name: t.vendorConnectCompleteAction }));

        expect(
          await screen.findByText(
            `vendor_account.connect_rejected: ${t.errorVendorAccountConnectRejected}`,
          ),
        ).toBeInTheDocument();
        // Still on step 2, still not connected, the paste is still there.
        expect(screen.getByLabelText(t.vendorConnectCodeLabel)).toHaveValue('typo-code');
        expect(screen.getByRole('button', { name: t.vendorConnectOpenLogin })).toBeInTheDocument();
        expect(screen.getByText(t.vendorConnectStatusNotConnected)).toBeInTheDocument();

        fireEvent.change(screen.getByLabelText(t.vendorConnectCodeLabel), {
          target: { value: 'right-code' },
        });
        fireEvent.click(screen.getByRole('button', { name: t.vendorConnectCompleteAction }));

        await waitFor(() => expect(completeVendorAccountConnect).toHaveBeenCalledTimes(2));
        expect(completeVendorAccountConnect).toHaveBeenLastCalledWith('va_sub', 'right-code');
        expect(await screen.findByText(t.vendorConnectStatusConnected)).toBeInTheDocument();
      });

      it('starts over: a second begin clears the stale pasted code', async () => {
        const { fakeApi } = renderSubscription();
        await openDetail();
        fireEvent.click(screen.getByRole('button', { name: t.vendorConnectBeginAction }));
        fireEvent.change(await screen.findByLabelText(t.vendorConnectCodeLabel), {
          target: { value: 'stale' },
        });

        fireEvent.click(screen.getByRole('button', { name: t.vendorConnectBeginAgainAction }));

        await waitFor(() => expect(fakeApi.beginVendorAccountConnect).toHaveBeenCalledTimes(2));
        await waitFor(() =>
          expect(screen.getByLabelText(t.vendorConnectCodeLabel)).toHaveValue(''),
        );
      });

      it('shows a refused begin as a localized toast and offers no sign-in', async () => {
        renderSubscription(
          {},
          { beginVendorAccountConnect: refusal('vendor_account.connect_key_required') },
        );
        await openDetail();

        fireEvent.click(screen.getByRole('button', { name: t.vendorConnectBeginAction }));

        expect(
          await screen.findByText(
            `vendor_account.connect_key_required: ${t.errorVendorAccountConnectKeyRequired}`,
          ),
        ).toBeInTheDocument();
        expect(screen.queryByRole('button', { name: t.vendorConnectOpenLogin })).toBeNull();
      });

      it('never offers to open a URL that is not a web address', async () => {
        const open = vi.spyOn(window, 'open').mockReturnValue(null);
        renderSubscription(
          {},
          {
            beginVendorAccountConnect: async () => ({ authorize_url: 'javascript:alert(1)' }),
          },
        );
        await openDetail();

        fireEvent.click(screen.getByRole('button', { name: t.vendorConnectBeginAction }));

        expect(await screen.findByText(t.errorRequestFailed)).toBeInTheDocument();
        expect(screen.queryByRole('button', { name: t.vendorConnectOpenLogin })).toBeNull();
        expect(open).not.toHaveBeenCalled();
      });
    });

    describe('token import guide', () => {
      it.each([
        ['anthropic', 'Team Claude Max'],
        ['openai', 'ChatGPT Plus'],
      ] as const)(
        'is collapsed by default and explains where to find the token for an %s account',
        async (vendor, name) => {
          renderSubscription({ vendor, name });
          await openDetail();

          const summary = screen.getByRole('button', { name: t.vendorConnectGuideTitle });
          expect(summary).toHaveAttribute('aria-expanded', 'false');
          expect(screen.queryByText(t.vendorConnectGuideClaudeBody)).not.toBeInTheDocument();

          fireEvent.click(summary);

          expect(summary).toHaveAttribute('aria-expanded', 'true');
          expect(screen.getByText(t.vendorConnectGuideClaudeTitle)).toBeInTheDocument();
          expect(screen.getByText(t.vendorConnectGuideClaudeBody)).toBeInTheDocument();
          expect(screen.getByText(t.vendorConnectGuideCodexTitle)).toBeInTheDocument();
          expect(screen.getByText(t.vendorConnectGuideCodexBody)).toBeInTheDocument();
        },
      );

      it('sits in the token-import section, above the token fields', async () => {
        renderSubscription();
        await openDetail();

        const importSection = screen
          .getByRole('heading', { name: t.vendorConnectImportTitle })
          .closest('section')!;
        const summary = within(importSection).getByRole('button', {
          name: t.vendorConnectGuideTitle,
        });
        const accessToken = within(importSection).getByLabelText(t.vendorConnectAccessTokenLabel);
        expect(
          summary.compareDocumentPosition(accessToken) & Node.DOCUMENT_POSITION_FOLLOWING,
        ).toBeTruthy();
      });

      it('names the files, fields and command of both command-line clients', () => {
        // The facts the guide exists for, pinned in both languages.
        expect(t.vendorConnectGuideClaudeBody).toContain('~/.claude/.credentials.json');
        expect(t.vendorConnectGuideClaudeBody).toContain('claudeAiOauth.accessToken');
        expect(t.vendorConnectGuideClaudeBody).toContain('Claude Code-credentials');
        expect(t.vendorConnectGuideClaudeBody).toContain('claude setup-token');
        expect(t.vendorConnectGuideCodexBody).toContain('~/.codex/auth.json');
        expect(t.vendorConnectGuideCodexBody).toContain('tokens.access_token');
      });
    });

    describe('device code', () => {
      const OPENAI: Partial<VendorAccount> = {
        vendor: 'openai',
        name: 'ChatGPT Plus',
      };
      const upstreamFailure = () =>
        new PortalApiError(502, 'vendor_account.connect_upstream_failed', 'raw upstream text');
      const rejection = () =>
        new PortalApiError(400, 'vendor_account.connect_rejected', 'raw server text');

      /** A poll mock answering `steps` in order; the last step repeats. A step is
       * a {connected} answer or an error to throw. */
      function pollSteps(...steps: ({ connected: boolean } | Error)[]) {
        let i = 0;
        return async () => {
          const step = steps[Math.min(i, steps.length - 1)];
          i += 1;
          if (step instanceof Error) throw step;
          return step;
        };
      }

      /** Open the detail view with real timers, THEN fake them: the poll's
       * setTimeout is then the faked one, and the list/detail loading is not. */
      async function openOpenAIDetail(opts: Parameters<typeof renderView>[0] = {}) {
        const view = renderSubscription(OPENAI, opts);
        await openDetail();
        vi.useFakeTimers();
        return view;
      }

      async function advance(ms: number) {
        await act(async () => {
          await vi.advanceTimersByTimeAsync(ms);
        });
      }

      async function startDevice() {
        fireEvent.click(screen.getByRole('button', { name: t.vendorConnectDeviceStartAction }));
        await advance(0);
      }

      it('is offered for an OpenAI subscription, as a third method', async () => {
        renderSubscription(OPENAI);
        await openDetail();

        expect(screen.getByRole('heading', { name: t.vendorConnectDeviceTitle })).toBeVisible();
        expect(
          screen.getByRole('button', { name: t.vendorConnectDeviceStartAction }),
        ).toBeEnabled();
        // The other two methods are still there.
        expect(screen.getByRole('button', { name: t.vendorConnectBeginAction })).toBeEnabled();
        expect(screen.getByLabelText(t.vendorConnectAccessTokenLabel)).toBeInTheDocument();
      });

      it('is hidden for an Anthropic subscription (Anthropic has no device login)', async () => {
        renderSubscription({ vendor: 'anthropic' });
        await openDetail();

        expect(screen.queryByText(t.vendorConnectDeviceTitle)).not.toBeInTheDocument();
        expect(
          screen.queryByRole('button', { name: t.vendorConnectDeviceStartAction }),
        ).not.toBeInTheDocument();
        // Still offered: the other two methods.
        expect(
          screen.getByRole('button', { name: t.vendorConnectBeginAction }),
        ).toBeInTheDocument();
        expect(screen.getByLabelText(t.vendorConnectAccessTokenLabel)).toBeInTheDocument();
      });

      it('is absent on an api_key account, which has no connect panel at all', async () => {
        renderView({ accounts: [makeVendorAccount({ vendor: 'openai', auth_type: 'api_key' })] });
        fireEvent.click(await screen.findByRole('button', { name: t.modelDetailsAction }));
        await screen.findByText(t.vendorAccountSettingsTitle);

        expect(screen.queryByText(t.vendorConnectDeviceTitle)).not.toBeInTheDocument();
      });

      it('begins without a body, shows the user code and the page, and opens it in a new tab only on its own click', async () => {
        const open = vi.spyOn(window, 'open').mockReturnValue(null);
        const { fakeApi } = await openOpenAIDetail();

        await startDevice();

        expect(fakeApi.beginVendorAccountDeviceConnect).toHaveBeenCalledWith('va_sub');
        // The pairing code is shown prominently, with its label and the steps.
        expect(screen.getByText(DEVICE_CODE)).toBeVisible();
        expect(screen.getByText(t.vendorConnectDeviceCodeLabel)).toBeInTheDocument();
        expect(screen.getByText(t.vendorConnectDeviceInstructions)).toBeInTheDocument();
        expect(screen.getByText(t.vendorConnectDeviceWaiting)).toBeInTheDocument();
        // The page is also written out, so it can be opened on another device.
        expect(screen.getByText(DEVICE_URL)).toBeInTheDocument();
        // Begin itself opens nothing (a popup after an async call would be blocked).
        expect(open).not.toHaveBeenCalled();

        fireEvent.click(screen.getByRole('button', { name: t.vendorConnectDeviceOpenAction }));
        expect(open).toHaveBeenCalledTimes(1);
        expect(open).toHaveBeenCalledWith(DEVICE_URL, '_blank', 'noopener');
        // Not polled yet: the first poll comes one interval after begin.
        expect(fakeApi.pollVendorAccountDeviceConnect).not.toHaveBeenCalled();
      });

      it('polls on the interval while the approval is pending, then stops on connected and refreshes the account', async () => {
        const { fakeApi } = await openOpenAIDetail({
          pollVendorAccountDeviceConnect: pollSteps(
            { connected: false },
            { connected: false },
            { connected: true },
          ),
        });
        await startDevice();
        const polls = () => fakeApi.pollVendorAccountDeviceConnect.mock.calls.length;

        await advance(DEVICE_POLL_INTERVAL_MS - 1);
        expect(polls()).toBe(0);
        await advance(1);
        expect(polls()).toBe(1);
        expect(fakeApi.pollVendorAccountDeviceConnect).toHaveBeenLastCalledWith('va_sub');
        // Still pending: the code stays on screen, nothing connected yet.
        expect(screen.getByText(DEVICE_CODE)).toBeInTheDocument();
        expect(screen.getByText(t.vendorConnectStatusNotConnected)).toBeInTheDocument();

        await advance(DEVICE_POLL_INTERVAL_MS);
        expect(polls()).toBe(2);
        expect(fakeApi.vendorAccount).not.toHaveBeenCalled();

        await advance(DEVICE_POLL_INTERVAL_MS);
        expect(polls()).toBe(3);

        // Connected: the account was re-read, the status flipped, the code is gone.
        expect(fakeApi.vendorAccount).toHaveBeenCalledWith('va_sub');
        expect(screen.getByText(t.vendorConnectStatusConnected)).toHaveAttribute(
          'data-status',
          'active',
        );
        expect(screen.getByText(t.vendorConnectSuccess)).toBeInTheDocument();
        expect(screen.queryByText(DEVICE_CODE)).not.toBeInTheDocument();
        expect(
          screen.getByRole('button', { name: t.vendorConnectDeviceStartAction }),
        ).toBeEnabled();

        // ... and the loop is over for good.
        await advance(DEVICE_POLL_INTERVAL_MS * 10);
        expect(polls()).toBe(3);
      });

      it('lists the account as stored after the device connect', async () => {
        await openOpenAIDetail({ pollVendorAccountDeviceConnect: pollSteps({ connected: true }) });
        await startDevice();
        await advance(DEVICE_POLL_INTERVAL_MS);
        expect(screen.getByText(t.vendorConnectStatusConnected)).toBeInTheDocument();

        vi.useRealTimers();
        fireEvent.click(screen.getByRole('button', { name: t.providers }));
        const row = (await screen.findByText('ChatGPT Plus')).closest('tr')!;
        expect(within(row).getByText(t.vendorAccountCredentialSet)).toBeInTheDocument();
      });

      it('still shows the account as connected when re-reading it fails', async () => {
        const { fakeApi } = await openOpenAIDetail({
          pollVendorAccountDeviceConnect: pollSteps({ connected: true }),
          vendorAccount: async () => {
            throw new PortalApiError(500, 'vendor_account.get_failed', 'raw server text');
          },
        });
        await startDevice();
        await advance(DEVICE_POLL_INTERVAL_MS);

        // Two reads, both failing: the connect's own re-read, then the usage
        // panel's read once the account reads as connected (a failed usage read
        // stays silent, see the usage & limits tests).
        expect(fakeApi.vendorAccount).toHaveBeenCalledTimes(2);
        expect(fakeApi.vendorAccount).toHaveBeenNthCalledWith(1, 'va_sub');
        expect(fakeApi.vendorAccount).toHaveBeenNthCalledWith(2, 'va_sub');
        expect(screen.getByText(t.vendorConnectStatusConnected)).toHaveAttribute(
          'data-status',
          'active',
        );
        expect(screen.getByText(t.vendorConnectSuccess)).toBeInTheDocument();
      });

      it.each([
        ['a 502 vendor_account.connect_upstream_failed', upstreamFailure],
        [
          'a proxy-level 502 without an error body',
          () => new PortalApiError(502, 'request.failed', 'Bad Gateway'),
        ],
        ['a 503 from the proxy', () => new PortalApiError(503, 'request.failed', 'Unavailable')],
        ['a network failure of the browser itself', () => new TypeError('Failed to fetch')],
      ])('keeps polling through %s and connects once the vendor answers again', async (_, blip) => {
        const { fakeApi } = await openOpenAIDetail({
          pollVendorAccountDeviceConnect: pollSteps(
            blip(),
            blip(),
            { connected: false },
            { connected: true },
          ),
        });
        await startDevice();
        const polls = () => fakeApi.pollVendorAccountDeviceConnect.mock.calls.length;

        // First blip: no error toast, no stop; the panel says it is still trying.
        await advance(DEVICE_POLL_INTERVAL_MS);
        expect(polls()).toBe(1);
        expect(screen.getByText(t.vendorConnectDeviceRetrying)).toBeInTheDocument();
        expect(screen.getByText(DEVICE_CODE)).toBeInTheDocument();
        expect(screen.queryByText(/vendor_account\./)).not.toBeInTheDocument();

        // Second blip: still polling.
        await advance(DEVICE_POLL_INTERVAL_MS);
        expect(polls()).toBe(2);
        expect(screen.getByText(t.vendorConnectDeviceRetrying)).toBeInTheDocument();

        // A good poll clears the retry hint; the loop carries on.
        await advance(DEVICE_POLL_INTERVAL_MS);
        expect(polls()).toBe(3);
        expect(screen.queryByText(t.vendorConnectDeviceRetrying)).not.toBeInTheDocument();
        expect(screen.getByText(t.vendorConnectDeviceWaiting)).toBeInTheDocument();

        await advance(DEVICE_POLL_INTERVAL_MS);
        expect(polls()).toBe(4);
        expect(screen.getByText(t.vendorConnectStatusConnected)).toBeInTheDocument();
        expect(screen.getByText(t.vendorConnectSuccess)).toBeInTheDocument();
      });

      it.each([
        [
          'a vendor refusal (400 connect_rejected)',
          rejection,
          `vendor_account.connect_rejected: ${t.errorVendorAccountConnectRejected}`,
        ],
        [
          'an expired login (400 device_connect_state)',
          () => new PortalApiError(400, 'vendor_account.device_connect_state', 'raw server text'),
          `vendor_account.device_connect_state: ${t.errorVendorAccountDeviceConnectState}`,
        ],
        [
          'a disabled module (409)',
          () => new PortalApiError(409, 'vendor_accounts.module_disabled', 'raw server text'),
          `vendor_accounts.module_disabled: ${t.errorVendorAccountsModuleDisabled}`,
        ],
      ])('stops on %s, says why, and offers a clean restart', async (_, failure, message) => {
        const { fakeApi } = await openOpenAIDetail({
          pollVendorAccountDeviceConnect: pollSteps({ connected: false }, failure()),
        });
        await startDevice();
        const polls = () => fakeApi.pollVendorAccountDeviceConnect.mock.calls.length;

        await advance(DEVICE_POLL_INTERVAL_MS * 2);
        expect(polls()).toBe(2);

        expect(screen.getByText(message)).toBeInTheDocument();
        // The dead login's code is gone and the start button is back.
        expect(screen.queryByText(DEVICE_CODE)).not.toBeInTheDocument();
        expect(
          screen.getByRole('button', { name: t.vendorConnectDeviceStartAction }),
        ).toBeEnabled();
        expect(screen.getByText(t.vendorConnectStatusNotConnected)).toBeInTheDocument();
        expect(fakeApi.vendorAccount).not.toHaveBeenCalled();

        // No further polls, however long we wait.
        await advance(DEVICE_POLL_INTERVAL_MS * 20);
        expect(polls()).toBe(2);
      });

      it('restarts after a rejection with a fresh begin, a new code and a new poll loop', async () => {
        let begins = 0;
        const { fakeApi } = await openOpenAIDetail({
          beginVendorAccountDeviceConnect: async () => {
            begins += 1;
            return {
              user_code: begins === 1 ? 'FIRST-1111' : 'SECOND-2222',
              verification_url: DEVICE_URL,
            };
          },
          pollVendorAccountDeviceConnect: pollSteps(rejection(), { connected: true }),
        });
        await startDevice();
        await advance(DEVICE_POLL_INTERVAL_MS);
        expect(screen.queryByText('FIRST-1111')).not.toBeInTheDocument();

        await startDevice();
        expect(screen.getByText('SECOND-2222')).toBeInTheDocument();
        expect(fakeApi.beginVendorAccountDeviceConnect).toHaveBeenCalledTimes(2);

        await advance(DEVICE_POLL_INTERVAL_MS);
        expect(screen.getByText(t.vendorConnectStatusConnected)).toBeInTheDocument();
      });

      it('gives up after the timeout, says so, and lets the user start again', async () => {
        const { fakeApi } = await openOpenAIDetail();
        await startDevice();
        const polls = () => fakeApi.pollVendorAccountDeviceConnect.mock.calls.length;

        await advance(DEVICE_POLL_TIMEOUT_MS - DEVICE_POLL_INTERVAL_MS);
        expect(screen.getByText(DEVICE_CODE)).toBeInTheDocument();
        expect(screen.queryByText(t.vendorConnectDeviceTimedOut)).not.toBeInTheDocument();

        await advance(DEVICE_POLL_INTERVAL_MS);
        expect(polls()).toBe(DEVICE_POLL_TIMEOUT_MS / DEVICE_POLL_INTERVAL_MS);
        expect(screen.getByText(t.vendorConnectDeviceTimedOut)).toBeInTheDocument();
        expect(screen.queryByText(DEVICE_CODE)).not.toBeInTheDocument();
        expect(
          screen.getByRole('button', { name: t.vendorConnectDeviceStartAction }),
        ).toBeEnabled();

        // The loop is over.
        await advance(DEVICE_POLL_INTERVAL_MS * 10);
        expect(polls()).toBe(DEVICE_POLL_TIMEOUT_MS / DEVICE_POLL_INTERVAL_MS);

        // Starting again clears the notice and polls anew.
        await startDevice();
        expect(screen.queryByText(t.vendorConnectDeviceTimedOut)).not.toBeInTheDocument();
        expect(screen.getByText(DEVICE_CODE)).toBeInTheDocument();
        await advance(DEVICE_POLL_INTERVAL_MS);
        expect(polls()).toBe(DEVICE_POLL_TIMEOUT_MS / DEVICE_POLL_INTERVAL_MS + 1);
      });

      it('honours an approval that lands on the very last poll before the timeout', async () => {
        const last = DEVICE_POLL_TIMEOUT_MS / DEVICE_POLL_INTERVAL_MS;
        let calls = 0;
        await openOpenAIDetail({
          pollVendorAccountDeviceConnect: async () => {
            calls += 1;
            return { connected: calls === last };
          },
        });
        await startDevice();

        await advance(DEVICE_POLL_TIMEOUT_MS);

        expect(calls).toBe(last);
        expect(screen.queryByText(t.vendorConnectDeviceTimedOut)).not.toBeInTheDocument();
        expect(screen.getByText(t.vendorConnectStatusConnected)).toBeInTheDocument();
      });

      it('never overlaps polls: the next one is scheduled only after the previous answered', async () => {
        let resolvePoll: (value: { connected: boolean }) => void = () => undefined;
        const { fakeApi } = await openOpenAIDetail({
          pollVendorAccountDeviceConnect: () =>
            new Promise((resolve) => {
              resolvePoll = resolve;
            }),
        });
        await startDevice();
        const polls = () => fakeApi.pollVendorAccountDeviceConnect.mock.calls.length;

        await advance(DEVICE_POLL_INTERVAL_MS);
        expect(polls()).toBe(1);
        // The poll is slow: several intervals pass without a second call.
        await advance(DEVICE_POLL_INTERVAL_MS * 4);
        expect(polls()).toBe(1);

        await act(async () => {
          resolvePoll({ connected: false });
        });
        await advance(DEVICE_POLL_INTERVAL_MS);
        expect(polls()).toBe(2);
      });

      it('stops polling when the user cancels, and a late answer changes nothing', async () => {
        let resolvePoll: (value: { connected: boolean }) => void = () => undefined;
        const { fakeApi } = await openOpenAIDetail({
          pollVendorAccountDeviceConnect: () =>
            new Promise((resolve) => {
              resolvePoll = resolve;
            }),
        });
        await startDevice();
        await advance(DEVICE_POLL_INTERVAL_MS);
        expect(fakeApi.pollVendorAccountDeviceConnect).toHaveBeenCalledTimes(1);

        fireEvent.click(screen.getByRole('button', { name: t.cancel }));
        expect(screen.queryByText(DEVICE_CODE)).not.toBeInTheDocument();
        expect(
          screen.getByRole('button', { name: t.vendorConnectDeviceStartAction }),
        ).toBeEnabled();

        // The in-flight poll answers "connected" after the cancel: it is dropped.
        await act(async () => {
          resolvePoll({ connected: true });
        });
        await advance(DEVICE_POLL_INTERVAL_MS * 10);
        expect(fakeApi.pollVendorAccountDeviceConnect).toHaveBeenCalledTimes(1);
        expect(fakeApi.vendorAccount).not.toHaveBeenCalled();
        expect(screen.getByText(t.vendorConnectStatusNotConnected)).toBeInTheDocument();
      });

      it('starts over while waiting: a new begin replaces the code and the old loop is dropped', async () => {
        let begins = 0;
        const { fakeApi } = await openOpenAIDetail({
          beginVendorAccountDeviceConnect: async () => {
            begins += 1;
            return { user_code: `CODE-${begins}`, verification_url: DEVICE_URL };
          },
        });
        await startDevice();
        await advance(DEVICE_POLL_INTERVAL_MS * 2);
        expect(fakeApi.pollVendorAccountDeviceConnect).toHaveBeenCalledTimes(2);

        fireEvent.click(screen.getByRole('button', { name: t.vendorConnectBeginAgainAction }));
        await advance(0);
        expect(screen.getByText('CODE-2')).toBeInTheDocument();
        expect(screen.queryByText('CODE-1')).not.toBeInTheDocument();

        // One loop only: exactly one poll per interval after the restart.
        await advance(DEVICE_POLL_INTERVAL_MS * 3);
        expect(fakeApi.pollVendorAccountDeviceConnect).toHaveBeenCalledTimes(5);
      });

      it('leaves no timer behind when the user leaves the detail view', async () => {
        const { fakeApi } = await openOpenAIDetail();
        await startDevice();
        await advance(DEVICE_POLL_INTERVAL_MS);
        expect(fakeApi.pollVendorAccountDeviceConnect).toHaveBeenCalledTimes(1);

        fireEvent.click(screen.getByRole('button', { name: t.providers }));
        await advance(0);
        expect(screen.queryByText(DEVICE_CODE)).not.toBeInTheDocument();
        expect(vi.getTimerCount()).toBe(0);

        await advance(DEVICE_POLL_INTERVAL_MS * 10);
        expect(fakeApi.pollVendorAccountDeviceConnect).toHaveBeenCalledTimes(1);
      });

      it('leaves no timer behind when the whole view unmounts', async () => {
        const { fakeApi, unmount } = await openOpenAIDetail();
        await startDevice();
        await advance(DEVICE_POLL_INTERVAL_MS);

        unmount();
        expect(vi.getTimerCount()).toBe(0);
        await advance(DEVICE_POLL_INTERVAL_MS * 10);
        expect(fakeApi.pollVendorAccountDeviceConnect).toHaveBeenCalledTimes(1);
      });

      it('stops waiting when another method connects the account in the meantime', async () => {
        const { fakeApi } = await openOpenAIDetail();
        await startDevice();
        await advance(DEVICE_POLL_INTERVAL_MS);
        expect(fakeApi.pollVendorAccountDeviceConnect).toHaveBeenCalledTimes(1);

        fireEvent.change(screen.getByLabelText(t.vendorConnectAccessTokenLabel), {
          target: { value: 'at-secret-access' },
        });
        fireEvent.click(screen.getByRole('button', { name: t.vendorConnectImportAction }));
        await advance(0);

        expect(screen.getByText(t.vendorConnectStatusConnected)).toBeInTheDocument();
        expect(screen.queryByText(DEVICE_CODE)).not.toBeInTheDocument();
        await advance(DEVICE_POLL_INTERVAL_MS * 10);
        expect(fakeApi.pollVendorAccountDeviceConnect).toHaveBeenCalledTimes(1);
      });

      it('shows a refused begin as a localized toast and starts no poll', async () => {
        const { fakeApi } = await openOpenAIDetail({
          beginVendorAccountDeviceConnect: async () => {
            throw new PortalApiError(400, 'vendor_account.device_not_supported', 'raw server text');
          },
        });
        await startDevice();

        expect(
          screen.getByText(
            `vendor_account.device_not_supported: ${t.errorVendorAccountDeviceNotSupported}`,
          ),
        ).toBeInTheDocument();
        expect(screen.queryByText(t.vendorConnectDeviceWaiting)).not.toBeInTheDocument();
        expect(
          screen.getByRole('button', { name: t.vendorConnectDeviceStartAction }),
        ).toBeEnabled();
        await advance(DEVICE_POLL_INTERVAL_MS * 5);
        expect(fakeApi.pollVendorAccountDeviceConnect).not.toHaveBeenCalled();
      });

      it('never offers to open a verification URL that is not a web address', async () => {
        const open = vi.spyOn(window, 'open').mockReturnValue(null);
        const { fakeApi } = await openOpenAIDetail({
          beginVendorAccountDeviceConnect: async () => ({
            user_code: DEVICE_CODE,
            verification_url: 'javascript:alert(1)',
          }),
        });
        await startDevice();

        expect(screen.getByText(t.errorRequestFailed)).toBeInTheDocument();
        expect(screen.queryByText(DEVICE_CODE)).not.toBeInTheDocument();
        expect(
          screen.queryByRole('button', { name: t.vendorConnectDeviceOpenAction }),
        ).not.toBeInTheDocument();
        expect(open).not.toHaveBeenCalled();
        await advance(DEVICE_POLL_INTERVAL_MS * 5);
        expect(fakeApi.pollVendorAccountDeviceConnect).not.toHaveBeenCalled();
      });
    });
  });

  describe(`VendorAccountsView test connection [${locale}]`, () => {
    async function openDetail(name = 'Work OpenAI') {
      const row = (await screen.findByText(name)).closest('tr')!;
      fireEvent.click(within(row).getByRole('button', { name: t.modelDetailsAction }));
      await screen.findByText(t.vendorAccountSettingsTitle);
    }

    const testButton = () => screen.getByRole('button', { name: t.vendorCheckAction });
    const verdict = () => screen.getByRole('status');

    it('offers the test button with a note that only the credentials are checked, not a model', async () => {
      const { fakeApi } = renderView();
      await openDetail();

      expect(testButton()).toBeEnabled();
      expect(screen.getByText(t.vendorCheckIntro)).toBeInTheDocument();
      // Nothing is sent, and no verdict is shown, until the user asks.
      expect(fakeApi.testConnection).not.toHaveBeenCalled();
      expect(screen.queryByRole('status')).not.toBeInTheDocument();
    });

    it('is offered on a subscription that is not connected too (the verdict then says why it cannot be checked)', async () => {
      renderView({ accounts: [makeVendorAccount(SUBSCRIPTION)] });
      await openDetail('Team Claude Max');

      expect(testButton()).toBeEnabled();
    });

    it('is not offered on the list or the create form', async () => {
      renderView();
      await screen.findByText('Work OpenAI');
      expect(screen.queryByRole('button', { name: t.vendorCheckAction })).not.toBeInTheDocument();

      fireEvent.click(screen.getByRole('button', { name: t.vendorAccountCreate }));
      await screen.findByLabelText(t.vendorAccountNameLabel);
      expect(screen.queryByRole('button', { name: t.vendorCheckAction })).not.toBeInTheDocument();
    });

    it('checks the open account by id and shows a valid verdict as success', async () => {
      const { fakeApi } = renderView();
      await openDetail();

      fireEvent.click(testButton());

      expect(await screen.findByText(t.vendorCheckValid)).toBeInTheDocument();
      expect(fakeApi.testConnection).toHaveBeenCalledTimes(1);
      expect(fakeApi.testConnection).toHaveBeenCalledWith('va_1');
      expect(verdict()).toHaveClass('MuiAlert-colorSuccess');
      expect(within(verdict()).getByText(t.vendorCheckValid)).toBeInTheDocument();
    });

    it('shows an invalid verdict as an error', async () => {
      renderView({
        testConnection: async () =>
          makeCheck({ status: 'invalid', detail: 'the vendor rejected the credential (401)' }),
      });
      await openDetail();

      fireEvent.click(testButton());

      expect(await screen.findByText(t.vendorCheckInvalid)).toBeInTheDocument();
      expect(verdict()).toHaveClass('MuiAlert-colorError');
    });

    it('shows an unverifiable verdict neutrally: neither success nor error', async () => {
      renderView({
        testConnection: async () =>
          makeCheck({ status: 'unverifiable', detail: 'the vendor could not be reached' }),
      });
      await openDetail();

      fireEvent.click(testButton());

      expect(await screen.findByText(t.vendorCheckUnverifiable)).toBeInTheDocument();
      expect(verdict()).toHaveClass('MuiAlert-colorInfo');
      expect(verdict()).not.toHaveClass('MuiAlert-colorSuccess');
      expect(verdict()).not.toHaveClass('MuiAlert-colorError');
    });

    it('words the three verdicts differently, so none reads as another', () => {
      const texts = [t.vendorCheckValid, t.vendorCheckInvalid, t.vendorCheckUnverifiable];
      expect(new Set(texts).size).toBe(3);
    });

    it('leads with the localized verdict and keeps the English detail as secondary technical text', async () => {
      const detail = 'the vendor rejected the credential (invalid_api_key)';
      renderView({ testConnection: async () => makeCheck({ status: 'invalid', detail }) });
      await openDetail();

      fireEvent.click(testButton());

      await screen.findByText(t.vendorCheckInvalid);
      // The detail is labelled as technical, never the verdict's headline.
      const secondary = within(verdict()).getByText(t.vendorCheckDetail(detail));
      expect(secondary).toBeInTheDocument();
      expect(screen.queryByText(detail, { exact: true })).not.toBeInTheDocument();
      // The localized headline comes first in the verdict.
      expect(verdict().textContent?.indexOf(t.vendorCheckInvalid)).toBeLessThan(
        verdict().textContent?.indexOf(detail) ?? -1,
      );
    });

    it('shows no technical line when the backend sent no detail', async () => {
      renderView({ testConnection: async () => makeCheck({ detail: '' }) });
      await openDetail();

      fireEvent.click(testButton());

      await screen.findByText(t.vendorCheckValid);
      expect(verdict().textContent).toBe(t.vendorCheckValid);
    });

    it('disables the button while the check runs, sends it once, and re-enables it with the verdict', async () => {
      const pending = deferred<VendorConnectionCheck>();
      const { fakeApi } = renderView({ testConnection: () => pending.promise });
      await openDetail();

      fireEvent.click(testButton());

      await waitFor(() => expect(testButton()).toBeDisabled());
      fireEvent.click(testButton());
      expect(fakeApi.testConnection).toHaveBeenCalledTimes(1);
      expect(screen.queryByRole('status')).not.toBeInTheDocument();

      await act(async () => pending.resolve(makeCheck()));

      expect(await screen.findByText(t.vendorCheckValid)).toBeInTheDocument();
      expect(testButton()).toBeEnabled();
    });

    it('hides the previous verdict while it checks again, then shows the new one', async () => {
      const second = deferred<VendorConnectionCheck>();
      const testConnection = vi
        .fn<PortalApi['testConnection']>()
        .mockResolvedValueOnce(makeCheck({ status: 'valid' }))
        .mockReturnValueOnce(second.promise);
      renderView({ testConnection });
      await openDetail();

      fireEvent.click(testButton());
      await screen.findByText(t.vendorCheckValid);

      fireEvent.click(testButton());
      await waitFor(() => expect(testButton()).toBeDisabled());
      // A stale "valid" must not stay on screen next to a check that is running.
      expect(screen.queryByText(t.vendorCheckValid)).not.toBeInTheDocument();

      await act(async () => second.resolve(makeCheck({ status: 'invalid' })));
      expect(await screen.findByText(t.vendorCheckInvalid)).toBeInTheDocument();
      expect(screen.queryByText(t.vendorCheckValid)).not.toBeInTheDocument();
    });

    it('shows a thrown error as the localized toast, not as a verdict, and re-enables the button', async () => {
      renderView({
        testConnection: async () => {
          throw new PortalApiError(500, 'vendor_account.check_failed', 'raw server text');
        },
      });
      await openDetail();

      fireEvent.click(testButton());

      expect(
        await screen.findByText(`vendor_account.check_failed: ${t.errorVendorAccountCheckFailed}`),
      ).toBeInTheDocument();
      expect(screen.queryByRole('status')).not.toBeInTheDocument();
      expect(screen.queryByText(t.vendorCheckValid)).not.toBeInTheDocument();
      expect(screen.queryByText(t.vendorCheckInvalid)).not.toBeInTheDocument();
      expect(screen.queryByText(t.vendorCheckUnverifiable)).not.toBeInTheDocument();
      expect(testButton()).toBeEnabled();
    });

    it('shows an unreadable stored credential as a localized toast about reading, not storing', async () => {
      renderView({
        testConnection: async () => {
          throw new PortalApiError(409, 'vendor_account.credential_unreadable', 'raw server text');
        },
      });
      await openDetail();

      fireEvent.click(testButton());

      expect(
        await screen.findByText(
          `vendor_account.credential_unreadable: ${t.errorVendorAccountCredentialUnreadable}`,
        ),
      ).toBeInTheDocument();
      expect(t.errorVendorAccountCredentialUnreadable).not.toBe(
        t.errorVendorAccountApiKeyKeyRequired,
      );
      expect(screen.queryByText(t.vendorCheckValid)).not.toBeInTheDocument();
      expect(screen.queryByText(t.vendorCheckInvalid)).not.toBeInTheDocument();
      expect(testButton()).toBeEnabled();
    });

    it('clears an earlier verdict when the next check throws', async () => {
      const testConnection = vi
        .fn<PortalApi['testConnection']>()
        .mockResolvedValueOnce(makeCheck())
        .mockRejectedValueOnce(new PortalApiError(500, 'vendor_account.check_failed', 'raw'));
      renderView({ testConnection });
      await openDetail();

      fireEvent.click(testButton());
      await screen.findByText(t.vendorCheckValid);
      fireEvent.click(testButton());

      await screen.findByText(`vendor_account.check_failed: ${t.errorVendorAccountCheckFailed}`);
      expect(screen.queryByText(t.vendorCheckValid)).not.toBeInTheDocument();
    });

    it("does not show one account's verdict on another account", async () => {
      renderView({
        accounts: [
          makeVendorAccount(),
          makeVendorAccount({ id: 'va_other', name: 'Other OpenAI' }),
        ],
      });
      await openDetail();
      fireEvent.click(testButton());
      await screen.findByText(t.vendorCheckValid);

      fireEvent.click(screen.getByRole('button', { name: t.providers }));
      await openDetail('Other OpenAI');

      expect(screen.queryByRole('status')).not.toBeInTheDocument();
      expect(testButton()).toBeEnabled();
    });

    it('drops a verdict once the account was saved, because the credential may have changed', async () => {
      renderView({
        updateVendorAccount: async (id) =>
          makeVendorAccount({ id, updated_at: '2026-10-08T11:00:00Z' }),
      });
      await openDetail();
      fireEvent.click(testButton());
      await screen.findByText(t.vendorCheckValid);

      fireEvent.change(screen.getByLabelText(t.vendorAccountApiKeyLabel), {
        target: { value: 'sk-rotated' },
      });
      fireEvent.click(screen.getByRole('button', { name: t.save }));

      await screen.findByText(t.save, { selector: '[role="alert"] *' });
      expect(screen.queryByRole('status')).not.toBeInTheDocument();
      expect(screen.queryByText(t.vendorCheckValid)).not.toBeInTheDocument();
    });

    it('ignores a result that arrives after the user left the account (no verdict, no toast)', async () => {
      const pending = deferred<VendorConnectionCheck>();
      const { fakeApi } = renderView({ testConnection: () => pending.promise });
      await openDetail();
      fireEvent.click(testButton());
      await waitFor(() => expect(fakeApi.testConnection).toHaveBeenCalledTimes(1));

      fireEvent.click(screen.getByRole('button', { name: t.providers }));
      await screen.findByRole('button', { name: t.vendorAccountCreate });
      await act(async () =>
        pending.reject(new PortalApiError(500, 'vendor_account.check_failed', 'raw')),
      );

      expect(screen.queryByText(/vendor_account\.check_failed/)).not.toBeInTheDocument();
      // Back on the same account: it has no verdict from the abandoned check.
      await openDetail();
      expect(screen.queryByRole('status')).not.toBeInTheDocument();
      expect(testButton()).toBeEnabled();
    });
  });

  describe(`VendorAccountsView usage & limits [${locale}]`, () => {
    // The usage snapshot rides on the single-account GET only: the list rows
    // carry none, so the detail view reads it when it opens.
    const withUsage = (usage?: VendorAccountUsage) => async (id: string) =>
      makeVendorAccount({ ...SUBSCRIPTION, id, subscription_connected: true, usage });

    async function openDetail() {
      fireEvent.click(await screen.findByRole('button', { name: t.modelDetailsAction }));
      await screen.findByText(t.vendorAccountSettingsTitle);
    }

    it('shows both windows with their reset countdown and the credit balance for a connected subscription', async () => {
      const { fakeApi } = renderView({
        accounts: [makeVendorAccount({ ...SUBSCRIPTION, subscription_connected: true })],
        vendorAccount: withUsage(makeUsage({ credit_balance: '12.34' })),
      });
      await openDetail();

      expect(await screen.findByText(t.vendorUsageTitle)).toBeInTheDocument();
      expect(fakeApi.vendorAccount).toHaveBeenCalledWith('va_sub');
      expect(screen.getByRole('progressbar', { name: t.vendorUsageFiveHour })).toHaveAttribute(
        'aria-valuenow',
        '42',
      );
      expect(screen.getByRole('progressbar', { name: t.vendorUsageWeekly })).toHaveAttribute(
        'aria-valuenow',
        '7',
      );
      expect(screen.getByText(t.vendorUsageResetsIn('2 h 14 min'))).toBeInTheDocument();
      expect(screen.getByText(t.vendorUsageResetsIn('3 d 4 h'))).toBeInTheDocument();
      expect(screen.getByText('12.34')).toBeInTheDocument();
    });

    it('draws no row, and no placeholder, for a window the vendor does not report', async () => {
      renderView({
        accounts: [makeVendorAccount({ ...SUBSCRIPTION, subscription_connected: true })],
        vendorAccount: withUsage(makeUsage({ weekly_pct: -1, weekly_reset_at: null })),
      });
      await openDetail();

      await screen.findByRole('progressbar', { name: t.vendorUsageFiveHour });
      expect(screen.queryByText(t.vendorUsageWeekly)).not.toBeInTheDocument();
      expect(screen.queryByText(noData)).not.toBeInTheDocument();
      expect(
        screen.queryByRole('progressbar', { name: t.vendorUsageWeekly }),
      ).not.toBeInTheDocument();
    });

    it('keeps the frame with an empty-state line for an account the gateway has no snapshot for', async () => {
      const { fakeApi } = renderView({
        accounts: [makeVendorAccount({ ...SUBSCRIPTION, subscription_connected: true })],
        vendorAccount: withUsage(undefined),
      });
      await openDetail();

      await waitFor(() => expect(fakeApi.vendorAccount).toHaveBeenCalledWith('va_sub'));
      expect(await screen.findByText(t.vendorUsageEmpty)).toBeInTheDocument();
      expect(screen.getByRole('region', { name: t.vendorUsageTitle })).toBeInTheDocument();
      expect(screen.queryByRole('progressbar')).not.toBeInTheDocument();
    });

    it('keeps the frame with an empty-state line for a snapshot that knows no window, balance, spend or credit status yet', async () => {
      const { fakeApi } = renderView({
        accounts: [makeVendorAccount({ ...SUBSCRIPTION, subscription_connected: true })],
        vendorAccount: withUsage(
          makeUsage({
            five_hour_pct: -1,
            five_hour_reset_at: null,
            weekly_pct: -1,
            weekly_reset_at: null,
            credit_balance: '',
            spend_unit: '',
            spend_limit: '',
            spend_used: '',
            spend_remaining: '',
            spend_used_pct: -1,
            spend_reset_at: null,
            credit_status: '',
          }),
        ),
      });
      await openDetail();

      await waitFor(() => expect(fakeApi.vendorAccount).toHaveBeenCalledWith('va_sub'));
      expect(await screen.findByText(t.vendorUsageEmpty)).toBeInTheDocument();
      expect(screen.getByRole('region', { name: t.vendorUsageTitle })).toBeInTheDocument();
    });

    it('shows ONLY the credit row for a Business snapshot, and no empty shell for a bare has_credits flag', async () => {
      renderView({
        accounts: [makeVendorAccount({ ...SUBSCRIPTION, subscription_connected: true })],
        vendorAccount: withUsage(
          makeUsage({
            five_hour_pct: -1,
            five_hour_reset_at: null,
            weekly_pct: -1,
            weekly_reset_at: null,
            credit_status: 'has_credits',
          }),
        ),
      });
      await openDetail();

      expect(await screen.findByText(t.vendorUsageEmpty)).toBeInTheDocument();
      expect(screen.queryByText(t.vendorUsageFiveHour)).not.toBeInTheDocument();
      expect(screen.queryByText(t.vendorUsageWeekly)).not.toBeInTheDocument();
      expect(screen.queryByText(t.vendorUsageSpendLabel)).not.toBeInTheDocument();
    });

    it('shows the panel with the spend-control credits for a Business snapshot that knows no window', async () => {
      renderView({
        accounts: [makeVendorAccount({ ...SUBSCRIPTION, subscription_connected: true })],
        vendorAccount: withUsage(
          makeUsage({
            five_hour_pct: -1,
            five_hour_reset_at: null,
            weekly_pct: -1,
            weekly_reset_at: null,
            spend_unit: 'credit',
            spend_limit: '6000',
            spend_used: '42.5',
            spend_remaining: '5957.5',
            spend_used_pct: 1,
            spend_reset_at: new Date(Date.now() + 6 * 24 * 3_600_000 + 30_000).toISOString(),
            credit_status: 'has_credits',
          }),
        ),
      });
      await openDetail();

      expect(await screen.findByText(t.vendorUsageTitle)).toBeInTheDocument();
      expect(screen.getByRole('progressbar', { name: t.vendorUsageSpendLabel })).toHaveAttribute(
        'aria-valuenow',
        '1',
      );
      expect(
        screen.getByText(
          t.vendorUsageSpendLine(t.vendorUsageSpendNumber(42.5) + ' / 6000 Credits', 1),
        ),
      ).toBeInTheDocument();
      expect(screen.getByText(t.vendorUsageResetsIn('6 d'))).toBeInTheDocument();
    });

    it('is also available for an api-key account that has a snapshot', async () => {
      renderView({
        vendorAccount: async (id: string) => makeVendorAccount({ id, usage: makeUsage() }),
      });
      await openDetail();

      expect(await screen.findByText(t.vendorUsageTitle)).toBeInTheDocument();
      expect(screen.getByRole('progressbar', { name: t.vendorUsageFiveHour })).toBeInTheDocument();
    });

    it('does not read a snapshot for a subscription that was never connected', async () => {
      const { fakeApi } = renderView({
        accounts: [makeVendorAccount(SUBSCRIPTION)],
        vendorAccount: withUsage(makeUsage()),
      });
      await openDetail();

      expect(fakeApi.vendorAccount).not.toHaveBeenCalled();
      expect(screen.queryByText(t.vendorUsageTitle)).not.toBeInTheDocument();
    });

    it('shows no rows and raises no error toast when the snapshot cannot be read', async () => {
      renderView({
        accounts: [makeVendorAccount({ ...SUBSCRIPTION, subscription_connected: true })],
        vendorAccount: async () => {
          throw new PortalApiError(500, 'vendor_account.get_failed', 'raw server text');
        },
      });
      await openDetail();

      // The settings panel is fully usable; the optional usage panel is just its
      // frame, with its empty-state line, and says nothing about the failed read.
      expect(await screen.findByText(t.vendorUsageEmpty)).toBeInTheDocument();
      expect(screen.queryByRole('progressbar')).not.toBeInTheDocument();
      expect(screen.queryByRole('alert')).not.toBeInTheDocument();
      expect(screen.getByLabelText(t.vendorAccountNameLabel)).toBeInTheDocument();
    });

    it('keeps the panel after the settings are saved (the PATCH answer carries no snapshot)', async () => {
      const { fakeApi } = renderView({
        vendorAccount: async (id: string) => makeVendorAccount({ id, usage: makeUsage() }),
      });
      await openDetail();
      await screen.findByText(t.vendorUsageTitle);

      fireEvent.change(screen.getByLabelText(t.vendorAccountNameLabel), {
        target: { value: 'Renamed' },
      });
      fireEvent.click(screen.getByRole('button', { name: t.save }));
      await waitFor(() => expect(fakeApi.updateVendorAccount).toHaveBeenCalled());

      expect(await screen.findByText(t.save, { selector: '[role="alert"] *' })).toBeInTheDocument();
      expect(screen.getByText(t.vendorUsageTitle)).toBeInTheDocument();
      expect(screen.getByRole('progressbar', { name: t.vendorUsageFiveHour })).toBeInTheDocument();
    });

    describe('usage refresh button and on-view refresh', () => {
      const usageButton = () => screen.queryByRole('button', { name: t.vendorUsageRefreshAction });
      const oaiAccount = () => makeVendorAccount(OPENAI_SUBSCRIPTION);
      const oaiRead = (usage?: VendorAccountUsage) => async (id: string) =>
        makeVendorAccount({ ...OPENAI_SUBSCRIPTION, id, usage });
      // A GET whose five-hour window moves on with every read: 42 %, then 55 %.
      const movingWindow = () => {
        const pcts = [42, 55];
        let reads = 0;
        return async (id: string) =>
          makeVendorAccount({
            ...OPENAI_SUBSCRIPTION,
            id,
            usage: makeUsage({ five_hour_pct: pcts[Math.min(reads++, pcts.length - 1)] }),
          });
      };

      it('shows the frame and the button for a connected OpenAI subscription even without a snapshot', async () => {
        renderView({ accounts: [oaiAccount()], vendorAccount: oaiRead(undefined) });
        await openDetail();

        expect(await screen.findByText(t.vendorUsageEmpty)).toBeInTheDocument();
        const panel = screen.getByRole('region', { name: t.vendorUsageTitle });
        expect(
          within(panel).getByRole('button', { name: t.vendorUsageRefreshAction }),
        ).toBeEnabled();
        expect(screen.queryByRole('progressbar')).not.toBeInTheDocument();
      });

      it.each([
        ['an api-key account', makeVendorAccount({ id: 'va_key' }), 'va_key'],
        [
          'an OpenAI api-key account',
          makeVendorAccount({ id: 'va_key', vendor: 'openai', auth_type: 'api_key' }),
          'va_key',
        ],
        [
          'an Anthropic api-key account',
          makeVendorAccount({ id: 'va_key', vendor: 'anthropic', auth_type: 'api_key' }),
          'va_key',
        ],
        [
          'an x.ai api-key account',
          makeVendorAccount({ id: 'va_key', vendor: 'xai', auth_type: 'api_key' }),
          'va_key',
        ],
        [
          'a Google api-key account',
          makeVendorAccount({ id: 'va_key', vendor: 'google', auth_type: 'api_key' }),
          'va_key',
        ],
        [
          'an OpenAI-compatible api-key account',
          makeVendorAccount({ id: 'va_key', vendor: 'openai_compatible', auth_type: 'api_key' }),
          'va_key',
        ],
        [
          'an OpenRouter account whose api key is not set',
          makeVendorAccount({
            id: 'va_key',
            vendor: 'openrouter',
            auth_type: 'api_key',
            api_key_set: false,
          }),
          'va_key',
        ],
      ])('hides the button for %s, which has no active usage pull', async (_name, account) => {
        renderView({
          accounts: [account],
          vendorAccount: async (id: string) =>
            makeVendorAccount({ ...account, id, usage: makeUsage() }),
        });
        await openDetail();

        await screen.findByRole('progressbar', { name: t.vendorUsageFiveHour });
        expect(usageButton()).not.toBeInTheDocument();
      });

      it.each(['openrouter', 'kilo'] as const)(
        'shows the button for a %s api-key account, which the gateway can ask for its usage',
        async (vendor) => {
          const account = makeVendorAccount({
            id: 'va_key',
            vendor,
            auth_type: 'api_key',
            api_key_set: true,
          });
          renderView({
            accounts: [account],
            vendorAccount: async (id: string) =>
              makeVendorAccount({ ...account, id, usage: makeUsage() }),
          });
          await openDetail();

          await screen.findByRole('progressbar', { name: t.vendorUsageFiveHour });
          const panel = screen.getByRole('region', { name: t.vendorUsageTitle });
          expect(
            within(panel).getByRole('button', { name: t.vendorUsageRefreshAction }),
          ).toBeEnabled();
        },
      );

      it.each(['openrouter', 'kilo'] as const)(
        'forces the refresh when the button of a %s api-key account is clicked',
        async (vendor) => {
          const account = makeVendorAccount({
            id: 'va_key',
            vendor,
            auth_type: 'api_key',
            api_key_set: true,
          });
          const { fakeApi } = renderView({
            accounts: [account],
            vendorAccount: async (id: string) =>
              makeVendorAccount({ ...account, id, usage: makeUsage() }),
            refreshUsage: async (_id, opts) =>
              opts?.force ? makeUsageRefresh('ok') : makeUsageRefresh('fresh'),
          });
          await openDetail();
          await waitFor(() => expect(fakeApi.refreshUsage).toHaveBeenCalledTimes(1));

          fireEvent.click(usageButton()!);

          await waitFor(() => expect(fakeApi.refreshUsage).toHaveBeenCalledTimes(2));
          expect(fakeApi.refreshUsage.mock.calls[1]).toEqual(['va_key', { force: true }]);
          expect(await screen.findByText(t.vendorUsageRefreshed)).toBeInTheDocument();
        },
      );

      it('forces the refresh when the button is clicked and shows the figures it re-reads', async () => {
        const { fakeApi } = renderView({
          accounts: [oaiAccount()],
          vendorAccount: movingWindow(),
          refreshUsage: async (_id, opts) =>
            opts?.force ? makeUsageRefresh('ok') : makeUsageRefresh('fresh'),
        });
        await openDetail();
        expect(
          await screen.findByRole('progressbar', { name: t.vendorUsageFiveHour }),
        ).toHaveAttribute('aria-valuenow', '42');
        expect(fakeApi.vendorAccount).toHaveBeenCalledTimes(1);

        fireEvent.click(usageButton()!);

        await waitFor(() =>
          expect(screen.getByRole('progressbar', { name: t.vendorUsageFiveHour })).toHaveAttribute(
            'aria-valuenow',
            '55',
          ),
        );
        expect(fakeApi.refreshUsage).toHaveBeenLastCalledWith('va_oai_sub', { force: true });
        expect(fakeApi.vendorAccount).toHaveBeenCalledTimes(2);
        expect(fakeApi.vendorAccount).toHaveBeenLastCalledWith('va_oai_sub');
        // It is the usage refresh only: the models were not asked.
        expect(fakeApi.refreshModels).not.toHaveBeenCalled();
        expect(await screen.findByText(t.vendorUsageRefreshed)).toBeInTheDocument();
      });

      it('keeps showing the previous snapshot while the forced refresh and the re-read run', async () => {
        const pull = deferred<VendorAccountUsageRefresh>();
        const { fakeApi } = renderView({
          accounts: [oaiAccount()],
          vendorAccount: oaiRead(makeUsage({ credit_balance: '12.34' })),
          refreshUsage: async (_id, opts) =>
            opts?.force ? pull.promise : makeUsageRefresh('fresh'),
        });
        await openDetail();
        await screen.findByText('12.34');

        fireEvent.click(usageButton()!);

        await waitFor(() => expect(usageButton()).toBeDisabled());
        expect(screen.getByText('12.34')).toBeInTheDocument();
        await act(async () => pull.resolve(makeUsageRefresh('ok')));
        await waitFor(() => expect(usageButton()).toBeEnabled());
        expect(fakeApi.vendorAccount).toHaveBeenCalledTimes(2);
        expect(screen.getByText('12.34')).toBeInTheDocument();
      });

      it('shows an unverifiable answer as a gentle note by its status, and still reads the stored snapshot again', async () => {
        const { fakeApi } = renderView({
          accounts: [oaiAccount()],
          vendorAccount: oaiRead(makeUsage()),
          refreshUsage: async (_id, opts) =>
            opts?.force ? makeUsageRefresh('unverifiable') : makeUsageRefresh('fresh'),
        });
        await openDetail();
        await screen.findByRole('progressbar', { name: t.vendorUsageFiveHour });

        fireEvent.click(usageButton()!);

        const note = await screen.findByRole('status');
        expect(within(note).getByText(t.vendorUsageRefreshUnverifiable)).toBeInTheDocument();
        expect(within(note).getByText(t.vendorUsageRefreshUnchanged)).toBeInTheDocument();
        expect(screen.queryByText(/raw English detail/)).not.toBeInTheDocument();
        expect(screen.queryByRole('alert')).not.toBeInTheDocument();
        await waitFor(() => expect(fakeApi.vendorAccount).toHaveBeenCalledTimes(2));
        expect(
          screen.getByRole('progressbar', { name: t.vendorUsageFiveHour }),
        ).toBeInTheDocument();
      });

      it('toasts the localized error and does not read again when the forced refresh fails', async () => {
        const { fakeApi } = renderView({
          accounts: [oaiAccount()],
          vendorAccount: oaiRead(makeUsage({ credit_balance: '12.34' })),
          refreshUsage: async (_id, opts) => {
            if (!opts?.force) return makeUsageRefresh('fresh');
            throw new PortalApiError(
              500,
              'vendor_account.usage_refresh_failed',
              'vendor account request failed',
            );
          },
        });
        await openDetail();
        await screen.findByText('12.34');

        fireEvent.click(usageButton()!);

        expect(
          await screen.findByText(
            `vendor_account.usage_refresh_failed: ${t.errorVendorAccountUsageRefreshFailed}`,
          ),
        ).toBeInTheDocument();
        expect(fakeApi.vendorAccount).toHaveBeenCalledTimes(1);
        expect(screen.getByText('12.34')).toBeInTheDocument();
        expect(usageButton()).toBeEnabled();
      });

      it('does not hold the account-write flag: a running usage refresh leaves the models refresh and the save usable', async () => {
        const pull = deferred<VendorAccountUsageRefresh>();
        renderView({
          accounts: [oaiAccount()],
          vendorAccount: oaiRead(makeUsage()),
          refreshUsage: async (_id, opts) =>
            opts?.force ? pull.promise : makeUsageRefresh('fresh'),
        });
        await openDetail();
        await screen.findByRole('progressbar', { name: t.vendorUsageFiveHour });

        fireEvent.click(usageButton()!);
        await waitFor(() => expect(usageButton()).toBeDisabled());

        expect(screen.getByRole('button', { name: t.vendorModelsRefreshAction })).toBeEnabled();
        expect(screen.getByRole('button', { name: t.save })).toBeEnabled();
        await act(async () => pull.resolve(makeUsageRefresh('ok')));
      });

      it('fires ONE lazy refresh without force when the detail of an OpenAI subscription opens', async () => {
        const { fakeApi } = renderView({
          accounts: [oaiAccount()],
          vendorAccount: oaiRead(makeUsage()),
        });
        await openDetail();

        await waitFor(() => expect(fakeApi.refreshUsage).toHaveBeenCalledTimes(1));
        // Exactly the account id: no options, so no ?force=1 on the wire.
        expect(fakeApi.refreshUsage.mock.calls[0]).toEqual(['va_oai_sub']);
        await screen.findByRole('progressbar', { name: t.vendorUsageFiveHour });
        // It is not a poll: nothing fires it again.
        await new Promise((resolve) => setTimeout(resolve, 50));
        expect(fakeApi.refreshUsage).toHaveBeenCalledTimes(1);
      });

      it.each(['openrouter', 'kilo'] as const)(
        'fires ONE lazy refresh without force when the detail of a %s api-key account opens',
        async (vendor) => {
          const account = makeVendorAccount({
            id: 'va_key',
            vendor,
            auth_type: 'api_key',
            api_key_set: true,
          });
          const { fakeApi } = renderView({
            accounts: [account],
            vendorAccount: async (id: string) =>
              makeVendorAccount({ ...account, id, usage: makeUsage() }),
          });
          await openDetail();

          await waitFor(() => expect(fakeApi.refreshUsage).toHaveBeenCalledTimes(1));
          // Exactly the account id: no options, so no ?force=1 on the wire.
          expect(fakeApi.refreshUsage.mock.calls[0]).toEqual(['va_key']);
          await screen.findByRole('progressbar', { name: t.vendorUsageFiveHour });
          // It is not a poll: nothing fires it again.
          await new Promise((resolve) => setTimeout(resolve, 50));
          expect(fakeApi.refreshUsage).toHaveBeenCalledTimes(1);
        },
      );

      // A connected Anthropic subscription has the Claude OAuth usage pull (the backend's
      // hasActiveVendorUsagePull), so it gets the button and the one on-view refresh.
      it('shows the button and fires ONE lazy refresh for a connected Anthropic subscription', async () => {
        const account = makeVendorAccount({ ...SUBSCRIPTION, subscription_connected: true });
        const { fakeApi } = renderView({
          accounts: [account],
          vendorAccount: async (id: string) =>
            makeVendorAccount({ ...account, id, usage: makeUsage() }),
        });
        await openDetail();

        await screen.findByRole('progressbar', { name: t.vendorUsageFiveHour });
        const panel = screen.getByRole('region', { name: t.vendorUsageTitle });
        expect(
          within(panel).getByRole('button', { name: t.vendorUsageRefreshAction }),
        ).toBeEnabled();
        await waitFor(() => expect(fakeApi.refreshUsage).toHaveBeenCalledTimes(1));
        expect(fakeApi.refreshUsage.mock.calls[0]).toEqual(['va_sub']);
      });

      it('hides the button for an Anthropic subscription that was never connected', async () => {
        const { fakeApi } = renderView({ accounts: [makeVendorAccount(SUBSCRIPTION)] });
        await openDetail();

        await new Promise((resolve) => setTimeout(resolve, 50));
        expect(usageButton()).not.toBeInTheDocument();
        expect(fakeApi.refreshUsage).not.toHaveBeenCalled();
      });

      it.each([
        ['an OpenAI api-key account', makeVendorAccount({ id: 'va_key' })],
        [
          'an Anthropic api-key account',
          makeVendorAccount({ id: 'va_key', vendor: 'anthropic', auth_type: 'api_key' }),
        ],
        [
          'an OpenAI subscription that was never connected',
          makeVendorAccount({ ...OPENAI_SUBSCRIPTION, subscription_connected: false }),
        ],
        [
          'an x.ai api-key account',
          makeVendorAccount({ id: 'va_key', vendor: 'xai', auth_type: 'api_key' }),
        ],
        [
          'a Google api-key account',
          makeVendorAccount({ id: 'va_key', vendor: 'google', auth_type: 'api_key' }),
        ],
        [
          'an OpenAI-compatible api-key account',
          makeVendorAccount({ id: 'va_key', vendor: 'openai_compatible', auth_type: 'api_key' }),
        ],
        [
          'an OpenRouter account whose api key is not set',
          makeVendorAccount({
            id: 'va_key',
            vendor: 'openrouter',
            auth_type: 'api_key',
            api_key_set: false,
          }),
        ],
      ])('does not fire the lazy refresh for %s', async (_name, account) => {
        const { fakeApi } = renderView({
          accounts: [account],
          vendorAccount: async (id: string) =>
            makeVendorAccount({ ...account, id, usage: makeUsage() }),
        });
        await openDetail();

        if (account.subscription_connected || account.auth_type === 'api_key') {
          await screen.findByRole('progressbar', { name: t.vendorUsageFiveHour });
        }
        await new Promise((resolve) => setTimeout(resolve, 50));
        expect(fakeApi.refreshUsage).not.toHaveBeenCalled();
      });

      it('reads the snapshot again when the lazy refresh really pulled (ok)', async () => {
        const { fakeApi } = renderView({
          accounts: [oaiAccount()],
          vendorAccount: movingWindow(),
          refreshUsage: async () => makeUsageRefresh('ok'),
        });
        await openDetail();

        await waitFor(() =>
          expect(screen.getByRole('progressbar', { name: t.vendorUsageFiveHour })).toHaveAttribute(
            'aria-valuenow',
            '55',
          ),
        );
        expect(fakeApi.refreshUsage).toHaveBeenCalledTimes(1);
        expect(fakeApi.vendorAccount).toHaveBeenCalledTimes(2);
      });

      it.each(['fresh', 'unverifiable', 'unsupported'] as const)(
        'does not read again when the lazy refresh answers %s: nothing was stored',
        async (status) => {
          const { fakeApi } = renderView({
            accounts: [oaiAccount()],
            vendorAccount: oaiRead(makeUsage()),
            refreshUsage: async () => makeUsageRefresh(status),
          });
          await openDetail();

          await screen.findByRole('progressbar', { name: t.vendorUsageFiveHour });
          await waitFor(() => expect(fakeApi.refreshUsage).toHaveBeenCalledTimes(1));
          await new Promise((resolve) => setTimeout(resolve, 50));
          expect(fakeApi.vendorAccount).toHaveBeenCalledTimes(1);
          // The lazy call is silent: no outcome note and no toast.
          expect(screen.queryByRole('status')).not.toBeInTheDocument();
          expect(screen.queryByRole('alert')).not.toBeInTheDocument();
        },
      );

      it('keeps the stored snapshot, silently, when the lazy refresh fails', async () => {
        const { fakeApi } = renderView({
          accounts: [oaiAccount()],
          vendorAccount: oaiRead(makeUsage({ credit_balance: '12.34' })),
          refreshUsage: async () => {
            throw new PortalApiError(500, 'vendor_account.usage_refresh_failed', 'raw server text');
          },
        });
        await openDetail();

        await waitFor(() => expect(fakeApi.refreshUsage).toHaveBeenCalledTimes(1));
        expect(await screen.findByText('12.34')).toBeInTheDocument();
        await new Promise((resolve) => setTimeout(resolve, 50));
        expect(screen.getByText('12.34')).toBeInTheDocument();
        expect(screen.queryByRole('alert')).not.toBeInTheDocument();
        expect(fakeApi.vendorAccount).toHaveBeenCalledTimes(1);
      });

      it('shows the stored snapshot at once without waiting for the lazy refresh', async () => {
        const pull = deferred<VendorAccountUsageRefresh>();
        const { fakeApi } = renderView({
          accounts: [oaiAccount()],
          vendorAccount: oaiRead(makeUsage({ credit_balance: '12.34' })),
          refreshUsage: () => pull.promise,
        });
        await openDetail();

        // The vendor call is still in flight, and the stored figures are on screen.
        expect(await screen.findByText('12.34')).toBeInTheDocument();
        expect(fakeApi.refreshUsage).toHaveBeenCalledTimes(1);
        await act(async () => pull.resolve(makeUsageRefresh('fresh')));
      });

      it('does not fire the lazy refresh again after the models refresh or a forced refresh re-reads', async () => {
        const { fakeApi } = renderView({
          accounts: [oaiAccount()],
          vendorAccount: oaiRead(makeUsage()),
          refreshModels: async (id: string) => ({
            account: makeVendorAccount({ ...OPENAI_SUBSCRIPTION, id }),
            refresh: makeRefresh(),
          }),
          refreshUsage: async (_id, opts) =>
            opts?.force ? makeUsageRefresh('ok') : makeUsageRefresh('fresh'),
        });
        await openDetail();
        await screen.findByRole('progressbar', { name: t.vendorUsageFiveHour });
        await waitFor(() => expect(fakeApi.refreshUsage).toHaveBeenCalledTimes(1));

        fireEvent.click(screen.getByRole('button', { name: t.vendorModelsRefreshAction }));
        await waitFor(() => expect(fakeApi.vendorAccount).toHaveBeenCalledTimes(2));
        fireEvent.click(usageButton()!);
        await waitFor(() => expect(fakeApi.vendorAccount).toHaveBeenCalledTimes(3));

        // One lazy call (no force) plus the one forced click; the re-reads fired no more.
        expect(fakeApi.refreshUsage).toHaveBeenCalledTimes(2);
        expect(fakeApi.refreshUsage.mock.calls[0]).toEqual(['va_oai_sub']);
        expect(fakeApi.refreshUsage.mock.calls[1]).toEqual(['va_oai_sub', { force: true }]);
      });
    });

    describe('after a models refresh', () => {
      // The refresh also pulls the vendor's usage on the gateway, so the snapshot
      // behind the panel changes while the account (id, updated_at) does not.
      const refreshButton = () => screen.getByRole('button', { name: t.vendorModelsRefreshAction });
      const refreshAnswer =
        (refresh: Partial<VendorModelsRefresh> = {}) =>
        async (id: string) => ({
          account: makeVendorAccount({ ...SUBSCRIPTION, id, subscription_connected: true }),
          refresh: makeRefresh(refresh),
        });
      // A GET whose credit balance moves on with every read: 12.34, then 56.78.
      const balances = ['12.34', '56.78'];
      const readsWithMovingBalance = () => {
        let reads = 0;
        return async (id: string) =>
          makeVendorAccount({
            ...SUBSCRIPTION,
            id,
            subscription_connected: true,
            usage: makeUsage({ credit_balance: balances[Math.min(reads++, balances.length - 1)] }),
          });
      };

      it('reads the snapshot again and shows the freshly pulled credit balance', async () => {
        const { fakeApi } = renderView({
          accounts: [makeVendorAccount({ ...SUBSCRIPTION, subscription_connected: true })],
          vendorAccount: readsWithMovingBalance(),
          refreshModels: refreshAnswer(),
        });
        await openDetail();
        expect(await screen.findByText('12.34')).toBeInTheDocument();
        expect(fakeApi.vendorAccount).toHaveBeenCalledTimes(1);

        fireEvent.click(refreshButton());

        expect(await screen.findByText('56.78')).toBeInTheDocument();
        expect(screen.queryByText('12.34')).not.toBeInTheDocument();
        expect(fakeApi.refreshModels).toHaveBeenCalledTimes(1);
        expect(fakeApi.vendorAccount).toHaveBeenCalledTimes(2);
        expect(fakeApi.vendorAccount).toHaveBeenLastCalledWith('va_sub');
      });

      it('keeps showing the previous snapshot while the new one is read', async () => {
        const second = deferred<VendorAccount>();
        const first = makeVendorAccount({
          ...SUBSCRIPTION,
          subscription_connected: true,
          usage: makeUsage({ credit_balance: '12.34' }),
        });
        const vendorAccount = vi
          .fn<PortalApi['vendorAccount']>()
          .mockResolvedValueOnce(first)
          .mockReturnValueOnce(second.promise);
        const { fakeApi } = renderView({
          accounts: [makeVendorAccount({ ...SUBSCRIPTION, subscription_connected: true })],
          vendorAccount,
          refreshModels: refreshAnswer(),
        });
        await openDetail();
        await screen.findByText('12.34');

        fireEvent.click(refreshButton());
        await waitFor(() => expect(fakeApi.vendorAccount).toHaveBeenCalledTimes(2));

        // The re-read is in flight: the panel has not blinked out.
        expect(screen.getByText(t.vendorUsageTitle)).toBeInTheDocument();
        expect(screen.getByText('12.34')).toBeInTheDocument();

        await act(async () =>
          second.resolve({
            ...first,
            usage: makeUsage({ credit_balance: '56.78' }),
          }),
        );
        expect(await screen.findByText('56.78')).toBeInTheDocument();
      });

      it('also reads again when the vendor could not list models, since the usage pull is independent', async () => {
        const { fakeApi } = renderView({
          accounts: [makeVendorAccount({ ...SUBSCRIPTION, subscription_connected: true })],
          vendorAccount: readsWithMovingBalance(),
          refreshModels: refreshAnswer({
            status: 'unverifiable',
            discovered: 0,
            detail: 'the vendor could not be reached',
          }),
        });
        await openDetail();
        await screen.findByText('12.34');

        fireEvent.click(refreshButton());

        expect(await screen.findByText('56.78')).toBeInTheDocument();
        expect(fakeApi.vendorAccount).toHaveBeenCalledTimes(2);
      });

      it('does not read again when the refresh fails', async () => {
        const { fakeApi } = renderView({
          accounts: [makeVendorAccount({ ...SUBSCRIPTION, subscription_connected: true })],
          vendorAccount: readsWithMovingBalance(),
          refreshModels: async () => {
            throw new PortalApiError(
              500,
              'vendor_account.refresh_failed',
              'vendor account request failed',
            );
          },
        });
        await openDetail();
        await screen.findByText('12.34');

        fireEvent.click(refreshButton());
        await screen.findByText(
          `vendor_account.refresh_failed: ${t.errorVendorAccountRefreshFailed}`,
        );

        expect(fakeApi.refreshModels).toHaveBeenCalledTimes(1);
        expect(fakeApi.vendorAccount).toHaveBeenCalledTimes(1);
        expect(screen.getByText('12.34')).toBeInTheDocument();
      });
    });

    it('never asks for a snapshot on the list (it would be one read per row)', async () => {
      const { fakeApi } = renderView({
        accounts: [
          makeVendorAccount({ id: 'va_a' }),
          makeVendorAccount({ id: 'va_b', name: 'Second' }),
        ],
      });
      await screen.findByText('Second');

      expect(fakeApi.vendorAccount).not.toHaveBeenCalled();
    });
  });

  describe(`VendorAccountsView model prefix [${locale}]`, () => {
    async function openCreate() {
      fireEvent.click(await screen.findByRole('button', { name: t.vendorAccountCreate }));
      await screen.findByLabelText(t.vendorAccountApiKeyLabel);
    }

    async function openDetail() {
      fireEvent.click(await screen.findByRole('button', { name: t.modelDetailsAction }));
      await screen.findByText(t.vendorAccountSettingsTitle);
    }

    const prefixField = () => screen.getByLabelText(t.vendorAccountModelPrefixLabel);
    const saveButton = () => screen.getByRole('button', { name: t.save });

    // An update that answers like the backend: the account as stored, prefix included.
    const storingUpdate: PortalApi['updateVendorAccount'] = async (id, body) =>
      makeVendorAccount({
        id,
        name: body.name ?? 'Work OpenAI',
        model_prefix: body.model_prefix ?? '',
      });

    describe('create form', () => {
      it('offers an optional prefix field with a hint that shows the resulting model id', async () => {
        renderView({ accounts: [] });
        await openCreate();

        const field = prefixField();
        expect(field).toHaveValue('');
        expect(field).not.toBeRequired();
        expect(screen.getByText(t.vendorAccountModelPrefixNote)).toBeInTheDocument();
        expect(t.vendorAccountModelPrefixNote).toContain('chatgpt/gpt-6-luna');
      });

      it('omits the prefix from the create body when none is typed', async () => {
        const { fakeApi } = renderView({ accounts: [] });
        await openCreate();

        fireEvent.change(screen.getByLabelText(t.vendorAccountNameLabel), {
          target: { value: 'Work' },
        });
        fireEvent.change(screen.getByLabelText(t.vendorAccountApiKeyLabel), {
          target: { value: 'sk-test-123' },
        });
        fireEvent.click(screen.getByRole('button', { name: t.vendorAccountCreate }));

        await waitFor(() => expect(fakeApi.createVendorAccount).toHaveBeenCalledTimes(1));
        expect('model_prefix' in fakeApi.createVendorAccount.mock.calls[0][0]).toBe(false);
      });

      it('sends a typed prefix, trimmed, with an api_key account', async () => {
        const { fakeApi } = renderView({ accounts: [] });
        await openCreate();

        fireEvent.change(screen.getByLabelText(t.vendorAccountNameLabel), {
          target: { value: 'Work' },
        });
        fireEvent.change(prefixField(), { target: { value: '  chatgpt/ ' } });
        fireEvent.change(screen.getByLabelText(t.vendorAccountApiKeyLabel), {
          target: { value: 'sk-test-123' },
        });
        fireEvent.click(screen.getByRole('button', { name: t.vendorAccountCreate }));

        await waitFor(() => expect(fakeApi.createVendorAccount).toHaveBeenCalledTimes(1));
        expect(fakeApi.createVendorAccount).toHaveBeenCalledWith({
          vendor: 'openai',
          auth_type: 'api_key',
          name: 'Work',
          api_key: 'sk-test-123',
          model_prefix: 'chatgpt/',
          share_usage_with_members: true,
        });
      });

      it('sends the prefix with a subscription account too, and shows it on the detail it opens', async () => {
        const { fakeApi } = renderView({
          accounts: [],
          createVendorAccount: async (body) =>
            makeVendorAccount({
              ...SUBSCRIPTION,
              id: 'va_created',
              name: body.name,
              model_prefix: body.model_prefix ?? '',
            }),
        });
        await openCreate();

        fireEvent.mouseDown(screen.getByLabelText(t.vendorAccountAuthTypeLabel));
        fireEvent.click(await screen.findByRole('option', { name: t.vendorAuthSubscription }));
        fireEvent.change(screen.getByLabelText(t.vendorAccountNameLabel), {
          target: { value: 'Team' },
        });
        fireEvent.change(prefixField(), { target: { value: 'claude/' } });
        fireEvent.click(screen.getByRole('button', { name: t.vendorAccountCreate }));

        await waitFor(() => expect(fakeApi.createVendorAccount).toHaveBeenCalledTimes(1));
        expect(fakeApi.createVendorAccount).toHaveBeenCalledWith({
          vendor: 'openai',
          auth_type: 'subscription',
          name: 'Team',
          model_prefix: 'claude/',
          share_usage_with_members: true,
        });
        await screen.findByText(t.vendorAccountSettingsTitle);
        expect(prefixField()).toHaveValue('claude/');
      });

      it('does not carry a typed prefix into the next create form', async () => {
        renderView({ accounts: [] });
        await openCreate();
        fireEvent.change(prefixField(), { target: { value: 'chatgpt/' } });

        fireEvent.click(screen.getByRole('button', { name: t.cancel }));
        await openCreate();

        expect(prefixField()).toHaveValue('');
      });

      it.each([
        ['a space', 'chat gpt/'],
        ['a query character', 'chat?gpt'],
        ['a non-ASCII letter', 'chätgpt/'],
        ['a ".."', 'a..b'],
        ['more than 64 characters', 'x'.repeat(65)],
      ])('rejects a prefix with %s inline, without calling the API', async (_why, bad) => {
        const { fakeApi, container } = renderView({ accounts: [] });
        await openCreate();

        fireEvent.change(screen.getByLabelText(t.vendorAccountNameLabel), {
          target: { value: 'Work' },
        });
        fireEvent.change(screen.getByLabelText(t.vendorAccountApiKeyLabel), {
          target: { value: 'sk-test-123' },
        });
        fireEvent.change(prefixField(), { target: { value: bad } });

        // The hint turns into the reason, the field is flagged and Create is off.
        expect(screen.getByText(t.errorVendorAccountModelPrefixInvalid)).toBeInTheDocument();
        expect(screen.queryByText(t.vendorAccountModelPrefixNote)).not.toBeInTheDocument();
        expect(prefixField()).toHaveAttribute('aria-invalid', 'true');
        expect(screen.getByRole('button', { name: t.vendorAccountCreate })).toBeDisabled();

        // Not even a submit that bypasses the disabled button (Enter in a field).
        fireEvent.submit(container.querySelector('form')!);
        expect(fakeApi.createVendorAccount).not.toHaveBeenCalled();

        // Correcting it brings the form back.
        fireEvent.change(prefixField(), { target: { value: 'ok/' } });
        expect(screen.queryByText(t.errorVendorAccountModelPrefixInvalid)).not.toBeInTheDocument();
        expect(screen.getByRole('button', { name: t.vendorAccountCreate })).toBeEnabled();
      });

      it('accepts every character the backend allows', async () => {
        renderView({ accounts: [] });
        await openCreate();

        fireEvent.change(prefixField(), { target: { value: 'aZ09._~:/@+-' } });

        expect(screen.queryByText(t.errorVendorAccountModelPrefixInvalid)).not.toBeInTheDocument();
        expect(prefixField()).toHaveAttribute('aria-invalid', 'false');
      });

      it('shows a prefix the backend still refuses as the localized toast and stays on the form', async () => {
        renderView({
          accounts: [],
          createVendorAccount: async () => {
            throw new PortalApiError(
              400,
              'vendor_account.model_prefix_invalid',
              'model prefix must be at most 64 characters',
            );
          },
        });
        await openCreate();
        fireEvent.change(screen.getByLabelText(t.vendorAccountNameLabel), {
          target: { value: 'Work' },
        });
        fireEvent.change(screen.getByLabelText(t.vendorAccountApiKeyLabel), {
          target: { value: 'sk-test-123' },
        });
        fireEvent.change(prefixField(), { target: { value: 'chatgpt/' } });
        fireEvent.click(screen.getByRole('button', { name: t.vendorAccountCreate }));

        expect(
          await screen.findByText(
            `vendor_account.model_prefix_invalid: ${t.errorVendorAccountModelPrefixInvalid}`,
          ),
        ).toBeInTheDocument();
        expect(prefixField()).toHaveValue('chatgpt/');
      });
    });

    describe('detail view', () => {
      it('shows the stored prefix, and an empty field for an account without one', async () => {
        renderView({ accounts: [makeVendorAccount({ model_prefix: 'chatgpt/' })] });
        await openDetail();
        expect(prefixField()).toHaveValue('chatgpt/');
        expect(screen.getByText(t.vendorAccountModelPrefixNote)).toBeInTheDocument();

        cleanup();
        renderView();
        await openDetail();
        expect(prefixField()).toHaveValue('');
      });

      it('round-trips: sends the edited prefix trimmed, then shows what the backend stored', async () => {
        const { fakeApi } = renderView({
          accounts: [makeVendorAccount({ model_prefix: 'chatgpt/' })],
          updateVendorAccount: storingUpdate,
        });
        await openDetail();

        fireEvent.change(prefixField(), { target: { value: '  claude/ ' } });
        fireEvent.click(saveButton());

        await waitFor(() => expect(fakeApi.updateVendorAccount).toHaveBeenCalledTimes(1));
        expect(fakeApi.updateVendorAccount).toHaveBeenCalledWith('va_1', {
          name: 'Work OpenAI',
          status: 'active',
          model_prefix: 'claude/',
        });
        // The field now shows the stored value (trimmed), not the typed one.
        await waitFor(() => expect(prefixField()).toHaveValue('claude/'));
      });

      it('clears the prefix with the exact empty string', async () => {
        const { fakeApi } = renderView({
          accounts: [makeVendorAccount({ model_prefix: 'chatgpt/' })],
          updateVendorAccount: storingUpdate,
        });
        await openDetail();

        fireEvent.change(prefixField(), { target: { value: '' } });
        fireEvent.click(saveButton());

        await waitFor(() => expect(fakeApi.updateVendorAccount).toHaveBeenCalledTimes(1));
        expect(fakeApi.updateVendorAccount.mock.calls[0][1]).toMatchObject({ model_prefix: '' });
        await waitFor(() => expect(prefixField()).toHaveValue(''));
      });

      it('re-sends an unchanged prefix, so the backend can heal a failed earlier re-label', async () => {
        const { fakeApi } = renderView({
          accounts: [makeVendorAccount({ model_prefix: 'chatgpt/' })],
          updateVendorAccount: storingUpdate,
        });
        await openDetail();

        fireEvent.click(saveButton());

        await waitFor(() => expect(fakeApi.updateVendorAccount).toHaveBeenCalledTimes(1));
        expect(fakeApi.updateVendorAccount.mock.calls[0][1]).toMatchObject({
          model_prefix: 'chatgpt/',
        });
      });

      it('updates the shown models to the ones the backend re-labelled on save', async () => {
        renderView({
          accounts: [makeVendorAccount({ model_prefix: 'chatgpt/', models: PREFIXED_MODELS })],
          updateVendorAccount: async (id) =>
            makeVendorAccount({
              id,
              model_prefix: 'oai/',
              models: PREFIXED_MODELS.map((m) => ({
                ...m,
                gateway_model: `oai/${m.upstream_model}`,
              })),
            }),
        });
        await openDetail();
        const table = screen.getByRole('table', { name: t.vendorModelsListLabel });
        expect(within(table).getByText('chatgpt/gpt-6-luna')).toBeInTheDocument();

        fireEvent.change(prefixField(), { target: { value: 'oai/' } });
        fireEvent.click(saveButton());

        expect(await within(table).findByText('oai/gpt-6-luna')).toBeInTheDocument();
        expect(within(table).queryByText('chatgpt/gpt-6-luna')).not.toBeInTheDocument();
      });

      it.each([
        ['a space', 'chat gpt/'],
        ['a fragment character', 'chat#gpt'],
        ['a ".."', '../x'],
        ['more than 64 characters', 'x'.repeat(65)],
      ])('rejects a prefix with %s inline, without calling the API', async (_why, bad) => {
        const { fakeApi, container } = renderView();
        await openDetail();

        fireEvent.change(prefixField(), { target: { value: bad } });

        expect(screen.getByText(t.errorVendorAccountModelPrefixInvalid)).toBeInTheDocument();
        expect(prefixField()).toHaveAttribute('aria-invalid', 'true');
        expect(saveButton()).toBeDisabled();
        fireEvent.submit(container.querySelector('form')!);
        expect(fakeApi.updateVendorAccount).not.toHaveBeenCalled();

        fireEvent.change(prefixField(), { target: { value: 'ok/' } });
        expect(saveButton()).toBeEnabled();
      });

      describe('after a failed save', () => {
        // The account as the backend persisted it although the save errored: the
        // row is written BEFORE the models are re-labelled, so a failure in that
        // follow-on step leaves the new name, status and prefix stored.
        const persisted = makeVendorAccount({
          name: 'Renamed',
          model_prefix: 'new/',
          updated_at: '2026-10-08T11:00:00Z',
          models: [
            {
              gateway_model: 'new/gpt-6-luna',
              upstream_model: 'gpt-6-luna',
              api_flavor: 'openai_responses',
              display_name: 'GPT-6 Luna',
            },
          ],
        });

        function renderFailingSave(
          reread: (id: string) => Promise<VendorAccount>,
          error: PortalApiError,
        ) {
          const rendered = renderView({
            accounts: [makeVendorAccount({ models: PREFIXED_MODELS, model_prefix: 'chatgpt/' })],
            updateVendorAccount: async () => {
              throw error;
            },
            vendorAccount: reread,
          });
          return rendered;
        }

        async function typeAndSave(name: string, prefix: string) {
          await openDetail();
          // The usage panel reads the account once when the detail opens.
          await screen.findByText(t.vendorUsageEmpty);
          fireEvent.change(screen.getByLabelText(t.vendorAccountNameLabel), {
            target: { value: name },
          });
          fireEvent.change(prefixField(), { target: { value: prefix } });
          fireEvent.click(saveButton());
        }

        it('re-reads the account and shows what was truly persisted', async () => {
          let reads = 0;
          const { fakeApi } = renderFailingSave(
            async () => {
              reads += 1;
              // The first read is the usage panel's, on opening the detail.
              return reads === 1 ? makeVendorAccount() : persisted;
            },
            new PortalApiError(500, 'vendor_account.update_failed', 'relabel failed'),
          );

          await typeAndSave('Renamed', 'new/');

          // The failure itself is still told.
          expect(
            await screen.findByText('vendor_account.update_failed: relabel failed'),
          ).toBeInTheDocument();
          expect(fakeApi.vendorAccount).toHaveBeenLastCalledWith('va_1');
          // The prefix and name fields and the model list read the persisted row.
          const table = screen.getByRole('table', { name: t.vendorModelsListLabel });
          expect(await within(table).findByText('new/gpt-6-luna')).toBeInTheDocument();
          expect(prefixField()).toHaveValue('new/');
          expect(screen.getByLabelText(t.vendorAccountNameLabel)).toHaveValue('Renamed');
          // And the list behind it.
          fireEvent.click(screen.getByRole('button', { name: t.providers }));
          expect(await screen.findByText('Renamed')).toBeInTheDocument();
        });

        it('keeps what was typed when the row was not written, so it can be corrected', async () => {
          const { fakeApi } = renderFailingSave(
            // Unchanged: the same updated_at the account was opened with.
            async () => makeVendorAccount({ models: PREFIXED_MODELS, model_prefix: 'chatgpt/' }),
            new PortalApiError(400, 'vendor_account.model_prefix_invalid', 'raw server text'),
          );

          await typeAndSave('Draft', 'bad/');

          expect(
            await screen.findByText(
              `vendor_account.model_prefix_invalid: ${t.errorVendorAccountModelPrefixInvalid}`,
            ),
          ).toBeInTheDocument();
          await waitFor(() => expect(fakeApi.vendorAccount).toHaveBeenCalledTimes(2));
          expect(prefixField()).toHaveValue('bad/');
          expect(screen.getByLabelText(t.vendorAccountNameLabel)).toHaveValue('Draft');
          // The stored models are still the ones listed.
          expect(screen.getByText('chatgpt/gpt-6-luna')).toBeInTheDocument();
          expect(saveButton()).toBeEnabled();
        });

        it('leaves the form alone, with only the original error, when the re-read fails too', async () => {
          let reads = 0;
          const { fakeApi } = renderFailingSave(
            async () => {
              reads += 1;
              if (reads === 1) return makeVendorAccount();
              throw new PortalApiError(404, 'vendor_account.not_found', 'gone');
            },
            new PortalApiError(500, 'vendor_account.update_failed', 'relabel failed'),
          );

          await typeAndSave('Draft', 'new/');

          expect(
            await screen.findByText('vendor_account.update_failed: relabel failed'),
          ).toBeInTheDocument();
          await waitFor(() => expect(fakeApi.vendorAccount).toHaveBeenCalledTimes(2));
          await waitFor(() => expect(saveButton()).toBeEnabled());
          expect(screen.queryByText(/vendor_account\.not_found/)).not.toBeInTheDocument();
          expect(screen.getAllByRole('alert')).toHaveLength(1);
          expect(prefixField()).toHaveValue('new/');
          expect(screen.getByLabelText(t.vendorAccountNameLabel)).toHaveValue('Draft');
        });
      });
    });
  });

  describe(`VendorAccountsView models [${locale}]`, () => {
    async function openDetail(name = 'Work OpenAI') {
      const row = (await screen.findByText(name)).closest('tr')!;
      fireEvent.click(within(row).getByRole('button', { name: t.modelDetailsAction }));
      await screen.findByText(t.vendorAccountSettingsTitle);
    }

    const panel = () => screen.getByRole('region', { name: t.vendorModelsTitle });
    const refreshButton = () => screen.getByRole('button', { name: t.vendorModelsRefreshAction });
    const outcome = () => within(panel()).getByRole('status');

    // What the backend answers after it stored `models` for an account.
    const refreshed = (
      models: VendorAccountModel[],
      overrides: Partial<VendorAccount> = {},
      refresh: Partial<VendorModelsRefresh> = {},
    ) => ({
      account: makeVendorAccount({ model_prefix: 'chatgpt/', models, ...overrides }),
      refresh: makeRefresh({ discovered: models.length, ...refresh }),
    });

    describe('model list', () => {
      it('shows each model by its display name and its gateway-facing (prefixed) id', async () => {
        renderView({
          accounts: [makeVendorAccount({ model_prefix: 'chatgpt/', models: PREFIXED_MODELS })],
        });
        await openDetail();

        const table = screen.getByRole('table', { name: t.vendorModelsListLabel });
        const rows = within(table).getAllByRole('row');
        // Header plus one row per model.
        expect(rows).toHaveLength(3);
        expect(within(table).getByText(t.vendorModelsColName)).toBeInTheDocument();
        expect(within(table).getByText(t.vendorModelsColId)).toBeInTheDocument();
        const luna = within(table).getByText('GPT-6 Luna').closest('tr')!;
        expect(within(luna).getByText('chatgpt/gpt-6-luna')).toBeInTheDocument();
        // The vendor's own (unprefixed) id is not what clients request.
        expect(within(table).queryByText('gpt-6-luna')).not.toBeInTheDocument();
        // A model without a display name shows a dash beside its id.
        const sol = within(table).getByText('chatgpt/gpt-6-sol').closest('tr')!;
        expect(within(sol).getByText('—')).toBeInTheDocument();
      });

      it('says so for an account without models, and shows no table', async () => {
        renderView();
        await openDetail();

        expect(within(panel()).getByText(t.vendorModelsEmpty)).toBeInTheDocument();
        expect(screen.queryByRole('table')).not.toBeInTheDocument();
      });

      it('renders vendor-supplied names and ids as text, never as markup', async () => {
        const hostile: VendorAccountModel[] = [
          {
            gateway_model: 'x/<b>bold</b>',
            upstream_model: '<b>bold</b>',
            api_flavor: 'openai_responses',
            display_name: '<img src=x onerror="alert(1)"> & "quoted" <script>boom()</script>',
          },
        ];
        renderView({ accounts: [makeVendorAccount({ model_prefix: 'x/', models: hostile })] });
        await openDetail();

        const table = screen.getByRole('table', { name: t.vendorModelsListLabel });
        expect(
          within(table).getByText(
            '<img src=x onerror="alert(1)"> & "quoted" <script>boom()</script>',
          ),
        ).toBeInTheDocument();
        expect(within(table).getByText('x/<b>bold</b>')).toBeInTheDocument();
        expect(table.querySelector('img, b, script')).toBeNull();
        expect(table.innerHTML).toContain('&lt;img');
      });

      it('is shown on the detail view only, not on the list or the create form', async () => {
        renderView();
        await screen.findByText('Work OpenAI');
        expect(screen.queryByRole('button', { name: t.vendorModelsRefreshAction })).toBeNull();

        fireEvent.click(screen.getByRole('button', { name: t.vendorAccountCreate }));
        await screen.findByLabelText(t.vendorAccountNameLabel);
        expect(screen.queryByRole('button', { name: t.vendorModelsRefreshAction })).toBeNull();
        expect(screen.queryByText(t.vendorModelsTitle)).not.toBeInTheDocument();
      });

      it('is offered on an api_key account and a subscription alike', async () => {
        renderView({ accounts: [makeVendorAccount(SUBSCRIPTION)] });
        await openDetail('Team Claude Max');
        expect(refreshButton()).toBeEnabled();
      });
    });

    describe('refresh', () => {
      it('asks for the open account by id and does nothing until the user clicks', async () => {
        const { fakeApi } = renderView();
        await openDetail();
        expect(fakeApi.refreshModels).not.toHaveBeenCalled();
        expect(within(panel()).queryByRole('status')).not.toBeInTheDocument();

        fireEvent.click(refreshButton());

        await waitFor(() => expect(fakeApi.refreshModels).toHaveBeenCalledTimes(1));
        expect(fakeApi.refreshModels).toHaveBeenCalledWith('va_1');
      });

      it('reads an ok outcome as "N models refreshed", in success style, and shows the new models', async () => {
        renderView({ refreshModels: async () => refreshed(PREFIXED_MODELS) });
        await openDetail();
        expect(within(panel()).getByText(t.vendorModelsEmpty)).toBeInTheDocument();

        fireEvent.click(refreshButton());

        expect(await within(panel()).findByText(t.vendorModelsRefreshed(2))).toBeInTheDocument();
        expect(outcome()).toHaveClass('MuiAlert-colorSuccess');
        // The model list follows the account the refresh answered with.
        const table = screen.getByRole('table', { name: t.vendorModelsListLabel });
        expect(within(table).getByText('GPT-6 Luna')).toBeInTheDocument();
        expect(within(table).getByText('chatgpt/gpt-6-sol')).toBeInTheDocument();
        expect(within(panel()).queryByText(t.vendorModelsEmpty)).not.toBeInTheDocument();
        // No technical line and no failure wording beside a success.
        expect(within(outcome()).queryByText(t.vendorModelsRefreshUnverifiable)).toBeNull();
      });

      it('words one model and several differently, and each outcome apart', () => {
        expect(t.vendorModelsRefreshed(1)).not.toBe(t.vendorModelsRefreshed(2));
        expect(t.vendorModelsRefreshed(2)).toContain('2');
        expect(t.vendorModelsRefreshed(1)).toContain('1');
        expect(t.vendorModelsRefreshed(2)).not.toBe(t.vendorModelsRefreshUnverifiable);
      });

      it('reads a single refreshed model in the singular', async () => {
        renderView({ refreshModels: async () => refreshed(PREFIXED_MODELS.slice(0, 1)) });
        await openDetail();

        fireEvent.click(refreshButton());

        expect(await within(panel()).findByText(t.vendorModelsRefreshed(1))).toBeInTheDocument();
      });

      it('reads an unverifiable outcome neutrally, with the technical detail and the models unchanged', async () => {
        const detail = 'the vendor could not be reached';
        renderView({
          accounts: [makeVendorAccount({ model_prefix: 'chatgpt/', models: PREFIXED_MODELS })],
          refreshModels: async () =>
            refreshed(PREFIXED_MODELS, {}, { status: 'unverifiable', discovered: 0, detail }),
        });
        await openDetail();

        fireEvent.click(refreshButton());

        expect(
          await within(panel()).findByText(t.vendorModelsRefreshUnverifiable),
        ).toBeInTheDocument();
        expect(outcome()).toHaveClass('MuiAlert-colorInfo');
        expect(outcome()).not.toHaveClass('MuiAlert-colorSuccess');
        expect(outcome()).not.toHaveClass('MuiAlert-colorError');
        // The English detail is secondary technical text, never the headline.
        expect(within(outcome()).getByText(t.vendorCheckDetail(detail))).toBeInTheDocument();
        expect(within(outcome()).getByText(t.vendorModelsRefreshUnchanged)).toBeInTheDocument();
        // No reconnect hint for an account that is fine, and no count.
        expect(
          within(outcome()).queryByText(t.vendorModelsRefreshReconnect(t.vendorConnectTitle)),
        ).toBeNull();
        expect(within(panel()).queryByText(t.vendorModelsRefreshed(0))).toBeNull();
        // The existing models stay listed.
        expect(screen.getByText('chatgpt/gpt-6-luna')).toBeInTheDocument();
        // It is no failure: no toast.
        expect(screen.queryByRole('alert')).not.toBeInTheDocument();
      });

      it('shows no technical line when an unverifiable outcome carries no detail', async () => {
        renderView({
          refreshModels: async () =>
            refreshed([], {}, { status: 'unverifiable', discovered: 0, detail: '' }),
        });
        await openDetail();

        fireEvent.click(refreshButton());

        await within(panel()).findByText(t.vendorModelsRefreshUnverifiable);
        // Only the headline and the "unchanged" note: no empty "technical detail:" line.
        const technicalLabel = t.vendorCheckDetail('').trim();
        expect(outcome().textContent).not.toContain(technicalLabel);
        expect(within(outcome()).getByText(t.vendorModelsRefreshUnchanged)).toBeInTheDocument();
      });

      it('adds the reconnect hint and flips the status when a rejected refresh token is why', async () => {
        const { fakeApi } = renderView({
          accounts: [makeVendorAccount({ ...SUBSCRIPTION, subscription_connected: true })],
          refreshModels: async (id) => ({
            account: makeVendorAccount({
              ...SUBSCRIPTION,
              id,
              subscription_connected: true,
              status: 'needs_reconnect',
            }),
            refresh: makeRefresh({
              status: 'unverifiable',
              discovered: 0,
              detail: 'the refresh token was rejected',
            }),
          }),
        });
        await openDetail('Team Claude Max');
        expect(screen.getByLabelText(t.vendorAccountStatusLabel)).toHaveTextContent(t.statusActive);

        fireEvent.click(refreshButton());

        expect(
          await within(panel()).findByText(t.vendorModelsRefreshReconnect(t.vendorConnectTitle)),
        ).toBeInTheDocument();
        expect(within(outcome()).getByText(t.vendorModelsRefreshUnverifiable)).toBeInTheDocument();
        // The status select follows, so a Save cannot quietly re-activate the account.
        expect(screen.getByLabelText(t.vendorAccountStatusLabel)).toHaveTextContent(
          t.vendorAccountStatusNeedsReconnect,
        );
        fireEvent.click(screen.getByRole('button', { name: t.save }));
        await waitFor(() => expect(fakeApi.updateVendorAccount).toHaveBeenCalledTimes(1));
        expect(fakeApi.updateVendorAccount.mock.calls[0][1].status).toBe('needs_reconnect');
      });

      it('omits the reconnect hint while subscriptions are off, since that panel is hidden', async () => {
        renderView({
          accounts: [makeVendorAccount({ ...SUBSCRIPTION, subscription_connected: true })],
          subscriptionsEnabled: false,
          refreshModels: async (id) => ({
            account: makeVendorAccount({
              ...SUBSCRIPTION,
              id,
              subscription_connected: true,
              status: 'needs_reconnect',
            }),
            refresh: makeRefresh({
              status: 'unverifiable',
              discovered: 0,
              detail: 'the refresh token was rejected',
            }),
          }),
        });
        await openDetail('Team Claude Max');

        fireEvent.click(refreshButton());

        // The refresh still runs and reports "unchanged"...
        await within(panel()).findByText(t.vendorModelsRefreshUnverifiable);
        expect(within(outcome()).getByText(t.vendorModelsRefreshUnchanged)).toBeInTheDocument();
        // ...but the "reconnect via that panel" hint is suppressed, because the
        // connect panel is hidden while subscriptions are disabled, so it would
        // otherwise point at a control that is not on the page.
        expect(
          within(outcome()).queryByText(t.vendorModelsRefreshReconnect(t.vendorConnectTitle)),
        ).toBeNull();
      });

      it('never renders a token, whatever the outcome says', async () => {
        const { container } = renderView({
          refreshModels: async () => refreshed(PREFIXED_MODELS),
        });
        await openDetail();

        fireEvent.click(refreshButton());
        await within(panel()).findByText(t.vendorModelsRefreshed(2));

        expect(container.innerHTML).not.toMatch(/sk-|access_token|refresh_token|Bearer/);
      });

      it('shows a thrown error as the localized toast, not as an outcome, and re-enables the button', async () => {
        renderView({
          refreshModels: async () => {
            throw new PortalApiError(
              409,
              'vendor_account.credential_unreadable',
              'raw server text',
            );
          },
        });
        await openDetail();

        fireEvent.click(refreshButton());

        expect(
          await screen.findByText(
            `vendor_account.credential_unreadable: ${t.errorVendorAccountCredentialUnreadable}`,
          ),
        ).toBeInTheDocument();
        expect(within(panel()).queryByRole('status')).not.toBeInTheDocument();
        expect(refreshButton()).toBeEnabled();
      });

      it('labels the refresh 500 and a disabled module with their own localized text', async () => {
        const refreshModels = vi
          .fn<PortalApi['refreshModels']>()
          .mockRejectedValueOnce(
            new PortalApiError(
              500,
              'vendor_account.refresh_failed',
              'vendor account request failed',
            ),
          )
          .mockRejectedValueOnce(
            new PortalApiError(409, 'vendor_accounts.module_disabled', 'module disabled'),
          );
        renderView({ refreshModels });
        await openDetail();

        fireEvent.click(refreshButton());
        expect(
          await screen.findByText(
            `vendor_account.refresh_failed: ${t.errorVendorAccountRefreshFailed}`,
          ),
        ).toBeInTheDocument();

        fireEvent.click(refreshButton());
        expect(
          await screen.findByText(
            `vendor_accounts.module_disabled: ${t.errorVendorAccountsModuleDisabled}`,
          ),
        ).toBeInTheDocument();
      });

      it('disables the button while it runs, sends one request, and re-enables it with the outcome', async () => {
        const pending = deferred<Awaited<ReturnType<PortalApi['refreshModels']>>>();
        const { fakeApi } = renderView({ refreshModels: () => pending.promise });
        await openDetail();

        fireEvent.click(refreshButton());

        await waitFor(() => expect(refreshButton()).toBeDisabled());
        fireEvent.click(refreshButton());
        expect(fakeApi.refreshModels).toHaveBeenCalledTimes(1);
        // A progress indicator, and no outcome yet.
        expect(within(refreshButton()).getByRole('progressbar')).toBeInTheDocument();
        expect(within(panel()).queryByRole('status')).not.toBeInTheDocument();
        // A settings save would overwrite the answer, so it waits too.
        expect(screen.getByRole('button', { name: t.save })).toBeDisabled();

        await act(async () => pending.resolve(refreshed(PREFIXED_MODELS)));

        expect(await within(panel()).findByText(t.vendorModelsRefreshed(2))).toBeInTheDocument();
        expect(refreshButton()).toBeEnabled();
        expect(screen.getByRole('button', { name: t.save })).toBeEnabled();
        expect(within(refreshButton()).queryByRole('progressbar')).not.toBeInTheDocument();
      });

      it('disables the refresh while a settings save runs', async () => {
        const pending = deferred<VendorAccount>();
        const { fakeApi } = renderView({ updateVendorAccount: () => pending.promise });
        await openDetail();

        fireEvent.click(screen.getByRole('button', { name: t.save }));

        await waitFor(() => expect(refreshButton()).toBeDisabled());
        fireEvent.click(refreshButton());
        expect(fakeApi.refreshModels).not.toHaveBeenCalled();

        await act(async () => pending.resolve(makeVendorAccount()));
        await waitFor(() => expect(refreshButton()).toBeEnabled());
      });

      it('hides the previous outcome while it refreshes again, then shows the new one', async () => {
        const second = deferred<Awaited<ReturnType<PortalApi['refreshModels']>>>();
        const refreshModels = vi
          .fn<PortalApi['refreshModels']>()
          .mockResolvedValueOnce(refreshed(PREFIXED_MODELS))
          .mockReturnValueOnce(second.promise);
        renderView({ refreshModels });
        await openDetail();

        fireEvent.click(refreshButton());
        await within(panel()).findByText(t.vendorModelsRefreshed(2));

        fireEvent.click(refreshButton());
        await waitFor(() => expect(refreshButton()).toBeDisabled());
        expect(within(panel()).queryByText(t.vendorModelsRefreshed(2))).not.toBeInTheDocument();

        await act(async () =>
          second.resolve(
            refreshed(
              [],
              {},
              { status: 'unverifiable', discovered: 0, detail: 'the vendor refused' },
            ),
          ),
        );
        expect(
          await within(panel()).findByText(t.vendorModelsRefreshUnverifiable),
        ).toBeInTheDocument();
        expect(within(panel()).queryByText(t.vendorModelsRefreshed(2))).not.toBeInTheDocument();
      });

      it('clears an earlier outcome when the next refresh throws', async () => {
        const refreshModels = vi
          .fn<PortalApi['refreshModels']>()
          .mockResolvedValueOnce(refreshed(PREFIXED_MODELS))
          .mockRejectedValueOnce(new PortalApiError(500, 'vendor_account.refresh_failed', 'raw'));
        renderView({ refreshModels });
        await openDetail();

        fireEvent.click(refreshButton());
        await within(panel()).findByText(t.vendorModelsRefreshed(2));
        fireEvent.click(refreshButton());

        await screen.findByText(
          `vendor_account.refresh_failed: ${t.errorVendorAccountRefreshFailed}`,
        );
        expect(within(panel()).queryByText(t.vendorModelsRefreshed(2))).not.toBeInTheDocument();
      });

      it('keeps unsaved edits in the settings form across a refresh', async () => {
        renderView({ refreshModels: async () => refreshed(PREFIXED_MODELS) });
        await openDetail();
        fireEvent.change(screen.getByLabelText(t.vendorAccountNameLabel), {
          target: { value: 'Draft name' },
        });
        fireEvent.change(screen.getByLabelText(t.vendorAccountModelPrefixLabel), {
          target: { value: 'draft/' },
        });

        fireEvent.click(refreshButton());
        await within(panel()).findByText(t.vendorModelsRefreshed(2));

        expect(screen.getByLabelText(t.vendorAccountNameLabel)).toHaveValue('Draft name');
        expect(screen.getByLabelText(t.vendorAccountModelPrefixLabel)).toHaveValue('draft/');
      });

      it("does not show one account's outcome on another account", async () => {
        renderView({
          accounts: [
            makeVendorAccount(),
            makeVendorAccount({ id: 'va_other', name: 'Other OpenAI' }),
          ],
        });
        await openDetail();
        fireEvent.click(refreshButton());
        await within(panel()).findByText(t.vendorModelsRefreshed(3));

        fireEvent.click(screen.getByRole('button', { name: t.providers }));
        await openDetail('Other OpenAI');

        expect(within(panel()).queryByRole('status')).not.toBeInTheDocument();
        expect(refreshButton()).toBeEnabled();
      });

      describe('when the answer arrives after the user left the account', () => {
        it('shows no outcome and no toast, but still updates the account in the list', async () => {
          const pending = deferred<Awaited<ReturnType<PortalApi['refreshModels']>>>();
          const { fakeApi } = renderView({ refreshModels: () => pending.promise });
          await openDetail();
          fireEvent.click(refreshButton());
          await waitFor(() => expect(fakeApi.refreshModels).toHaveBeenCalledTimes(1));

          fireEvent.click(screen.getByRole('button', { name: t.providers }));
          await screen.findByRole('button', { name: t.vendorAccountCreate });
          await act(async () =>
            pending.resolve({
              account: makeVendorAccount({ status: 'needs_reconnect' }),
              refresh: makeRefresh({ status: 'unverifiable', discovered: 0 }),
            }),
          );

          expect(screen.queryByRole('alert')).not.toBeInTheDocument();
          expect(screen.queryByRole('status')).not.toBeInTheDocument();
          // The list row now reads what the refresh found.
          const row = screen.getByText('Work OpenAI').closest('tr')!;
          expect(within(row).getByText(t.vendorAccountStatusNeedsReconnect)).toBeInTheDocument();
          // Back on the account: no outcome, and the status select follows the account.
          await openDetail();
          expect(within(panel()).queryByRole('status')).not.toBeInTheDocument();
          expect(screen.getByLabelText(t.vendorAccountStatusLabel)).toHaveTextContent(
            t.vendorAccountStatusNeedsReconnect,
          );
        });

        it('shows no toast for a refresh that failed', async () => {
          const pending = deferred<Awaited<ReturnType<PortalApi['refreshModels']>>>();
          const { fakeApi } = renderView({ refreshModels: () => pending.promise });
          await openDetail();
          fireEvent.click(refreshButton());
          await waitFor(() => expect(fakeApi.refreshModels).toHaveBeenCalledTimes(1));

          fireEvent.click(screen.getByRole('button', { name: t.providers }));
          await screen.findByRole('button', { name: t.vendorAccountCreate });
          await act(async () =>
            pending.reject(new PortalApiError(500, 'vendor_account.refresh_failed', 'raw')),
          );

          expect(screen.queryByText(/vendor_account\.refresh_failed/)).not.toBeInTheDocument();
          await openDetail();
          expect(refreshButton()).toBeEnabled();
        });
      });
    });
  });

  describe(`VendorAccountsView configurable-root providers [${locale}]`, () => {
    async function openCreate() {
      fireEvent.click(await screen.findByRole('button', { name: t.vendorAccountCreate }));
      await screen.findByLabelText(t.vendorAccountApiKeyLabel);
    }

    async function openDetail() {
      fireEvent.click(await screen.findByRole('button', { name: t.modelDetailsAction }));
      await screen.findByText(t.vendorAccountSettingsTitle);
    }

    async function chooseVendor(label: string) {
      fireEvent.mouseDown(screen.getByLabelText(t.vendorAccountVendorLabel));
      fireEvent.click(await screen.findByRole('option', { name: label }));
      // The menu closes with a transition, and until it is gone from the DOM (it
      // leaves the accessibility tree earlier) it still carries the select's
      // label, so wait it out entirely or the next label query finds two matches.
      await waitFor(() => expect(screen.queryByRole('listbox', { hidden: true })).toBeNull());
    }

    const baseUrlField = () => screen.getByLabelText(t.vendorAccountBaseUrlLabel);
    const queryBaseUrlField = () => screen.queryByLabelText(t.vendorAccountBaseUrlLabel);
    const createButton = () => screen.getByRole('button', { name: t.vendorAccountCreate });
    const nameField = () => screen.getByLabelText(t.vendorAccountNameLabel);
    const keyField = () => screen.getByLabelText(t.vendorAccountApiKeyLabel);

    function fillNameAndKey(name = 'Work', key = 'sk-test-123') {
      fireEvent.change(nameField(), { target: { value: name } });
      fireEvent.change(keyField(), { target: { value: key } });
    }

    it('lists the eight providers in order: OpenAI, Anthropic, then the compatible ones', async () => {
      renderView({ accounts: [] });
      await openCreate();

      fireEvent.mouseDown(screen.getByLabelText(t.vendorAccountVendorLabel));
      const listbox = await screen.findByRole('listbox');
      expect(
        within(listbox)
          .getAllByRole('option')
          .map((o) => o.textContent),
      ).toEqual([
        t.vendorOpenAI,
        t.vendorAnthropic,
        t.vendorXAI,
        t.vendorOpenRouter,
        t.vendorKilo,
        t.vendorGoogle,
        t.vendorGoogleNative,
        t.vendorOpenAICompatible,
      ]);
    });

    it('has no base-URL field for OpenAI or Anthropic, and keeps the authentication choice', async () => {
      renderView({ accounts: [] });
      await openCreate();

      expect(queryBaseUrlField()).not.toBeInTheDocument();
      expect(screen.getByLabelText(t.vendorAccountAuthTypeLabel)).toBeInTheDocument();

      await chooseVendor(t.vendorAnthropic);
      expect(queryBaseUrlField()).not.toBeInTheDocument();
      expect(screen.getByLabelText(t.vendorAccountAuthTypeLabel)).toBeInTheDocument();
    });

    it('shows an optional base-URL field for a preset, with its default root as the placeholder', async () => {
      renderView({ accounts: [] });
      await openCreate();

      await chooseVendor(t.vendorXAI);
      expect(baseUrlField()).toHaveValue('');
      expect(baseUrlField()).toHaveAttribute('placeholder', 'https://api.x.ai');
      expect(baseUrlField()).not.toBeRequired();
      expect(baseUrlField()).toHaveAttribute('aria-invalid', 'false');
      expect(screen.getByText(t.vendorAccountBaseUrlNote)).toBeInTheDocument();

      await chooseVendor(t.vendorOpenRouter);
      expect(baseUrlField()).toHaveAttribute('placeholder', 'https://openrouter.ai/api');
      await chooseVendor(t.vendorKilo);
      expect(baseUrlField()).toHaveAttribute('placeholder', 'https://api.kilo.ai/api');
      await chooseVendor(t.vendorGoogle);
      expect(baseUrlField()).toHaveAttribute(
        'placeholder',
        'https://generativelanguage.googleapis.com',
      );
      await chooseVendor(t.vendorGoogleNative);
      expect(baseUrlField()).toHaveAttribute(
        'placeholder',
        'https://generativelanguage.googleapis.com',
      );
    });

    it('hides the authentication select for a compatible vendor and says why', async () => {
      renderView({ accounts: [] });
      await openCreate();

      await chooseVendor(t.vendorXAI);

      expect(screen.queryByLabelText(t.vendorAccountAuthTypeLabel)).not.toBeInTheDocument();
      expect(screen.getByText(t.vendorAccountApiKeyOnlyNote)).toBeInTheDocument();
      // The api key stays, the subscription note never shows.
      expect(keyField()).toBeRequired();
      expect(screen.queryByText(t.vendorAccountSubscriptionCreateNote)).not.toBeInTheDocument();
    });

    it('forces api_key for a compatible vendor even after subscription was chosen', async () => {
      const { fakeApi } = renderView({ accounts: [] });
      await openCreate();
      fireEvent.mouseDown(screen.getByLabelText(t.vendorAccountAuthTypeLabel));
      fireEvent.click(await screen.findByRole('option', { name: t.vendorAuthSubscription }));
      await waitFor(() => expect(screen.queryByRole('listbox', { hidden: true })).toBeNull());
      expect(document.getElementById('vendor-account-api-key')).not.toBeInTheDocument();

      await chooseVendor(t.vendorOpenAICompatible);
      // The key field is back (api_key), not the subscription note.
      expect(keyField()).toBeInTheDocument();
      fillNameAndKey('Custom', 'sk-custom');
      fireEvent.change(baseUrlField(), { target: { value: 'https://llm.example.com' } });
      fireEvent.click(createButton());

      await waitFor(() => expect(fakeApi.createVendorAccount).toHaveBeenCalledTimes(1));
      expect(fakeApi.createVendorAccount).toHaveBeenCalledWith({
        vendor: 'openai_compatible',
        auth_type: 'api_key',
        name: 'Custom',
        api_key: 'sk-custom',
        base_url: 'https://llm.example.com',
        share_usage_with_members: true,
      });
    });

    it('does not carry a subscription choice back to a vendor that is switched to and from', async () => {
      renderView({ accounts: [] });
      await openCreate();
      fireEvent.mouseDown(screen.getByLabelText(t.vendorAccountAuthTypeLabel));
      fireEvent.click(await screen.findByRole('option', { name: t.vendorAuthSubscription }));
      await waitFor(() => expect(screen.queryByRole('listbox', { hidden: true })).toBeNull());

      await chooseVendor(t.vendorXAI);
      await chooseVendor(t.vendorOpenAI);

      expect(screen.getByLabelText(t.vendorAccountAuthTypeLabel)).toHaveTextContent(
        t.vendorAuthApiKey,
      );
      expect(keyField()).toBeInTheDocument();
    });

    it('omits base_url from the create body for a preset left on its default root', async () => {
      const { fakeApi } = renderView({ accounts: [] });
      await openCreate();

      await chooseVendor(t.vendorXAI);
      fillNameAndKey('Grok', 'xai-key');
      fireEvent.click(createButton());

      await waitFor(() => expect(fakeApi.createVendorAccount).toHaveBeenCalledTimes(1));
      expect(fakeApi.createVendorAccount).toHaveBeenCalledWith({
        vendor: 'xai',
        auth_type: 'api_key',
        name: 'Grok',
        api_key: 'xai-key',
        share_usage_with_members: true,
      });
      expect('base_url' in fakeApi.createVendorAccount.mock.calls[0][0]).toBe(false);
    });

    it('omits base_url when the preset field holds only whitespace', async () => {
      const { fakeApi } = renderView({ accounts: [] });
      await openCreate();

      await chooseVendor(t.vendorOpenRouter);
      fillNameAndKey('Router', 'or-key');
      fireEvent.change(baseUrlField(), { target: { value: '   ' } });
      fireEvent.click(createButton());

      await waitFor(() => expect(fakeApi.createVendorAccount).toHaveBeenCalledTimes(1));
      expect('base_url' in fakeApi.createVendorAccount.mock.calls[0][0]).toBe(false);
    });

    it('sends an overridden preset root, trimmed, together with a model prefix', async () => {
      const { fakeApi } = renderView({ accounts: [] });
      await openCreate();

      await chooseVendor(t.vendorOpenRouter);
      fillNameAndKey('Router', 'or-key');
      fireEvent.change(baseUrlField(), { target: { value: '  https://proxy.example.com/or  ' } });
      fireEvent.change(screen.getByLabelText(t.vendorAccountModelPrefixLabel), {
        target: { value: 'or/' },
      });
      fireEvent.click(createButton());

      await waitFor(() => expect(fakeApi.createVendorAccount).toHaveBeenCalledTimes(1));
      expect(fakeApi.createVendorAccount).toHaveBeenCalledWith({
        vendor: 'openrouter',
        auth_type: 'api_key',
        name: 'Router',
        api_key: 'or-key',
        model_prefix: 'or/',
        base_url: 'https://proxy.example.com/or',
        share_usage_with_members: true,
      });
    });

    it('requires a base URL for Custom and sends it trimmed', async () => {
      const { fakeApi, container } = renderView({ accounts: [] });
      await openCreate();

      await chooseVendor(t.vendorOpenAICompatible);
      expect(baseUrlField()).toBeRequired();
      expect(baseUrlField()).toHaveAttribute('placeholder', 'https://llm.example.com');
      expect(screen.getByText(t.vendorAccountBaseUrlCustomNote)).toBeInTheDocument();
      fillNameAndKey('Custom', 'sk-custom');

      // Empty, or only whitespace: Create is off and not even a bypassing submit
      // (Enter in a field) reaches the API.
      expect(createButton()).toBeDisabled();
      fireEvent.change(baseUrlField(), { target: { value: '   ' } });
      expect(createButton()).toBeDisabled();
      expect(baseUrlField()).toHaveAttribute('aria-invalid', 'false');
      fireEvent.submit(container.querySelector('form')!);
      expect(fakeApi.createVendorAccount).not.toHaveBeenCalled();

      fireEvent.change(baseUrlField(), { target: { value: '  https://llm.example.com/v1/  ' } });
      expect(createButton()).toBeEnabled();
      fireEvent.click(createButton());

      await waitFor(() => expect(fakeApi.createVendorAccount).toHaveBeenCalledTimes(1));
      expect(fakeApi.createVendorAccount).toHaveBeenCalledWith({
        vendor: 'openai_compatible',
        auth_type: 'api_key',
        name: 'Custom',
        api_key: 'sk-custom',
        base_url: 'https://llm.example.com/v1/',
        share_usage_with_members: true,
      });
    });

    it.each([
      ['plain http', 'http://x.test'],
      ['credentials', 'https://u:p@x.test'],
      ['a query', 'https://x.test/?a=1'],
      ['a fragment', 'https://x.test/#f'],
      ['no scheme', 'x.test'],
    ])('rejects a base URL with %s inline, without calling the API', async (_why, bad) => {
      const { fakeApi, container } = renderView({ accounts: [] });
      await openCreate();

      await chooseVendor(t.vendorXAI);
      fillNameAndKey('Grok', 'xai-key');
      fireEvent.change(baseUrlField(), { target: { value: bad } });

      // The hint turns into the reason, the field is flagged and Create is off.
      expect(screen.getByText(t.errorVendorAccountBaseUrlInvalid)).toBeInTheDocument();
      expect(screen.queryByText(t.vendorAccountBaseUrlNote)).not.toBeInTheDocument();
      expect(baseUrlField()).toHaveAttribute('aria-invalid', 'true');
      expect(createButton()).toBeDisabled();

      fireEvent.submit(container.querySelector('form')!);
      expect(fakeApi.createVendorAccount).not.toHaveBeenCalled();

      // Correcting it brings the form back.
      fireEvent.change(baseUrlField(), { target: { value: 'https://ok.example.com' } });
      expect(screen.queryByText(t.errorVendorAccountBaseUrlInvalid)).not.toBeInTheDocument();
      expect(createButton()).toBeEnabled();
    });

    it('does not carry a typed base URL into another vendor or the next create form', async () => {
      renderView({ accounts: [] });
      await openCreate();
      await chooseVendor(t.vendorXAI);
      fireEvent.change(baseUrlField(), { target: { value: 'https://proxy.example.com' } });

      // Another vendor starts empty.
      await chooseVendor(t.vendorOpenRouter);
      expect(baseUrlField()).toHaveValue('');

      // So does a re-opened form.
      fireEvent.change(baseUrlField(), { target: { value: 'https://proxy.example.com' } });
      fireEvent.click(screen.getByRole('button', { name: t.cancel }));
      await openCreate();
      expect(queryBaseUrlField()).not.toBeInTheDocument();
      await chooseVendor(t.vendorOpenRouter);
      expect(baseUrlField()).toHaveValue('');
    });

    it('does not send a base URL typed for a compatible vendor once the form is back on OpenAI', async () => {
      const { fakeApi } = renderView({ accounts: [] });
      await openCreate();
      await chooseVendor(t.vendorXAI);
      fireEvent.change(baseUrlField(), { target: { value: 'https://proxy.example.com' } });
      await chooseVendor(t.vendorOpenAI);

      fillNameAndKey('Work', 'sk-test-123');
      fireEvent.click(createButton());

      await waitFor(() => expect(fakeApi.createVendorAccount).toHaveBeenCalledTimes(1));
      expect(fakeApi.createVendorAccount).toHaveBeenCalledWith({
        vendor: 'openai',
        auth_type: 'api_key',
        name: 'Work',
        api_key: 'sk-test-123',
        share_usage_with_members: true,
      });
    });

    it.each([
      ['vendor_account.base_url_required', 'errorVendorAccountBaseUrlRequired'],
      ['vendor_account.base_url_invalid', 'errorVendorAccountBaseUrlInvalid'],
    ] as const)(
      'shows a %s refusal as the localized toast and stays on the form',
      async (code, key) => {
        renderView({
          accounts: [],
          createVendorAccount: async () => {
            throw new PortalApiError(400, code, 'raw server text');
          },
        });
        await openCreate();
        await chooseVendor(t.vendorOpenAICompatible);
        fillNameAndKey('Custom', 'sk-custom');
        fireEvent.change(baseUrlField(), { target: { value: 'https://llm.example.com' } });
        fireEvent.click(createButton());

        expect(await screen.findByText(`${code}: ${t[key]}`)).toBeInTheDocument();
        expect(baseUrlField()).toHaveValue('https://llm.example.com');
      },
    );

    it('labels a compatible account in the list with its provider name', async () => {
      renderView({
        accounts: [
          makeVendorAccount({
            id: 'va_x',
            vendor: 'xai',
            name: 'Grok work',
            base_url: 'https://api.x.ai',
          }),
        ],
      });

      expect(await screen.findByText('Grok work')).toBeInTheDocument();
      expect(screen.getByText(t.vendorXAI)).toBeInTheDocument();
    });

    describe('detail view', () => {
      it('shows the base URL read-only for a compatible account', async () => {
        renderView({
          accounts: [
            makeVendorAccount({
              id: 'va_c',
              vendor: 'openai_compatible',
              name: 'Local gateway',
              base_url: 'https://llm.example.com',
            }),
          ],
        });
        await openDetail();

        const field = baseUrlField();
        expect(field).toHaveValue('https://llm.example.com');
        expect(field).toHaveAttribute('readonly');
        expect(screen.getByLabelText(t.vendorAccountVendorLabel)).toHaveValue(
          t.vendorOpenAICompatible,
        );
        // Typing over it changes nothing: it is immutable.
        fireEvent.change(field, { target: { value: 'https://other.example.com' } });
        expect(field).toHaveValue('https://llm.example.com');
      });

      it('shows the default root a preset account was stored with', async () => {
        renderView({
          accounts: [
            makeVendorAccount({ id: 'va_x', vendor: 'xai', base_url: 'https://api.x.ai' }),
          ],
        });
        await openDetail();

        expect(baseUrlField()).toHaveValue('https://api.x.ai');
        expect(baseUrlField()).toHaveAttribute('readonly');
      });

      it('has no base-URL field for OpenAI or Anthropic accounts', async () => {
        renderView({ accounts: [makeVendorAccount()] });
        await openDetail();
        expect(queryBaseUrlField()).not.toBeInTheDocument();

        cleanup();
        renderView({
          accounts: [makeVendorAccount({ id: 'va_a', vendor: 'anthropic', name: 'Claude' })],
        });
        await openDetail();
        expect(queryBaseUrlField()).not.toBeInTheDocument();
      });

      it('never sends base_url when the account is saved', async () => {
        const { fakeApi } = renderView({
          accounts: [
            makeVendorAccount({
              id: 'va_c',
              vendor: 'openai_compatible',
              name: 'Local gateway',
              base_url: 'https://llm.example.com',
            }),
          ],
        });
        await openDetail();

        fireEvent.change(nameField(), { target: { value: 'Renamed' } });
        fireEvent.click(screen.getByRole('button', { name: t.save }));

        await waitFor(() => expect(fakeApi.updateVendorAccount).toHaveBeenCalledTimes(1));
        expect(fakeApi.updateVendorAccount).toHaveBeenCalledWith('va_c', {
          name: 'Renamed',
          status: 'active',
          model_prefix: '',
        });
        expect('base_url' in fakeApi.updateVendorAccount.mock.calls[0][1]).toBe(false);
      });
    });
  });
}
