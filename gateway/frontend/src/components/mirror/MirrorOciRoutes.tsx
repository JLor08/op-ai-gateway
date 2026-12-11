// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The oci sources' routes of an AI server's mirror: the registry each source
// replaces, the local port that serves it and the image reference a pull
// uses instead (127.0.0.1:<port>/<image>).

import { Box, Stack, Typography } from '@mui/material';
import type { MirrorOCIRoute } from '../../api';
import type { Translation } from '../shared/types';

// The names a Docker Hub image reference may carry for the registry host.
const DOCKER_HUB_HOSTS = ['docker.io', 'index.docker.io', 'registry-1.docker.io'];

// rewrittenReference is the reference a pull of image uses through the
// mirror: the registry host is dropped, the path and tag stay. An image
// without a registry host (a Docker Hub short name) keeps its whole name.
export function rewrittenReference(route: MirrorOCIRoute, image: string): string {
  let rest = image;
  const hosts = route.docker_hub ? [route.registry, ...DOCKER_HUB_HOSTS] : [route.registry];
  for (const host of hosts) {
    if (rest.startsWith(`${host}/`)) {
      rest = rest.slice(host.length + 1);
      break;
    }
  }
  return `127.0.0.1:${route.port}/${rest}`;
}

export function MirrorOciRoutes({
  t,
  routes,
}: Readonly<{ t: Translation; routes: MirrorOCIRoute[] }>) {
  if (routes.length === 0) return null;
  return (
    <Box data-testid="server-mirror-oci-routes">
      <Typography variant="subtitle2">{t.mirrorOciRoutesTitle}</Typography>
      <Stack spacing={0.5}>
        {routes.map((r) => (
          <Typography key={r.source} variant="body2" data-testid={`server-mirror-oci-${r.source}`}>
            {`${r.source}: `}
            <MirrorOciRouteText t={t} route={r} />
          </Typography>
        ))}
      </Stack>
    </Box>
  );
}

function MirrorOciRouteText({ t, route }: Readonly<{ t: Translation; route: MirrorOCIRoute }>) {
  if (route.port === 0) return <>{t.mirrorOciRouteNoPort}</>;
  const text = route.docker_hub
    ? t.mirrorOciRouteDockerHub(route.port)
    : t.mirrorOciRouteRewrite(route.registry, route.port);
  return (
    <>
      {text}
      {' ('}
      <code>{rewrittenReference(route, `${route.registry}/<image>`)}</code>
      {')'}
    </>
  );
}
