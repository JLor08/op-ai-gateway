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
  validAptSpec,
  validOciSpec,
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

describe('apt and oci spec checks', () => {
  it('accepts the gateway apt grammar and refuses options', () => {
    expect(validAptSpec('libc6')).toBe(true);
    expect(validAptSpec('libc6=2.39-0ubuntu8')).toBe(true);
    expect(validAptSpec('-o')).toBe(false);
    expect(validAptSpec('foo=bar')).toBe(false);
    expect(validAptSpec('curl:arm64')).toBe(false);
  });

  it('accepts the reference grammar', () => {
    expect(validOciSpec('nvcr.io/nvidia/cuda:12.4.1-base-ubuntu22.04')).toBe(true);
    expect(validOciSpec('ubuntu')).toBe(true);
    expect(validOciSpec(`ubuntu@sha256:${'a'.repeat(64)}`)).toBe(true);
    expect(validOciSpec('localhost:5000/app:1')).toBe(true);
    expect(validOciSpec('Ubuntu')).toBe(false);
    expect(validOciSpec(`ubuntu:1@sha256:${'a'.repeat(64)}`)).toBe(false);
    expect(validOciSpec('ubuntu@sha512:abc')).toBe(false);
    expect(validOciSpec('ubuntu:')).toBe(false);
  });

  it('pins the name, tag and domain grammar', () => {
    for (const ok of [
      'a/b/c',
      'x/a.b_c__d--e/f',
      'a-b',
      'ubuntu:_x.y-z',
      'Reg.IO/app',
      'my-host.example.com:5/app:1',
      'localhost/app',
      'a.b/app',
      'a-b.c/app',
    ])
      expect(validOciSpec(ok), ok).toBe(true);
    for (const bad of [
      '',
      '/a',
      'a/',
      'a//b',
      '.a',
      'a.',
      'a._b',
      'a___b',
      '_a',
      '-a',
      'ubuntu:-x',
      'ubuntu:.x',
      'localhost:/app',
      'localhost:123456/app',
      'localhost:1x/app',
      'a:1:2/app',
      'a..b:5/app',
      '-a.b/app',
      'a-.b/app',
      '.b:5/app',
      'a.b./app',
    ])
      expect(validOciSpec(bad), bad).toBe(false);
  });

  it('pins the apt version grammar', () => {
    expect(validAptSpec('a+=1')).toBe(true);
    expect(validAptSpec('ab=1:2.3+x~y-4')).toBe(true);
    expect(validAptSpec('ab=_1')).toBe(false);
    expect(validAptSpec('ab=1_')).toBe(false);
    expect(validAptSpec('ab=')).toBe(false);
  });
});

describe('PrefillSpecFields', () => {
  it('shows the oci platform of the target', () => {
    render(
      <PrefillSpecFields
        idPrefix="p"
        type="oci"
        spec=""
        target={{ oci_platform: 'linux/arm64' }}
        onChange={vi.fn()}
        t={t}
      />,
    );
    expect(screen.getByText(t.mirrorPrefillOciPlatform('linux/arm64'))).toBeTruthy();
  });

  it('passes an invalid apt spec on to onChange', () => {
    const onChange = vi.fn();
    render(<PrefillSpecFields idPrefix="p" type="apt" spec="" onChange={onChange} t={t} />);
    fireEvent.change(screen.getByLabelText(t.mirrorPrefillAptPackage), {
      target: { value: 'foo=bar' },
    });
    expect(onChange).toHaveBeenCalledWith('foo=bar');
  });

  it('flags an invalid apt spec and an invalid oci reference', () => {
    render(<PrefillSpecFields idPrefix="p" type="apt" spec="foo=bar" onChange={vi.fn()} t={t} />);
    expect(screen.getByText(t.mirrorPrefillAptPackageInvalid)).toBeTruthy();
    cleanup();
    render(<PrefillSpecFields idPrefix="p" type="oci" spec="Ubuntu" onChange={vi.fn()} t={t} />);
    expect(screen.getByText(t.mirrorPrefillOciImageInvalid)).toBeTruthy();
    expect(screen.queryByText(/linux\/amd64/)).toBeNull();
  });

  it('splits the include field on commas and emits the JSON spec', () => {
    const onChange = vi.fn();
    render(<PrefillSpecFields idPrefix="p" type="huggingface" spec="" onChange={onChange} t={t} />);
    fireEvent.change(screen.getByLabelText(t.mirrorPrefillRepo), { target: { value: 'org/m' } });
    fireEvent.change(screen.getByLabelText(t.mirrorPrefillInclude, { exact: false }), {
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
    fireEvent.change(screen.getByLabelText(t.mirrorPrefillUrl, { exact: false }), {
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

  it('pre-fills the huggingface editor from a stored spec and edits exclude and repo type', () => {
    const onChange = vi.fn();
    const stored =
      '{"repo":"org/d","repo_type":"dataset","revision":"v1","include":["a","b"],"exclude":["*.bin"]}';
    render(
      <PrefillSpecFields idPrefix="p" type="huggingface" spec={stored} onChange={onChange} t={t} />,
    );
    expect(screen.getByLabelText(t.mirrorPrefillRepo)).toHaveValue('org/d');
    expect(screen.getByLabelText(t.mirrorPrefillRevision)).toHaveValue('v1');
    expect(screen.getByLabelText(t.mirrorPrefillInclude, { exact: false })).toHaveValue('a, b');
    expect(screen.getByLabelText(t.mirrorPrefillExclude)).toHaveValue('*.bin');
    expect(screen.getByRole('combobox', { name: t.mirrorPrefillRepoType })).toHaveTextContent(
      t.mirrorRepoTypeDataset,
    );
    fireEvent.change(screen.getByLabelText(t.mirrorPrefillExclude), {
      target: { value: '*.bin, *.pt' },
    });
    expect(JSON.parse(onChange.mock.calls.at(-1)?.[0] as string).exclude).toEqual([
      '*.bin',
      '*.pt',
    ]);
    fireEvent.mouseDown(screen.getByRole('combobox', { name: t.mirrorPrefillRepoType }));
    fireEvent.click(screen.getByRole('option', { name: t.mirrorRepoTypeModel }));
    expect(JSON.parse(onChange.mock.calls.at(-1)?.[0] as string).repo_type).toBe('model');
  });

  it('pre-fills the files editor from a stored spec', () => {
    const sha = 'b'.repeat(64);
    render(
      <PrefillSpecFields
        idPrefix="p"
        type="files"
        spec={`{"url":"https://x.test/f.bin","sha256":"${sha}"}`}
        onChange={vi.fn()}
        t={t}
      />,
    );
    expect(screen.getByLabelText(t.mirrorPrefillUrl, { exact: false })).toHaveValue(
      'https://x.test/f.bin',
    );
    expect(screen.getByLabelText(t.mirrorPrefillSha256)).toHaveValue(sha);
  });

  it('keeps an unreadable stored spec as text and never swaps the editor while typing', () => {
    const onChange = vi.fn();
    const { rerender } = render(
      <PrefillSpecFields idPrefix="p" type="huggingface" spec="legacy" onChange={onChange} t={t} />,
    );
    const input = screen.getByLabelText(t.mirrorPrefillSpec);
    expect(input).toHaveValue('legacy');
    // The parent now holds a spec that parses: the text field must stay.
    rerender(
      <PrefillSpecFields
        idPrefix="p"
        type="huggingface"
        spec='{"repo":"a"}'
        onChange={onChange}
        t={t}
      />,
    );
    expect(screen.getByLabelText(t.mirrorPrefillSpec)).toBe(input);
    rerender(
      <PrefillSpecFields idPrefix="p" type="huggingface" spec="" onChange={onChange} t={t} />,
    );
    expect(screen.getByLabelText(t.mirrorPrefillSpec)).toBe(input);
  });

  it('hints include, sha256 and https without blocking input', () => {
    const onChange = vi.fn();
    const { unmount } = render(
      <PrefillSpecFields idPrefix="p" type="huggingface" spec="" onChange={onChange} t={t} />,
    );
    const include = screen.getByLabelText(t.mirrorPrefillInclude, { exact: false });
    expect(include).toBeRequired();
    expect(include).toHaveAttribute('aria-invalid', 'false');
    fireEvent.change(screen.getByLabelText(t.mirrorPrefillRepo), { target: { value: 'org/m' } });
    expect(include).toHaveAttribute('aria-invalid', 'true');
    fireEvent.change(include, { target: { value: 'a' } });
    expect(include).toHaveAttribute('aria-invalid', 'false');
    fireEvent.change(include, {
      target: { value: Array.from({ length: 33 }, (_, i) => `p${i}`).join(',') },
    });
    expect(include).toHaveAttribute('aria-invalid', 'true');
    unmount();

    render(<PrefillSpecFields idPrefix="p" type="files" spec="" onChange={onChange} t={t} />);
    fireEvent.change(screen.getByLabelText(t.mirrorPrefillUrl, { exact: false }), {
      target: { value: 'http://x.test/f' },
    });
    expect(screen.getByText(t.mirrorPrefillUrlHttps)).toBeInTheDocument();
    fireEvent.change(screen.getByLabelText(t.mirrorPrefillSha256), { target: { value: 'zz' } });
    expect(screen.getByText(t.mirrorPrefillSha256Invalid)).toBeInTheDocument();
    fireEvent.change(screen.getByLabelText(t.mirrorPrefillSha256), {
      target: { value: 'A'.repeat(64) },
    });
    expect(screen.queryByText(t.mirrorPrefillSha256Invalid)).toBeNull();
  });
});
