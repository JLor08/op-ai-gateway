// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { TokenList } from './TokenList';
import { ToastProvider } from './shared/ToastProvider';
import { messages, type Locale } from '../i18n';
import {
  PortalApiError,
  type CreateTokenRequest,
  type ModelOption,
  type PortalServer,
  type PortalToken,
  type ProjectRef,
  type ServerModelOption,
  type VendorAccount,
} from '../api';

const models = [
  { id: 'gpt-oss-20b', display_name: 'gpt-oss-20b', flavors: ['openai'], loading_on_count: 0 },
];
// 'sd-child' is listed with flavors []: served under no API, so no override
// picker offers it and a save that targets it is refused.
const pickerModels: ModelOption[] = [
  { id: 'gpt-oss-20b', display_name: 'gpt-oss-20b', flavors: ['openai'], loading_on_count: 0 },
  { id: 'sd-child', display_name: 'sd-child', flavors: [], loading_on_count: 0 },
];
const defaultProjects: ProjectRef[] = [
  { id: 'proj_a', name: 'Project A' },
  { id: 'proj_b', name: 'Project B' },
];

function makeServer(overrides: Partial<PortalServer> = {}): PortalServer {
  return {
    id: 'srv_a',
    name: 'Server A',
    domain: 'srv-a.example.test',
    server_path_suffix: '',
    status: 'active',
    health_status: 'healthy',
    owners: [],
    last_seen_at: null,
    created_at: '2026-08-12T12:00:00Z',
    netbird_enabled: false,
    netbird_setup_key_id: '',
    netbird_group_id: '',
    netbird_peer_id: '',
    netbird_connected: false,
    netbird_group_ids: [],
    netbird_peer_managed: false,
    netbird_policy_override: '',
    netbird_allow_ping: false,
    netbird_ping_exclude: false,
    agent_status: 'unconfigured',
    agent_presence_timeout_seconds: 0,
    estimated_watts: 0,
    idle_watts: 0,
    price_per_kwh: 0,
    pue: 0,
    price_unit: 'eur_cent',
    admin_groups: [],
    system_group_id: '',
    system_group_name: '',
    ...overrides,
  };
}

function makeVendorAccount(overrides: Partial<VendorAccount> = {}): VendorAccount {
  return {
    id: 'acc_a',
    vendor: 'openai',
    auth_type: 'api_key',
    name: 'Work OpenAI',
    status: 'active',
    model_prefix: 'work/',
    base_url: '',
    api_key_set: true,
    subscription_connected: false,
    models: [],
    created_at: '2026-08-12T12:00:00Z',
    updated_at: '2026-08-12T12:00:00Z',
    share_level: '',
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

const defaultVendorAccounts: VendorAccount[] = [
  makeVendorAccount({ id: 'acc_a', name: 'Work OpenAI', model_prefix: 'work/' }),
  makeVendorAccount({
    id: 'acc_b',
    vendor: 'anthropic',
    name: 'Team Claude',
    model_prefix: 'team/',
  }),
];

function makeToken(overrides: Partial<PortalToken> = {}): PortalToken {
  return {
    id: 'tok_1',
    name: 'Dev Token',
    secret_prefix: 'dev-secr',
    status: 'active',
    scopes: ['gateway:use'],
    expires_at: null,
    last_used_at: null,
    created_at: '2026-07-10T12:00:00Z',
    model_override: '',
    log_communication: false,
    secret: false,
    claude_code_usage_display: false,
    send_usage_limits: false,
    codex_model_switch_prompt: false,
    is_chat_session: false,
    deletable: true,
    ...overrides,
  };
}

function makeChatSessionRow(overrides: Partial<PortalToken> = {}): PortalToken {
  return makeToken({
    id: 'chat-session',
    name: 'chat-session',
    secret_prefix: '',
    scopes: [],
    model_override: '',
    is_chat_session: true,
    deletable: false,
    ...overrides,
  });
}

for (const locale of ['de', 'en'] as readonly Locale[]) {
  const t = messages[locale];

  function renderTokenList(opts: {
    tokens?: PortalToken[];
    created?: CreateTokenRequest[];
    myProjects?: ProjectRef[];
    servers?: PortalServer[];
    serverModelsByServer?: Record<string, ServerModelOption[]>;
    // Override the default single-model list — used by the unknown-model
    // redirect's fallback-picker test, which needs a group entry (is_group)
    // alongside a plain model in the SAME list (Task 8).
    models?: ModelOption[];
    // The vendor-accounts master flag (system setting vendor_accounts_enabled):
    // off by default, like the TokenList prop. vendorAccounts is the caller's
    // usable account list api.usableVendorAccounts() resolves with.
    vendorAccountsEnabled?: boolean;
    vendorAccounts?: VendorAccount[];
    unavailableAccountIds?: string[];
    createdSecret?: string;
  }) {
    const created = opts.created ?? [];
    const tokens = opts.tokens ?? [];
    const servers = opts.servers ?? [];
    const setTokens = vi.fn();
    const fakeApi = {
      createToken: vi.fn(async (body: CreateTokenRequest) => {
        created.push(body);
        const token = makeToken({
          id: 'tok_created',
          name: body.name,
          scopes: body.scopes,
          model_override: body.model_override ?? '',
          log_communication: body.log_communication ?? false,
          claude_code_usage_display: body.claude_code_usage_display ?? false,
          send_usage_limits: body.send_usage_limits ?? false,
          codex_model_switch_prompt: body.codex_model_switch_prompt ?? false,
        });
        return { token, secret: opts.createdSecret ?? 'opaigw_created_secret' };
      }),
      updateToken: vi.fn(async (id: string, body: Record<string, unknown>) =>
        makeToken({ id, name: (body.name as string) ?? '', ...body }),
      ),
      deleteToken: vi.fn(),
      rotateToken: vi.fn(async (id: string) => ({
        token: makeToken({ id, secret_prefix: 'opaigw_new' }),
        secret: 'opaigw_rotated_secret',
      })),
      updateChatSettings: vi.fn(async () => ({
        id: 'u',
        email: 'e',
        display_name: 'd',
        role: 'admin',
        preferred_language: 'de',
        totp_enabled: false,
        totp_mode: '',
        system_admin_mode: false,
        system_admin_mode_expires_at: '',
        system_admin_mode_require_password: false,
      })),
      // The token form's project picker (Task 8, spec §6) loads the caller's own
      // eligible projects each time the form opens; default to a fixed set so
      // pre-existing tests (which never touch the picker) stay stable.
      myProjects: vi.fn(async () => opts.myProjects ?? defaultProjects),
      // The server-override picker's filtered-model fetch (Task 6, step 2).
      serverModels: vi.fn(async (serverId: string) => opts.serverModelsByServer?.[serverId] ?? []),
      // The vendor-access section's usable account list for the caller.
      // Only fetched while vendorAccountsEnabled is on.
      usableVendorAccounts: vi.fn(async () => ({
        data: opts.vendorAccounts ?? defaultVendorAccounts,
        unavailable_account_ids: opts.unavailableAccountIds ?? [],
      })),
      vendorAccounts: vi.fn(async () => ({
        data: [
          makeVendorAccount({
            id: 'management',
            name: 'Management only',
            is_owner: false,
            share_level: 'shared',
          }),
        ],
      })),
      vendorAccountGroups: vi.fn(async () => ({ groups: [] })),
    };

    render(
      <ToastProvider>
        <TokenList
          t={t}
          api={fakeApi}
          tokens={tokens}
          setTokens={setTokens}
          role="admin"
          models={opts.models ?? models}
          servers={servers}
          vendorAccountsEnabled={opts.vendorAccountsEnabled}
        />
      </ToastProvider>,
    );

    return { fakeApi, created, setTokens };
  }

  // The create form is now a sub-view: click the page-level "Token erstellen"
  // button to open the input mask, then interact with the form fields.
  function openCreate() {
    fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));
  }

  // The edit form is the same sub-view mask, opened via a row's inline Edit icon.
  function openEdit() {
    fireEvent.click(screen.getByRole('button', { name: t.tokenActionEdit }));
  }

  // SearchableSelect renders a non-native MUI Select (role="combobox"): open the
  // named combobox, then click the option (options render in a portal). Used for the
  // catch-all select and each per-row gateway-model select.
  async function selectOption(comboName: string | RegExp, optionText: string) {
    fireEvent.mouseDown(screen.getByRole('combobox', { name: comboName }));
    fireEvent.click(await screen.findByRole('option', { name: optionText }));
  }

  afterEach(cleanup);

  describe(`TokenList model override map + catch-all + log communication [${locale}]`, () => {
    it('starts with no mapping rows and can add one (a requested field + a gateway select)', async () => {
      renderTokenList({});
      openCreate();
      // No per-model rows initially.
      expect(
        screen.queryByRole('textbox', { name: `${t.tokenOverrideFromLabel} 1` }),
      ).not.toBeInTheDocument();

      fireEvent.click(screen.getByRole('button', { name: t.tokenOverrideAddRow }));
      expect(
        screen.getByRole('textbox', { name: `${t.tokenOverrideFromLabel} 1` }),
      ).toBeInTheDocument();
      expect(
        screen.getByRole('combobox', { name: `${t.tokenOverrideToLabel} 1` }),
      ).toBeInTheDocument();
    });

    it('disables submit while a mapping row is half-filled and re-enables once completed', async () => {
      renderTokenList({});
      openCreate();
      const submit = screen.getByRole('button', { name: t.tokenCreate });
      expect(submit).not.toBeDisabled();

      // A row with only the requested side filled is incomplete -> block submit.
      fireEvent.click(screen.getByRole('button', { name: t.tokenOverrideAddRow }));
      fireEvent.change(screen.getByRole('textbox', { name: `${t.tokenOverrideFromLabel} 1` }), {
        target: { value: 'gpt-4o' },
      });
      expect(submit).toBeDisabled();

      // Completing the row (pick a gateway model) re-enables submit.
      await selectOption(`${t.tokenOverrideToLabel} 1`, 'gpt-oss-20b');
      expect(submit).not.toBeDisabled();
    });

    it('submits model_override_map + catch-all + log_communication when creating a token', async () => {
      const { fakeApi, created } = renderTokenList({});
      openCreate();

      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), { target: { value: 'New Token' } });
      // One mapping row: gpt-4o -> gpt-oss-20b, offered as its own model name.
      fireEvent.click(screen.getByRole('button', { name: t.tokenOverrideAddRow }));
      fireEvent.change(screen.getByRole('textbox', { name: `${t.tokenOverrideFromLabel} 1` }), {
        target: { value: 'gpt-4o' },
      });
      await selectOption(`${t.tokenOverrideToLabel} 1`, 'gpt-oss-20b');
      fireEvent.click(screen.getByRole('checkbox', { name: t.tokenOverrideOffer }));
      // Catch-all + log communication.
      await selectOption(t.tokenOverrideCatchAllLabel, 'gpt-oss-20b');
      fireEvent.click(screen.getByLabelText(t.tokenLogCommunicationLabel));

      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));

      await waitFor(() => expect(fakeApi.createToken).toHaveBeenCalled());
      expect(created[0]).toMatchObject({
        model_override: 'gpt-oss-20b',
        model_override_map: {
          'gpt-4o': { to: 'gpt-oss-20b', offer: true, hide_target: false },
        },
        log_communication: true,
      });
    });

    it('drops fully-empty rows from the submitted map', async () => {
      const { fakeApi, created } = renderTokenList({});
      openCreate();
      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), { target: { value: 'T' } });
      // Add an empty row and leave it empty -> should be dropped (map stays empty).
      fireEvent.click(screen.getByRole('button', { name: t.tokenOverrideAddRow }));
      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));

      await waitFor(() => expect(fakeApi.createToken).toHaveBeenCalled());
      expect(created[0].model_override_map).toEqual({});
    });

    it('renders the override summary (mappings + catch-all) or a dash in the read-only column', () => {
      renderTokenList({
        tokens: [
          makeToken({
            id: 'tok_a',
            name: 'A',
            model_override: 'gpt-oss-20b',
            model_override_map: {
              'gpt-4o': { to: 'gpt-oss-20b', offer: false, hide_target: false },
            },
          }),
          makeToken({ id: 'tok_b', name: 'B', model_override: '', model_override_map: {} }),
        ],
      });

      // "gpt-4o→gpt-oss-20b, Rest→gpt-oss-20b" (Rest = catch-all short label).
      expect(
        screen.getByRole('cell', {
          name: `gpt-4o→gpt-oss-20b, ${t.tokenOverrideCatchAllShort}→gpt-oss-20b`,
        }),
      ).toBeInTheDocument();
      expect(screen.getByRole('cell', { name: '-' })).toBeInTheDocument();
    });

    it('submits secret:true when creating a token with Geheim checked (and false by default)', async () => {
      const { fakeApi, created } = renderTokenList({});
      openCreate();

      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), {
        target: { value: 'Secret Token' },
      });
      fireEvent.click(screen.getByLabelText(t.tokenSecretLabel));

      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));

      await waitFor(() => expect(fakeApi.createToken).toHaveBeenCalled());
      expect(created[0]).toMatchObject({ secret: true });
    });

    it('defaults secret to false when creating a token without checking Geheim', async () => {
      const { fakeApi, created } = renderTokenList({});
      openCreate();

      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), {
        target: { value: 'Plain Token' },
      });
      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));

      await waitFor(() => expect(fakeApi.createToken).toHaveBeenCalled());
      expect(created[0]).toMatchObject({ secret: false });
    });

    it('submits secret when editing a token and seeds the current value', async () => {
      const { fakeApi } = renderTokenList({
        tokens: [makeToken({ id: 'tok_edit', name: 'Edit Me', secret: false })],
      });

      openEdit();

      // In the edit sub-view the form fields carry their plain labels (the mask
      // fully replaces the list, so there is no clash to disambiguate).
      fireEvent.click(screen.getByLabelText(t.tokenSecretLabel));
      fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));

      await waitFor(() => expect(fakeApi.updateToken).toHaveBeenCalled());
      const [, body] = (fakeApi.updateToken as unknown as { mock: { calls: unknown[][] } }).mock
        .calls[0];
      expect(body).toMatchObject({ secret: true });
    });

    it('seeds existing map rows (incl. both switches) on edit and submits the updated map + catch-all', async () => {
      const { fakeApi } = renderTokenList({
        tokens: [
          makeToken({
            id: 'tok_edit',
            name: 'Edit Me',
            model_override: '',
            model_override_map: {
              claude: { to: 'gpt-oss-20b', offer: false, hide_target: true },
            },
            log_communication: false,
          }),
        ],
      });

      openEdit();

      // The existing map entry is seeded as row 1, hide-target checked and
      // offer unchecked per the seeded wire value.
      expect(screen.getByRole('textbox', { name: `${t.tokenOverrideFromLabel} 1` })).toHaveValue(
        'claude',
      );
      expect(screen.getAllByRole('checkbox', { name: t.tokenOverrideOffer })[0]).not.toBeChecked();
      expect(screen.getAllByRole('checkbox', { name: t.tokenOverrideHideTarget })[0]).toBeChecked();

      // Add a second mapping + a catch-all + toggle log communication.
      fireEvent.click(screen.getByRole('button', { name: t.tokenOverrideAddRow }));
      fireEvent.change(screen.getByRole('textbox', { name: `${t.tokenOverrideFromLabel} 2` }), {
        target: { value: 'gpt-4o' },
      });
      await selectOption(`${t.tokenOverrideToLabel} 2`, 'gpt-oss-20b');
      await selectOption(t.tokenOverrideCatchAllLabel, 'gpt-oss-20b');
      fireEvent.click(screen.getByLabelText(t.tokenLogCommunicationLabel));

      fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));

      await waitFor(() => expect(fakeApi.updateToken).toHaveBeenCalled());
      const [, body] = (fakeApi.updateToken as unknown as { mock: { calls: unknown[][] } }).mock
        .calls[0];
      expect(body).toMatchObject({
        model_override: 'gpt-oss-20b',
        model_override_map: {
          claude: { to: 'gpt-oss-20b', offer: false, hide_target: true },
          'gpt-4o': { to: 'gpt-oss-20b', offer: false, hide_target: false },
        },
        log_communication: true,
      });
    });

    it('treats a missing switch on a seeded row as false, both on screen and on the next save', async () => {
      // A hand-written or pre-migration response might carry only `to`. The
      // editor must not crash, and re-saving the untouched row must resubmit
      // explicit `false`s rather than silently dropping the keys (which is what
      // would happen if the missing switches were passed through as `undefined`
      // instead of being defaulted).
      const legacyEntry = { to: 'gpt-oss-20b' } as unknown as {
        to: string;
        offer: boolean;
        hide_target: boolean;
      };
      const { fakeApi } = renderTokenList({
        tokens: [
          makeToken({
            id: 'tok_legacy',
            name: 'Legacy',
            model_override: '',
            model_override_map: { claude: legacyEntry },
          }),
        ],
      });

      openEdit();

      expect(screen.getAllByRole('checkbox', { name: t.tokenOverrideOffer })[0]).not.toBeChecked();
      expect(
        screen.getAllByRole('checkbox', { name: t.tokenOverrideHideTarget })[0],
      ).not.toBeChecked();

      fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));

      await waitFor(() => expect(fakeApi.updateToken).toHaveBeenCalled());
      const [, body] = (fakeApi.updateToken as unknown as { mock: { calls: unknown[][] } }).mock
        .calls[0];
      expect(body).toMatchObject({
        model_override_map: { claude: { to: 'gpt-oss-20b', offer: false, hide_target: false } },
      });
    });
  });

  describe(`TokenList project picker (spec: 2026-08-08-projects-design.md §6) [${locale}]`, () => {
    it("loads the caller's own projects and sends the picked project_id on create", async () => {
      const { fakeApi, created } = renderTokenList({});
      openCreate();
      await waitFor(() => expect(fakeApi.myProjects).toHaveBeenCalled());

      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), {
        target: { value: 'Project Token' },
      });
      await selectOption(t.tokenProjectLabel, 'Project A');
      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));

      await waitFor(() => expect(fakeApi.createToken).toHaveBeenCalled());
      expect(created[0]).toMatchObject({ project_id: 'proj_a' });
    });

    it("submits an empty project_id when the picker is left at its default '(no project)' option", async () => {
      const { fakeApi, created } = renderTokenList({});
      openCreate();
      await waitFor(() => expect(fakeApi.myProjects).toHaveBeenCalled());

      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), {
        target: { value: 'No Project Token' },
      });
      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));

      await waitFor(() => expect(fakeApi.createToken).toHaveBeenCalled());
      expect(created[0]).toMatchObject({ project_id: '' });
    });

    it("seeds the picker from the token's current project on edit and submits the new pick", async () => {
      const { fakeApi } = renderTokenList({
        tokens: [
          makeToken({
            id: 'tok_proj',
            name: 'Has Project',
            project_id: 'proj_a',
            project_name: 'Project A',
          }),
        ],
      });

      openEdit();
      await waitFor(() => expect(fakeApi.myProjects).toHaveBeenCalled());
      expect(screen.getByRole('combobox', { name: t.tokenProjectLabel })).toHaveValue('Project A');

      await selectOption(t.tokenProjectLabel, 'Project B');
      fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));

      await waitFor(() => expect(fakeApi.updateToken).toHaveBeenCalled());
      const [, body] = (fakeApi.updateToken as unknown as { mock: { calls: unknown[][] } }).mock
        .calls[0];
      expect(body).toMatchObject({ project_id: 'proj_b' });
    });

    it("clears the project attribution when picking '(no project)' on edit", async () => {
      const { fakeApi } = renderTokenList({
        tokens: [
          makeToken({
            id: 'tok_proj',
            name: 'Has Project',
            project_id: 'proj_a',
            project_name: 'Project A',
          }),
        ],
      });

      openEdit();
      await waitFor(() => expect(fakeApi.myProjects).toHaveBeenCalled());
      await selectOption(t.tokenProjectLabel, t.tokenProjectNone);
      fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));

      await waitFor(() => expect(fakeApi.updateToken).toHaveBeenCalled());
      const [, body] = (fakeApi.updateToken as unknown as { mock: { calls: unknown[][] } }).mock
        .calls[0];
      expect(body).toMatchObject({ project_id: '' });
    });

    it('keeps a stale project attribution selectable/visible even when it dropped out of myProjects()', async () => {
      renderTokenList({
        tokens: [
          makeToken({
            id: 'tok_stale',
            name: 'Stale Project',
            project_id: 'proj_gone',
            project_name: 'Departed Project',
          }),
        ],
        myProjects: [{ id: 'proj_a', name: 'Project A' }],
      });

      openEdit();
      await screen.findByRole('combobox', { name: t.tokenProjectLabel });
      // The field still shows the current (now-foreign) attribution rather than
      // silently blanking it out.
      expect(screen.getByRole('combobox', { name: t.tokenProjectLabel })).toHaveValue(
        'Departed Project',
      );
    });

    it('shows a specific toast on a token.project_not_member 403', async () => {
      const fakeApi = {
        createToken: vi.fn(async () => {
          throw new PortalApiError(403, 'token.project_not_member', 'forbidden');
        }),
        myProjects: vi.fn(async () => defaultProjects),
        deleteToken: vi.fn(),
        rotateToken: vi.fn(),
        serverModels: vi.fn(async () => []),
        updateChatSettings: vi.fn(),
        updateToken: vi.fn(),
        usableVendorAccounts: vi.fn(async () => ({ data: [] })),
        vendorAccountGroups: vi.fn(async () => ({ groups: [] })),
      };

      render(
        <ToastProvider>
          <TokenList
            t={t}
            api={fakeApi}
            tokens={[]}
            setTokens={vi.fn()}
            role="admin"
            models={models}
          />
        </ToastProvider>,
      );
      openCreate();
      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), { target: { value: 'T' } });
      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));

      expect(await screen.findByText(new RegExp(t.errorTokenProjectNotMember))).toBeInTheDocument();
    });
  });

  describe(`TokenList synthetic ChatSession row [${locale}]`, () => {
    // The ChatSession pseudo-token is now its own settings panel (a labelled
    // region), not a table row.
    function chatPanel() {
      return within(screen.getByRole('region', { name: t.chatSessionName }));
    }

    it('renders the localized name and hint, never the raw marker', () => {
      renderTokenList({
        tokens: [makeChatSessionRow(), makeToken({ id: 'tok_real', name: 'Real Token' })],
      });

      expect(screen.getByText(t.chatSessionName)).toBeInTheDocument();
      expect(screen.getByText(t.chatSessionHint)).toBeInTheDocument();
      // The stable backend marker "chat-session" must never surface as visible text.
      expect(screen.queryByText('chat-session')).not.toBeInTheDocument();
    });

    it('shows no edit / disable / delete actions for the ChatSession row', () => {
      renderTokenList({
        tokens: [makeChatSessionRow(), makeToken({ id: 'tok_real', name: 'Real Token' })],
      });

      const chat = chatPanel();
      expect(chat.queryByRole('button', { name: t.tokenActionEdit })).not.toBeInTheDocument();
      expect(chat.queryByRole('button', { name: t.tokenActionDelete })).not.toBeInTheDocument();
      expect(chat.queryByRole('button', { name: t.tokenActionDisable })).not.toBeInTheDocument();
      expect(chat.queryByRole('button', { name: t.tokenActionEnable })).not.toBeInTheDocument();

      // Real rows keep their normal actions (proves the branch is row-scoped).
      expect(screen.getByRole('button', { name: t.tokenActionEdit })).toBeInTheDocument();
      expect(screen.getByRole('button', { name: t.tokenActionDelete })).toBeInTheDocument();
    });

    it('saves the two profile flags via updateChatSettings, not updateToken', async () => {
      const { fakeApi } = renderTokenList({
        tokens: [makeChatSessionRow({ log_communication: false, secret: false })],
      });

      const chat = chatPanel();
      fireEvent.click(chat.getByLabelText(`${t.tokenLogCommunicationLabel} ${t.chatSessionName}`));
      fireEvent.click(chat.getByLabelText(`${t.tokenSecretLabel} ${t.chatSessionName}`));
      fireEvent.click(chat.getByRole('button', { name: t.tokenActionSave }));

      await waitFor(() => expect(fakeApi.updateChatSettings).toHaveBeenCalled());
      expect(fakeApi.updateChatSettings).toHaveBeenCalledWith({
        log_communication: true,
        secret: true,
      });
      expect(fakeApi.updateToken).not.toHaveBeenCalled();
      expect(fakeApi.deleteToken).not.toHaveBeenCalled();
    });

    it("seeds the checkboxes from the row's current flags", () => {
      renderTokenList({
        tokens: [makeChatSessionRow({ log_communication: true, secret: false })],
      });

      const chat = chatPanel();
      expect(
        chat.getByLabelText(`${t.tokenLogCommunicationLabel} ${t.chatSessionName}`),
      ).toBeChecked();
      expect(chat.getByLabelText(`${t.tokenSecretLabel} ${t.chatSessionName}`)).not.toBeChecked();
    });
  });

  describe(`TokenList temporarily unavailable provider rights [${locale}]`, () => {
    it.each(['disabled', 'needs_reconnect', 'subscriptions_disabled'])(
      'omits unchanged provider rights when renaming a token with a %s account',
      async (reason) => {
        const hiddenId = `hidden_${reason}`;
        const { fakeApi } = renderTokenList({
          vendorAccountsEnabled: true,
          unavailableAccountIds: [hiddenId],
          tokens: [
            makeToken({ vendor_access: { all: false, accounts: [{ account_id: hiddenId }] } }),
          ],
        });
        fireEvent.click(screen.getByRole('button', { name: t.tokenActionEdit }));
        await screen.findByRole('checkbox', { name: 'Work OpenAI' });
        fireEvent.change(screen.getByLabelText(t.tokenNameLabel), { target: { value: 'Renamed' } });
        fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));
        await waitFor(() => expect(fakeApi.updateToken).toHaveBeenCalled());
        expect(fakeApi.updateToken.mock.calls[0][1]).not.toHaveProperty('vendor_access');
      },
    );

    it.each([
      ['personal', false],
      ['personal', true],
      ['chat', false],
      ['chat', true],
    ] as const)(
      'preserves temporarily unavailable stored rights but prunes revoked IDs on a deliberate %s edit with all=%s',
      async (surface, all) => {
        const retained = ['disabled', 'needs_reconnect', 'subscriptions_disabled'].map(
          (reason) => ({
            account_id: `hidden_${reason}`,
            prefix_override: { enabled: true, value: `${reason}/` },
          }),
        );
        const policy = { all, accounts: [...retained, { account_id: 'revoked' }] };
        const { fakeApi } = renderTokenList({
          vendorAccountsEnabled: true,
          vendorAccounts: [makeVendorAccount({ is_owner: false, share_level: '', shared_by: '' })],
          unavailableAccountIds: retained.map((entry) => entry.account_id),
          tokens: [
            surface === 'chat'
              ? makeChatSessionRow({ vendor_access: policy })
              : makeToken({ vendor_access: policy }),
          ],
        });
        if (surface === 'personal')
          fireEvent.click(screen.getByRole('button', { name: t.tokenActionEdit }));
        fireEvent.click(await screen.findByRole('checkbox', { name: 'Work OpenAI' }));
        expect(screen.queryByRole('checkbox', { name: /hidden_|revoked/ })).not.toBeInTheDocument();
        fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));
        const save = surface === 'chat' ? fakeApi.updateChatSettings : fakeApi.updateToken;
        await waitFor(() => expect(save).toHaveBeenCalled());
        const body =
          surface === 'chat'
            ? (fakeApi.updateChatSettings.mock.calls as unknown[][])[0][0]
            : fakeApi.updateToken.mock.calls[0][1];
        expect(body).toHaveProperty('vendor_access', {
          all,
          accounts: [...retained, { account_id: 'acc_a' }],
        });
        expect(fakeApi.vendorAccounts).not.toHaveBeenCalled();
      },
    );

    it('does not turn unavailable account IDs into choices or grants on create', async () => {
      const { fakeApi, created } = renderTokenList({
        vendorAccountsEnabled: true,
        vendorAccounts: [],
        unavailableAccountIds: ['hidden_disabled'],
      });
      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));
      await screen.findByText(t.tokenVendorAccessNone);
      expect(screen.queryByRole('checkbox', { name: 'hidden_disabled' })).not.toBeInTheDocument();
      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), { target: { value: 'Empty' } });
      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));
      await waitFor(() => expect(fakeApi.createToken).toHaveBeenCalled());
      expect(created[0].vendor_access).toEqual({ all: false, accounts: [] });
    });
  });

  describe(`TokenList chat-session provider access [${locale}]`, () => {
    function chatPanel() {
      return within(screen.getByRole('region', { name: t.chatSessionName }));
    }
    function save() {
      fireEvent.click(chatPanel().getByRole('button', { name: t.tokenActionSave }));
    }

    it('pre-fills "all + incl. groups" for an unset user and sends only the booleans when untouched', async () => {
      const { fakeApi } = renderTokenList({
        vendorAccountsEnabled: true,
        tokens: [makeChatSessionRow({ vendor_access: { all: true, include_groups: true } })],
      });
      await waitFor(() => expect(fakeApi.usableVendorAccounts).toHaveBeenCalledTimes(1));
      expect(fakeApi.vendorAccounts).not.toHaveBeenCalled();
      expect(screen.queryByRole('checkbox', { name: 'Management only' })).not.toBeInTheDocument();
      const chat = chatPanel();
      expect(chat.getByLabelText(t.tokenVendorAccessAll)).toBeChecked();
      expect(chat.getByLabelText(t.tokenVendorAccessIncludeGroups)).toBeChecked();

      fireEvent.click(chat.getByLabelText(`${t.tokenSecretLabel} ${t.chatSessionName}`));
      save();
      await waitFor(() => expect(fakeApi.updateChatSettings).toHaveBeenCalled());
      expect(fakeApi.updateChatSettings).toHaveBeenCalledWith({
        log_communication: false,
        secret: true,
      });
      expect(fakeApi.vendorAccountGroups).toHaveBeenCalledTimes(1);
    });

    it('sends the explicit object once the editor was edited, even alongside a flag toggle', async () => {
      const { fakeApi } = renderTokenList({
        vendorAccountsEnabled: true,
        tokens: [makeChatSessionRow({ vendor_access: { all: true, include_groups: true } })],
      });
      const chat = chatPanel();
      fireEvent.click(chat.getByLabelText(t.tokenVendorAccessAll));
      fireEvent.click(await chat.findByRole('checkbox', { name: 'Work OpenAI' }));
      fireEvent.click(chat.getByLabelText(`${t.tokenSecretLabel} ${t.chatSessionName}`));

      save();
      await waitFor(() => expect(fakeApi.updateChatSettings).toHaveBeenCalled());
      expect(fakeApi.updateChatSettings).toHaveBeenCalledWith({
        log_communication: false,
        secret: true,
        vendor_access: { all: false, accounts: [{ account_id: 'acc_a' }] },
      });
    });

    it('an explicit-zero edit still sends {all:false, accounts:[]}', async () => {
      const { fakeApi } = renderTokenList({
        vendorAccountsEnabled: true,
        tokens: [makeChatSessionRow({ vendor_access: { all: true, include_groups: true } })],
      });
      const chat = chatPanel();
      await waitFor(() => expect(fakeApi.usableVendorAccounts).toHaveBeenCalled());
      expect(fakeApi.vendorAccounts).not.toHaveBeenCalled();
      fireEvent.click(chat.getByLabelText(t.tokenVendorAccessAll));

      save();
      await waitFor(() => expect(fakeApi.updateChatSettings).toHaveBeenCalled());
      expect(fakeApi.updateChatSettings).toHaveBeenCalledWith({
        log_communication: false,
        secret: false,
        vendor_access: { all: false, accounts: [] },
      });
    });

    it('leaves an explicit "no providers" row untouched when only a flag is saved', async () => {
      const { fakeApi } = renderTokenList({
        vendorAccountsEnabled: true,
        tokens: [makeChatSessionRow({ vendor_access: { all: false, accounts: [] } })],
      });
      const chat = chatPanel();
      expect(await chat.findByRole('checkbox', { name: 'Work OpenAI' })).not.toBeChecked();
      expect(chat.getByLabelText(t.tokenVendorAccessAll)).not.toBeChecked();

      save();
      await waitFor(() => expect(fakeApi.updateChatSettings).toHaveBeenCalled());
      expect(fakeApi.updateChatSettings).toHaveBeenCalledWith({
        log_communication: false,
        secret: false,
      });
    });

    it('unticking all and ticking one account sends that explicit list', async () => {
      const { fakeApi } = renderTokenList({
        vendorAccountsEnabled: true,
        tokens: [makeChatSessionRow({ vendor_access: { all: true, include_groups: true } })],
      });
      const chat = chatPanel();
      fireEvent.click(chat.getByLabelText(t.tokenVendorAccessAll));
      fireEvent.click(await chat.findByRole('checkbox', { name: 'Work OpenAI' }));

      save();
      await waitFor(() => expect(fakeApi.updateChatSettings).toHaveBeenCalled());
      expect(fakeApi.updateChatSettings).toHaveBeenCalledWith({
        log_communication: false,
        secret: false,
        vendor_access: { all: false, accounts: [{ account_id: 'acc_a' }] },
      });
    });

    it('hides the editor behind a hint and sends only the booleans when the row has no policy', async () => {
      const { fakeApi } = renderTokenList({
        vendorAccountsEnabled: true,
        tokens: [makeChatSessionRow()],
      });
      const chat = chatPanel();
      expect(chat.getByText(t.chatSessionVendorAccessUnavailable)).toBeInTheDocument();
      expect(chat.queryByLabelText(t.tokenVendorAccessAll)).not.toBeInTheDocument();

      save();
      await waitFor(() => expect(fakeApi.updateChatSettings).toHaveBeenCalled());
      expect(fakeApi.updateChatSettings).toHaveBeenCalledWith({
        log_communication: false,
        secret: false,
      });
      expect(fakeApi.usableVendorAccounts).not.toHaveBeenCalled();
    });

    it('omits the editor and the field while the vendor-accounts flag is off', async () => {
      const { fakeApi } = renderTokenList({
        tokens: [makeChatSessionRow({ vendor_access: { all: true, include_groups: true } })],
      });
      expect(chatPanel().queryByText(t.tokenVendorAccessLabel)).not.toBeInTheDocument();
      save();
      await waitFor(() => expect(fakeApi.updateChatSettings).toHaveBeenCalled());
      expect(fakeApi.updateChatSettings).toHaveBeenCalledWith({
        log_communication: false,
        secret: false,
      });
      expect(fakeApi.usableVendorAccounts).not.toHaveBeenCalled();
    });

    it('renders a policy conflict translated', async () => {
      const { fakeApi } = renderTokenList({
        vendorAccountsEnabled: true,
        tokens: [makeChatSessionRow({ vendor_access: { all: true, include_groups: true } })],
      });
      fakeApi.updateChatSettings.mockRejectedValueOnce(
        new PortalApiError(400, 'portal.token_vendor_access_conflict', 'raw'),
      );
      await waitFor(() => expect(fakeApi.usableVendorAccounts).toHaveBeenCalled());
      save();
      expect(
        await screen.findByText(
          `portal.token_vendor_access_conflict: ${t.errorTokenVendorAccessConflict}`,
        ),
      ).toBeInTheDocument();
    });
  });

  describe(`TokenList one-time-secret reveal modal [${locale}]`, () => {
    it('shows the created secret in a widened (md) dialog', async () => {
      renderTokenList({});
      openCreate();
      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), { target: { value: 'Reveal Me' } });
      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));

      const dialog = await screen.findByRole('dialog');
      expect(dialog).toHaveClass('MuiDialog-paperWidthMd');
      expect(within(dialog).getByText('opaigw_created_secret')).toBeInTheDocument();
    });
  });

  describe(`TokenList Claude Code usage display option (#407) [${locale}]`, () => {
    const box = () => screen.getByRole('checkbox', { name: t.tokenClaudeCodeUsageDisplay });

    it('defaults to off, shows the hint and sends false on create', async () => {
      const { fakeApi, created } = renderTokenList({});
      openCreate();
      expect(box()).not.toBeChecked();
      expect(screen.getByText(t.tokenClaudeCodeUsageDisplayHint)).toBeInTheDocument();
      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), { target: { value: 'neu' } });
      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));
      await waitFor(() => expect(fakeApi.createToken).toHaveBeenCalled());
      expect(created[0]).toMatchObject({ claude_code_usage_display: false });
    });

    it('sends true on create when checked and shows the long secret unchanged', async () => {
      const longSecret = `eyJhbGciOi.${'a'.repeat(130)}.signature`;
      const { fakeApi, created } = renderTokenList({ createdSecret: longSecret });
      openCreate();
      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), { target: { value: 'cc' } });
      fireEvent.click(box());
      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));
      await waitFor(() => expect(fakeApi.createToken).toHaveBeenCalled());
      expect(created[0]).toMatchObject({ claude_code_usage_display: true });
      const dialog = await screen.findByRole('dialog');
      expect(within(dialog).getByText(longSecret)).toBeInTheDocument();
    });

    it('resets to off when the create form is opened again', async () => {
      const { fakeApi } = renderTokenList({});
      openCreate();
      fireEvent.click(box());
      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), { target: { value: 'cc' } });
      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));
      await waitFor(() => expect(fakeApi.createToken).toHaveBeenCalled());
      fireEvent.click(await screen.findByRole('button', { name: t.captureClose }));
      fireEvent.click(await screen.findByRole('button', { name: t.tokenCreate }));
      expect(box()).not.toBeChecked();
    });

    it('shows a Claude Code chip only on tokens with the flag', () => {
      renderTokenList({
        tokens: [
          makeToken({ id: 'tok_a', name: 'With Flag', claude_code_usage_display: true }),
          makeToken({ id: 'tok_b', name: 'Without Flag' }),
        ],
      });
      const withRow = screen.getByText('With Flag').closest('tr') as HTMLElement;
      const withoutRow = screen.getByText('Without Flag').closest('tr') as HTMLElement;
      expect(within(withRow).getByText(t.tokenClaudeCodeBadge)).toBeInTheDocument();
      expect(within(withoutRow).queryByText(t.tokenClaudeCodeBadge)).not.toBeInTheDocument();
    });
  });

  describe(`TokenList Claude Code option on an existing token (#407) [${locale}]`, () => {
    const box = () => screen.getByRole('checkbox', { name: t.tokenClaudeCodeUsageDisplay });
    const rotateMock = (fakeApi: { rotateToken: unknown }) =>
      fakeApi.rotateToken as unknown as { mock: { calls: unknown[][] } };

    it('shows the stored value and no warning until it is changed', () => {
      renderTokenList({
        tokens: [makeToken({ id: 'tok_e', claude_code_usage_display: true })],
      });
      openEdit();
      expect(box()).toBeChecked();
      expect(screen.queryByText(t.tokenClaudeCodeUsageRotateWarning)).not.toBeInTheDocument();
      fireEvent.click(box());
      expect(screen.getByText(t.tokenClaudeCodeUsageRotateWarning)).toBeInTheDocument();
      fireEvent.click(box());
      expect(screen.queryByText(t.tokenClaudeCodeUsageRotateWarning)).not.toBeInTheDocument();
    });

    it('saves, rotates with the new value and reveals the new secret', async () => {
      const { fakeApi } = renderTokenList({
        tokens: [makeToken({ id: 'tok_e', claude_code_usage_display: false })],
      });
      openEdit();
      fireEvent.click(box());
      fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));

      await waitFor(() =>
        expect(fakeApi.rotateToken).toHaveBeenCalledWith('tok_e', {
          claude_code_usage_display: true,
        }),
      );
      const [, body] = (fakeApi.updateToken as unknown as { mock: { calls: unknown[][] } }).mock
        .calls[0];
      expect(body).not.toHaveProperty('claude_code_usage_display');
      expect(await screen.findByText('opaigw_rotated_secret')).toBeInTheDocument();
    });

    it('does not rotate when the checkbox is left unchanged', async () => {
      const { fakeApi } = renderTokenList({
        tokens: [makeToken({ id: 'tok_e', claude_code_usage_display: true })],
      });
      openEdit();
      fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));
      await waitFor(() => expect(fakeApi.updateToken).toHaveBeenCalled());
      expect(rotateMock(fakeApi).mock.calls).toHaveLength(0);
    });

    it('shows the error and keeps the old setting when the rotation fails after the save', async () => {
      const fakeApi = {
        createToken: vi.fn(),
        updateToken: vi.fn(async (id: string, body: Record<string, unknown>) =>
          makeToken({ id, name: (body.name as string) ?? '', claude_code_usage_display: false }),
        ),
        deleteToken: vi.fn(),
        rotateToken: vi.fn(async () => {
          throw new PortalApiError(500, 'internal', 'boom');
        }),
        updateChatSettings: vi.fn(),
        myProjects: vi.fn(async () => defaultProjects),
        serverModels: vi.fn(async () => []),
        usableVendorAccounts: vi.fn(async () => ({ data: [] })),
        vendorAccountGroups: vi.fn(async () => ({ groups: [] })),
      };
      const setTokens = vi.fn();
      render(
        <ToastProvider>
          <TokenList
            t={t}
            api={fakeApi}
            tokens={[makeToken({ id: 'tok_e', claude_code_usage_display: false })]}
            setTokens={setTokens}
            role="admin"
            models={models}
            servers={[]}
          />
        </ToastProvider>,
      );
      openEdit();
      fireEvent.click(box());
      fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));

      await waitFor(() => expect(fakeApi.rotateToken).toHaveBeenCalled());
      // The rotate warning plus the error toast.
      await waitFor(() => expect(screen.getAllByRole('alert')).toHaveLength(2));
      expect(screen.queryByText('opaigw_rotated_secret')).not.toBeInTheDocument();
      // The list state only ever received the PATCH result (old setting).
      for (const [updater] of setTokens.mock.calls) {
        const next = (updater as (rows: PortalToken[]) => PortalToken[])([
          makeToken({ id: 'tok_e' }),
        ]);
        expect(next.every((row) => row.claude_code_usage_display === false)).toBe(true);
      }
    });
  });

  describe(`TokenList usage-limit switches (#420) [${locale}]`, () => {
    const send = () => screen.getByRole('checkbox', { name: t.tokenSendUsageLimits });
    const codex = () => screen.getByRole('checkbox', { name: t.tokenCodexModelSwitchPrompt });
    const format = () => screen.getByRole('checkbox', { name: t.tokenClaudeCodeUsageDisplay });
    const bodyOf = (fn: unknown) =>
      (fn as { mock: { calls: unknown[][] } }).mock.calls[0][1] as Record<string, unknown>;

    it('shows both help texts', () => {
      renderTokenList({});
      openCreate();
      expect(screen.getByText(t.tokenSendUsageLimitsHint)).toBeInTheDocument();
      expect(screen.getByText(t.tokenCodexModelSwitchPromptHint)).toBeInTheDocument();
      expect(t.tokenSendUsageLimitsHint).toMatch(/Codex/);
      expect(t.tokenCodexModelSwitchPromptHint).toMatch(/gpt-5\.4-mini/);
      expect(t.tokenCodexModelSwitchPromptHint).toMatch(/90/);
    });

    it('sends both switches false by default on create', async () => {
      const { fakeApi, created } = renderTokenList({});
      openCreate();
      expect(send()).not.toBeChecked();
      expect(codex()).not.toBeChecked();
      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), { target: { value: 'n' } });
      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));
      await waitFor(() => expect(fakeApi.createToken).toHaveBeenCalled());
      expect(created[0]).toMatchObject({
        send_usage_limits: false,
        codex_model_switch_prompt: false,
      });
    });

    it('sends both switches on create', async () => {
      const { fakeApi, created } = renderTokenList({});
      openCreate();
      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), { target: { value: 'n' } });
      fireEvent.click(send());
      fireEvent.click(codex());
      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));
      await waitFor(() => expect(fakeApi.createToken).toHaveBeenCalled());
      expect(created[0]).toMatchObject({
        send_usage_limits: true,
        codex_model_switch_prompt: true,
      });
    });

    it('keeps the Codex switch disabled until usage limits are sent, and clears it with them', () => {
      renderTokenList({});
      openCreate();
      expect(codex()).toBeDisabled();
      fireEvent.click(send());
      expect(codex()).toBeEnabled();
      fireEvent.click(codex());
      expect(codex()).toBeChecked();
      fireEvent.click(send());
      expect(codex()).not.toBeChecked();
      expect(codex()).toBeDisabled();
    });

    it('ticks usage limits with the Claude Code token format, and lets the user untick them', () => {
      renderTokenList({});
      openCreate();
      fireEvent.click(format());
      expect(send()).toBeChecked();
      fireEvent.click(send());
      expect(send()).not.toBeChecked();
      expect(format()).toBeChecked();
    });

    it('resets both switches when the create form is opened again', async () => {
      const { fakeApi } = renderTokenList({});
      openCreate();
      fireEvent.click(send());
      fireEvent.click(codex());
      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), { target: { value: 'n' } });
      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));
      await waitFor(() => expect(fakeApi.createToken).toHaveBeenCalled());
      fireEvent.click(await screen.findByRole('button', { name: t.captureClose }));
      fireEvent.click(await screen.findByRole('button', { name: t.tokenCreate }));
      expect(send()).not.toBeChecked();
      expect(codex()).not.toBeChecked();
    });

    it('PATCHes both changed values on edit without rotating', async () => {
      const { fakeApi } = renderTokenList({ tokens: [makeToken({ id: 'tok_e' })] });
      openEdit();
      expect(send()).not.toBeChecked();
      fireEvent.click(send());
      fireEvent.click(codex());
      expect(screen.queryByText(t.tokenClaudeCodeUsageRotateWarning)).not.toBeInTheDocument();
      fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));
      await waitFor(() => expect(fakeApi.updateToken).toHaveBeenCalled());
      expect(bodyOf(fakeApi.updateToken)).toMatchObject({
        send_usage_limits: true,
        codex_model_switch_prompt: true,
      });
      expect(
        (fakeApi.rotateToken as unknown as { mock: { calls: unknown[][] } }).mock.calls,
      ).toHaveLength(0);
    });

    it('shows the stored values on edit and PATCHes an unchecked pair', async () => {
      const { fakeApi } = renderTokenList({
        tokens: [
          makeToken({ id: 'tok_e', send_usage_limits: true, codex_model_switch_prompt: true }),
        ],
      });
      openEdit();
      expect(send()).toBeChecked();
      expect(codex()).toBeChecked();
      fireEvent.click(send());
      fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));
      await waitFor(() => expect(fakeApi.updateToken).toHaveBeenCalled());
      expect(bodyOf(fakeApi.updateToken)).toMatchObject({
        send_usage_limits: false,
        codex_model_switch_prompt: false,
      });
    });

    it('shows a badge only on tokens that send usage limits', () => {
      renderTokenList({
        tokens: [
          makeToken({ id: 'tok_a', name: 'Sends', send_usage_limits: true }),
          makeToken({ id: 'tok_b', name: 'Silent' }),
        ],
      });
      const on = screen.getByText('Sends').closest('tr') as HTMLElement;
      const off = screen.getByText('Silent').closest('tr') as HTMLElement;
      expect(within(on).getByText(t.tokenUsageLimitsBadge)).toBeInTheDocument();
      expect(within(off).queryByText(t.tokenUsageLimitsBadge)).not.toBeInTheDocument();
    });
  });

  describe(`TokenList rotate action [${locale}]`, () => {
    it('requires confirmation, then rotates and reveals the new secret', async () => {
      const { fakeApi } = renderTokenList({
        tokens: [makeToken({ id: 'tok_rot', name: 'Rotate Me' })],
      });

      // The row rotate icon is unambiguous before the dialog opens.
      fireEvent.click(screen.getByRole('button', { name: t.tokenActionRotate }));

      // Confirm is required: nothing fired yet, the confirm dialog is shown.
      expect(fakeApi.rotateToken).not.toHaveBeenCalled();
      const dialog = within(screen.getByRole('dialog'));
      expect(screen.getByText(t.tokenRotateConfirmTitle)).toBeInTheDocument();

      fireEvent.click(dialog.getByRole('button', { name: t.tokenRotateConfirm }));

      await waitFor(() => expect(fakeApi.rotateToken).toHaveBeenCalledWith('tok_rot'));
      // The existing one-time-secret reveal now shows the freshly rotated secret.
      expect(await screen.findByText('opaigw_rotated_secret')).toBeInTheDocument();
    });

    it('does not call rotateToken until the dialog is confirmed', () => {
      const { fakeApi } = renderTokenList({
        tokens: [makeToken({ id: 'tok_rot', name: 'Rotate Me' })],
      });
      fireEvent.click(screen.getByRole('button', { name: t.tokenActionRotate }));
      expect(fakeApi.rotateToken).not.toHaveBeenCalled();
    });

    it('shows no rotate action for the ChatSession pseudo row', () => {
      renderTokenList({
        tokens: [makeChatSessionRow(), makeToken({ id: 'tok_real', name: 'Real Token' })],
      });
      const chat = within(screen.getByRole('region', { name: t.chatSessionName }));
      expect(chat.queryByRole('button', { name: t.tokenActionRotate })).not.toBeInTheDocument();
      // The real row keeps its rotate action (proves the pseudo-row exclusion is real).
      expect(screen.getByRole('button', { name: t.tokenActionRotate })).toBeInTheDocument();
    });
  });

  describe(`TokenList server override (Task 6) [${locale}]`, () => {
    it('hides the whole control when the caller manages zero servers', () => {
      renderTokenList({});
      openCreate();
      expect(
        screen.queryByRole('combobox', { name: t.serverOverrideLabel }),
      ).not.toBeInTheDocument();
    });

    it('shows the picker (and no force checkbox yet) when the caller manages at least one server', () => {
      renderTokenList({ servers: [makeServer({ id: 'srv_a', name: 'Server A' })] });
      openCreate();
      expect(screen.getByRole('combobox', { name: t.serverOverrideLabel })).toBeInTheDocument();
      // The force checkbox only appears once a server is actually picked.
      expect(screen.queryByLabelText(t.serverOverrideForceLabel)).not.toBeInTheDocument();
    });

    it('labels a maintenance-status server, filters the model dropdown to its offered models once picked, and submits both fields', async () => {
      const { fakeApi, created } = renderTokenList({
        servers: [
          makeServer({ id: 'srv_a', name: 'Server A', status: 'active' }),
          makeServer({ id: 'srv_b', name: 'Server B', status: 'maintenance' }),
        ],
        serverModelsByServer: {
          srv_a: [{ id: 'server-only-model', display_name: 'server-only-model' }],
        },
      });
      openCreate();

      // The maintenance server is annotated in the option list.
      fireEvent.mouseDown(screen.getByRole('combobox', { name: t.serverOverrideLabel }));
      expect(
        await screen.findByRole('option', { name: `Server B (${t.statusMaintenance})` }),
      ).toBeInTheDocument();
      fireEvent.click(screen.getByRole('option', { name: 'Server A' }));

      await waitFor(() => expect(fakeApi.serverModels).toHaveBeenCalledWith('srv_a'));
      // The force checkbox now renders (server override is set).
      expect(screen.getByLabelText(t.serverOverrideForceLabel)).toBeInTheDocument();

      // The model-override map's per-row "to" dropdown now offers ONLY the
      // override server's own model, not the full model list.
      fireEvent.click(screen.getByRole('button', { name: t.tokenOverrideAddRow }));
      fireEvent.mouseDown(screen.getByRole('combobox', { name: `${t.tokenOverrideToLabel} 1` }));
      expect(await screen.findByRole('option', { name: 'server-only-model' })).toBeInTheDocument();
      expect(screen.queryByRole('option', { name: 'gpt-oss-20b' })).not.toBeInTheDocument();
      fireEvent.click(screen.getByRole('option', { name: 'server-only-model' }));
      fireEvent.change(screen.getByRole('textbox', { name: `${t.tokenOverrideFromLabel} 1` }), {
        target: { value: 'req' },
      });

      fireEvent.click(screen.getByLabelText(t.serverOverrideForceLabel));
      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), {
        target: { value: 'Overridden' },
      });
      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));

      await waitFor(() => expect(fakeApi.createToken).toHaveBeenCalled());
      expect(created[0]).toMatchObject({
        server_override: 'srv_a',
        server_override_force_unreachable: true,
        model_override_map: { req: { to: 'server-only-model', offer: false, hide_target: false } },
      });
    });

    it("seeds the picker + checkbox from the token's current override on edit", async () => {
      const { fakeApi } = renderTokenList({
        servers: [makeServer({ id: 'srv_a', name: 'Server A' })],
        tokens: [
          makeToken({
            id: 'tok_edit',
            name: 'Edit Me',
            server_override: 'srv_a',
            server_override_force_unreachable: true,
          }),
        ],
      });

      openEdit();
      expect(screen.getByRole('combobox', { name: t.serverOverrideLabel })).toHaveValue('Server A');
      expect(screen.getByLabelText(t.serverOverrideForceLabel)).toBeChecked();

      fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));

      await waitFor(() => expect(fakeApi.updateToken).toHaveBeenCalled());
      const [, body] = (fakeApi.updateToken as unknown as { mock: { calls: unknown[][] } }).mock
        .calls[0];
      expect(body).toMatchObject({
        server_override: 'srv_a',
        server_override_force_unreachable: true,
      });
    });
  });

  describe(`TokenList unknown-model redirect (Task 8) [${locale}]`, () => {
    it('keeps the sub-settings disabled until the redirect is on', () => {
      renderTokenList({});
      openCreate();
      expect(screen.getByRole('checkbox', { name: t.tokenUnknownRedirectBlocked })).toBeDisabled();
      expect(screen.getByLabelText(t.tokenUnknownFallback)).toBeDisabled();

      fireEvent.click(screen.getByRole('checkbox', { name: t.tokenUnknownRedirect }));

      expect(
        screen.getByRole('checkbox', { name: t.tokenUnknownRedirectBlocked }),
      ).not.toBeDisabled();
      expect(screen.getByLabelText(t.tokenUnknownFallback)).not.toBeDisabled();
    });

    it('shows the last used model in the edit form', () => {
      renderTokenList({ tokens: [makeToken({ last_used_model: 'qwen3-32b' })] });
      openEdit();
      expect(screen.getByText('qwen3-32b')).toBeInTheDocument();
    });

    it('shows a placeholder when the token has never been used', () => {
      renderTokenList({ tokens: [makeToken({ last_used_model: '' })] });
      openEdit();
      expect(screen.getByText(t.tokenLastUsedModelNone)).toBeInTheDocument();
    });

    it('always shows the placeholder in the create form (no last-used value yet)', () => {
      renderTokenList({});
      openCreate();
      expect(screen.getByText(t.tokenLastUsedModelNone)).toBeInTheDocument();
    });

    it('offers models and groups in one fallback picker', async () => {
      renderTokenList({
        models: [
          { id: 'qwen3-32b', display_name: 'qwen3-32b', flavors: ['openai'], loading_on_count: 0 },
          {
            id: 'fast-group',
            display_name: 'fast-group',
            flavors: ['openai'],
            loading_on_count: 0,
            is_group: true,
          },
        ],
      });
      openCreate();
      fireEvent.click(screen.getByRole('checkbox', { name: t.tokenUnknownRedirect }));
      fireEvent.mouseDown(screen.getByLabelText(t.tokenUnknownFallback));
      expect(await screen.findByRole('option', { name: 'qwen3-32b' })).toBeInTheDocument();
      expect(screen.getByRole('option', { name: 'fast-group' })).toBeInTheDocument();
    });

    it('sends the redirect settings on submit', async () => {
      const { fakeApi, created } = renderTokenList({});
      openCreate();
      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), { target: { value: 'neu' } });
      fireEvent.click(screen.getByRole('checkbox', { name: t.tokenUnknownRedirect }));
      fireEvent.click(screen.getByRole('checkbox', { name: t.tokenUnknownRedirectBlocked }));
      await selectOption(t.tokenUnknownFallback, 'gpt-oss-20b');
      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));

      await waitFor(() => expect(fakeApi.createToken).toHaveBeenCalled());
      expect(created[0]).toMatchObject({
        unknown_model_redirect: true,
        unknown_model_redirect_blocked: true,
        unknown_model_fallback: 'gpt-oss-20b',
      });
    });

    it('never sends last_used_model on create, even blank', async () => {
      const { fakeApi, created } = renderTokenList({});
      openCreate();
      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), { target: { value: 'neu' } });
      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));

      await waitFor(() => expect(fakeApi.createToken).toHaveBeenCalled());
      expect(created[0]).not.toHaveProperty('last_used_model');
    });

    it('never resends last_used_model when saving an edit', async () => {
      const { fakeApi } = renderTokenList({
        tokens: [makeToken({ id: 'tok_edit', last_used_model: 'qwen3-32b' })],
      });
      openEdit();
      fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));

      await waitFor(() => expect(fakeApi.updateToken).toHaveBeenCalled());
      const [, body] = (fakeApi.updateToken as unknown as { mock: { calls: unknown[][] } }).mock
        .calls[0];
      expect(body).not.toHaveProperty('last_used_model');
    });

    it("seeds the redirect settings from the token's current values on edit", async () => {
      const { fakeApi } = renderTokenList({
        tokens: [
          makeToken({
            id: 'tok_edit',
            unknown_model_redirect: true,
            unknown_model_redirect_blocked: true,
            unknown_model_fallback: 'gpt-oss-20b',
          }),
        ],
      });

      openEdit();
      expect(screen.getByRole('checkbox', { name: t.tokenUnknownRedirect })).toBeChecked();
      expect(screen.getByRole('checkbox', { name: t.tokenUnknownRedirectBlocked })).toBeChecked();
      expect(screen.getByLabelText(t.tokenUnknownFallback)).toHaveValue('gpt-oss-20b');

      fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));

      await waitFor(() => expect(fakeApi.updateToken).toHaveBeenCalled());
      const [, body] = (fakeApi.updateToken as unknown as { mock: { calls: unknown[][] } }).mock
        .calls[0];
      expect(body).toMatchObject({
        unknown_model_redirect: true,
        unknown_model_redirect_blocked: true,
        unknown_model_fallback: 'gpt-oss-20b',
      });
    });

    it('clears the sub-settings when the redirect is switched off before saving', async () => {
      const { fakeApi } = renderTokenList({
        tokens: [
          makeToken({
            id: 'tok_edit',
            unknown_model_redirect: true,
            unknown_model_redirect_blocked: true,
            unknown_model_fallback: 'gpt-oss-20b',
          }),
        ],
      });

      openEdit();
      // Seeded on: both sub-settings visible/enabled and set.
      expect(screen.getByRole('checkbox', { name: t.tokenUnknownRedirectBlocked })).toBeChecked();
      expect(screen.getByLabelText(t.tokenUnknownFallback)).toHaveValue('gpt-oss-20b');

      // Turn the redirect itself off — the sub-settings must not just render
      // disabled, they must be cleared, so the saved request matches what the
      // form now shows.
      fireEvent.click(screen.getByRole('checkbox', { name: t.tokenUnknownRedirect }));
      fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));

      await waitFor(() => expect(fakeApi.updateToken).toHaveBeenCalled());
      const [, body] = (fakeApi.updateToken as unknown as { mock: { calls: unknown[][] } }).mock
        .calls[0];
      expect(body).toMatchObject({
        unknown_model_redirect: false,
        unknown_model_redirect_blocked: false,
        unknown_model_fallback: '',
      });
    });
  });

  describe(`TokenList Claude model aliases toggle (#225) [${locale}]`, () => {
    function updateBody(fakeApi: { updateToken: unknown }) {
      const [, body] = (fakeApi.updateToken as { mock: { calls: unknown[][] } }).mock.calls[0];
      return body;
    }

    it('defaults to off and sends claude_model_aliases: false on create', async () => {
      const { fakeApi, created } = renderTokenList({});
      openCreate();
      expect(screen.getByRole('checkbox', { name: t.tokenClaudeAliases })).not.toBeChecked();
      expect(screen.getByText(t.tokenClaudeAliasesHint)).toBeInTheDocument();
      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), { target: { value: 'neu' } });
      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));

      await waitFor(() => expect(fakeApi.createToken).toHaveBeenCalled());
      expect(created[0]).toMatchObject({ claude_model_aliases: false });
    });

    it('sends claude_model_aliases: true on create once the checkbox is toggled', async () => {
      const { fakeApi, created } = renderTokenList({});
      openCreate();
      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), { target: { value: 'neu' } });
      fireEvent.click(screen.getByRole('checkbox', { name: t.tokenClaudeAliases }));
      expect(screen.getByRole('checkbox', { name: t.tokenClaudeAliases })).toBeChecked();
      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));

      await waitFor(() => expect(fakeApi.createToken).toHaveBeenCalled());
      expect(created[0]).toMatchObject({ claude_model_aliases: true });
    });

    it("seeds the checkbox from the token's current value on edit and resends it on save", async () => {
      const { fakeApi } = renderTokenList({
        tokens: [makeToken({ id: 'tok_edit', claude_model_aliases: true })],
      });

      openEdit();
      expect(screen.getByRole('checkbox', { name: t.tokenClaudeAliases })).toBeChecked();

      fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));

      await waitFor(() => expect(fakeApi.updateToken).toHaveBeenCalled());
      expect(updateBody(fakeApi)).toMatchObject({ claude_model_aliases: true });
    });

    it('sends the toggled value in the update body when the checkbox is changed on edit', async () => {
      const { fakeApi } = renderTokenList({
        tokens: [makeToken({ id: 'tok_edit', claude_model_aliases: true })],
      });

      openEdit();
      fireEvent.click(screen.getByRole('checkbox', { name: t.tokenClaudeAliases }));
      expect(screen.getByRole('checkbox', { name: t.tokenClaudeAliases })).not.toBeChecked();
      fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));

      await waitFor(() => expect(fakeApi.updateToken).toHaveBeenCalled());
      expect(updateBody(fakeApi)).toMatchObject({ claude_model_aliases: false });
    });

    it('treats a token without the field as off on edit and enables it on save when toggled', async () => {
      const { fakeApi } = renderTokenList({ tokens: [makeToken({ id: 'tok_edit' })] });

      openEdit();
      expect(screen.getByRole('checkbox', { name: t.tokenClaudeAliases })).not.toBeChecked();
      fireEvent.click(screen.getByRole('checkbox', { name: t.tokenClaudeAliases }));
      fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));

      await waitFor(() => expect(fakeApi.updateToken).toHaveBeenCalled());
      expect(updateBody(fakeApi)).toMatchObject({ claude_model_aliases: true });
    });
  });

  describe(`TokenList decisions confidence normalization toggle (#373) [${locale}]`, () => {
    const box = () => screen.getByRole('checkbox', { name: t.tokenDecisionsConfidenceNormalize });
    function updateBody(fakeApi: { updateToken: unknown }) {
      const [, body] = (fakeApi.updateToken as { mock: { calls: unknown[][] } }).mock.calls[0];
      return body;
    }

    it('defaults to off and sends false on create', async () => {
      const { fakeApi, created } = renderTokenList({});
      openCreate();
      expect(box()).not.toBeChecked();
      expect(screen.getByText(t.tokenDecisionsConfidenceNormalizeHint)).toBeInTheDocument();
      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), { target: { value: 'neu' } });
      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));
      await waitFor(() => expect(fakeApi.createToken).toHaveBeenCalled());
      expect(created[0]).toMatchObject({ decisions_confidence_normalize: false });
    });

    it('sends true on create once toggled', async () => {
      const { fakeApi, created } = renderTokenList({});
      openCreate();
      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), { target: { value: 'neu' } });
      fireEvent.click(box());
      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));
      await waitFor(() => expect(fakeApi.createToken).toHaveBeenCalled());
      expect(created[0]).toMatchObject({ decisions_confidence_normalize: true });
    });

    it('seeds from the stored value on edit and resends it on save', async () => {
      const { fakeApi } = renderTokenList({
        tokens: [makeToken({ id: 'tok_edit', decisions_confidence_normalize: true })],
      });
      openEdit();
      expect(box()).toBeChecked();
      fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));
      await waitFor(() => expect(fakeApi.updateToken).toHaveBeenCalled());
      expect(updateBody(fakeApi)).toMatchObject({ decisions_confidence_normalize: true });
    });

    it('treats a token without the field as off and sends the toggled value on edit', async () => {
      const { fakeApi } = renderTokenList({ tokens: [makeToken({ id: 'tok_edit' })] });
      openEdit();
      expect(box()).not.toBeChecked();
      fireEvent.click(box());
      fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));
      await waitFor(() => expect(fakeApi.updateToken).toHaveBeenCalled());
      expect(updateBody(fakeApi)).toMatchObject({ decisions_confidence_normalize: true });
    });
  });

  describe(`TokenList decisions emulation toggle (#380) [${locale}]`, () => {
    const box = () => screen.getByRole('checkbox', { name: t.tokenDecisionsEmulation });

    it('defaults to off and sends false on create', async () => {
      const { fakeApi, created } = renderTokenList({});
      openCreate();
      expect(box()).not.toBeChecked();
      expect(screen.getByText(t.tokenDecisionsEmulationHint)).toBeInTheDocument();
      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), { target: { value: 'neu' } });
      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));
      await waitFor(() => expect(fakeApi.createToken).toHaveBeenCalled());
      expect(created[0]).toMatchObject({ decisions_emulation: false });
    });

    it('sends true on create once toggled', async () => {
      const { fakeApi, created } = renderTokenList({});
      openCreate();
      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), { target: { value: 'neu' } });
      fireEvent.click(box());
      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));
      await waitFor(() => expect(fakeApi.createToken).toHaveBeenCalled());
      expect(created[0]).toMatchObject({ decisions_emulation: true });
    });

    it('seeds from the stored value on edit and resends the toggled value on save', async () => {
      const { fakeApi } = renderTokenList({
        tokens: [makeToken({ id: 'tok_edit', decisions_emulation: true })],
      });
      openEdit();
      expect(box()).toBeChecked();
      fireEvent.click(box());
      fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));
      await waitFor(() => expect(fakeApi.updateToken).toHaveBeenCalled());
      const [, body] = (fakeApi.updateToken as unknown as { mock: { calls: unknown[][] } }).mock
        .calls[0];
      expect(body).toMatchObject({ decisions_emulation: false });
    });
  });

  describe(`TokenList has no Claude Code effort toggle [${locale}]`, () => {
    it('token form has no effort toggle on create or edit and sends no effort field', async () => {
      const { fakeApi, created } = renderTokenList({
        tokens: [makeToken({ id: 'tok_edit', claude_effort_compatibility: true })],
      });
      openCreate();
      expect(screen.queryByRole('checkbox', { name: /effort/i })).not.toBeInTheDocument();
      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), { target: { value: 'neu' } });
      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));
      await waitFor(() => expect(fakeApi.createToken).toHaveBeenCalled());
      expect(created[0]).not.toHaveProperty('claude_effort_compatibility');
    });

    it('edit dialog has no effort toggle and its update body omits the field', async () => {
      const { fakeApi } = renderTokenList({
        tokens: [makeToken({ id: 'tok_edit', claude_effort_compatibility: true })],
      });
      openEdit();
      expect(screen.queryByRole('checkbox', { name: /effort/i })).not.toBeInTheDocument();
      fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));
      await waitFor(() => expect(fakeApi.updateToken).toHaveBeenCalled());
      const [, body] = (fakeApi.updateToken as { mock: { calls: unknown[][] } }).mock.calls[0];
      expect(body).not.toHaveProperty('claude_effort_compatibility');
    });
  });

  describe(`TokenList override pickers offer only names served under an API [${locale}]`, () => {
    it('leaves such a name out of a rule target', async () => {
      renderTokenList({ models: pickerModels });
      openCreate();
      fireEvent.click(screen.getByRole('button', { name: t.tokenOverrideAddRow }));
      fireEvent.mouseDown(screen.getByRole('combobox', { name: `${t.tokenOverrideToLabel} 1` }));
      expect(await screen.findByRole('option', { name: 'gpt-oss-20b' })).toBeInTheDocument();
      expect(screen.queryByRole('option', { name: /sd-child/ })).not.toBeInTheDocument();
    });

    it('leaves such a name out of the catch-all', async () => {
      renderTokenList({ models: pickerModels });
      openCreate();
      fireEvent.mouseDown(screen.getByRole('combobox', { name: t.tokenOverrideCatchAllLabel }));
      expect(await screen.findByRole('option', { name: 'gpt-oss-20b' })).toBeInTheDocument();
      expect(screen.queryByRole('option', { name: /sd-child/ })).not.toBeInTheDocument();
    });

    it('leaves such a name out of the fallback', async () => {
      renderTokenList({ models: pickerModels });
      openCreate();
      fireEvent.click(screen.getByRole('checkbox', { name: t.tokenUnknownRedirect }));
      fireEvent.mouseDown(screen.getByLabelText(t.tokenUnknownFallback));
      expect(await screen.findByRole('option', { name: 'gpt-oss-20b' })).toBeInTheDocument();
      expect(screen.queryByRole('option', { name: /sd-child/ })).not.toBeInTheDocument();
    });

    it("subtracts such a name from the server override's models and keeps a hidden one", async () => {
      // 'hidden-model' has no Models() row (a hidden name), so nothing
      // subtracts it and it stays. 'sd-child' has a row with flavors [] and
      // goes.
      const { fakeApi } = renderTokenList({
        models: pickerModels,
        servers: [makeServer({ id: 'srv_a', name: 'Server A' })],
        serverModelsByServer: {
          srv_a: [
            { id: 'hidden-model', display_name: 'hidden-model' },
            { id: 'sd-child', display_name: 'sd-child' },
          ],
        },
      });
      openCreate();
      await selectOption(t.serverOverrideLabel, 'Server A');
      await waitFor(() => expect(fakeApi.serverModels).toHaveBeenCalledWith('srv_a'));
      fireEvent.mouseDown(screen.getByRole('combobox', { name: t.tokenOverrideCatchAllLabel }));
      expect(await screen.findByRole('option', { name: 'hidden-model' })).toBeInTheDocument();
      expect(screen.queryByRole('option', { name: /sd-child/ })).not.toBeInTheDocument();
      expect(screen.queryByRole('option', { name: 'gpt-oss-20b' })).not.toBeInTheDocument();
    });

    it('keeps saved targets that no API serves visible and marks them unavailable', () => {
      renderTokenList({
        models: pickerModels,
        tokens: [
          makeToken({
            id: 'tok_edit',
            model_override: 'sd-child',
            model_override_map: { claude: { to: 'sd-child', offer: false, hide_target: false } },
            unknown_model_redirect: true,
            unknown_model_fallback: 'sd-child',
          }),
        ],
      });
      openEdit();
      const unavailable = `sd-child ${t.tokenOverrideTargetUnavailable}`;
      expect(screen.getByRole('combobox', { name: `${t.tokenOverrideToLabel} 1` })).toHaveValue(
        unavailable,
      );
      expect(screen.getByRole('combobox', { name: t.tokenOverrideCatchAllLabel })).toHaveValue(
        unavailable,
      );
      expect(screen.getByLabelText(t.tokenUnknownFallback)).toHaveValue(unavailable);
      expect(screen.getAllByTestId('searchable-select-unavailable')).toHaveLength(3);
    });
  });

  describe(`TokenList vendor-account access (per-token provider access) [${locale}]`, () => {
    // The last updateToken call's request body.
    function lastUpdateBody(fakeApi: { updateToken: unknown }): Record<string, unknown> {
      const calls = (fakeApi.updateToken as { mock: { calls: unknown[][] } }).mock.calls;
      return calls[calls.length - 1][1] as Record<string, unknown>;
    }

    // The per-account override group (the toggle + prefix field of one opted-in
    // account), named by the account.
    function accountGroup(name: string) {
      return screen.getByRole('group', { name });
    }

    it('hides the whole section, and never fetches accounts, while the flag is off', async () => {
      const { fakeApi, created } = renderTokenList({});
      openCreate();
      await waitFor(() => expect(fakeApi.myProjects).toHaveBeenCalled());

      expect(screen.queryByText(t.tokenVendorAccessLabel)).not.toBeInTheDocument();
      expect(screen.queryByLabelText(t.tokenVendorAccessAll)).not.toBeInTheDocument();
      expect(fakeApi.usableVendorAccounts).not.toHaveBeenCalled();

      // The flag-off create body carries no vendor_access value (JSON drops the
      // undefined key): the strict default.
      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), { target: { value: 'No VA' } });
      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));
      await waitFor(() => expect(fakeApi.createToken).toHaveBeenCalled());
      expect(created[0].vendor_access).toBeUndefined();
    });

    it("with the flag on, shows the all switch and the caller's own accounts", async () => {
      const { fakeApi } = renderTokenList({ vendorAccountsEnabled: true });
      openCreate();
      await waitFor(() => expect(fakeApi.usableVendorAccounts).toHaveBeenCalled());

      expect(fakeApi.vendorAccounts).not.toHaveBeenCalled();
      expect(screen.queryByRole('checkbox', { name: 'Management only' })).not.toBeInTheDocument();
      expect(screen.getByText(t.tokenVendorAccessLabel)).toBeInTheDocument();
      expect(screen.getByRole('checkbox', { name: t.tokenVendorAccessAll })).not.toBeChecked();
      expect(await screen.findByRole('checkbox', { name: 'Work OpenAI' })).not.toBeChecked();
      expect(screen.getByRole('checkbox', { name: 'Team Claude' })).not.toBeChecked();
      // No account is opted in yet, so no override control shows.
      expect(screen.queryByLabelText(t.tokenVendorAccessPrefixToggle)).not.toBeInTheDocument();
    });

    it('creates with the strict default (no accounts) when nothing is picked', async () => {
      const { fakeApi, created } = renderTokenList({ vendorAccountsEnabled: true });
      openCreate();
      await screen.findByRole('checkbox', { name: 'Work OpenAI' });

      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), { target: { value: 'Strict' } });
      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));
      await waitFor(() => expect(fakeApi.createToken).toHaveBeenCalled());
      expect(created[0].vendor_access).toEqual({ all: false, accounts: [] });
    });

    it('creates with an opted-in account and a prefix override', async () => {
      const { fakeApi, created } = renderTokenList({ vendorAccountsEnabled: true });
      openCreate();
      fireEvent.click(await screen.findByRole('checkbox', { name: 'Work OpenAI' }));

      // Opting an account in reveals its override toggle; the prefix field only
      // appears once the toggle is on.
      const group = accountGroup('Work OpenAI');
      expect(within(group).queryByLabelText(t.tokenVendorAccessPrefixLabel)).toBeNull();
      fireEvent.click(
        within(group).getByRole('checkbox', { name: t.tokenVendorAccessPrefixToggle }),
      );
      fireEvent.change(within(group).getByLabelText(t.tokenVendorAccessPrefixLabel), {
        target: { value: 'x/' },
      });

      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), { target: { value: 'With VA' } });
      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));
      await waitFor(() => expect(fakeApi.createToken).toHaveBeenCalled());
      expect(created[0].vendor_access).toEqual({
        all: false,
        accounts: [{ account_id: 'acc_a', prefix_override: { enabled: true, value: 'x/' } }],
      });
    });

    it('omits prefix_override entirely for an opted-in account whose override is off', async () => {
      const { fakeApi, created } = renderTokenList({ vendorAccountsEnabled: true });
      openCreate();
      fireEvent.click(await screen.findByRole('checkbox', { name: 'Work OpenAI' }));
      fireEvent.click(screen.getByRole('checkbox', { name: 'Team Claude' }));

      // Typing then switching the override off again must not leak the value.
      const group = accountGroup('Work OpenAI');
      const toggle = within(group).getByRole('checkbox', { name: t.tokenVendorAccessPrefixToggle });
      fireEvent.click(toggle);
      fireEvent.change(within(group).getByLabelText(t.tokenVendorAccessPrefixLabel), {
        target: { value: 'leaky/' },
      });
      fireEvent.click(toggle);

      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), { target: { value: 'Off' } });
      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));
      await waitFor(() => expect(fakeApi.createToken).toHaveBeenCalled());
      expect(created[0].vendor_access).toEqual({
        all: false,
        accounts: [{ account_id: 'acc_a' }, { account_id: 'acc_b' }],
      });
    });

    it('sends an enabled override with an empty value as "no prefix"', async () => {
      const { fakeApi, created } = renderTokenList({ vendorAccountsEnabled: true });
      openCreate();
      fireEvent.click(await screen.findByRole('checkbox', { name: 'Work OpenAI' }));
      const group = accountGroup('Work OpenAI');
      fireEvent.click(
        within(group).getByRole('checkbox', { name: t.tokenVendorAccessPrefixToggle }),
      );
      // The empty-value hint explains what an empty prefix means.
      expect(within(group).getByText(t.tokenVendorAccessPrefixEmptyHint)).toBeInTheDocument();

      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), { target: { value: 'Bare' } });
      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));
      await waitFor(() => expect(fakeApi.createToken).toHaveBeenCalled());
      expect(created[0].vendor_access).toEqual({
        all: false,
        accounts: [{ account_id: 'acc_a', prefix_override: { enabled: true, value: '' } }],
      });
    });

    it('the all switch hides the account list and sends { all: true } only', async () => {
      const { fakeApi, created } = renderTokenList({ vendorAccountsEnabled: true });
      openCreate();
      // A prior opt-in must not leak into the all=true body.
      fireEvent.click(await screen.findByRole('checkbox', { name: 'Work OpenAI' }));
      fireEvent.click(screen.getByRole('checkbox', { name: t.tokenVendorAccessAll }));

      expect(screen.getByText(t.tokenVendorAccessAllHint)).toBeInTheDocument();
      expect(screen.queryByRole('checkbox', { name: 'Work OpenAI' })).not.toBeInTheDocument();

      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), { target: { value: 'All' } });
      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));
      await waitFor(() => expect(fakeApi.createToken).toHaveBeenCalled());
      expect(created[0].vendor_access).toEqual({ all: true });
    });

    it('shows the empty state when the caller has no vendor accounts', async () => {
      renderTokenList({ vendorAccountsEnabled: true, vendorAccounts: [] });
      openCreate();
      expect(await screen.findByText(t.tokenVendorAccessNone)).toBeInTheDocument();
    });

    it('blocks the save while an enabled override prefix is malformed', async () => {
      renderTokenList({ vendorAccountsEnabled: true });
      openCreate();
      fireEvent.click(await screen.findByRole('checkbox', { name: 'Work OpenAI' }));
      const group = accountGroup('Work OpenAI');
      fireEvent.click(
        within(group).getByRole('checkbox', { name: t.tokenVendorAccessPrefixToggle }),
      );
      fireEvent.change(within(group).getByLabelText(t.tokenVendorAccessPrefixLabel), {
        target: { value: 'bad prefix?' },
      });

      expect(screen.getByRole('button', { name: t.tokenCreate })).toBeDisabled();
      expect(within(group).getByText(t.errorVendorAccountModelPrefixInvalid)).toBeInTheDocument();

      // Switching the override off lifts the block: the value is no longer sent.
      fireEvent.click(
        within(group).getByRole('checkbox', { name: t.tokenVendorAccessPrefixToggle }),
      );
      expect(screen.getByRole('button', { name: t.tokenCreate })).toBeEnabled();
    });

    it('hydrates the edit form without rewriting an unchanged vendor_access', async () => {
      const { fakeApi } = renderTokenList({
        vendorAccountsEnabled: true,
        tokens: [
          makeToken({
            vendor_access: {
              all: false,
              accounts: [
                { account_id: 'acc_a', prefix_override: { enabled: true, value: 'p/' } },
                { account_id: 'acc_b' },
              ],
            },
          }),
        ],
      });
      openEdit();

      expect(await screen.findByRole('checkbox', { name: 'Work OpenAI' })).toBeChecked();
      expect(screen.getByRole('checkbox', { name: 'Team Claude' })).toBeChecked();
      expect(screen.getByRole('checkbox', { name: t.tokenVendorAccessAll })).not.toBeChecked();
      const work = accountGroup('Work OpenAI');
      expect(
        within(work).getByRole('checkbox', { name: t.tokenVendorAccessPrefixToggle }),
      ).toBeChecked();
      expect(within(work).getByLabelText(t.tokenVendorAccessPrefixLabel)).toHaveValue('p/');
      const team = accountGroup('Team Claude');
      expect(
        within(team).getByRole('checkbox', { name: t.tokenVendorAccessPrefixToggle }),
      ).not.toBeChecked();

      fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));
      await waitFor(() => expect(fakeApi.updateToken).toHaveBeenCalled());
      expect(lastUpdateBody(fakeApi)).not.toHaveProperty('vendor_access');
    });

    it('hydrates an all=true token and leaves its unchanged provider policy omitted', async () => {
      const { fakeApi } = renderTokenList({
        vendorAccountsEnabled: true,
        tokens: [makeToken({ vendor_access: { all: true, accounts: [] } })],
      });
      openEdit();

      expect(await screen.findByRole('checkbox', { name: t.tokenVendorAccessAll })).toBeChecked();
      expect(screen.queryByRole('checkbox', { name: 'Work OpenAI' })).not.toBeInTheDocument();

      fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));
      await waitFor(() => expect(fakeApi.updateToken).toHaveBeenCalled());
      expect(lastUpdateBody(fakeApi)).not.toHaveProperty('vendor_access');
    });

    it('lets an edit narrow all=true back down to an explicit account list', async () => {
      const { fakeApi } = renderTokenList({
        vendorAccountsEnabled: true,
        tokens: [makeToken({ vendor_access: { all: true, accounts: [] } })],
      });
      openEdit();
      fireEvent.click(await screen.findByRole('checkbox', { name: t.tokenVendorAccessAll }));
      fireEvent.click(await screen.findByRole('checkbox', { name: 'Team Claude' }));

      fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));
      await waitFor(() => expect(fakeApi.updateToken).toHaveBeenCalled());
      expect(lastUpdateBody(fakeApi).vendor_access).toEqual({
        all: false,
        accounts: [{ account_id: 'acc_b' }],
      });
    });

    it('drops an opt-in for an account that no longer exists, so the save is not rejected', async () => {
      const { fakeApi } = renderTokenList({
        vendorAccountsEnabled: true,
        tokens: [
          makeToken({
            vendor_access: {
              all: false,
              accounts: [{ account_id: 'acc_deleted' }, { account_id: 'acc_a' }],
            },
          }),
        ],
      });
      openEdit();
      expect(await screen.findByRole('checkbox', { name: 'Work OpenAI' })).toBeChecked();

      fireEvent.click(screen.getByRole('checkbox', { name: 'Team Claude' }));
      fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));
      await waitFor(() => expect(fakeApi.updateToken).toHaveBeenCalled());
      expect(lastUpdateBody(fakeApi).vendor_access).toEqual({
        all: false,
        accounts: [{ account_id: 'acc_a' }, { account_id: 'acc_b' }],
      });
    });

    it('keeps the stored opt-ins when the account list could not be loaded', async () => {
      const { fakeApi } = renderTokenList({
        vendorAccountsEnabled: true,
        tokens: [makeToken({ vendor_access: { all: false, accounts: [{ account_id: 'acc_a' }] } })],
      });
      fakeApi.usableVendorAccounts.mockRejectedValue(new Error('network down'));
      openEdit();
      await waitFor(() => expect(fakeApi.usableVendorAccounts).toHaveBeenCalled());

      expect(fakeApi.vendorAccounts).not.toHaveBeenCalled();
      // Without a loaded list nothing can be judged stale: do not prune.
      fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));
      await waitFor(() => expect(fakeApi.updateToken).toHaveBeenCalled());
      expect(lastUpdateBody(fakeApi)).not.toHaveProperty('vendor_access');
    });

    it.each([
      ['portal.token_vendor_access_invalid', t.errorTokenVendorAccessInvalid],
      ['portal.token_vendor_access_conflict', t.errorTokenVendorAccessConflict],
    ])('shows a specific toast on a %s 400', async (code, label) => {
      const { fakeApi } = renderTokenList({ vendorAccountsEnabled: true });
      fakeApi.createToken.mockRejectedValueOnce(new PortalApiError(400, code, 'raw'));
      openCreate();
      await screen.findByRole('checkbox', { name: 'Work OpenAI' });
      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), { target: { value: 'T' } });
      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));

      expect(await screen.findByText(`${code}: ${label}`)).toBeInTheDocument();
    });

    it('leaves the stored vendor access untouched on an edit while the flag is off', async () => {
      const { fakeApi } = renderTokenList({
        tokens: [makeToken({ vendor_access: { all: false, accounts: [{ account_id: 'acc_a' }] } })],
      });
      openEdit();
      await waitFor(() => expect(fakeApi.myProjects).toHaveBeenCalled());

      fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));
      await waitFor(() => expect(fakeApi.updateToken).toHaveBeenCalled());
      expect(lastUpdateBody(fakeApi)).not.toHaveProperty('vendor_access');
    });
  });

  // #183 sharing, phase 5.3: the per-token provider opt-in also offers the accounts
  // SHARED with the caller. The usable list contains accounts reachable by the
  // caller, including a co-managed account only if provisioned. An all=true token covers only the
  // caller's OWN accounts: a shared one needs its explicit per-account entry.
  describe(`TokenList opt-in to shared vendor accounts (#183) [${locale}]`, () => {
    const ownAccount = makeVendorAccount({
      id: 'acc_own',
      name: 'Work OpenAI',
      model_prefix: 'work/',
    });
    // A member (routing-reachable) row: the minimal view, share_level withheld.
    const memberAccount = makeVendorAccount({
      id: 'acc_member',
      name: 'Team Claude',
      vendor: 'anthropic',
      model_prefix: 'team/',
      is_owner: false,
      shared_by: 'Alice',
      share_level: '',
    });
    // A co-managed row: the management view of somebody else's account.
    const managedAccount = makeVendorAccount({
      id: 'acc_managed',
      name: 'Ops Gemini',
      vendor: 'google',
      is_owner: false,
      shared_by: 'Bob',
      share_level: 'shared',
    });
    const sharedLabel = (name: string, by: string) => `${name} (${t.vendorAccountSharedBy} ${by})`;
    const memberLabel = sharedLabel('Team Claude', 'Alice');
    const ownAndMember = [ownAccount, memberAccount];

    function lastUpdateBody(fakeApi: { updateToken: unknown }): Record<string, unknown> {
      const calls = (fakeApi.updateToken as { mock: { calls: unknown[][] } }).mock.calls;
      return calls[calls.length - 1][1] as Record<string, unknown>;
    }
    function accountGroup(name: string) {
      return screen.getByRole('group', { name });
    }
    async function createAndWait(fakeApi: { createToken: unknown }, tokenName: string) {
      fireEvent.change(screen.getByLabelText(t.tokenNameLabel), { target: { value: tokenName } });
      fireEvent.click(screen.getByRole('button', { name: t.tokenCreate }));
      await waitFor(() => expect(fakeApi.createToken).toHaveBeenCalled());
    }

    it('lists the own accounts and the accounts shared with the caller in separate groups', async () => {
      renderTokenList({ vendorAccountsEnabled: true, vendorAccounts: ownAndMember });
      openCreate();

      const mine = await screen.findByRole('group', { name: t.tokenVendorAccessAccountsLabel });
      expect(within(mine).getByRole('checkbox', { name: 'Work OpenAI' })).toBeInTheDocument();
      expect(within(mine).queryByRole('checkbox', { name: memberLabel })).not.toBeInTheDocument();

      const shared = screen.getByRole('group', { name: t.tokenVendorAccessSharedLabel });
      expect(within(shared).getByRole('checkbox', { name: memberLabel })).not.toBeChecked();
      expect(
        within(shared).queryByRole('checkbox', { name: 'Work OpenAI' }),
      ).not.toBeInTheDocument();
      // The owner's name is what tells two same-named shared accounts apart; the
      // hint says why a shared account is chosen one by one.
      expect(screen.getByText(t.tokenVendorAccessSharedHint)).toBeInTheDocument();
    });

    it('shows no shared group when nothing is shared with the caller', async () => {
      renderTokenList({ vendorAccountsEnabled: true, vendorAccounts: [ownAccount] });
      openCreate();

      await screen.findByRole('checkbox', { name: 'Work OpenAI' });
      expect(
        screen.queryByRole('group', { name: t.tokenVendorAccessSharedLabel }),
      ).not.toBeInTheDocument();
    });

    it('opts a token into a shared account, with a prefix override, per account', async () => {
      const { fakeApi, created } = renderTokenList({
        vendorAccountsEnabled: true,
        vendorAccounts: ownAndMember,
      });
      openCreate();
      fireEvent.click(await screen.findByRole('checkbox', { name: memberLabel }));

      // The shared entry supports the same override controls an own one does.
      const group = accountGroup(memberLabel);
      expect(within(group).queryByLabelText(t.tokenVendorAccessPrefixLabel)).toBeNull();
      fireEvent.click(
        within(group).getByRole('checkbox', { name: t.tokenVendorAccessPrefixToggle }),
      );
      fireEvent.change(within(group).getByLabelText(t.tokenVendorAccessPrefixLabel), {
        target: { value: 'borrowed/' },
      });

      await createAndWait(fakeApi, 'Shared');
      expect(created[0].vendor_access).toEqual({
        all: false,
        accounts: [
          { account_id: 'acc_member', prefix_override: { enabled: true, value: 'borrowed/' } },
        ],
      });
    });

    it('sends an own and a shared account side by side, the shared one without an override when it is off', async () => {
      const { fakeApi, created } = renderTokenList({
        vendorAccountsEnabled: true,
        vendorAccounts: ownAndMember,
      });
      openCreate();
      fireEvent.click(await screen.findByRole('checkbox', { name: 'Work OpenAI' }));
      fireEvent.click(screen.getByRole('checkbox', { name: memberLabel }));

      await createAndWait(fakeApi, 'Both');
      expect(created[0].vendor_access).toEqual({
        all: false,
        accounts: [{ account_id: 'acc_own' }, { account_id: 'acc_member' }],
      });
    });

    it('offers a co-managed account already confirmed usable by the endpoint', async () => {
      // Management alone grants nothing; the endpoint includes a co-managed account
      // only when the caller can also reach it through a resource group.
      renderTokenList({
        vendorAccountsEnabled: true,
        vendorAccounts: [ownAccount, managedAccount],
      });
      openCreate();

      const shared = await screen.findByRole('group', { name: t.tokenVendorAccessSharedLabel });
      expect(
        within(shared).getByRole('checkbox', { name: sharedLabel('Ops Gemini', 'Bob') }),
      ).toBeInTheDocument();
    });

    it('does not offer a foreign account that is not shared at all', async () => {
      renderTokenList({
        vendorAccountsEnabled: true,
        vendorAccounts: [
          ownAccount,
          makeVendorAccount({
            id: 'acc_none',
            name: 'Hidden',
            is_owner: false,
            shared_by: 'Carol',
            share_level: 'none',
          }),
        ],
      });
      openCreate();

      await screen.findByRole('checkbox', { name: 'Work OpenAI' });
      expect(screen.queryByRole('checkbox', { name: /Hidden/ })).not.toBeInTheDocument();
      expect(
        screen.queryByRole('group', { name: t.tokenVendorAccessSharedLabel }),
      ).not.toBeInTheDocument();
    });

    it('shows the empty state when the caller has neither own nor shared accounts to offer', async () => {
      renderTokenList({
        vendorAccountsEnabled: true,
        vendorAccounts: [
          makeVendorAccount({ id: 'acc_none', is_owner: false, share_level: 'none', name: 'Gone' }),
        ],
      });
      openCreate();
      expect(await screen.findByText(t.tokenVendorAccessNone)).toBeInTheDocument();
    });

    it('words the all switch as own accounts only and says a shared account is chosen one by one', async () => {
      renderTokenList({ vendorAccountsEnabled: true, vendorAccounts: ownAndMember });
      openCreate();
      await screen.findByRole('checkbox', { name: 'Work OpenAI' });

      const ownWord = locale === 'de' ? /\beigenen\b/i : /\bown\b/i;
      const sharedWord = locale === 'de' ? /geteilt/i : /shared/i;
      const allSwitch = screen.getByRole('checkbox', { name: ownWord });
      expect(allSwitch).toHaveAccessibleName(t.tokenVendorAccessAll);
      fireEvent.click(allSwitch);
      expect(screen.getByText(t.tokenVendorAccessAllHint)).toHaveTextContent(sharedWord);
    });

    it('keeps the shared accounts selectable under all=true while the own ones are covered by the switch', async () => {
      const { fakeApi, created } = renderTokenList({
        vendorAccountsEnabled: true,
        vendorAccounts: ownAndMember,
      });
      openCreate();
      // A prior own opt-in is covered by all=true and must not be sent.
      fireEvent.click(await screen.findByRole('checkbox', { name: 'Work OpenAI' }));
      fireEvent.click(screen.getByRole('checkbox', { name: t.tokenVendorAccessAll }));

      expect(screen.queryByRole('checkbox', { name: 'Work OpenAI' })).not.toBeInTheDocument();
      fireEvent.click(screen.getByRole('checkbox', { name: memberLabel }));

      await createAndWait(fakeApi, 'All plus shared');
      expect(created[0].vendor_access).toEqual({
        all: true,
        accounts: [{ account_id: 'acc_member' }],
      });
    });

    it('still sends { all: true } alone when no shared account is picked', async () => {
      const { fakeApi, created } = renderTokenList({
        vendorAccountsEnabled: true,
        vendorAccounts: ownAndMember,
      });
      openCreate();
      fireEvent.click(await screen.findByRole('checkbox', { name: t.tokenVendorAccessAll }));

      await createAndWait(fakeApi, 'All');
      expect(created[0].vendor_access).toEqual({ all: true });
    });

    it('hydrates all=true and a shared account without rewriting unchanged rights', async () => {
      const { fakeApi } = renderTokenList({
        vendorAccountsEnabled: true,
        vendorAccounts: ownAndMember,
        tokens: [
          makeToken({
            vendor_access: {
              all: true,
              accounts: [
                { account_id: 'acc_member', prefix_override: { enabled: true, value: 'b/' } },
              ],
            },
          }),
        ],
      });
      openEdit();

      expect(await screen.findByRole('checkbox', { name: t.tokenVendorAccessAll })).toBeChecked();
      expect(screen.getByRole('checkbox', { name: memberLabel })).toBeChecked();
      expect(screen.queryByRole('checkbox', { name: 'Work OpenAI' })).not.toBeInTheDocument();
      const group = accountGroup(memberLabel);
      expect(within(group).getByLabelText(t.tokenVendorAccessPrefixLabel)).toHaveValue('b/');

      fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));
      await waitFor(() => expect(fakeApi.updateToken).toHaveBeenCalled());
      expect(lastUpdateBody(fakeApi)).not.toHaveProperty('vendor_access');
    });

    it('drops a stored own entry under all=true (the switch wins) but keeps the shared one', async () => {
      const { fakeApi } = renderTokenList({
        vendorAccountsEnabled: true,
        vendorAccounts: ownAndMember,
        tokens: [
          makeToken({
            vendor_access: {
              all: true,
              accounts: [{ account_id: 'acc_own' }, { account_id: 'acc_member' }],
            },
          }),
        ],
      });
      openEdit();
      expect(await screen.findByRole('checkbox', { name: memberLabel })).toBeChecked();

      fireEvent.click(screen.getByRole('checkbox', { name: t.tokenVendorAccessIncludeGroups }));
      fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));
      await waitFor(() => expect(fakeApi.updateToken).toHaveBeenCalled());
      expect(lastUpdateBody(fakeApi).vendor_access).toEqual({
        all: true,
        include_groups: true,
        accounts: [{ account_id: 'acc_member' }],
      });
    });

    it('drops a stored shared opt-in whose account the caller no longer sees, so the save is not refused', async () => {
      const { fakeApi } = renderTokenList({
        vendorAccountsEnabled: true,
        vendorAccounts: [ownAccount],
        tokens: [
          makeToken({
            vendor_access: {
              all: false,
              accounts: [{ account_id: 'acc_unshared_since' }, { account_id: 'acc_own' }],
            },
          }),
        ],
      });
      openEdit();
      expect(await screen.findByRole('checkbox', { name: 'Work OpenAI' })).toBeChecked();

      fireEvent.click(screen.getByRole('checkbox', { name: 'Work OpenAI' }));
      fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));
      await waitFor(() => expect(fakeApi.updateToken).toHaveBeenCalled());
      expect(lastUpdateBody(fakeApi).vendor_access).toEqual({
        all: false,
        accounts: [],
      });
    });

    it('keeps a stored all=true policy and its shared entries when the account list could not be loaded', async () => {
      const { fakeApi } = renderTokenList({
        vendorAccountsEnabled: true,
        tokens: [
          makeToken({
            vendor_access: { all: true, accounts: [{ account_id: 'acc_member' }] },
          }),
        ],
      });
      fakeApi.usableVendorAccounts.mockRejectedValue(new Error('network down'));
      openEdit();
      await waitFor(() => expect(fakeApi.usableVendorAccounts).toHaveBeenCalled());

      expect(fakeApi.vendorAccounts).not.toHaveBeenCalled();
      // Nothing can be judged stale or own without a loaded list: do not prune.
      fireEvent.click(screen.getByRole('button', { name: t.tokenActionSave }));
      await waitFor(() => expect(fakeApi.updateToken).toHaveBeenCalled());
      expect(lastUpdateBody(fakeApi)).not.toHaveProperty('vendor_access');
    });

    it('blocks the save while a shared account override prefix is malformed, even under all=true', async () => {
      renderTokenList({ vendorAccountsEnabled: true, vendorAccounts: ownAndMember });
      openCreate();
      fireEvent.click(await screen.findByRole('checkbox', { name: t.tokenVendorAccessAll }));
      fireEvent.click(screen.getByRole('checkbox', { name: memberLabel }));
      const group = accountGroup(memberLabel);
      fireEvent.click(
        within(group).getByRole('checkbox', { name: t.tokenVendorAccessPrefixToggle }),
      );
      fireEvent.change(within(group).getByLabelText(t.tokenVendorAccessPrefixLabel), {
        target: { value: 'bad prefix?' },
      });

      expect(screen.getByRole('button', { name: t.tokenCreate })).toBeDisabled();
      expect(within(group).getByText(t.errorVendorAccountModelPrefixInvalid)).toBeInTheDocument();
    });

    it('does not let a malformed prefix on a hidden own entry block an all=true save', async () => {
      renderTokenList({ vendorAccountsEnabled: true, vendorAccounts: ownAndMember });
      openCreate();
      fireEvent.click(await screen.findByRole('checkbox', { name: 'Work OpenAI' }));
      const group = accountGroup('Work OpenAI');
      fireEvent.click(
        within(group).getByRole('checkbox', { name: t.tokenVendorAccessPrefixToggle }),
      );
      fireEvent.change(within(group).getByLabelText(t.tokenVendorAccessPrefixLabel), {
        target: { value: 'bad prefix?' },
      });
      fireEvent.click(screen.getByRole('checkbox', { name: t.tokenVendorAccessAll }));

      expect(screen.getByRole('button', { name: t.tokenCreate })).toBeEnabled();
    });
  });

  describe(`TokenList last-used-model column (Task 9) [${locale}]`, () => {
    // The column-visibility toggle persists to localStorage (usePreference), so
    // clear it between cases to keep each test starting from the hidden-by-default
    // state (see ServerList.test.tsx's Server-ID column tests for the same pattern).
    beforeEach(() => {
      try {
        window.localStorage.clear();
      } catch {
        /* jsdom/private-mode guard */
      }
    });

    it('hides the last-used-model column by default and shows it from the column menu', async () => {
      renderTokenList({ tokens: [makeToken({ last_used_model: 'qwen3-32b' })] });
      await screen.findByText('Dev Token');
      expect(screen.queryByText('qwen3-32b')).not.toBeInTheDocument();

      fireEvent.click(screen.getByRole('button', { name: t.listColumns }));
      fireEvent.click(screen.getByRole('checkbox', { name: t.tokenLastUsedModel }));
      expect(screen.getByText('qwen3-32b')).toBeInTheDocument();
    });

    it('renders the placeholder for a token that has never been used', async () => {
      renderTokenList({ tokens: [makeToken({ name: 'token-a', last_used_model: '' })] });
      await screen.findByText('token-a');
      fireEvent.click(screen.getByRole('button', { name: t.listColumns }));
      fireEvent.click(screen.getByRole('checkbox', { name: t.tokenLastUsedModel }));
      expect(screen.getByText('—')).toBeInTheDocument();
    });
  });
}
