// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Single source of truth for "who may see which view": one registry entry per
// View id carries both the NAV gate (does the sidebar item show?) and the
// CONTENT gate (does the main area render it?) as the same `gate` function,
// plus the `render` that produces its content. NavSidebar filters its items
// with `gate`; App looks up the current view's entry and, if its gate holds,
// calls `render` — otherwise falls back to the dashboard entry (see App.tsx).
// Adding a view = one entry here + the `View` union member in shared/types.

import type { Dispatch, ReactNode, SetStateAction } from 'react';
import { Box } from '@mui/material';
import {
  Activity as ActivityIcon,
  Bot,
  Boxes,
  Cloud,
  Cpu,
  FolderKanban,
  HardDrive,
  KeyRound,
  LayoutDashboard,
  MessageSquare,
  Network,
  ScrollText,
  Server,
  ShieldCheck,
  SlidersHorizontal,
  Users,
  UsersRound,
  Warehouse,
  Wrench,
  type LucideIcon,
} from 'lucide-react';
import type { DashboardResponse, ModelOption, PortalServer, PortalToken } from '../api';
import type { Locale } from '../i18n';
import type { MessageKey, NavItem, PortalApi, Translation, View } from './shared/types';
import { Dashboard } from './Dashboard';
import { Chat } from './Chat';
import { TokenList } from './TokenList';
import { ConnectAppsSection } from './ConnectAppsSection';
import { Activity } from './Activity';
import { ModelList } from './ModelList';
import { ModelGroupSection } from './ModelGroupSection';
import { ServerList } from './ServerList';
import { MirrorView } from './MirrorView';
import { ResourceGroupsView } from './ResourceGroupsView';
import { ServicesView } from './ServicesView';
import { VendorAccountsView } from './VendorAccountsView';
import { UsersView } from './UsersView';
import { GroupsView } from './GroupsView';
import { ProjectsView } from './ProjectsView';
import { ManagementView } from './ManagementView';
import { ToolsView } from './ToolsView';
import { SystemSettings } from './SystemSettings';
import { NetbirdSettings } from './NetbirdSettings';
import { CertificateSettings } from './CertificateSettings';
import { LogsView } from './LogsView';
import { LegalPages } from './legal/LegalPages';
import { SectionStub } from './SectionStub';

// Flags a `gate` reads to decide whether a view (nav item + content) is
// currently allowed. Kept minimal and boolean-only; both NavSidebar and App
// build one of these from the same underlying state.
export type ViewGateCtx = {
  isAdmin: boolean;
  systemAdminMode: boolean;
  netbirdModuleEnabled: boolean;
  certificatesModuleEnabled: boolean;
  // The vendor-accounts MASTER flag (system setting vendor_accounts_enabled,
  // off by default); gates the "providers" view for every authenticated user.
  vendorAccountsEnabled: boolean;
};

// Everything a `render` needs to produce a view's content. Extends
// ViewGateCtx since several renders also branch on the same flags (e.g. the
// admin/non-admin split on `users`, or `isAdmin` picking manageModels).
export type ViewRenderCtx = ViewGateCtx & {
  // The vendor_subscriptions_enabled switch (on by default). Render-only: it
  // gates no nav item, the providers page uses it to flag subscription accounts.
  vendorSubscriptionsEnabled: boolean;
  // Vendor-account sharing (#183): the vendor_account_sharing_enabled master flag
  // together with the module flag, off by default. Render-only: it gates no nav
  // item, the views that offer sharing hide those controls while it is off.
  vendorAccountSharingEnabled: boolean;
  // The vendor_subscription_sharing_enabled switch (#236) together with the module
  // flag and the sharing master flag, off by default. Render-only: the providers page
  // offers the raise to Shared of a subscription account only while it is on.
  vendorSubscriptionSharingEnabled: boolean;
  t: Translation;
  api: PortalApi;
  locale: Locale;
  role: string;
  userId: string;
  dashboard: DashboardResponse | null;
  productName: string;
  tokens: PortalToken[];
  setTokens: Dispatch<SetStateAction<PortalToken[]>>;
  models: ModelOption[];
  manageModels: ModelOption[];
  servers: PortalServer[];
  setServers: Dispatch<SetStateAction<PortalServer[]>>;
  loading: boolean;
  modelDetailOpen: boolean;
  setModelDetailOpen: (open: boolean) => void;
  onModelsChanged: () => void;
  onActivityUnauthorized: () => void;
  onSystemSettingsSaved: () => void;
  onSelectLocale: (locale: Locale) => void;
};

export type ViewEntry = {
  id: View;
  // labelKey/icon/href are present only for views reachable from the nav
  // sidebar; the remaining views (management, the legal pages) are reached
  // via other UI (profile menu, footer links) and carry none of the three.
  labelKey?: MessageKey;
  icon?: LucideIcon;
  href?: string;
  gate: (ctx: ViewGateCtx) => boolean;
  render: (ctx: ViewRenderCtx) => ReactNode;
};

const alwaysVisible: ViewEntry['gate'] = () => true;

// Keyed by View so TypeScript enforces exhaustiveness (a new View union
// member that's missing here is a compile error). Insertion order doubles as
// nav display order for the entries that have an `href` — see `navItems`
// below.
export const viewRegistry: Record<View, ViewEntry> = {
  dashboard: {
    id: 'dashboard',
    labelKey: 'dashboard',
    href: '/dashboard',
    icon: LayoutDashboard,
    gate: alwaysVisible,
    render: (ctx) => (
      <Dashboard
        t={ctx.t}
        dashboard={ctx.dashboard}
        productName={ctx.productName}
        vendorAccountsEnabled={ctx.vendorAccountsEnabled}
        api={ctx.api}
      />
    ),
  },
  chat: {
    id: 'chat',
    labelKey: 'chat',
    href: '/chat',
    icon: MessageSquare,
    gate: alwaysVisible,
    render: (ctx) => <Chat t={ctx.t} />,
  },
  tokens: {
    id: 'tokens',
    labelKey: 'apiTokens',
    href: '/api-tokens',
    icon: KeyRound,
    gate: alwaysVisible,
    render: (ctx) => (
      <>
        <TokenList
          t={ctx.t}
          api={ctx.api}
          tokens={ctx.tokens}
          setTokens={ctx.setTokens}
          role={ctx.role}
          models={ctx.models}
          servers={ctx.servers}
          vendorAccountsEnabled={ctx.vendorAccountsEnabled}
          loading={ctx.loading}
        />
        <ConnectAppsSection t={ctx.t} api={ctx.api} />
      </>
    ),
  },
  projects: {
    id: 'projects',
    labelKey: 'projects',
    href: '/projects',
    icon: FolderKanban,
    gate: alwaysVisible,
    render: (ctx) => <ProjectsView t={ctx.t} api={ctx.api} role={ctx.role} userId={ctx.userId} />,
  },
  usage: {
    id: 'usage',
    labelKey: 'usage',
    href: '/usage',
    icon: ActivityIcon,
    gate: alwaysVisible,
    render: (ctx) => (
      <Activity
        t={ctx.t}
        api={ctx.api}
        role={ctx.role}
        onUnauthorized={ctx.onActivityUnauthorized}
      />
    ),
  },
  models: {
    id: 'models',
    labelKey: 'models',
    href: '/models',
    icon: Cpu,
    gate: alwaysVisible,
    render: (ctx) => (
      <Box sx={{ display: 'grid', gap: 3 }}>
        <ModelList
          t={ctx.t}
          models={ctx.isAdmin ? ctx.manageModels : ctx.models}
          api={ctx.api}
          isAdmin={ctx.isAdmin}
          loading={ctx.loading}
          onModelsChanged={ctx.onModelsChanged}
          onDetailViewChange={ctx.setModelDetailOpen}
        />
        {ctx.isAdmin && !ctx.modelDetailOpen && (
          <ModelGroupSection
            t={ctx.t}
            api={ctx.api}
            models={ctx.manageModels}
            onModelsChanged={ctx.onModelsChanged}
          />
        )}
      </Box>
    ),
  },
  servers: {
    id: 'servers',
    labelKey: 'servers',
    href: '/servers',
    icon: Server,
    gate: alwaysVisible,
    render: (ctx) => (
      <ServerList
        key="ai"
        t={ctx.t}
        api={ctx.api}
        servers={ctx.servers}
        setServers={ctx.setServers}
        role={ctx.role}
        isSystemAdmin={ctx.systemAdminMode}
        onModelsChanged={ctx.onModelsChanged}
        loading={ctx.loading}
      />
    ),
  },
  // Storage servers: the same ServerList component in its storage section, which
  // loads its own list (GET /api/portal/storage-servers). Same gate as `servers`.
  storageServers: {
    id: 'storageServers',
    labelKey: 'storageServers',
    href: '/storage-servers',
    icon: HardDrive,
    gate: alwaysVisible,
    render: (ctx) => (
      <ServerList
        key="storage"
        t={ctx.t}
        api={ctx.api}
        servers={ctx.servers}
        setServers={ctx.setServers}
        role={ctx.role}
        isSystemAdmin={ctx.systemAdminMode}
        onModelsChanged={ctx.onModelsChanged}
        loading={ctx.loading}
        section="storage"
      />
    ),
  },
  // The storage mirror's sources and profiles. Every mirror write needs the
  // system scope (and the reads too, for anyone who manages no storage
  // server), so the area is gated like the other system-admin views: an
  // elevated system admin.
  mirror: {
    id: 'mirror',
    labelKey: 'mirrorNav',
    href: '/mirror',
    icon: Warehouse,
    gate: (ctx) => ctx.systemAdminMode,
    render: (ctx) => <MirrorView t={ctx.t} api={ctx.api} />,
  },
  // Vendor accounts ("Anbieter"): every authenticated user manages their OWN
  // accounts at external AI vendors, so there is deliberately NO role gate --
  // only the vendor_accounts_enabled master flag (off by default) that hides
  // the nav item + view and that the backend enforces with 409
  // vendor_accounts.module_disabled. `isAdmin` is threaded in for one reason:
  // only an admin owner may raise an account's share level (#183). Who owns, co-
  // manages or merely borrows an account is read off the account itself
  // (is_owner and the share level the backend rendered for the viewer), so the
  // portal needs no user id here. `sharingEnabled` is the sharing master flag:
  // while it is off the view offers none of the controls that create or change
  // sharing (the backend answers each 409).
  providers: {
    id: 'providers',
    labelKey: 'providers',
    href: '/providers',
    icon: Cloud,
    gate: (ctx) => ctx.vendorAccountsEnabled,
    render: (ctx) => (
      <VendorAccountsView
        t={ctx.t}
        api={ctx.api}
        isAdmin={ctx.isAdmin}
        subscriptionsEnabled={ctx.vendorSubscriptionsEnabled}
        sharingEnabled={ctx.vendorAccountSharingEnabled}
        subscriptionSharingEnabled={ctx.vendorSubscriptionSharingEnabled}
      />
    ),
  },
  resourceGroups: {
    id: 'resourceGroups',
    labelKey: 'resourceGroups',
    href: '/resource-groups',
    icon: Boxes,
    gate: (ctx) => ctx.isAdmin,
    render: (ctx) => (
      <ResourceGroupsView
        t={ctx.t}
        api={ctx.api}
        role={ctx.role}
        vendorAccountSharingEnabled={ctx.vendorAccountSharingEnabled}
      />
    ),
  },
  services: {
    id: 'services',
    labelKey: 'services',
    href: '/services',
    icon: Bot,
    gate: alwaysVisible,
    render: (ctx) => (
      <ServicesView
        t={ctx.t}
        api={ctx.api}
        models={ctx.models}
        role={ctx.role}
        userId={ctx.userId}
        vendorAccountsEnabled={ctx.vendorAccountsEnabled}
      />
    ),
  },
  users: {
    id: 'users',
    labelKey: 'users',
    href: '/users',
    icon: Users,
    // Always visible (nav + content): admins get the full UsersView, everyone
    // else gets a stub. There is no "hidden" state for this view.
    gate: alwaysVisible,
    render: (ctx) =>
      ctx.isAdmin ? (
        <UsersView t={ctx.t} api={ctx.api} canAssignSystemAdmin={ctx.systemAdminMode} />
      ) : (
        <SectionStub title={ctx.t.users} t={ctx.t} />
      ),
  },
  groups: {
    id: 'groups',
    labelKey: 'groups',
    href: '/groups',
    icon: UsersRound,
    gate: alwaysVisible,
    render: (ctx) => (
      <GroupsView
        t={ctx.t}
        api={ctx.api}
        role={ctx.role}
        userId={ctx.userId}
        systemAdminMode={ctx.systemAdminMode}
        vendorAccountSharingEnabled={ctx.vendorAccountSharingEnabled}
      />
    ),
  },
  tools: {
    id: 'tools',
    labelKey: 'tools',
    href: '/tools',
    icon: Wrench,
    gate: (ctx) => ctx.isAdmin,
    render: (ctx) => <ToolsView t={ctx.t} api={ctx.api} />,
  },
  system: {
    id: 'system',
    labelKey: 'system',
    href: '/system',
    icon: SlidersHorizontal,
    gate: (ctx) => ctx.systemAdminMode,
    render: (ctx) => <SystemSettings t={ctx.t} api={ctx.api} onSaved={ctx.onSystemSettingsSaved} />,
  },
  netbird: {
    id: 'netbird',
    labelKey: 'settingsNetbirdTitle',
    href: '/netbird',
    icon: Network,
    gate: (ctx) => ctx.systemAdminMode && ctx.netbirdModuleEnabled,
    render: (ctx) => <NetbirdSettings t={ctx.t} api={ctx.api} />,
  },
  certificates: {
    id: 'certificates',
    labelKey: 'settingsCertificatesTitle',
    href: '/certificates',
    icon: ShieldCheck,
    gate: (ctx) => ctx.systemAdminMode && ctx.certificatesModuleEnabled,
    render: (ctx) => <CertificateSettings t={ctx.t} api={ctx.api} />,
  },
  logs: {
    id: 'logs',
    labelKey: 'logsNav',
    href: '/logs',
    icon: ScrollText,
    gate: (ctx) => ctx.systemAdminMode,
    render: (ctx) => <LogsView t={ctx.t} api={ctx.api} />,
  },
  // Not reachable from the nav sidebar (no labelKey/icon/href): `management`
  // opens from the user-profile menu item; the legal pages open from the
  // footer links. Their content gate is unconditional either way.
  management: {
    id: 'management',
    gate: alwaysVisible,
    render: (ctx) => (
      <ManagementView
        t={ctx.t}
        api={ctx.api}
        locale={ctx.locale}
        onSelectLocale={ctx.onSelectLocale}
      />
    ),
  },
  impressum: {
    id: 'impressum',
    gate: alwaysVisible,
    render: (ctx) => <LegalPages page="impressum" locale={ctx.locale} />,
  },
  nutzungsbedingungen: {
    id: 'nutzungsbedingungen',
    gate: alwaysVisible,
    render: (ctx) => <LegalPages page="nutzungsbedingungen" locale={ctx.locale} />,
  },
  datenschutz: {
    id: 'datenschutz',
    gate: alwaysVisible,
    render: (ctx) => <LegalPages page="datenschutz" locale={ctx.locale} />,
  },
};

// The sidebar's item list, derived from the registry in its declared order.
// Only entries that declare a href are nav-reachable.
export const navItems: NavItem[] = (Object.values(viewRegistry) as ViewEntry[])
  .filter(
    (entry): entry is ViewEntry & { labelKey: MessageKey; href: string; icon: LucideIcon } =>
      entry.href !== undefined && entry.labelKey !== undefined && entry.icon !== undefined,
  )
  .map((entry) => ({ id: entry.id, labelKey: entry.labelKey, href: entry.href, icon: entry.icon }));
