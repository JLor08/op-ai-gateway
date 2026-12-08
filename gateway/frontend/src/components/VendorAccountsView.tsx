// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useRef, useState, type SubmitEvent } from 'react';
import { Alert, Box, Button, Checkbox, FormControlLabel, Typography } from '@mui/material';
import AddIcon from '@mui/icons-material/Add';
import DeleteIcon from '@mui/icons-material/Delete';
import ListAltIcon from '@mui/icons-material/ListAlt';
import type { VendorAccount, VendorModelsRefresh, VendorUsageRefresh } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { formatPortalError } from './shared/format';
import { useResource } from './shared/useResource';
import { PageTitle } from './shared/PageTitle';
import { Panel } from './shared/Panel';
import { Field } from './shared/Field';
import { SelectField } from './shared/SelectField';
import { StatusChip } from './shared/StatusChip';
import { Breadcrumbs } from './shared/Breadcrumbs';
import { ConfirmDialog } from './shared/ConfirmDialog';
import { ListTable, listTableLabels, type ListColumn } from './shared/ListTable';
import type { RowAction } from './shared/RowActionsMenu';
import { useToast } from './shared/ToastProvider';
import { authTypeLabel, vendorLabel } from './shared/vendorLabel';
import { vendorStatusBadge, vendorStatusLabel } from './shared/vendorStatus';
import { isValidBaseUrl, isValidModelPrefix, normalizeModelPrefix } from './shared/vendorInputs';
import {
  defaultBaseUrl,
  isConfigurableRootVendor,
  CONFIGURABLE_ROOT_VENDORS,
} from './shared/vendorPresets';
import { vendorAccountAccess } from './shared/vendorAccountAccess';
import { VendorAccountModels } from './VendorAccountModels';
import { VendorAccountReadOnlyDetail } from './VendorAccountReadOnlyDetail';
import { VendorAccountGroupsSection } from './VendorAccountGroupsSection';
import { VendorAccountResourceGroupsSection } from './VendorAccountResourceGroupsSection';
import { VendorAccountDecisionEmulationPanel } from './VendorAccountDecisionEmulationPanel';
import { VendorAccountSharePanel, VendorAccountSharingOffPanel } from './VendorAccountSharePanel';
import { VendorAccountCostsPanel } from './VendorAccountCostsPanel';
import { VendorAccountPricePanel } from './VendorAccountPricePanel';
import { VendorAccountLimitsPanel } from './VendorAccountLimitsPanel';
import { hasActiveUsagePull, VendorAccountUsageSection } from './VendorAccountUsagePanel';
import { isCreditPlan } from '../vendorCost';
import { VendorConnectionTest } from './VendorConnectionTest';
import { VendorSubscriptionConnect } from './VendorSubscriptionConnect';

type Mode = 'list' | 'create' | { kind: 'detail'; account: VendorAccount };

// The vendors and authentication types a user can create an account for. An
// api_key account is created with its key; a subscription account is created
// disconnected and connected from its detail view (VendorSubscriptionConnect).
// openai and anthropic offer both; the configurable-root vendors (x.ai,
// OpenRouter, Kilo, Gemini, native Gemini and Custom) are api-key only and carry a
// base URL.
const VENDORS: VendorAccount['vendor'][] = ['openai', 'anthropic', ...CONFIGURABLE_ROOT_VENDORS];
const AUTH_TYPES: VendorAccount['auth_type'][] = ['api_key', 'subscription'];

// Whether the account holds a credential, whichever auth type it uses.
function hasCredential(account: VendorAccount): boolean {
  return account.api_key_set || account.subscription_connected;
}

/**
 * Vendor accounts ("Anbieter"): the signed-in user's OWN accounts at external
 * AI vendors, kept as a CRUD list -> create form -> detail (rename / status /
 * key rotation / delete). Every authenticated user manages their own accounts,
 * so there is no role gate (the backend answers 404 for a stranger's id).
 *
 * An owner who is an admin may SHARE an account (#183, spec 2026-10-15): the
 * list then also carries the accounts the user co-manages and the ones they can
 * only borrow through a resource group, and the detail view is tiered by what
 * vendorAccountAccess says the viewer may do. The owner sees everything; a
 * co-manager (CM) sees the same view without what the backend refuses them (the
 * credential, the api key and the delete at `shared`; the credential-opening
 * test, refresh and usage pull on a SUBSCRIPTION account); a member sees a
 * read-only, minimal view (VendorAccountReadOnlyDetail). The "Sharing" area
 * (VendorAccountSharePanel) holds the share level and the management groups, and
 * the OWNER of a shared account also gets the resource-group link
 * (VendorAccountResourceGroupsSection), a join/leave switch table. While the
 * vendor_account_sharing_enabled master flag is off (`sharingEnabled`) none of
 * those sharing controls is offered, since the backend answers each 409 and every
 * account behaves as personal: a notice (VendorAccountSharingOffPanel) stands in
 * for the sharing area, an already-shared account stays readable, and the owner's
 * own account management is untouched.
 *
 * The API key is a WRITE-ONLY secret, following ApplicationSection's api-token
 * pattern: the DTO only says `api_key_set`, never the value, so the detail
 * field starts empty and shows a "set" placeholder; a typed value replaces the
 * stored key, the Clear button commits "" on Save, and an untouched field
 * omits `api_key` from the PATCH so the stored key is kept.
 *
 * A subscription account has no key: it is created disconnected (the create
 * form then opens its detail view) and connected from the detail view's
 * "connect subscription" panel, which only ever sees `subscription_connected`.
 *
 * A configurable-root account (x.ai, OpenRouter, Kilo, Gemini, native Gemini,
 * Custom) is api-key only -- the create form hides the authentication select for it -- and
 * carries a base URL: an optional create-form field (blank = the preset's default
 * root, shown as the placeholder; required for Custom) validated inline. The base
 * URL is IMMUTABLE, so the detail view shows it read-only and a save never sends
 * it.
 *
 * An account may carry a model prefix (an optional input on the create form and
 * the settings panel, validated inline against the shape the backend accepts):
 * every model it serves is then listed and requested as prefix + the vendor's
 * id. The detail view's "Models" panel (VendorAccountModels) lists the current
 * models and refreshes them from the vendor. Saving the settings always sends the
 * prefix -- the backend re-labels the account's models on any request that carries
 * one, which also heals rows a failed earlier re-label left behind -- and a failed
 * save re-reads the account, so the view shows what was truly persisted.
 *
 * The detail view also shows a "Check credentials" panel
 * (VendorConnectionTest): a "Test connection" button whose verdict is about the
 * stored credential only, not about any model -- and a "Usage & limits" panel
 * (VendorAccountUsageSection) for any account that can have a rate-limit
 * snapshot: an api key or a connected subscription. The panel is always there for
 * such an account (its limits, or an empty-state line) and shows only the limits
 * the vendor actually reports; it reads the snapshot from the single-account GET so
 * it can re-read it on its own. A connected OpenAI or Anthropic subscription and an
 * OpenRouter or Kilo api key -- the accounts the gateway can actively ask -- also get a
 * "Refresh" button (a forced usage refresh, independent of the models refresh) and
 * one on-view refresh when the detail opens.
 */
export function VendorAccountsView({
  t,
  api,
  isAdmin,
  sharingEnabled,
  subscriptionSharingEnabled = false,
  subscriptionsEnabled = true,
}: Readonly<{
  t: Translation;
  // Whether the signed-in user is an admin or system_admin right now: only an admin
  // owner is offered the raise of an account's share level.
  isAdmin: boolean;
  // The vendor_account_sharing_enabled master switch (off by default). While it is
  // off every account behaves as personal and the backend answers the share-level,
  // management-group and resource-group endpoints 409, so the sharing area, the
  // management-group editor and the resource-group link are not offered: a notice
  // stands in for them. Only what creates or changes sharing is gated; the owner's
  // own account management (credentials, name, status, prefix, the upstream panels)
  // and the member's read view are not.
  sharingEnabled: boolean;
  // The vendor_subscription_sharing_enabled switch (off by default, #236): whether a
  // SUBSCRIPTION account may be raised to Shared. While it is off the backend answers
  // that raise 409, so a personal subscription account is not offered it. It only
  // narrows `sharingEnabled`, and is moot while that is off.
  subscriptionSharingEnabled?: boolean;
  // The vendor_subscriptions_enabled system switch (on by default). While it is
  // off every subscription account is shown inactive with a notice: the backend
  // no longer routes it, nor lets it be created or connected, but it stays listed.
  // The UI follows suit: the create form disables the Subscription option and the
  // detail view drops the connect panel, so nothing invites a request that would
  // be refused with a 409.
  subscriptionsEnabled?: boolean;
  api: Pick<
    PortalApi,
    | 'vendorAccounts'
    | 'usableVendorAccounts'
    | 'createVendorAccount'
    | 'updateVendorAccount'
    | 'deleteVendorAccount'
    | 'connectVendorAccountImport'
    | 'beginVendorAccountConnect'
    | 'completeVendorAccountConnect'
    | 'beginVendorAccountDeviceConnect'
    | 'pollVendorAccountDeviceConnect'
    | 'vendorAccount'
    | 'testConnection'
    | 'refreshModels'
    | 'refreshUsage'
    | 'getVendorAccountPrice'
    | 'setVendorAccountPrice'
    | 'getVendorAccountLimits'
    | 'setVendorAccountLimits'
    | 'myVendorLimits'
    | 'getVendorAccountCosts'
    | 'setVendorAccountShareLevel'
    | 'setVendorAccountShareUsage'
    | 'setVendorAccountDecisionEmulation'
    | 'setVendorAccountAdminGroups'
    | 'vendorAccountAdminGroupCandidates'
    | 'vendorAccountResourceGroups'
    | 'joinVendorAccountResourceGroup'
    | 'leaveVendorAccountResourceGroup'
    | 'vendorAccountGroups'
    | 'createVendorAccountGroup'
    | 'updateVendorAccountGroup'
    | 'deleteVendorAccountGroup'
    | 'setVendorAccountGroupMembers'
  >;
}>) {
  const { showError, showSuccess } = useToast();
  const {
    data: accountsData,
    setData: setAccountsData,
    loading,
    error,
  } = useResource(() => api.vendorAccounts().then((r) => r.data), [api, t], t, {
    trackLoading: false,
  });
  useEffect(() => {
    if (error) showError(error);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [error]);
  const accounts = accountsData ?? [];
  // A subscription account is unusable while the subscriptions switch is off;
  // an api_key account never is.
  const subscriptionBlocked = (account: VendorAccount) =>
    !subscriptionsEnabled && account.auth_type === 'subscription';
  // The status a row shows AND filters on: a blocked subscription account that is
  // stored active reads disabled (it cannot be used until the switch is back on).
  // A stored disabled or needs_reconnect status is kept as it is: needs_reconnect
  // is system-managed and must not be masked, or its reconnect hint would vanish.
  const effectiveStatus = (account: VendorAccount) =>
    subscriptionBlocked(account) && account.status === 'active' ? 'disabled' : account.status;

  const [mode, setMode] = useState<Mode>('list');
  // The latest mode, for callbacks an async connect holds across renders: the
  // closure it captured would still see the detail view it was started from.
  const modeRef = useRef<Mode>(mode);
  useEffect(() => {
    modeRef.current = mode;
  }, [mode]);
  const [busy, setBusy] = useState(false);
  // Bumped after every models refresh and every explicit usage refresh that the
  // gateway answered: both pull the vendor's usage, which changes neither the
  // account's id nor its updated_at, so the usage panel needs this to know it
  // should read again.
  const [usageRefreshes, setUsageRefreshes] = useState(0);
  const [confirmingDeleteId, setConfirmingDeleteId] = useState('');

  // Form state, shared by the create form and the detail view's settings panel.
  const [name, setName] = useState('');
  const [status, setStatus] = useState('active');
  const [vendor, setVendor] = useState<string>('openai');
  // Create only: api_key | subscription (immutable once created).
  const [authType, setAuthType] = useState<string>('api_key');
  // Create: the plain api-key field. Detail: the write-only replace input
  // (empty = keep the stored key) and the pending-clear flag.
  const [apiKey, setApiKey] = useState('');
  const [keyCleared, setKeyCleared] = useState(false);
  // The optional model prefix, as typed (create and detail); trimmed on send.
  const [modelPrefix, setModelPrefix] = useState('');
  const modelPrefixValid = isValidModelPrefix(modelPrefix);
  // Create only: the root URL of a configurable-root account, as typed (trimmed
  // on send; immutable once created, so the detail view never edits it).
  const [baseUrl, setBaseUrl] = useState('');
  const baseUrlValid = isValidBaseUrl(baseUrl);
  // Create only: share the usage figures with members (on by default for a new account).
  const [shareUsage, setShareUsage] = useState(true);
  const rootVendor = isConfigurableRootVendor(vendor);
  // Custom has no default root, so a blank base URL cannot be created.
  const baseUrlMissing = vendor === 'openai_compatible' && baseUrl.trim() === '';
  // A configurable-root vendor is api-key only, whatever the select last said --
  // and so is every vendor while the subscriptions switch is off (a subscription
  // create would only be refused with a 409).
  const createAuthType = rootVendor || !subscriptionsEnabled ? 'api_key' : authType;
  const baseUrlNote =
    vendor === 'openai_compatible' ? t.vendorAccountBaseUrlCustomNote : t.vendorAccountBaseUrlNote;

  function resetKeyInput() {
    setApiKey('');
    setKeyCleared(false);
  }

  function openCreate() {
    setName('');
    setVendor('openai');
    setAuthType('api_key');
    setModelPrefix('');
    setBaseUrl('');
    setShareUsage(true);
    resetKeyInput();
    setMode('create');
  }

  function openDetail(account: VendorAccount) {
    setName(account.name);
    setStatus(account.status);
    setModelPrefix(account.model_prefix);
    resetKeyInput();
    setMode({ kind: 'detail', account });
  }

  function backToList() {
    // Never carry a typed secret across views.
    resetKeyInput();
    setMode('list');
  }

  async function submitCreate(event: SubmitEvent<HTMLFormElement>) {
    event.preventDefault();
    // A malformed prefix or base URL (or a missing one for Custom) is already
    // flagged inline; never round-trip it for a 400.
    if (!modelPrefixValid || !baseUrlValid || baseUrlMissing) return;
    setBusy(true);
    try {
      // An empty prefix is simply omitted (= none).
      const prefix = normalizeModelPrefix(modelPrefix);
      const prefixField = prefix === '' ? {} : { model_prefix: prefix };
      // The base URL only exists for a configurable-root vendor; left blank it is
      // omitted and the backend applies the preset's default root.
      const base = baseUrl.trim();
      const baseUrlField = rootVendor && base !== '' ? { base_url: base } : {};
      // A subscription account carries no key: it is created disconnected.
      const created = await api.createVendorAccount(
        createAuthType === 'subscription'
          ? {
              vendor,
              auth_type: 'subscription',
              name,
              share_usage_with_members: shareUsage,
              ...prefixField,
            }
          : {
              vendor,
              auth_type: 'api_key',
              name,
              api_key: apiKey,
              share_usage_with_members: shareUsage,
              ...prefixField,
              ...baseUrlField,
            },
      );
      setAccountsData((current) => [...(current ?? []), created]);
      if (created.auth_type === 'subscription') {
        // Straight to the detail view, where the account is connected.
        openDetail(created);
      } else {
        backToList();
      }
    } catch (err) {
      showError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  }

  async function saveSettings() {
    if (typeof mode === 'string' || mode.kind !== 'detail') return;
    // A malformed prefix is already flagged inline; never round-trip it for a 400.
    if (!modelPrefixValid) return;
    const before = accounts.find((a) => a.id === mode.account.id) ?? mode.account;
    setBusy(true);
    try {
      // Key sentinel: a pending clear -> "" (clear); a typed value -> replace;
      // otherwise omit the field so the stored key is kept.
      let apiKeyPatch: { api_key?: string } = {};
      if (keyCleared) {
        apiKeyPatch = { api_key: '' };
      } else if (apiKey !== '') {
        apiKeyPatch = { api_key: apiKey };
      }
      const updated = await api.updateVendorAccount(before.id, {
        name,
        status,
        // Always sent, even unchanged: it makes the backend re-label the models.
        model_prefix: normalizeModelPrefix(modelPrefix),
        ...apiKeyPatch,
      });
      setAccountsData((current) => (current ?? []).map((a) => (a.id === updated.id ? updated : a)));
      setMode({ kind: 'detail', account: updated });
      setStatus(updated.status);
      setModelPrefix(updated.model_prefix);
      resetKeyInput();
      showSuccess(t.save);
    } catch (err) {
      showError(formatPortalError(err, t));
      await reloadAfterFailedSave(before);
    } finally {
      setBusy(false);
    }
  }

  // A save that failed may still have written: the backend persists the account
  // BEFORE it re-labels its models, so an error on that follow-on step leaves the
  // new name, status and prefix stored. Re-read the account, so the list, the
  // model list and (when the row was in fact written) the form show what is truly
  // persisted rather than what was typed. A row that was not written (a refused
  // value) keeps what the user typed, so it can be corrected. A re-read that fails
  // too changes nothing: the error toast above already says what went wrong.
  async function reloadAfterFailedSave(before: VendorAccount) {
    let fresh: VendorAccount;
    try {
      fresh = await api.vendorAccount(before.id);
    } catch {
      return;
    }
    accountRefreshed(fresh);
    const current = modeRef.current;
    if (typeof current === 'string' || current.kind !== 'detail') return;
    if (current.account.id !== fresh.id || fresh.updated_at === before.updated_at) return;
    setName(fresh.name);
    setStatus(fresh.status);
    setModelPrefix(fresh.model_prefix);
    resetKeyInput();
  }

  // A connect succeeded: the account now reads as connected (and active), so
  // refresh it in the list. When the user is still on that account's detail view,
  // re-seed it too -- only the status select from the server; an unsaved rename in
  // the settings form is left alone. A connect that completes after the user has
  // navigated away (back to the list, or into another account) must NOT touch the
  // view: it would re-open the wrong account, and a later Save would PATCH the
  // wrong name/status onto it.
  function accountConnected(updated: VendorAccount) {
    setAccountsData((current) => (current ?? []).map((a) => (a.id === updated.id ? updated : a)));
    const current = modeRef.current;
    if (typeof current === 'string' || current.kind !== 'detail') return;
    if (current.account.id !== updated.id) return;
    setMode({ kind: 'detail', account: updated });
    setStatus(updated.status);
  }

  // The models were refreshed (or the account was re-read after a failed save):
  // the account in the list is replaced, and when the user is still on that
  // account's detail view, so is the one it shows. The settings form is left
  // alone -- an unsaved rename or prefix survives -- except for the status select,
  // and only when the status itself changed: a refresh that finds the account's
  // refresh token rejected flips it to needs_reconnect, and a Save with the stale
  // select value would otherwise quietly re-activate it. Like accountConnected,
  // it must not touch the view of an account the user has since left.
  function accountRefreshed(updated: VendorAccount) {
    setAccountsData((current) => (current ?? []).map((a) => (a.id === updated.id ? updated : a)));
    const current = modeRef.current;
    if (typeof current === 'string' || current.kind !== 'detail') return;
    if (current.account.id !== updated.id) return;
    if (current.account.status !== updated.status) setStatus(updated.status);
    setMode({ kind: 'detail', account: updated });
  }

  // A sharing change was answered (a raise, a lower or a new set of management
  // groups): the account as the viewer now reads it replaces the one in the list and
  // the view. A co-manager who stopped sharing no longer reaches the account at all
  // (the next read would be a 404): it leaves the list and the view goes with it. A
  // co-manager's typed api key is dropped too, since the credential may have left
  // their reach (a save would otherwise send it and be refused).
  function accountShareChanged(updated: VendorAccount) {
    if (!updated.is_owner && updated.share_level === 'none') {
      setAccountsData((current) => (current ?? []).filter((a) => a.id !== updated.id));
      const current = modeRef.current;
      if (
        typeof current !== 'string' &&
        current.kind === 'detail' &&
        current.account.id === updated.id
      ) {
        backToList();
      }
      return;
    }
    if (!updated.is_owner) resetKeyInput();
    accountRefreshed(updated);
  }

  // The explicit "refresh models": ask the gateway to re-discover the models from
  // the vendor, adopt the account it answers with, and hand the outcome to the
  // panel. `busy` keeps it and a settings save from overlapping. A thrown error
  // is the panel's to show. An answered refresh -- whatever its outcome, since the
  // usage pull runs even when the model list was unusable -- also makes the usage
  // panel read its snapshot again; a thrown one does not.
  async function refreshAccountModels(id: string): Promise<VendorModelsRefresh> {
    setBusy(true);
    try {
      const { account, refresh } = await api.refreshModels(id);
      accountRefreshed(account);
      setUsageRefreshes((n) => n + 1);
      return refresh;
    } finally {
      setBusy(false);
    }
  }

  // The explicit "refresh usage": force the gateway to ask the vendor for the
  // account's limits NOW (past its server-side TTL), without touching the models,
  // and hand the answer to the usage panel, which shows it by its status. Unlike
  // the models refresh it neither writes the account nor sets `busy`: the panel
  // keeps its own running state, so it never blocks (or is blocked by) a settings
  // save. A thrown error is the panel's to show; any answered call -- whatever its
  // outcome -- makes the panel read the stored snapshot again.
  async function refreshAccountUsage(id: string): Promise<VendorUsageRefresh> {
    const { refresh } = await api.refreshUsage(id, { force: true });
    setUsageRefreshes((n) => n + 1);
    return refresh;
  }

  async function removeAccount(id: string) {
    try {
      await api.deleteVendorAccount(id);
      setAccountsData((current) => (current ?? []).filter((a) => a.id !== id));
      setConfirmingDeleteId('');
      if (typeof mode !== 'string' && mode.kind === 'detail' && mode.account.id === id) {
        backToList();
      }
    } catch (err) {
      setConfirmingDeleteId('');
      showError(formatPortalError(err, t));
    }
  }

  const columns: ListColumn<VendorAccount>[] = [
    {
      id: 'vendor',
      label: t.vendorAccountColVendor,
      value: (a) => a.vendor,
      filter: 'enum',
      searchable: false,
      enumLabel: (v) => vendorLabel(t, v),
      render: (a) => vendorLabel(t, a.vendor),
    },
    {
      id: 'authType',
      label: t.vendorAccountColAuthType,
      value: (a) => a.auth_type,
      filter: 'enum',
      searchable: false,
      enumLabel: (v) => authTypeLabel(t, v),
      render: (a) => authTypeLabel(t, a.auth_type),
    },
    {
      id: 'name',
      label: t.tableName,
      value: (a) => a.name,
      filter: 'text',
      render: (a) =>
        subscriptionBlocked(a) ? (
          <Box>
            <Typography component="span" variant="body2" color="text.secondary">
              {a.name}
            </Typography>
            <Typography variant="caption" color="warning.dark" sx={{ display: 'block' }}>
              {t.vendorAccountSubscriptionsDisabledNotice}
            </Typography>
          </Box>
        ) : (
          a.name
        ),
    },
    {
      id: 'status',
      label: t.tableStatus,
      value: effectiveStatus,
      filter: 'enum',
      searchable: false,
      enumLabel: (v) => vendorStatusLabel(t, v),
      // The cell and the filter share effectiveStatus, so filtering on "Disabled"
      // finds exactly the rows labelled Disabled.
      render: (a) => {
        const shown = effectiveStatus(a);
        return <StatusChip status={vendorStatusBadge(shown)} label={vendorStatusLabel(t, shown)} />;
      },
    },
    {
      id: 'credential',
      label: t.vendorAccountColCredential,
      value: (a) => (hasCredential(a) ? 'set' : 'missing'),
      filter: 'enum',
      searchable: false,
      enumLabel: (v) =>
        v === 'set' ? t.vendorAccountCredentialSet : t.vendorAccountCredentialMissing,
      render: (a) =>
        hasCredential(a) ? t.vendorAccountCredentialSet : t.vendorAccountCredentialMissing,
    },
  ];

  const rowActions = (account: VendorAccount): RowAction[] => [
    {
      key: 'open',
      label: t.modelDetailsAction,
      icon: <ListAltIcon fontSize="small" />,
      onClick: () => openDetail(account),
    },
  ];

  const listLabels = listTableLabels(t, { empty: t.vendorAccountListEmpty });

  // Create sub-view: vendor + authentication + name, and the (plain, required)
  // api key for an api_key account. A subscription account has no key field: it
  // is created disconnected and connected from its detail view. A
  // configurable-root vendor has no authentication choice (api key only) and a
  // base-URL field instead.
  if (mode === 'create') {
    return (
      <>
        <Breadcrumbs
          ariaLabel={t.breadcrumb}
          backLabel={t.back}
          items={[{ label: t.providers, onClick: backToList }, { label: t.vendorAccountCreate }]}
        />
        <Panel titleId="vendor-account-form-heading" title={t.vendorAccountCreate}>
          <Box
            component="form"
            onSubmit={submitCreate}
            sx={{ display: 'grid', gridTemplateColumns: 'minmax(260px, 480px)', gap: 2.25 }}
          >
            <SelectField
              id="vendor-account-vendor"
              label={t.vendorAccountVendorLabel}
              value={vendor}
              onChange={(e) => {
                const next = e.target.value;
                setVendor(next);
                // The root URL belongs to one vendor: never carry it (or a
                // subscription choice the new vendor cannot have) across.
                setBaseUrl('');
                if (isConfigurableRootVendor(next)) setAuthType('api_key');
              }}
            >
              {VENDORS.map((v) => (
                <option value={v} key={v}>
                  {vendorLabel(t, v)}
                </option>
              ))}
            </SelectField>
            {rootVendor ? (
              <Typography color="text.secondary" variant="body2">
                {t.vendorAccountApiKeyOnlyNote}
              </Typography>
            ) : (
              <SelectField
                id="vendor-account-auth-type"
                label={t.vendorAccountAuthTypeLabel}
                value={createAuthType}
                onChange={(e) => {
                  setAuthType(e.target.value);
                  // Never carry a typed key into a subscription account.
                  resetKeyInput();
                }}
                helperText={
                  subscriptionsEnabled ? undefined : t.vendorAccountSubscriptionsUnavailableNote
                }
              >
                {AUTH_TYPES.map((a) => (
                  // While the switch is off Subscription stays listed but not
                  // choosable: the helper text says why.
                  <option
                    value={a}
                    key={a}
                    disabled={a === 'subscription' && !subscriptionsEnabled}
                  >
                    {authTypeLabel(t, a)}
                  </option>
                ))}
              </SelectField>
            )}
            <Field
              id="vendor-account-name"
              label={t.vendorAccountNameLabel}
              value={name}
              onChange={(e) => setName(e.target.value)}
              required
            />
            {rootVendor && (
              <Field
                id="vendor-account-base-url"
                label={t.vendorAccountBaseUrlLabel}
                value={baseUrl}
                onChange={(e) => setBaseUrl(e.target.value)}
                autoComplete="off"
                placeholder={defaultBaseUrl(vendor)}
                required={vendor === 'openai_compatible'}
                error={!baseUrlValid}
                helperText={baseUrlValid ? baseUrlNote : t.errorVendorAccountBaseUrlInvalid}
              />
            )}
            <Field
              id="vendor-account-model-prefix"
              label={t.vendorAccountModelPrefixLabel}
              value={modelPrefix}
              onChange={(e) => setModelPrefix(e.target.value)}
              autoComplete="off"
              error={!modelPrefixValid}
              helperText={
                modelPrefixValid
                  ? t.vendorAccountModelPrefixNote
                  : t.errorVendorAccountModelPrefixInvalid
              }
            />
            {createAuthType === 'subscription' ? (
              <Typography color="text.secondary" variant="body2">
                {t.vendorAccountSubscriptionCreateNote}
              </Typography>
            ) : (
              <Field
                id="vendor-account-api-key"
                type="password"
                label={t.vendorAccountApiKeyLabel}
                value={apiKey}
                onChange={(e) => setApiKey(e.target.value)}
                autoComplete="new-password"
                helperText={t.vendorAccountApiKeyNote}
                required
              />
            )}
            <Box>
              <FormControlLabel
                control={
                  <Checkbox
                    checked={shareUsage}
                    onChange={(e) => setShareUsage(e.target.checked)}
                  />
                }
                label={t.vendorAccountShareUsageLabel}
              />
              <Typography variant="body2" color="text.secondary">
                {t.vendorAccountShareUsageHelp}
              </Typography>
            </Box>
            <Box sx={{ display: 'flex', gap: 1.5 }}>
              <Button
                type="submit"
                variant="contained"
                disabled={busy || !modelPrefixValid || !baseUrlValid || baseUrlMissing}
              >
                {t.vendorAccountCreate}
              </Button>
              <Button type="button" variant="text" color="secondary" onClick={backToList}>
                {t.cancel}
              </Button>
            </Box>
          </Box>
        </Panel>
      </>
    );
  }

  // Detail sub-view: rename / status / key rotation + delete, plus the
  // credential-check and usage panels and the connect panel of a subscription
  // account. Vendor and auth type are immutable server-side, so they are shown
  // read-only. Every part is gated by what the viewer's tier may do with the
  // account (see vendorAccountAccess): the backend refuses the rest, so it is not
  // offered.
  if (typeof mode !== 'string' && mode.kind === 'detail') {
    const account = accounts.find((a) => a.id === mode.account.id) ?? mode.account;
    // While sharing is off the notice stands in for the whole area whatever the
    // subordinate switch says (it only narrows the master), so a subscription account
    // keeps that notice like any other.
    const access = vendorAccountAccess(
      account,
      isAdmin,
      subscriptionSharingEnabled || !sharingEnabled,
    );
    // The resource-group link is the OWNER's self-service (the backend answers a
    // co-manager 403) and only once the account is shared (a private one is a 400
    // vendor_account.not_shared). Not gated on the admin role: an owner who has lost
    // it keeps the links they made, and may still manage them.
    // Not offered while sharing is off either (a 409 there, and every account is
    // personal).
    const canLinkResourceGroups =
      sharingEnabled && access.tier === 'owner' && access.level !== 'none';
    const keyStored = account.api_key_set && !keyCleared;
    // A viewer who may not even operate the account (a member) reads it only.
    if (!access.canOperate) {
      return (
        <>
          <Breadcrumbs
            ariaLabel={t.breadcrumb}
            backLabel={t.back}
            items={[{ label: t.providers, onClick: backToList }, { label: account.name }]}
          />
          {subscriptionBlocked(account) && (
            <Alert severity="warning" role="status" sx={{ mb: 2.25 }}>
              {t.vendorAccountSubscriptionsDisabledNotice}
            </Alert>
          )}
          <VendorAccountReadOnlyDetail
            t={t}
            api={api}
            account={account}
            status={effectiveStatus(account)}
          />
          {/* The usage figures only when the owner shared them (the backend omits
              `usage` from a member's view otherwise). Read-only: no refresh. */}
          {account.usage && (
            <VendorAccountUsageSection
              t={t}
              api={api}
              account={account}
              refreshKey={usageRefreshes}
              onRefresh={refreshAccountUsage}
              canRefresh={false}
            />
          )}
        </>
      );
    }
    return (
      <>
        <Breadcrumbs
          ariaLabel={t.breadcrumb}
          backLabel={t.back}
          items={[{ label: t.providers, onClick: backToList }, { label: account.name }]}
        />
        {subscriptionBlocked(account) && (
          <Alert severity="warning" role="status" sx={{ mb: 2.25 }}>
            {t.vendorAccountSubscriptionsDisabledNotice}
          </Alert>
        )}
        <Panel
          titleId="vendor-account-settings-heading"
          title={t.vendorAccountSettingsTitle}
          actions={
            // Delete is the credential gate: the owner, or a co-manager at `full`.
            access.canManageCredential ? (
              <Button
                type="button"
                variant="outlined"
                color="error"
                startIcon={<DeleteIcon fontSize="small" />}
                onClick={() => setConfirmingDeleteId(account.id)}
              >
                {t.vendorAccountActionDelete}
              </Button>
            ) : undefined
          }
        >
          <Box
            component="form"
            onSubmit={(event) => {
              event.preventDefault();
              void saveSettings();
            }}
            sx={{ display: 'grid', gridTemplateColumns: 'minmax(260px, 480px)', gap: 2.25 }}
          >
            <Field
              id="vendor-account-detail-vendor"
              label={t.vendorAccountVendorLabel}
              value={vendorLabel(t, account.vendor)}
              onChange={() => undefined}
              readOnly
            />
            <Field
              id="vendor-account-detail-auth-type"
              label={t.vendorAccountAuthTypeLabel}
              value={authTypeLabel(t, account.auth_type)}
              onChange={() => undefined}
              readOnly
            />
            {/* A co-manager's account is somebody else's: say whose. */}
            {!account.is_owner && account.shared_by !== '' && (
              <Field
                id="vendor-account-detail-shared-by"
                label={t.vendorAccountSharedBy}
                value={account.shared_by}
                onChange={() => undefined}
                readOnly
              />
            )}
            {/* Immutable: fixed when the account was created, never part of a save. */}
            {isConfigurableRootVendor(account.vendor) && (
              <Field
                id="vendor-account-detail-base-url"
                label={t.vendorAccountBaseUrlLabel}
                value={account.base_url}
                onChange={() => undefined}
                readOnly
              />
            )}
            <Field
              id="vendor-account-detail-name"
              label={t.vendorAccountNameLabel}
              value={name}
              onChange={(e) => setName(e.target.value)}
              required
            />
            <SelectField
              id="vendor-account-detail-status"
              label={t.vendorAccountStatusLabel}
              value={status}
              onChange={(e) => setStatus(e.target.value)}
            >
              <option value="active">{t.statusActive}</option>
              <option value="disabled">{t.statusDisabled}</option>
              {/* System-managed: never assignable, but the select needs the
                  option while the account is in that state (the backend lets
                  an unchanged status ride along on a PATCH). */}
              {account.status === 'needs_reconnect' && (
                <option value="needs_reconnect" disabled>
                  {t.vendorAccountStatusNeedsReconnect}
                </option>
              )}
            </SelectField>
            <Field
              id="vendor-account-detail-model-prefix"
              label={t.vendorAccountModelPrefixLabel}
              value={modelPrefix}
              onChange={(e) => setModelPrefix(e.target.value)}
              autoComplete="off"
              error={!modelPrefixValid}
              helperText={
                modelPrefixValid
                  ? t.vendorAccountModelPrefixNote
                  : t.errorVendorAccountModelPrefixInvalid
              }
            />
            {/* The api key is the credential gate: the owner, or a co-manager at
                `full`. A co-manager at `shared` never sees it, so a save never
                carries an api_key the backend would refuse. */}
            {account.auth_type === 'api_key' && access.canManageCredential && (
              <Box>
                <Field
                  id="vendor-account-detail-api-key"
                  type="password"
                  label={t.vendorAccountApiKeyLabel}
                  value={keyCleared ? '' : apiKey}
                  onChange={(e) => {
                    setApiKey(e.target.value);
                    setKeyCleared(false);
                  }}
                  autoComplete="new-password"
                  placeholder={keyStored ? t.vendorAccountApiKeySetPlaceholder : undefined}
                  helperText={t.vendorAccountApiKeyNote}
                />
                {keyStored && (
                  <Button
                    type="button"
                    size="small"
                    variant="text"
                    color="secondary"
                    onClick={() => {
                      setKeyCleared(true);
                      setApiKey('');
                    }}
                  >
                    {t.vendorAccountApiKeyClear}
                  </Button>
                )}
              </Box>
            )}
            <Box sx={{ display: 'flex', gap: 1.5 }}>
              <Button type="submit" variant="contained" disabled={busy || !modelPrefixValid}>
                {t.save}
              </Button>
            </Box>
          </Box>
        </Panel>

        {/* The owner's decision-emulation opt-in (#380); the panel renders only for the
            owner of an OpenAI subscription account. */}
        <Box sx={{ mt: 3 }}>
          <VendorAccountDecisionEmulationPanel
            key={`de-${account.id}`}
            t={t}
            api={api}
            account={account}
            disabled={busy}
            onChanged={accountRefreshed}
          />
        </Box>

        {/* Sharing: the share level and the management groups, for the viewer who
            has anything to do or see there; while sharing is switched off, only the
            notice that says why there is nothing to do. Keyed by id, so another
            account never inherits a half-filled raise form. */}
        {access.showSharePanel && (
          <Box sx={{ mt: 3 }}>
            {sharingEnabled ? (
              <VendorAccountSharePanel
                key={account.id}
                t={t}
                api={api}
                account={account}
                access={access}
                busy={busy}
                onChanged={accountShareChanged}
              />
            ) : (
              <VendorAccountSharingOffPanel t={t} access={access} />
            )}
          </Box>
        )}

        {/* The owner's resource-group self-service: which resource groups this
            shared account is entered into, with join/leave -- the analogue of the
            server-owner section, placed straight after the sharing area it follows
            from (the groups decide who can borrow the account). Owner-only and only
            at shared/full (see canLinkResourceGroups); the section's own load treats
            any refusal as the empty state. key= resets its state per account. */}
        {canLinkResourceGroups && (
          <Box sx={{ mt: 3 }}>
            <VendorAccountResourceGroupsSection
              key={`rg-${account.id}`}
              t={t}
              api={api}
              account={account}
            />
          </Box>
        )}

        {/* The account's current models, and the explicit refresh from the
            vendor (not offered to a viewer whose refresh the backend would
            refuse: a co-manager of a subscription account). Keyed by id only: a
            refresh answer must not drop its own outcome, but another account
            never inherits one. */}
        <Box sx={{ mt: 3 }}>
          <VendorAccountModels
            key={account.id}
            t={t}
            account={account}
            busy={busy}
            onRefresh={access.canRunUpstreamOps ? refreshAccountModels : undefined}
            subscriptionsEnabled={subscriptionsEnabled}
          />
        </Box>

        {/* The credential check works for every account: one without a stored
            credential simply answers "unverifiable". Keyed by id and updated_at,
            so saving or reconnecting the account drops a verdict that described
            the previous credential. It opens the stored credential, so a
            co-manager of a subscription account (owner-only there) has none. */}
        {access.canRunUpstreamOps && (
          <Box sx={{ mt: 3 }}>
            <VendorConnectionTest
              key={`${account.id}:${account.updated_at}`}
              t={t}
              api={api}
              accountId={account.id}
            />
          </Box>
        )}

        {/* The usage frame for every usage-capable account; the refresh button and
            the one on-view refresh only for an account the gateway can actively ask
            AND a viewer who may ask it (see VendorAccountUsageSection). */}
        <VendorAccountUsageSection
          t={t}
          api={api}
          account={account}
          refreshKey={usageRefreshes}
          onRefresh={refreshAccountUsage}
          canRefresh={access.canRunUpstreamOps}
        />

        {/* The subscription price form and the cost report: operate rights only (the
            backend answers a member 403, and a member never reaches this branch). The
            price is a subscription's; an api-key account only has the cost report. */}
        {account.auth_type === 'subscription' && (
          <VendorAccountPricePanel
            key={`price-${account.id}`}
            t={t}
            api={api}
            accountId={account.id}
            creditPlan={isCreditPlan(account.usage)}
            activePull={hasActiveUsagePull(account)}
          />
        )}
        <VendorAccountLimitsPanel
          key={`limits-${account.id}`}
          t={t}
          api={api}
          accountId={account.id}
        />
        <VendorAccountCostsPanel
          key={`costs-${account.id}`}
          t={t}
          api={api}
          accountId={account.id}
        />

        {/* No connect panel while the subscriptions switch is off: every connect
            flow would be refused with a 409, and the notice above says why. The
            connect flows are the credential gate, so only the owner is offered
            them (a subscription account is never shared fully). */}
        {account.auth_type === 'subscription' &&
          access.canManageCredential &&
          !subscriptionBlocked(account) && (
            <Box sx={{ mt: 3 }}>
              <VendorSubscriptionConnect
                t={t}
                account={account}
                api={api}
                onConnected={accountConnected}
              />
            </Box>
          )}

        <ConfirmDialog
          open={confirmingDeleteId !== ''}
          title={t.vendorAccountDeleteConfirm}
          confirmLabel={t.vendorAccountActionDelete}
          cancelLabel={t.cancel}
          onConfirm={() => void removeAccount(confirmingDeleteId)}
          onCancel={() => setConfirmingDeleteId('')}
        />
      </>
    );
  }

  // List view.
  return (
    <>
      <PageTitle
        title={t.providers}
        subtitle={t.providersIntro}
        action={
          <Button variant="contained" startIcon={<AddIcon />} onClick={openCreate}>
            {t.vendorAccountCreate}
          </Button>
        }
      />
      <Panel titleId="vendor-accounts-list-heading" title={t.vendorAccountListTitle}>
        <ListTable
          rows={accounts}
          columns={columns}
          rowKey={(a) => a.id}
          actions={rowActions}
          storageKey="op.vendor-accounts"
          labels={listLabels}
          loading={loading || accountsData === null}
        />
      </Panel>
      <Box sx={{ mt: 3 }}>
        <VendorAccountGroupsSection t={t} api={api} />
      </Box>
    </>
  );
}
