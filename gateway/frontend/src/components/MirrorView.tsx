// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The Mirror area (admins, system scope): the source types the storage agents
// report, the sources and the profiles with their prefill runs. A storage
// server's mirror settings and an AI server's mirror status live in the
// server lists (StorageMirrorSection, ServerMirrorSection).

import { useCallback, useEffect, useState } from 'react';
import { Alert, Stack } from '@mui/material';
import type { MirrorProfile, MirrorSource, MirrorType } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { formatPortalError } from './shared/format';
import { PageTitle } from './shared/PageTitle';
import { MirrorSourcesSection, type MirrorSourcesApi } from './MirrorSourcesSection';
import { MirrorProfilesSection, type MirrorProfilesApi } from './MirrorProfilesSection';

export type MirrorViewApi = Pick<
  PortalApi,
  'listMirrorTypes' | 'listMirrorSources' | 'listMirrorProfiles'
> &
  MirrorSourcesApi &
  MirrorProfilesApi;

export function MirrorView({ t, api }: Readonly<{ t: Translation; api: MirrorViewApi }>) {
  const [types, setTypes] = useState<MirrorType[]>([]);
  const [sources, setSources] = useState<MirrorSource[]>([]);
  const [profiles, setProfiles] = useState<MirrorProfile[]>([]);
  const [error, setError] = useState('');

  const load = useCallback(async () => {
    try {
      const [ty, src, prof] = await Promise.all([
        api.listMirrorTypes(),
        api.listMirrorSources(),
        api.listMirrorProfiles(),
      ]);
      setTypes(ty);
      setSources(src);
      setProfiles(prof);
      setError('');
    } catch (err) {
      setError(formatPortalError(err, t));
    }
  }, [api, t]);

  useEffect(() => {
    void load();
  }, [load]);

  return (
    <>
      <PageTitle title={t.mirrorNav} subtitle={t.mirrorIntro} />
      <Stack spacing={3}>
        {error && <Alert severity="error">{error}</Alert>}
        <MirrorSourcesSection t={t} api={api} types={types} sources={sources} onChanged={load} />
        <MirrorProfilesSection
          t={t}
          api={api}
          types={types}
          sources={sources}
          profiles={profiles}
          onChanged={load}
        />
      </Stack>
    </>
  );
}
