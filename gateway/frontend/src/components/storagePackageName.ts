// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Derives a binary package's name, version and archive format from the archive
// file name the operator picked. The stem splits at the first "-" or "_" that
// is followed by a digit, or by "v"/"b" and a digit: llama-b6100-bin-ubuntu-x64.zip
// is llama / b6100-bin-ubuntu-x64. Null for anything that is not .zip/.tar.gz.

import type { StorageModelCategory } from '../api';
import type { MessageKey } from './shared/types';

export type ArchiveFormat = 'zip' | 'tar.gz';

const SPLIT = /[-_](?=[vb]?\d)/i;

export function packageNameFromArchive(
  fileName: string,
): { name: string; version: string; format: ArchiveFormat } | null {
  const lower = fileName.toLowerCase();
  let format: ArchiveFormat;
  let stem: string;
  if (lower.endsWith('.tar.gz')) {
    format = 'tar.gz';
    stem = fileName.slice(0, -'.tar.gz'.length);
  } else if (lower.endsWith('.zip')) {
    format = 'zip';
    stem = fileName.slice(0, -'.zip'.length);
  } else {
    return null;
  }
  const m = SPLIT.exec(stem);
  if (!m || m.index === 0) return { name: stem, version: '', format };
  return { name: stem.slice(0, m.index), version: stem.slice(m.index + 1), format };
}

// The safe-segment rule the gateway and the agent enforce for a package name,
// version and every rel_path segment: 1..128 of [A-Za-z0-9._-], no leading or
// trailing dot, and not a Windows reserved device name (CON, PRN, AUX, NUL,
// COM1-COM9, LPT1-LPT9, any case, with or without an extension). It mirrors
// routing.ValidStorageSegment, so the server only ever sees a name that passed.
const SAFE_SEGMENT = /^[A-Za-z0-9_-][A-Za-z0-9._-]{0,127}$/;
const RESERVED_DEVICE = /^(?:CON|PRN|AUX|NUL|COM[1-9]|LPT[1-9])$/i;
export function safeSegment(v: string): boolean {
  if (!SAFE_SEGMENT.test(v) || v.endsWith('.')) return false;
  return !RESERVED_DEVICE.test(v.split('.')[0]);
}

// The message key naming each model category.
export const STORAGE_CATEGORY_LABEL: Record<StorageModelCategory, MessageKey> = {
  chat: 'storageCategoryChat',
  embedding: 'storageCategoryEmbedding',
  reranker: 'storageCategoryReranker',
  image: 'storageCategoryImage',
  asr: 'storageCategoryAsr',
  tts: 'storageCategoryTts',
  other: 'storageCategoryOther',
};
