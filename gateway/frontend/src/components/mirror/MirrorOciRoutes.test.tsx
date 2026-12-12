// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it } from 'vitest';
import { MirrorOciRoutes, rewrittenReference } from './MirrorOciRoutes';
import { messages } from '../../i18n';

const t = messages.de;
const ghcr = { source: 'ghcr', port: 7482, registry: 'ghcr.io', docker_hub: false };
const hub = { source: 'dockerhub', port: 7481, registry: 'registry-1.docker.io', docker_hub: true };

afterEach(cleanup);

describe('rewrittenReference', () => {
  it('drops the registry host and keeps path and tag', () => {
    expect(rewrittenReference(ghcr, 'ghcr.io/org/img:1')).toBe('127.0.0.1:7482/org/img:1');
    for (const host of ['docker.io', 'index.docker.io', 'registry-1.docker.io']) {
      expect(rewrittenReference(hub, `${host}/library/nginx`)).toBe('127.0.0.1:7481/library/nginx');
    }
    expect(rewrittenReference(ghcr, 'docker.io/library/nginx')).toBe(
      '127.0.0.1:7482/docker.io/library/nginx',
    );
    expect(rewrittenReference(hub, 'library/nginx')).toBe('127.0.0.1:7481/library/nginx');
  });
});

describe('MirrorOciRoutes', () => {
  it('renders nothing for an empty list', () => {
    const { container } = render(<MirrorOciRoutes t={t} routes={[]} />);
    expect(container).toBeEmptyDOMElement();
  });

  it('shows the rewrite, the Docker Hub text and a missing port', () => {
    render(<MirrorOciRoutes t={t} routes={[hub, ghcr, { ...ghcr, source: 'quay', port: 0 }]} />);
    expect(screen.getByTestId('server-mirror-oci-ghcr')).toHaveTextContent(
      t.mirrorOciRouteRewrite('ghcr.io', 7482),
    );
    expect(screen.getByTestId('server-mirror-oci-ghcr')).toHaveTextContent(
      '127.0.0.1:7482/<image>',
    );
    expect(screen.getByTestId('server-mirror-oci-dockerhub')).toHaveTextContent(
      t.mirrorOciRouteDockerHub(7481),
    );
    expect(screen.getByTestId('server-mirror-oci-quay')).toHaveTextContent(t.mirrorOciRouteNoPort);
  });
});
