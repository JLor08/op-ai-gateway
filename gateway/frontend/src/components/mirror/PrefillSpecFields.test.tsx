// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  PrefillSpecFields,
  formatFilesSpec,
  formatHFSpec,
  parseFilesSpec,
  parseHFSpec,
  primaryTypes,
} from './PrefillSpecFields';
import { messages } from '../../i18n';
import { filesType, hfType } from './__fixtures__/mirrorFixtures';

const t = messages.de;
afterEach(cleanup);

describe('spec helpers', () => {
  it('formats an HF spec in the gateway canonical key order', () => {
    expect(
      formatHFSpec({
        repo: 'org/m',
        repo_type: 'model',
        revision: 'main',
        include: ['*.json'],
        exclude: [],
      }),
    ).toBe(
      '{"repo":"org/m","repo_type":"model","revision":"main","include":["*.json"],"exclude":[]}',
    );
  });

  it('parses an HF spec and refuses non-JSON', () => {
    expect(parseHFSpec('not json')).toBeNull();
    expect(parseHFSpec('[1]')).toBeNull();
    expect(parseHFSpec('{"repo":"m","repo_type":"dataset","include":["a"]}')).toEqual({
      repo: 'm',
      repo_type: 'dataset',
      revision: '',
      include: ['a'],
      exclude: [],
    });
  });

  it('round-trips a files spec with and without sha256', () => {
    const sha = 'a'.repeat(64);
    expect(formatFilesSpec({ url: 'https://x.test/f.bin' })).toBe('{"url":"https://x.test/f.bin"}');
    expect(formatFilesSpec({ url: 'https://x.test/f.bin', sha256: sha })).toBe(
      `{"url":"https://x.test/f.bin","sha256":"${sha}"}`,
    );
    expect(parseFilesSpec(formatFilesSpec({ url: 'https://x.test/f.bin', sha256: sha }))).toEqual({
      url: 'https://x.test/f.bin',
      sha256: sha,
    });
    expect(parseFilesSpec('{"url":"https://x.test/f.bin"}')).toEqual({
      url: 'https://x.test/f.bin',
    });
    expect(parseFilesSpec('nope')).toBeNull();
  });

  it('lists the primary-capable types from the descriptors', () => {
    expect(primaryTypes([hfType, filesType])).toEqual(['huggingface']);
  });
});

describe('PrefillSpecFields', () => {
  it('splits the include field on commas and emits the JSON spec', () => {
    const onChange = vi.fn();
    render(<PrefillSpecFields idPrefix="p" type="huggingface" spec="" onChange={onChange} t={t} />);
    fireEvent.change(screen.getByLabelText(t.mirrorPrefillRepo), { target: { value: 'org/m' } });
    fireEvent.change(screen.getByLabelText(t.mirrorPrefillInclude), {
      target: { value: '*.json, *.safetensors' },
    });
    const last = onChange.mock.calls.at(-1)?.[0] as string;
    expect(JSON.parse(last)).toEqual({
      repo: 'org/m',
      repo_type: 'model',
      revision: '',
      include: ['*.json', '*.safetensors'],
      exclude: [],
    });
    expect(screen.getByLabelText(t.mirrorPrefillRevision)).toHaveAttribute('placeholder', 'main');
  });

  it('emits an empty spec while every field is blank', () => {
    const onChange = vi.fn();
    render(<PrefillSpecFields idPrefix="p" type="huggingface" spec="" onChange={onChange} t={t} />);
    fireEvent.change(screen.getByLabelText(t.mirrorPrefillRepo), { target: { value: 'a' } });
    fireEvent.change(screen.getByLabelText(t.mirrorPrefillRepo), { target: { value: '' } });
    expect(onChange.mock.calls.at(-1)?.[0]).toBe('');
  });

  it('shows the files fields and emits url and sha256', () => {
    const onChange = vi.fn();
    render(<PrefillSpecFields idPrefix="p" type="files" spec="" onChange={onChange} t={t} />);
    fireEvent.change(screen.getByLabelText(t.mirrorPrefillUrl), {
      target: { value: 'https://x.test/f.bin' },
    });
    expect(onChange.mock.calls.at(-1)?.[0]).toBe('{"url":"https://x.test/f.bin"}');
    fireEvent.change(screen.getByLabelText(t.mirrorPrefillSha256), {
      target: { value: 'ab' },
    });
    expect(onChange.mock.calls.at(-1)?.[0]).toBe('{"url":"https://x.test/f.bin","sha256":"ab"}');
  });

  it('keeps the plain text field for pypi', () => {
    const onChange = vi.fn();
    render(<PrefillSpecFields idPrefix="p" type="pypi" spec="numpy" onChange={onChange} t={t} />);
    fireEvent.change(screen.getByLabelText(t.mirrorPrefillSpec), { target: { value: 'torch' } });
    expect(onChange).toHaveBeenCalledWith('torch');
  });
});
