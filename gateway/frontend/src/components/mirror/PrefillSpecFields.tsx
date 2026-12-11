// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The editors of one prefill entry's spec. A pypi entry is a plain text line;
// a huggingface entry is a JSON object (repo, repo_type, revision, include,
// exclude) and a files entry one (url, optional sha256), both edited as
// fields and sent as compact JSON in the gateway's canonical key order (the
// gateway canonicalises and checks them again).

import { useState, type ReactNode } from 'react';
import { Stack, Typography } from '@mui/material';
import type { MirrorType } from '../../api';
import type { Translation } from '../shared/types';
import { Field } from '../shared/Field';
import { SelectField } from '../shared/SelectField';

export interface HFPrefillSpec {
  repo: string;
  repo_type: 'model' | 'dataset';
  revision: string;
  include: string[];
  exclude: string[];
}

export interface FilesPrefillSpec {
  url: string;
  sha256?: string;
}

function parseObject(spec: string): Record<string, unknown> | null {
  try {
    const v: unknown = JSON.parse(spec);
    return v !== null && typeof v === 'object' && !Array.isArray(v)
      ? (v as Record<string, unknown>)
      : null;
  } catch {
    return null;
  }
}

const str = (v: unknown): string => (typeof v === 'string' ? v : '');
const strList = (v: unknown): string[] =>
  Array.isArray(v) ? v.filter((x): x is string => typeof x === 'string') : [];

export function parseHFSpec(spec: string): HFPrefillSpec | null {
  const o = parseObject(spec);
  if (!o || typeof o.repo !== 'string') return null;
  return {
    repo: o.repo,
    repo_type: o.repo_type === 'dataset' ? 'dataset' : 'model',
    revision: str(o.revision),
    include: strList(o.include),
    exclude: strList(o.exclude),
  };
}

export function formatHFSpec(s: HFPrefillSpec): string {
  return JSON.stringify({
    repo: s.repo,
    repo_type: s.repo_type,
    revision: s.revision,
    include: s.include,
    exclude: s.exclude,
  });
}

export function parseFilesSpec(spec: string): FilesPrefillSpec | null {
  const o = parseObject(spec);
  if (!o || typeof o.url !== 'string') return null;
  const sha256 = str(o.sha256);
  return sha256 === '' ? { url: o.url } : { url: o.url, sha256 };
}

export function formatFilesSpec(s: FilesPrefillSpec): string {
  return JSON.stringify(s.sha256 ? { url: s.url, sha256: s.sha256 } : { url: s.url });
}

// The types whose profile sources carry a primary flag, from the descriptors.
export function primaryTypes(types: readonly MirrorType[]): string[] {
  return types.filter((ty) => ty.primary === true).map((ty) => ty.type);
}

// The gateway's apt package spec rule: a package name, optionally =version.
const aptSpecRE = /^[a-z0-9][a-z0-9+.-]+(=\d[A-Za-z0-9.+~:-]{0,127})?$/;
const maxAptSpecBytes = 200;
const byteLength = (s: string): number => new TextEncoder().encode(s).length;

export function validAptSpec(spec: string): boolean {
  return byteLength(spec) <= maxAptSpecBytes && aptSpecRE.test(spec);
}

// The docker reference grammar of the gateway's oci check:
// [domain/]name[:tag|@sha256:<hex>].
const maxOciNameBytes = 255;
const ociNameComponentRE = /^[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*$/;
const ociTagRE = /^\w[\w.-]{0,127}$/;
const ociDigestRE = /^sha256:[a-f0-9]{64}$/;
const ociDomainLabelRE = /^[a-z0-9]([a-z0-9-]*[a-z0-9])?$/;
const ociPortRE = /^\d{1,5}$/;

// One or more "/"-separated name components.
const validOciName = (name: string): boolean =>
  name.split('/').every((c) => ociNameComponentRE.test(c));

// A registry domain: localhost or dot-separated labels, then an optional :port.
function validOciDomain(domain: string): boolean {
  const colon = domain.indexOf(':');
  const host = colon < 0 ? domain : domain.slice(0, colon);
  if (colon >= 0 && !ociPortRE.test(domain.slice(colon + 1))) return false;
  return host === 'localhost' || host.split('.').every((l) => ociDomainLabelRE.test(l));
}

// The tag after the last "/", split off; null when it is not a valid tag.
function cutOciTag(s: string): { rest: string; tag: string } | null {
  const i = s.lastIndexOf(':');
  if (i <= s.lastIndexOf('/')) return { rest: s, tag: '' };
  const tag = s.slice(i + 1);
  return ociTagRE.test(tag) ? { rest: s.slice(0, i), tag } : null;
}

// The registry domain (lower-cased) of the first component, when it is one;
// null when that domain is malformed.
function cutOciDomain(s: string): { domain: string; name: string } | null {
  const slash = s.indexOf('/');
  if (slash < 0) return { domain: '', name: s };
  const first = s.slice(0, slash);
  const isDomain = /[.:]/.test(first) || first === 'localhost' || first.toLowerCase() !== first;
  if (!isDomain) return { domain: '', name: s };
  const domain = first.toLowerCase();
  return validOciDomain(domain) ? { domain, name: s.slice(slash + 1) } : null;
}

export function validOciSpec(spec: string): boolean {
  const at = spec.indexOf('@');
  const digest = at < 0 ? '' : spec.slice(at + 1);
  if (at >= 0 && !ociDigestRE.test(digest)) return false;
  const tagged = cutOciTag(at < 0 ? spec : spec.slice(0, at));
  if (!tagged || (at >= 0 && tagged.tag !== '')) return false;
  const split = cutOciDomain(tagged.rest);
  if (!split) return false;
  const { domain, name } = split;
  if (byteLength(name) > maxOciNameBytes || !validOciName(name)) return false;
  return domain === '' || byteLength(domain) + 1 + byteLength(name) <= maxOciNameBytes;
}

// Patterns split on commas, trimmed, empties dropped.
const splitPatterns = (text: string): string[] =>
  text
    .split(',')
    .map((p) => p.trim())
    .filter((p) => p !== '');

type Props = Readonly<{
  idPrefix: string;
  type: string;
  spec: string;
  onChange: (spec: string) => void;
  // The profile's target values (oci shows its platform).
  target?: Readonly<Record<string, string>>;
  t: Translation;
}>;

type HFDraft = {
  repo: string;
  repoType: 'model' | 'dataset';
  revision: string;
  include: string;
  exclude: string;
};

// The fields keep their typed text (a trailing comma must survive the
// keystroke), so the draft lives here and only the formatted spec goes up.
function HFFields({ idPrefix, spec, onChange, t }: Omit<Props, 'type'>) {
  const [d, setD] = useState<HFDraft>(() => {
    const p = parseHFSpec(spec);
    return {
      repo: p?.repo ?? '',
      repoType: p?.repo_type ?? 'model',
      revision: p?.revision ?? '',
      include: p?.include.join(', ') ?? '',
      exclude: p?.exclude.join(', ') ?? '',
    };
  });
  const update = (patch: Partial<HFDraft>) => {
    const n = { ...d, ...patch };
    setD(n);
    const blank = [n.repo, n.revision, n.include, n.exclude].every((x) => x.trim() === '');
    onChange(
      blank
        ? ''
        : formatHFSpec({
            repo: n.repo.trim(),
            repo_type: n.repoType,
            revision: n.revision.trim(),
            include: splitPatterns(n.include),
            exclude: splitPatterns(n.exclude),
          }),
    );
  };
  // Hints only; the gateway stays the authority. Quiet until a field is set.
  const includeCount = splitPatterns(d.include).length;
  const started = [d.repo, d.revision, d.include, d.exclude].some((x) => x.trim() !== '');
  const includeBad = started && (includeCount < 1 || includeCount > 32);
  return (
    <Stack spacing={1} sx={{ flexGrow: 1 }}>
      <Stack direction="row" spacing={1}>
        <Field
          id={`${idPrefix}-repo`}
          label={t.mirrorPrefillRepo}
          value={d.repo}
          onChange={(e) => update({ repo: e.target.value })}
          sx={{ flexGrow: 1 }}
        />
        <SelectField
          id={`${idPrefix}-repo-type`}
          label={t.mirrorPrefillRepoType}
          value={d.repoType}
          onChange={(e) => update({ repoType: e.target.value === 'dataset' ? 'dataset' : 'model' })}
          sx={{ minWidth: 140 }}
        >
          <option value="model">{t.mirrorRepoTypeModel}</option>
          <option value="dataset">{t.mirrorRepoTypeDataset}</option>
        </SelectField>
        <Field
          id={`${idPrefix}-revision`}
          label={t.mirrorPrefillRevision}
          placeholder="main"
          value={d.revision}
          onChange={(e) => update({ revision: e.target.value })}
        />
      </Stack>
      <Field
        id={`${idPrefix}-include`}
        label={t.mirrorPrefillInclude}
        required
        error={includeBad}
        helperText={t.mirrorPrefillIncludeHint}
        value={d.include}
        onChange={(e) => update({ include: e.target.value })}
      />
      <Field
        id={`${idPrefix}-exclude`}
        label={t.mirrorPrefillExclude}
        value={d.exclude}
        onChange={(e) => update({ exclude: e.target.value })}
      />
    </Stack>
  );
}

function FilesFields({ idPrefix, spec, onChange, t }: Omit<Props, 'type'>) {
  const [d, setD] = useState(() => {
    const p = parseFilesSpec(spec);
    return { url: p?.url ?? '', sha256: p?.sha256 ?? '' };
  });
  const update = (patch: Partial<typeof d>) => {
    const n = { ...d, ...patch };
    setD(n);
    const url = n.url.trim();
    const sha256 = n.sha256.trim();
    onChange(url === '' && sha256 === '' ? '' : formatFilesSpec({ url, sha256 }));
  };
  const url = d.url.trim();
  const urlBad = url !== '' && !/^https:\/\//i.test(url);
  const shaBad = d.sha256.trim() !== '' && !/^[0-9a-fA-F]{64}$/.test(d.sha256.trim());
  return (
    <Stack spacing={1} sx={{ flexGrow: 1 }}>
      <Field
        id={`${idPrefix}-url`}
        label={t.mirrorPrefillUrl}
        required
        error={urlBad}
        helperText={urlBad ? t.mirrorPrefillUrlHttps : undefined}
        value={d.url}
        onChange={(e) => update({ url: e.target.value })}
      />
      <Field
        id={`${idPrefix}-sha256`}
        label={t.mirrorPrefillSha256}
        error={shaBad}
        helperText={shaBad ? t.mirrorPrefillSha256Invalid : undefined}
        value={d.sha256}
        onChange={(e) => update({ sha256: e.target.value })}
      />
    </Stack>
  );
}

// One text line whose non-blank value is checked by valid; the gateway stays
// the authority, so an invalid value is flagged but still passed on.
function CheckedSpecField({
  props,
  label,
  help,
  invalidText,
  valid,
  children,
}: Readonly<{
  props: Omit<Props, 'type'>;
  label: string;
  help: string;
  invalidText: string;
  valid: (spec: string) => boolean;
  children?: ReactNode;
}>) {
  const { idPrefix, spec, onChange } = props;
  const bad = spec.trim() !== '' && !valid(spec.trim());
  return (
    <Stack spacing={0.5} sx={{ flexGrow: 1 }}>
      <Field
        id={`${idPrefix}-spec`}
        label={label}
        error={bad}
        helperText={bad ? invalidText : help}
        value={spec}
        onChange={(ev) => onChange(ev.target.value)}
      />
      {children}
    </Stack>
  );
}

// Which editor a row gets: by its type, falling back to the plain text field
// for a pypi (or unknown) type and for a stored spec the structured editor
// cannot read (it stays editable as text). Decided once on mount, so typing
// in the fallback never swaps the editor under the cursor.
export function PrefillSpecFields(props: Props) {
  const { type, spec } = props;
  const [mode] = useState<'huggingface' | 'files' | 'apt' | 'oci' | 'text'>(() => {
    const blank = spec.trim() === '';
    if (type === 'apt' || type === 'oci') return type;
    if (type === 'huggingface' && (blank || parseHFSpec(spec) !== null)) return 'huggingface';
    if (type === 'files' && (blank || parseFilesSpec(spec) !== null)) return 'files';
    return 'text';
  });
  if (mode === 'huggingface') return <HFFields {...props} />;
  if (mode === 'files') return <FilesFields {...props} />;
  const { t } = props;
  if (mode === 'apt') {
    return (
      <CheckedSpecField
        props={props}
        label={t.mirrorPrefillAptPackage}
        help={t.mirrorPrefillAptPackageHelp}
        invalidText={t.mirrorPrefillAptPackageInvalid}
        valid={validAptSpec}
      />
    );
  }
  if (mode === 'oci') {
    // The platform default comes from the descriptor's target field.
    const platform = props.target?.oci_platform ?? '';
    return (
      <CheckedSpecField
        props={props}
        label={t.mirrorPrefillOciImage}
        help={t.mirrorPrefillOciImageHelp}
        invalidText={t.mirrorPrefillOciImageInvalid}
        valid={validOciSpec}
      >
        {platform !== '' && (
          <Typography variant="caption" color="text.secondary">
            {t.mirrorPrefillOciPlatform(platform)}
          </Typography>
        )}
      </CheckedSpecField>
    );
  }
  return (
    <Field
      id={`${props.idPrefix}-spec`}
      label={props.t.mirrorPrefillSpec}
      value={spec}
      onChange={(ev) => props.onChange(ev.target.value)}
      sx={{ flexGrow: 1 }}
    />
  );
}
