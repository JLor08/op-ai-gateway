// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { SystemSettings } from './SystemSettings';
import { ToastProvider } from './shared/ToastProvider';
import { ThemeControlsContext, type ThemeControls } from '../theme/useThemeControls';
import { messages, type Locale } from '../i18n';
import {
  PortalApiError,
  type PriceListStatus,
  type SystemSettings as SystemSettingsDTO,
} from '../api';
import type { PortalApi } from './shared/types';

// NOTE on i18n key reuse: SystemSettings' NetBird panel renders ONLY the enable
// checkbox (`settingsNetbirdTitle`/`settingsNetbirdIntro`/`settingsNetbirdEnable`).
// Everything else — url/groups/token/test + the operational settings — lives in
// the separate NetbirdSettings view (see NetbirdSettings.test.tsx), which reuses
// the SAME `settingsNetbird*` i18n keys for its own (different) panel; this is
// intentional (the design explicitly reuses existing keys, no new ones).

type SystemSettingsApi = Pick<
  PortalApi,
  | 'getSystemSettings'
  | 'testSmtp'
  | 'updateSystemSettings'
  | 'getPriceList'
  | 'loadPriceList'
  | 'uploadPriceList'
  | 'resetPriceList'
>;

const builtinPriceList: PriceListStatus = {
  source: 'builtin',
  source_ref: 'abc1234',
  loaded_at: '2026-12-01T00:00:00Z',
  model_count: 812,
  source_url: 'https://example.test/default.json',
};

function makeSettings(overrides: Partial<SystemSettingsDTO> = {}): SystemSettingsDTO {
  return {
    theme: 'default',
    available_themes: [{ id: 'default', name: 'Default' }],
    language: 'de',
    available_languages: ['de'],
    capture_retention_days: 30,
    capture_enabled: true,
    capture_override: false,
    health_check_interval_seconds: 30,
    agent_presence_timeout_seconds: 15,
    smtp_enabled: false,
    smtp_host: '',
    smtp_port: 587,
    smtp_username: '',
    smtp_password_set: false,
    smtp_from: '',
    smtp_from_name: '',
    smtp_tls_mode: 'starttls',
    totp_mode: 'off',
    route_affinity_session_mode: 'client_session',
    vision_probe_mode: 'accept',
    vendor_accounts_enabled: false,
    vendor_subscriptions_enabled: true,
    vendor_account_sharing_enabled: false,
    vendor_subscription_sharing_enabled: false,
    anthropic_prompt_caching_enabled: false,
    vendor_account_routing_mode: 'vendor_first',
    vendor_openai_codex_client_version: '26.930.61225',
    energy_default_price_per_kwh: 0,
    energy_default_pue: 0,
    energy_default_wh_per_token: 0,
    currency_usd_per_eur: 0,
    energy_default_price_unit: 'eur_cent',
    vendor_model_price_overrides: '',
    pricing_snapshot_commit: 'abc1234',
    pricing_snapshot_fetched_at: '2026-12-01',
    netbird_enabled: false,
    netbird_url: '',
    netbird_groups: [],
    netbird_token_set: false,
    netbird_only: false,
    netbird_gateway_peer_id: '',
    netbird_gateway_peer_name: '',
    netbird_manage_policies: false,
    netbird_policy_scope: 'auto',
    netbird_effective_policy_scope: 'selected',
    netbird_deny_by_default: false,
    netbird_deny_by_default_enforce: false,
    netbird_peer_sync_interval_seconds: 30,
    netbird_reconcile_interval_seconds: 60,
    netbird_allow_ping_gateway: false,
    netbird_allow_ping_all_servers: false,
    netbird_token_rotate_before_days: 14,
    netbird_agent_download_only: false,
    system_admin_mode_require_password: true,
    resource_provisioning_enforce: false,
    cert_enabled: false,
    cert_issuer_mode: 'acme',
    cert_self_signed_validity_days: 365,
    cert_ca_renew_before_days: 365,
    acme_email: '',
    acme_directory_url: 'https://acme-v02.api.letsencrypt.org/directory',
    cert_base_domain: '',
    cert_gateway_domain: '',
    cert_server_scope: 'selected',
    cert_manage_public_domain: false,
    cert_public_domains: [],
    cert_renew_before_days: 30,
    ...overrides,
  };
}

for (const locale of ['de', 'en'] as readonly Locale[]) {
  const t = messages[locale];

  function renderSystemSettings(
    initial: SystemSettingsDTO,
    overrides: Partial<SystemSettingsApi> = {},
  ) {
    let current = initial;
    const updateSystemSettings = vi.fn(async (body: Record<string, unknown>) => {
      current = { ...current, ...body } as SystemSettingsDTO;
      return current;
    });
    const fakeApi: SystemSettingsApi = {
      getSystemSettings: vi.fn(async () => current),
      updateSystemSettings,
      testSmtp: vi.fn(async () => ({ ok: true })),
      getPriceList: vi.fn(async () => builtinPriceList),
      loadPriceList: vi.fn(async () => builtinPriceList),
      uploadPriceList: vi.fn(async () => builtinPriceList),
      resetPriceList: vi.fn(async () => builtinPriceList),
      ...overrides,
    };
    const onSaved = vi.fn();

    const themeControls: ThemeControls = {
      activeThemeId: 'default',
      setActiveThemeId: vi.fn(),
      reloadTheme: vi.fn(),
      pref: 'system',
      effective: 'light',
      setMode: vi.fn(),
      toggle: vi.fn(),
      hasDark: true,
      brand: { mark: { type: 'text', text: 'OP' }, title: 'AI Gateway' },
      productName: 'On-Prem AI Gateway',
    };

    render(
      <ThemeControlsContext.Provider value={themeControls}>
        <ToastProvider>
          <SystemSettings t={t} api={fakeApi} onSaved={onSaved} />
        </ToastProvider>
      </ThemeControlsContext.Provider>,
    );

    return { fakeApi, updateSystemSettings, onSaved };
  }

  afterEach(cleanup);

  describe(`SystemSettings theme picker [${locale}]`, () => {
    it('renders theme options by display name (available_themes is [{id,name}])', async () => {
      renderSystemSettings(
        makeSettings({ available_themes: [{ id: 'default', name: 'Default' }] }),
      );

      const select = await screen.findByLabelText(t.systemThemeLabel);
      fireEvent.mouseDown(select);
      expect(await screen.findByRole('option', { name: 'Default' })).toBeInTheDocument();
    });
  });

  describe(`SystemSettings capture_override [${locale}]`, () => {
    it('renders the capture_override checkbox unchecked and saves capture_override:true', async () => {
      const { updateSystemSettings } = renderSystemSettings(
        makeSettings({ capture_override: false }),
      );

      const checkbox = await screen.findByLabelText(t.captureOverrideLabel);
      expect(checkbox).not.toBeChecked();

      fireEvent.click(checkbox);
      expect(checkbox).toBeChecked();

      const save = screen.getByRole('button', { name: t.save });
      await waitFor(() => expect(save).not.toBeDisabled());
      fireEvent.click(save);

      await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
      expect(updateSystemSettings.mock.calls[0][0]).toMatchObject({ capture_override: true });
    });

    it('calls onSaved after a successful save (so the shell can refresh the NetBird nav)', async () => {
      const { updateSystemSettings, onSaved } = renderSystemSettings(
        makeSettings({ capture_override: false }),
      );

      const checkbox = await screen.findByLabelText(t.captureOverrideLabel);
      fireEvent.click(checkbox);

      const save = screen.getByRole('button', { name: t.save });
      await waitFor(() => expect(save).not.toBeDisabled());
      fireEvent.click(save);

      await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
      await waitFor(() => expect(onSaved).toHaveBeenCalled());
    });
  });

  describe(`SystemSettings health_check_interval_seconds [${locale}]`, () => {
    it('renders the interval field with the current value and includes it in the save payload', async () => {
      const { updateSystemSettings } = renderSystemSettings(
        makeSettings({ health_check_interval_seconds: 30 }),
      );

      const field = (await screen.findByLabelText(t.healthIntervalLabel)) as HTMLInputElement;
      expect(field.value).toBe('30');

      fireEvent.change(field, { target: { value: '60' } });

      const save = screen.getByRole('button', { name: t.save });
      await waitFor(() => expect(save).not.toBeDisabled());
      fireEvent.click(save);

      await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
      expect(updateSystemSettings.mock.calls[0][0]).toMatchObject({
        health_check_interval_seconds: 60,
      });
    });

    it('disables save when the interval is out of the 5–3600 range', async () => {
      renderSystemSettings(makeSettings({ health_check_interval_seconds: 30 }));

      const field = (await screen.findByLabelText(t.healthIntervalLabel)) as HTMLInputElement;
      const save = screen.getByRole('button', { name: t.save });

      fireEvent.change(field, { target: { value: '4' } });
      expect(save).toBeDisabled();

      fireEvent.change(field, { target: { value: '3601' } });
      expect(save).toBeDisabled();

      fireEvent.change(field, { target: { value: '30' } });
      expect(save).not.toBeDisabled();
    });
  });

  describe(`SystemSettings agent_presence_timeout_seconds [${locale}]`, () => {
    it('renders the agent-presence-timeout field with the current value and includes it in the save payload', async () => {
      const { updateSystemSettings } = renderSystemSettings(
        makeSettings({ agent_presence_timeout_seconds: 15 }),
      );

      const field = (await screen.findByLabelText(
        t.settingsAgentPresenceTimeoutLabel,
      )) as HTMLInputElement;
      expect(field.value).toBe('15');

      fireEvent.change(field, { target: { value: '30' } });

      const save = screen.getByRole('button', { name: t.save });
      await waitFor(() => expect(save).not.toBeDisabled());
      fireEvent.click(save);

      await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
      expect(updateSystemSettings.mock.calls[0][0]).toMatchObject({
        agent_presence_timeout_seconds: 30,
      });
    });

    it('disables save when the agent-presence timeout is out of the 3–3600 range', async () => {
      renderSystemSettings(makeSettings({ agent_presence_timeout_seconds: 15 }));

      const field = (await screen.findByLabelText(
        t.settingsAgentPresenceTimeoutLabel,
      )) as HTMLInputElement;
      const save = screen.getByRole('button', { name: t.save });

      fireEvent.change(field, { target: { value: '2' } });
      expect(save).toBeDisabled();

      fireEvent.change(field, { target: { value: '3601' } });
      expect(save).toBeDisabled();

      fireEvent.change(field, { target: { value: '15' } });
      expect(save).not.toBeDisabled();
    });
  });

  describe(`SystemSettings SMTP panel [${locale}]`, () => {
    it("keeps the password on save when the input is left blank (placeholder shows 'gesetzt')", async () => {
      const { updateSystemSettings } = renderSystemSettings(
        makeSettings({
          smtp_enabled: true,
          smtp_host: 'mx.local',
          smtp_from: 'no-reply@x.io',
          smtp_password_set: true,
        }),
      );
      const pw = (await screen.findByLabelText(t.smtpPasswordLabel)) as HTMLInputElement;
      expect(pw.placeholder).toBe(t.smtpPasswordSetPlaceholder);
      const save = screen.getByRole('button', { name: t.save });
      await waitFor(() => expect(save).not.toBeDisabled());
      fireEvent.click(save);
      await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
      expect(updateSystemSettings.mock.calls[0][0]).not.toHaveProperty('smtp_password');
    });

    it("sends smtp_password:'' when the clear affordance is used", async () => {
      const { updateSystemSettings } = renderSystemSettings(
        makeSettings({
          smtp_enabled: true,
          smtp_host: 'mx.local',
          smtp_from: 'no-reply@x.io',
          smtp_password_set: true,
        }),
      );
      fireEvent.click(await screen.findByRole('button', { name: t.smtpPasswordClear }));
      fireEvent.click(screen.getByRole('button', { name: t.save }));
      await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
      expect(updateSystemSettings.mock.calls[0][0]).toMatchObject({ smtp_password: '' });
    });

    it('blocks save while enabled without host/from', async () => {
      renderSystemSettings(makeSettings({ smtp_enabled: true, smtp_host: '', smtp_from: '' }));
      await screen.findByLabelText(t.smtpHostLabel);
      expect(screen.getByRole('button', { name: t.save })).toBeDisabled();
    });

    it('calls testSmtp and toasts the result', async () => {
      const { fakeApi } = renderSystemSettings(
        makeSettings({ smtp_enabled: true, smtp_host: 'mx', smtp_from: 'a@b.io' }),
      );
      fireEvent.change(await screen.findByLabelText(t.smtpTestToLabel), {
        target: { value: 'me@x.io' },
      });
      fireEvent.click(screen.getByRole('button', { name: t.smtpTestButton }));
      await waitFor(() => expect(fakeApi.testSmtp).toHaveBeenCalledWith({ to: 'me@x.io' }));
      expect(await screen.findByText(t.smtpTestSuccess)).toBeInTheDocument();
    });
  });

  describe(`SystemSettings totp_mode [${locale}]`, () => {
    it('saves the selected totp_mode', async () => {
      const { updateSystemSettings } = renderSystemSettings(makeSettings({ totp_mode: 'off' }));
      fireEvent.mouseDown(await screen.findByLabelText(t.totpModeLabel));
      fireEvent.click(await screen.findByRole('option', { name: t.totpModeRequired }));
      fireEvent.click(screen.getByRole('button', { name: t.save }));
      await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
      expect(updateSystemSettings.mock.calls[0][0]).toMatchObject({ totp_mode: 'required' });
    });
  });

  describe(`SystemSettings route_affinity_session_mode [${locale}]`, () => {
    it('renders both options, defaults to the stored mode, and saves the selected mode', async () => {
      const { updateSystemSettings } = renderSystemSettings(
        makeSettings({ route_affinity_session_mode: 'client_session' }),
      );
      const field = await screen.findByRole('combobox', { name: t.settingsRouteAffinityModeLabel });
      expect(field).toHaveTextContent(t.settingsRouteAffinityModeClient);

      fireEvent.mouseDown(field);
      // Both options are present in the dropdown.
      expect(
        await screen.findByRole('option', { name: t.settingsRouteAffinityModeClient }),
      ).toBeInTheDocument();
      fireEvent.click(
        await screen.findByRole('option', { name: t.settingsRouteAffinityModeLegacy }),
      );

      const save = screen.getByRole('button', { name: t.save });
      await waitFor(() => expect(save).not.toBeDisabled());
      fireEvent.click(save);
      await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
      expect(updateSystemSettings.mock.calls[0][0]).toMatchObject({
        route_affinity_session_mode: 'legacy_header',
      });
    });
  });

  describe(`SystemSettings vision_probe_mode [${locale}]`, () => {
    it('saves the selected vision_probe_mode', async () => {
      const { updateSystemSettings } = renderSystemSettings(
        makeSettings({ vision_probe_mode: 'accept' }),
      );
      fireEvent.mouseDown(await screen.findByLabelText(t.settingsVisionProbeMode));
      fireEvent.click(await screen.findByRole('option', { name: t.settingsVisionProbeModeVerify }));
      fireEvent.click(screen.getByRole('button', { name: t.save }));
      await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
      expect(updateSystemSettings.mock.calls[0][0]).toMatchObject({ vision_probe_mode: 'verify' });
    });
  });

  describe(`SystemSettings vendor accounts [${locale}]`, () => {
    it('shows the master toggle OFF and the routing precedence on vendor_first by default', async () => {
      renderSystemSettings(makeSettings());
      const toggle = (await screen.findByLabelText(
        t.systemVendorAccountsEnabledLabel,
      )) as HTMLInputElement;
      expect(toggle.checked).toBe(false);
      // The help text explains what off means; the select shows the default label.
      expect(screen.getByText(t.systemVendorAccountsEnabledNote)).toBeInTheDocument();
      expect(screen.getByText(t.systemVendorAccountRoutingModeNote)).toBeInTheDocument();
      expect(screen.getByLabelText(t.systemVendorAccountRoutingModeLabel)).toHaveTextContent(
        t.vendorRoutingModeVendorFirst,
      );
    });

    it('reflects the stored values', async () => {
      renderSystemSettings(
        makeSettings({
          vendor_accounts_enabled: true,
          vendor_account_routing_mode: 'fallback_only',
        }),
      );
      const toggle = (await screen.findByLabelText(
        t.systemVendorAccountsEnabledLabel,
      )) as HTMLInputElement;
      expect(toggle.checked).toBe(true);
      expect(screen.getByLabelText(t.systemVendorAccountRoutingModeLabel)).toHaveTextContent(
        t.vendorRoutingModeFallbackOnly,
      );
    });

    it('sends the stored values unchanged on a save that does not touch them', async () => {
      const { updateSystemSettings } = renderSystemSettings(makeSettings());
      const save = await screen.findByRole('button', { name: t.save });
      await waitFor(() => expect(save).not.toBeDisabled());
      fireEvent.click(save);
      await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
      expect(updateSystemSettings.mock.calls[0][0]).toMatchObject({
        vendor_accounts_enabled: false,
        vendor_account_routing_mode: 'vendor_first',
      });
    });

    it('saves the enabled toggle and the chosen routing precedence, then notifies the shell', async () => {
      const { updateSystemSettings, onSaved } = renderSystemSettings(makeSettings());
      fireEvent.click(await screen.findByLabelText(t.systemVendorAccountsEnabledLabel));
      fireEvent.mouseDown(await screen.findByLabelText(t.systemVendorAccountRoutingModeLabel));
      fireEvent.click(await screen.findByRole('option', { name: t.vendorRoutingModeFallbackOnly }));
      fireEvent.click(screen.getByRole('button', { name: t.save }));
      await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
      expect(updateSystemSettings.mock.calls[0][0]).toMatchObject({
        vendor_accounts_enabled: true,
        vendor_account_routing_mode: 'fallback_only',
      });
      // onSaved is what makes the shell re-read the flag, so the nav item follows live.
      await waitFor(() => expect(onSaved).toHaveBeenCalled());
      // The saved values stay shown after the form resets its pending state.
      await waitFor(() =>
        expect(
          (screen.getByLabelText(t.systemVendorAccountsEnabledLabel) as HTMLInputElement).checked,
        ).toBe(true),
      );
    });
  });

  describe(`SystemSettings vendor subscriptions [${locale}]`, () => {
    it('places the subscriptions toggle directly beneath the providers toggle, ON by default', async () => {
      renderSystemSettings(makeSettings());
      const accounts = (await screen.findByLabelText(
        t.systemVendorAccountsEnabledLabel,
      )) as HTMLInputElement;
      const toggle = screen.getByRole('checkbox', {
        name: t.systemVendorSubscriptionsEnabledLabel,
      }) as HTMLInputElement;
      expect(toggle.checked).toBe(true);
      expect(screen.getByText(t.systemVendorSubscriptionsEnabledNote)).toBeInTheDocument();
      // Same panel, and the next checkbox after the providers one.
      const checkboxes = within(accounts.closest('section') ?? document.body).getAllByRole(
        'checkbox',
      );
      expect(checkboxes.indexOf(toggle)).toBe(checkboxes.indexOf(accounts) + 1);
    });

    it('renders checked when the server does not send the field (default on)', async () => {
      renderSystemSettings(makeSettings({ vendor_subscriptions_enabled: undefined }));
      const toggle = (await screen.findByRole('checkbox', {
        name: t.systemVendorSubscriptionsEnabledLabel,
      })) as HTMLInputElement;
      expect(toggle.checked).toBe(true);
    });

    it('reflects a stored OFF value', async () => {
      renderSystemSettings(makeSettings({ vendor_subscriptions_enabled: false }));
      const toggle = (await screen.findByRole('checkbox', {
        name: t.systemVendorSubscriptionsEnabledLabel,
      })) as HTMLInputElement;
      expect(toggle.checked).toBe(false);
    });

    it('sends the stored value unchanged on a save that does not touch it', async () => {
      const { updateSystemSettings } = renderSystemSettings(makeSettings());
      const save = await screen.findByRole('button', { name: t.save });
      await waitFor(() => expect(save).not.toBeDisabled());
      fireEvent.click(save);
      await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
      expect(updateSystemSettings.mock.calls[0][0]).toMatchObject({
        vendor_subscriptions_enabled: true,
      });
    });

    it('saves the toggled value, notifies the shell and keeps it shown after the reset', async () => {
      const { updateSystemSettings, onSaved } = renderSystemSettings(makeSettings());
      fireEvent.click(
        await screen.findByRole('checkbox', { name: t.systemVendorSubscriptionsEnabledLabel }),
      );
      fireEvent.click(screen.getByRole('button', { name: t.save }));
      await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
      expect(updateSystemSettings.mock.calls[0][0]).toMatchObject({
        vendor_subscriptions_enabled: false,
      });
      await waitFor(() => expect(onSaved).toHaveBeenCalled());
      await waitFor(() =>
        expect(
          (
            screen.getByRole('checkbox', {
              name: t.systemVendorSubscriptionsEnabledLabel,
            }) as HTMLInputElement
          ).checked,
        ).toBe(false),
      );
    });
  });

  describe(`SystemSettings vendor account sharing [${locale}]`, () => {
    const masterToggle = () =>
      screen.getByRole('checkbox', {
        name: t.systemVendorAccountSharingEnabledLabel,
      }) as HTMLInputElement;
    const subscriptionToggle = () =>
      screen.getByRole('checkbox', {
        name: t.systemVendorSubscriptionSharingEnabledLabel,
      }) as HTMLInputElement;

    it('places both sharing toggles in the providers panel after the subscriptions toggle, OFF by default, with their notes', async () => {
      renderSystemSettings(makeSettings());
      const accounts = (await screen.findByLabelText(
        t.systemVendorAccountsEnabledLabel,
      )) as HTMLInputElement;
      const subscriptions = screen.getByRole('checkbox', {
        name: t.systemVendorSubscriptionsEnabledLabel,
      }) as HTMLInputElement;
      expect(masterToggle().checked).toBe(false);
      expect(subscriptionToggle().checked).toBe(false);
      expect(screen.getByText(t.systemVendorAccountSharingEnabledNote)).toBeInTheDocument();
      expect(screen.getByText(t.systemVendorSubscriptionSharingEnabledNote)).toBeInTheDocument();
      // Same panel, in this order: providers, subscriptions, sharing, subscription sharing.
      const checkboxes = within(accounts.closest('section') ?? document.body).getAllByRole(
        'checkbox',
      );
      const at = checkboxes.indexOf(subscriptions);
      expect(checkboxes.indexOf(masterToggle())).toBe(at + 1);
      expect(checkboxes.indexOf(subscriptionToggle())).toBe(at + 2);
    });

    it('renders both unchecked when the server does not send the fields (default off)', async () => {
      renderSystemSettings(
        makeSettings({
          vendor_account_sharing_enabled: undefined,
          vendor_subscription_sharing_enabled: undefined,
        }),
      );
      await screen.findByLabelText(t.systemVendorAccountsEnabledLabel);
      expect(masterToggle().checked).toBe(false);
      expect(subscriptionToggle().checked).toBe(false);
    });

    it('reflects the stored values', async () => {
      renderSystemSettings(
        makeSettings({
          vendor_account_sharing_enabled: true,
          vendor_subscription_sharing_enabled: true,
        }),
      );
      await screen.findByLabelText(t.systemVendorAccountsEnabledLabel);
      expect(masterToggle().checked).toBe(true);
      expect(subscriptionToggle().checked).toBe(true);
    });

    it('disables the subscription sharing toggle while the master is off and enables it once the master is switched on', async () => {
      renderSystemSettings(makeSettings());
      await screen.findByLabelText(t.systemVendorAccountsEnabledLabel);
      // Meaningful only with the master on: shown, but not editable.
      expect(subscriptionToggle()).toBeDisabled();
      expect(masterToggle()).toBeEnabled();

      fireEvent.click(masterToggle());
      expect(subscriptionToggle()).toBeEnabled();

      fireEvent.click(masterToggle());
      expect(subscriptionToggle()).toBeDisabled();
    });

    it('keeps a stored subscription sharing value while the master is off (disabled, not cleared)', async () => {
      const { updateSystemSettings } = renderSystemSettings(
        makeSettings({
          vendor_account_sharing_enabled: false,
          vendor_subscription_sharing_enabled: true,
        }),
      );
      await screen.findByLabelText(t.systemVendorAccountsEnabledLabel);
      expect(subscriptionToggle().checked).toBe(true);
      expect(subscriptionToggle()).toBeDisabled();

      const save = screen.getByRole('button', { name: t.save });
      await waitFor(() => expect(save).not.toBeDisabled());
      fireEvent.click(save);
      await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
      expect(updateSystemSettings.mock.calls[0][0]).toMatchObject({
        vendor_account_sharing_enabled: false,
        vendor_subscription_sharing_enabled: true,
      });
    });

    it('sends the stored values unchanged on a save that does not touch them', async () => {
      const { updateSystemSettings } = renderSystemSettings(makeSettings());
      const save = await screen.findByRole('button', { name: t.save });
      await waitFor(() => expect(save).not.toBeDisabled());
      fireEvent.click(save);
      await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
      expect(updateSystemSettings.mock.calls[0][0]).toMatchObject({
        vendor_account_sharing_enabled: false,
        vendor_subscription_sharing_enabled: false,
      });
    });

    it('saves both toggled values, notifies the shell and keeps them shown after the reset', async () => {
      const { updateSystemSettings, onSaved } = renderSystemSettings(makeSettings());
      await screen.findByLabelText(t.systemVendorAccountsEnabledLabel);
      fireEvent.click(masterToggle());
      fireEvent.click(subscriptionToggle());
      fireEvent.click(screen.getByRole('button', { name: t.save }));
      await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
      expect(updateSystemSettings.mock.calls[0][0]).toMatchObject({
        vendor_account_sharing_enabled: true,
        vendor_subscription_sharing_enabled: true,
      });
      // onSaved is what makes the shell re-read the flag, so the share UI follows live.
      await waitFor(() => expect(onSaved).toHaveBeenCalled());
      await waitFor(() => expect(masterToggle().checked).toBe(true));
      expect(subscriptionToggle().checked).toBe(true);
    });
  });

  describe(`SystemSettings Anthropic prompt caching [${locale}]`, () => {
    it('shows the toggle OFF by default, with its help text', async () => {
      renderSystemSettings(makeSettings());
      const toggle = (await screen.findByLabelText(
        t.settingsAnthropicPromptCaching,
      )) as HTMLInputElement;
      expect(toggle.checked).toBe(false);
      expect(screen.getByText(t.settingsAnthropicPromptCachingHelp)).toBeInTheDocument();
    });

    it('reflects the stored value', async () => {
      renderSystemSettings(makeSettings({ anthropic_prompt_caching_enabled: true }));
      const toggle = (await screen.findByLabelText(
        t.settingsAnthropicPromptCaching,
      )) as HTMLInputElement;
      expect(toggle.checked).toBe(true);
    });

    it('sends the stored value unchanged on a save that does not touch it', async () => {
      const { updateSystemSettings } = renderSystemSettings(makeSettings());
      const save = await screen.findByRole('button', { name: t.save });
      await waitFor(() => expect(save).not.toBeDisabled());
      fireEvent.click(save);
      await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
      expect(updateSystemSettings.mock.calls[0][0]).toMatchObject({
        anthropic_prompt_caching_enabled: false,
      });
    });

    it('saves the enabled toggle and keeps it shown after the form resets', async () => {
      const { updateSystemSettings, onSaved } = renderSystemSettings(makeSettings());
      fireEvent.click(await screen.findByLabelText(t.settingsAnthropicPromptCaching));
      fireEvent.click(screen.getByRole('button', { name: t.save }));
      await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
      expect(updateSystemSettings.mock.calls[0][0]).toMatchObject({
        anthropic_prompt_caching_enabled: true,
      });
      await waitFor(() => expect(onSaved).toHaveBeenCalled());
      await waitFor(() =>
        expect(
          (screen.getByLabelText(t.settingsAnthropicPromptCaching) as HTMLInputElement).checked,
        ).toBe(true),
      );
    });
  });

  describe(`SystemSettings vendor Codex client version [${locale}]`, () => {
    const versionField = async () =>
      (await screen.findByLabelText(
        t.systemVendorOpenAICodexClientVersionLabel,
      )) as HTMLInputElement;
    const saveButton = () => screen.getByRole('button', { name: t.save });

    it('shows the effective version with a note on why to raise it', async () => {
      renderSystemSettings(makeSettings({ vendor_openai_codex_client_version: '26.930.61225' }));

      const field = await versionField();
      expect(field.value).toBe('26.930.61225');
      expect(field).toHaveAttribute('aria-invalid', 'false');
      expect(screen.getByText(t.systemVendorOpenAICodexClientVersionNote)).toBeInTheDocument();
      // The help says what happens when it is stale.
      expect(t.systemVendorOpenAICodexClientVersionNote).toMatch(/OpenAI/);
    });

    it('does not re-send the loaded value on a save that does not touch it', async () => {
      // The loaded value is the EFFECTIVE one (the built-in default when none is
      // stored): sending it back would pin today's default.
      const { updateSystemSettings } = renderSystemSettings(makeSettings());
      await versionField();
      await waitFor(() => expect(saveButton()).not.toBeDisabled());

      fireEvent.click(saveButton());

      await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
      expect('vendor_openai_codex_client_version' in updateSystemSettings.mock.calls[0][0]).toBe(
        false,
      );
    });

    it('round-trips an edited version, trimmed, and shows what was saved', async () => {
      const { updateSystemSettings } = renderSystemSettings(makeSettings());
      const field = await versionField();

      fireEvent.change(field, { target: { value: ' 27.101.5 ' } });
      fireEvent.click(saveButton());

      await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
      expect(updateSystemSettings.mock.calls[0][0]).toMatchObject({
        vendor_openai_codex_client_version: '27.101.5',
      });
      await waitFor(() => expect(saveButton()).not.toBeDisabled());
      expect((await versionField()).value).toBe('27.101.5');
    });

    it('sends a blank value as "" so the backend resets to its default', async () => {
      const { updateSystemSettings } = renderSystemSettings(makeSettings());
      const field = await versionField();

      fireEvent.change(field, { target: { value: '' } });
      expect(field).toHaveAttribute('aria-invalid', 'false');
      fireEvent.click(saveButton());

      await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
      expect(updateSystemSettings.mock.calls[0][0]).toMatchObject({
        vendor_openai_codex_client_version: '',
      });
    });

    it.each([
      ['a leading v', 'v26.1'],
      ['a space inside', '26 1'],
      ['a leading letter', 'abc'],
      ['more than 64 characters', `1${'0'.repeat(64)}`],
    ])('flags a version with %s inline and does not save it', async (_why, bad) => {
      const { updateSystemSettings } = renderSystemSettings(makeSettings());
      const field = await versionField();

      fireEvent.change(field, { target: { value: bad } });

      expect(field).toHaveAttribute('aria-invalid', 'true');
      expect(
        screen.getByText(t.errorSystemVendorOpenAICodexClientVersionInvalid),
      ).toBeInTheDocument();
      expect(
        screen.queryByText(t.systemVendorOpenAICodexClientVersionNote),
      ).not.toBeInTheDocument();
      expect(saveButton()).toBeDisabled();
      fireEvent.click(saveButton());
      expect(updateSystemSettings).not.toHaveBeenCalled();

      // Correcting it brings Save back.
      fireEvent.change(field, { target: { value: '26.1' } });
      expect(field).toHaveAttribute('aria-invalid', 'false');
      expect(saveButton()).toBeEnabled();
    });

    it('shows a version the backend still refuses as the localized toast', async () => {
      const updateSystemSettings = vi.fn(async () => {
        throw new PortalApiError(
          400,
          'system.vendor_openai_codex_client_version_invalid',
          'codex client version must be 1-64 characters',
        );
      });
      renderSystemSettings(makeSettings(), {
        updateSystemSettings: updateSystemSettings as unknown as PortalApi['updateSystemSettings'],
      });
      const field = await versionField();

      fireEvent.change(field, { target: { value: '27.1' } });
      fireEvent.click(saveButton());

      expect(
        await screen.findByText(
          `system.vendor_openai_codex_client_version_invalid: ${t.errorSystemVendorOpenAICodexClientVersionInvalid}`,
        ),
      ).toBeInTheDocument();
      // The edit is kept so it can be corrected.
      expect(field.value).toBe('27.1');
    });
  });

  describe(`SystemSettings energy defaults [${locale}]`, () => {
    // energy_default_price_per_kwh is stored canonically in EUR; the price field
    // displays it converted into the current price_unit (default "eur_cent" per
    // makeSettings() => 0.3 EUR/kWh displays as "30").
    it('renders the energy-default fields with the current values (price shown in its unit) and includes them in the save payload', async () => {
      const { updateSystemSettings } = renderSystemSettings(
        makeSettings({
          energy_default_price_per_kwh: 0.3,
          energy_default_pue: 1.3,
          energy_default_wh_per_token: 0.002,
        }),
      );

      const priceField = (await screen.findByLabelText(
        t.settingsEnergyPricePerKwh,
      )) as HTMLInputElement;
      expect(priceField.value).toBe('30');
      const pueField = screen.getByLabelText(t.settingsEnergyPue) as HTMLInputElement;
      expect(pueField.value).toBe('1.3');
      const whField = screen.getByLabelText(t.settingsEnergyWhPerToken) as HTMLInputElement;
      expect(whField.value).toBe('0.002');

      fireEvent.change(priceField, { target: { value: '32' } });
      fireEvent.change(pueField, { target: { value: '1.4' } });
      fireEvent.change(whField, { target: { value: '0.0025' } });

      const save = screen.getByRole('button', { name: t.save });
      await waitFor(() => expect(save).not.toBeDisabled());
      fireEvent.click(save);

      await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
      expect(updateSystemSettings.mock.calls[0][0]).toMatchObject({
        energy_default_price_per_kwh: 0.32,
        energy_default_price_unit: 'eur_cent',
        energy_default_pue: 1.4,
        energy_default_wh_per_token: 0.0025,
      });
    });

    it('disables save when an energy default is negative', async () => {
      renderSystemSettings(makeSettings({ energy_default_price_per_kwh: 0.3 }));

      const priceField = (await screen.findByLabelText(
        t.settingsEnergyPricePerKwh,
      )) as HTMLInputElement;
      const save = screen.getByRole('button', { name: t.save });

      fireEvent.change(priceField, { target: { value: '-0.1' } });
      expect(save).toBeDisabled();

      fireEvent.change(priceField, { target: { value: '30' } });
      expect(save).not.toBeDisabled();
    });
  });

  describe(`SystemSettings currency factor + price unit [${locale}]`, () => {
    it('saves energy_default_price_per_kwh normalized to EUR when entering a value in eur_cent', async () => {
      const { updateSystemSettings } = renderSystemSettings(
        makeSettings({
          energy_default_price_per_kwh: 0,
          energy_default_price_unit: 'eur_cent',
          currency_usd_per_eur: 1.1,
        }),
      );

      const priceField = (await screen.findByLabelText(
        t.settingsEnergyPricePerKwh,
      )) as HTMLInputElement;
      fireEvent.change(priceField, { target: { value: '30' } });

      const save = screen.getByRole('button', { name: t.save });
      await waitFor(() => expect(save).not.toBeDisabled());
      fireEvent.click(save);

      await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
      expect(updateSystemSettings.mock.calls[0][0]).toMatchObject({
        energy_default_price_per_kwh: 0.3,
        energy_default_price_unit: 'eur_cent',
      });
    });

    it('round-trips the conversion-factor field into the save payload', async () => {
      const { updateSystemSettings } = renderSystemSettings(
        makeSettings({ currency_usd_per_eur: 0 }),
      );

      const factorField = (await screen.findByLabelText(
        t.systemCurrencyFactor,
      )) as HTMLInputElement;
      expect(factorField.value).toBe('0');
      fireEvent.change(factorField, { target: { value: '1.1' } });

      const save = screen.getByRole('button', { name: t.save });
      await waitFor(() => expect(save).not.toBeDisabled());
      fireEvent.click(save);

      await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
      expect(updateSystemSettings.mock.calls[0][0]).toMatchObject({ currency_usd_per_eur: 1.1 });
    });

    it('shows the active price list with its source URL and the three actions', async () => {
      renderSystemSettings(makeSettings());
      expect(await screen.findByText(t.settingsPriceListTitle)).toBeInTheDocument();
      expect(
        await screen.findByText(
          `${t.settingsPriceListSourceBuiltin('abc1234', '2026-12-01')}, ${t.settingsPriceListModelCount(812)}`,
        ),
      ).toBeInTheDocument();
      expect(
        (screen.getByLabelText(t.settingsPriceListSourceUrlLabel) as HTMLInputElement).value,
      ).toBe('https://example.test/default.json');
      expect(screen.getByRole('button', { name: t.settingsPriceListLoad })).toBeEnabled();
      expect(screen.getByRole('button', { name: t.settingsPriceListUpload })).toBeEnabled();
      // Nothing to reset while the built-in list is active.
      expect(screen.getByRole('button', { name: t.settingsPriceListReset })).toBeDisabled();
    });

    it('stores an edited source URL, loads the list and shows the new source', async () => {
      const loaded: PriceListStatus = {
        source: 'url',
        source_ref: 'https://prices.test/p.json',
        loaded_at: '2026-12-05T10:00:00Z',
        model_count: 5,
        source_url: 'https://prices.test/p.json',
      };
      const { fakeApi, updateSystemSettings } = renderSystemSettings(makeSettings(), {
        loadPriceList: vi.fn(async () => loaded),
      });
      const urlField = await screen.findByLabelText(t.settingsPriceListSourceUrlLabel);
      fireEvent.change(urlField, { target: { value: ' https://prices.test/p.json ' } });
      fireEvent.click(screen.getByRole('button', { name: t.settingsPriceListLoad }));

      expect(
        await screen.findByText(
          `${t.settingsPriceListSourceUrl('https://prices.test/p.json', '2026-12-05')}, ${t.settingsPriceListModelCount(5)}`,
        ),
      ).toBeInTheDocument();
      expect(updateSystemSettings).toHaveBeenCalledWith({
        pricing_source_url: 'https://prices.test/p.json',
      });
      expect(fakeApi.loadPriceList).toHaveBeenCalledTimes(1);
      expect(screen.getByRole('button', { name: t.settingsPriceListReset })).toBeEnabled();
    });

    it('shows the backend error text when loading fails', async () => {
      renderSystemSettings(makeSettings(), {
        loadPriceList: vi.fn(async () => {
          throw new PortalApiError(
            502,
            'price_list.fetch_failed',
            'price_list.fetch_failed: HTTP 404',
          );
        }),
      });
      fireEvent.click(await screen.findByRole('button', { name: t.settingsPriceListLoad }));
      expect(await screen.findByRole('alert')).toHaveTextContent('HTTP 404');
      // The previous source stays on display.
      expect(
        screen.getByText(
          `${t.settingsPriceListSourceBuiltin('abc1234', '2026-12-01')}, ${t.settingsPriceListModelCount(812)}`,
        ),
      ).toBeInTheDocument();
    });

    it('uploads a chosen file and resets to the built-in list', async () => {
      const uploaded: PriceListStatus = {
        source: 'upload',
        source_ref: 'mine.json',
        loaded_at: '2026-12-05T10:00:00Z',
        model_count: 2,
        source_url: 'https://example.test/default.json',
      };
      const uploadPriceList = vi.fn(async () => uploaded);
      const resetPriceList = vi.fn(async () => builtinPriceList);
      renderSystemSettings(makeSettings(), { uploadPriceList, resetPriceList });
      const input = (await screen.findByTestId('price-list-file')) as HTMLInputElement;
      const file = new File(['{}'], 'mine.json', { type: 'application/json' });
      fireEvent.change(input, { target: { files: [file] } });

      expect(
        await screen.findByText(
          `${t.settingsPriceListSourceUpload('mine.json', '2026-12-05')}, ${t.settingsPriceListModelCount(2)}`,
        ),
      ).toBeInTheDocument();
      expect(uploadPriceList).toHaveBeenCalledWith(file);

      fireEvent.click(screen.getByRole('button', { name: t.settingsPriceListReset }));
      expect(
        await screen.findByText(
          `${t.settingsPriceListSourceBuiltin('abc1234', '2026-12-01')}, ${t.settingsPriceListModelCount(812)}`,
        ),
      ).toBeInTheDocument();
      expect(resetPriceList).toHaveBeenCalledTimes(1);
    });

    it('edits the model price list and saves it as JSON in USD per 1M tokens', async () => {
      const { updateSystemSettings } = renderSystemSettings(makeSettings());

      expect(await screen.findByText(t.settingsModelPricesTitle)).toBeInTheDocument();
      expect(
        screen.getByText(t.settingsPriceListSnapshot('abc1234', '2026-12-01')),
      ).toBeInTheDocument();

      fireEvent.click(screen.getByRole('button', { name: t.settingsModelPricesAdd }));
      fireEvent.change(screen.getByLabelText(t.settingsModelPricesModel), {
        target: { value: 'x-model' },
      });
      fireEvent.change(screen.getByLabelText(t.settingsModelPricesInput), {
        target: { value: '3' },
      });

      // Output is required: an incomplete row blocks Save.
      const save = screen.getByRole('button', { name: t.save });
      expect(save).toBeDisabled();
      expect(screen.getByText(t.settingsModelPricesInvalid)).toBeInTheDocument();

      fireEvent.change(screen.getByLabelText(t.settingsModelPricesOutput), {
        target: { value: '15' },
      });
      fireEvent.change(screen.getByLabelText(t.settingsModelPricesCacheRead), {
        target: { value: '0.3' },
      });
      await waitFor(() => expect(save).not.toBeDisabled());
      fireEvent.click(save);

      await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
      const sent = updateSystemSettings.mock.calls[0][0] as {
        vendor_model_price_overrides: string;
      };
      expect(JSON.parse(sent.vendor_model_price_overrides)).toEqual({
        'x-model': { input: 3, output: 15, cache_read: 0.3 },
      });
    });

    it('does not send the price list unless it was edited', async () => {
      const { updateSystemSettings } = renderSystemSettings(
        makeSettings({
          vendor_model_price_overrides: '{"x-model":{"input":3,"output":15}}',
        }),
      );
      expect(
        ((await screen.findByLabelText(t.settingsModelPricesModel)) as HTMLInputElement).value,
      ).toBe('x-model');
      const save = screen.getByRole('button', { name: t.save });
      await waitFor(() => expect(save).not.toBeDisabled());
      fireEvent.click(save);
      await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
      expect(updateSystemSettings.mock.calls[0][0]).not.toHaveProperty(
        'vendor_model_price_overrides',
      );
    });

    it('re-displays the same underlying price after switching units, without reinterpreting the typed number', async () => {
      const { updateSystemSettings } = renderSystemSettings(
        makeSettings({
          energy_default_price_per_kwh: 0,
          energy_default_price_unit: 'eur_cent',
          currency_usd_per_eur: 0,
        }),
      );

      const priceField = (await screen.findByLabelText(
        t.settingsEnergyPricePerKwh,
      )) as HTMLInputElement;
      fireEvent.change(priceField, { target: { value: '30' } });

      const unitField = await screen.findByLabelText(t.priceUnitLabel);
      fireEvent.mouseDown(unitField);
      fireEvent.click(await screen.findByRole('option', { name: t.currencyUnitEur }));

      // 30 eur_cent == 0.3 EUR -> switching to "eur" must re-display "0.3", not "30".
      expect(priceField.value).toBe('0.3');

      const save = screen.getByRole('button', { name: t.save });
      await waitFor(() => expect(save).not.toBeDisabled());
      fireEvent.click(save);

      await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
      expect(updateSystemSettings.mock.calls[0][0]).toMatchObject({
        energy_default_price_per_kwh: 0.3,
        energy_default_price_unit: 'eur',
      });
    });

    it('hides USD units when the conversion factor is 0', async () => {
      renderSystemSettings(makeSettings({ currency_usd_per_eur: 0 }));
      const unitField = await screen.findByLabelText(t.priceUnitLabel);
      fireEvent.mouseDown(unitField);
      expect(screen.queryByRole('option', { name: t.currencyUnitUsd })).not.toBeInTheDocument();
      expect(screen.queryByRole('option', { name: t.currencyUnitUsdCent })).not.toBeInTheDocument();
    });

    // Review finding (MEDIUM, data-loss): a stored USD default price unit with
    // the conversion factor at 0 (USD unavailable) must degrade to eur_cent for
    // display/save — never show/save 0 (fromEur(x,"usd",0)===0) and never leave
    // the unit Select out of its own option set (which excludes USD at factor 0).
    it('degrades a stored USD price unit to eur_cent when the conversion factor is 0 (no data loss)', async () => {
      const { updateSystemSettings } = renderSystemSettings(
        makeSettings({
          energy_default_price_unit: 'usd',
          energy_default_price_per_kwh: 0.3,
          currency_usd_per_eur: 0,
        }),
      );

      // The stored unit is "usd", but the factor is 0 -> the field must show the
      // eur_cent-converted price (30), never 0 (which fromEur(0.3,"usd",0) would give).
      const priceField = (await screen.findByLabelText(
        t.settingsEnergyPricePerKwh,
      )) as HTMLInputElement;
      expect(priceField.value).toBe('30');

      // The unit Select must show the degraded eur_cent option, never a blank/
      // out-of-range "usd".
      const unitField = screen.getByRole('combobox', { name: t.priceUnitLabel });
      expect(unitField).toHaveTextContent(t.currencyUnitEurCent);

      const save = screen.getByRole('button', { name: t.save });
      await waitFor(() => expect(save).not.toBeDisabled());
      fireEvent.click(save);

      await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
      // Must round-trip the original 0.3 EUR (via eur_cent "30"), never 0 and
      // never the raw stored "usd" unit.
      expect(updateSystemSettings.mock.calls[0][0]).toMatchObject({
        energy_default_price_per_kwh: 0.3,
        energy_default_price_unit: 'eur_cent',
      });
    });
  });

  describe(`SystemSettings NetBird enable checkbox [${locale}]`, () => {
    it('renders ONLY the NetBird enable checkbox — url/groups/token/test live in the separate NetbirdSettings view', async () => {
      renderSystemSettings(makeSettings());
      expect((await screen.findAllByText(t.settingsNetbirdTitle)).length).toBeGreaterThan(0);
      await screen.findByLabelText(t.settingsNetbirdEnable);
      expect(screen.queryByLabelText(t.settingsNetbirdUrl)).not.toBeInTheDocument();
      expect(screen.queryByLabelText(t.settingsNetbirdToken)).not.toBeInTheDocument();
      expect(screen.queryByRole('button', { name: t.settingsNetbirdTest })).not.toBeInTheDocument();
      expect(
        screen.queryByRole('combobox', { name: t.settingsNetbirdGroups }),
      ).not.toBeInTheDocument();
    });

    it('saves netbird_enabled only — no url/token/groups nor any operational NetBird field', async () => {
      const { updateSystemSettings } = renderSystemSettings(
        makeSettings({ netbird_enabled: false }),
      );

      const toggle = (await screen.findByLabelText(t.settingsNetbirdEnable)) as HTMLInputElement;
      expect(toggle).not.toBeChecked();
      fireEvent.click(toggle);
      expect(toggle).toBeChecked();

      const save = screen.getByRole('button', { name: t.save });
      await waitFor(() => expect(save).not.toBeDisabled());
      fireEvent.click(save);

      await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
      const body = updateSystemSettings.mock.calls[0][0] as Record<string, unknown>;
      expect(body).toMatchObject({ netbird_enabled: true });
      // The module-config (url/groups/token) AND operational NetBird fields all
      // belong to the separate NetbirdSettings save, not this one — the two
      // payloads must stay disjoint.
      expect(body).not.toHaveProperty('netbird_url');
      expect(body).not.toHaveProperty('netbird_groups');
      expect(body).not.toHaveProperty('netbird_token');
      expect(body).not.toHaveProperty('netbird_only');
      expect(body).not.toHaveProperty('netbird_gateway_peer_id');
      expect(body).not.toHaveProperty('netbird_gateway_peer_name');
      expect(body).not.toHaveProperty('netbird_manage_policies');
      expect(body).not.toHaveProperty('netbird_policy_scope');
      expect(body).not.toHaveProperty('netbird_deny_by_default');
      expect(body).not.toHaveProperty('netbird_deny_by_default_enforce');
      expect(body).not.toHaveProperty('netbird_peer_sync_interval_seconds');
      expect(body).not.toHaveProperty('netbird_reconcile_interval_seconds');
      expect(body).not.toHaveProperty('netbird_allow_ping_gateway');
      expect(body).not.toHaveProperty('netbird_allow_ping_all_servers');
    });

    it('save is never gated on url/token config — an enabled-but-unconfigured module can still be saved', async () => {
      const { updateSystemSettings } = renderSystemSettings(
        makeSettings({ netbird_enabled: true, netbird_url: '', netbird_token_set: false }),
      );
      const toggle = await screen.findByLabelText(t.settingsNetbirdEnable);
      const save = screen.getByRole('button', { name: t.save });
      expect(save).not.toBeDisabled();
      fireEvent.click(toggle);
      fireEvent.click(save);
      await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
      expect(updateSystemSettings.mock.calls[0][0]).toMatchObject({ netbird_enabled: false });
    });
  });

  describe(`SystemSettings resource_provisioning_enforce (Phase 2, spec 2026-08-12-resource-groups-phase-2-provisioning) [${locale}]`, () => {
    it('renders the checkbox unchecked and saves resource_provisioning_enforce:true', async () => {
      const { updateSystemSettings } = renderSystemSettings(
        makeSettings({ resource_provisioning_enforce: false }),
      );

      const toggle = await screen.findByLabelText(t.settingsResourceProvisioningEnforceLabel);
      expect(toggle).not.toBeChecked();
      fireEvent.click(toggle);
      expect(toggle).toBeChecked();

      const save = screen.getByRole('button', { name: t.save });
      await waitFor(() => expect(save).not.toBeDisabled());
      fireEvent.click(save);

      await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
      expect(updateSystemSettings.mock.calls[0][0]).toMatchObject({
        resource_provisioning_enforce: true,
      });
    });

    it('renders already-checked when the loaded setting is on, and saves the flag back off', async () => {
      const { updateSystemSettings } = renderSystemSettings(
        makeSettings({ resource_provisioning_enforce: true }),
      );

      const toggle = await screen.findByLabelText(t.settingsResourceProvisioningEnforceLabel);
      expect(toggle).toBeChecked();
      fireEvent.click(toggle);
      expect(toggle).not.toBeChecked();

      const save = screen.getByRole('button', { name: t.save });
      await waitFor(() => expect(save).not.toBeDisabled());
      fireEvent.click(save);

      await waitFor(() => expect(updateSystemSettings).toHaveBeenCalled());
      expect(updateSystemSettings.mock.calls[0][0]).toMatchObject({
        resource_provisioning_enforce: false,
      });
    });
  });
}
