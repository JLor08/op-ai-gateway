// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Derives a binary package's name, version and archive format from the archive
// file name the operator picked. The stem splits at the first "-" or "_" that
// is followed by a digit, or by "v"/"b" and a digit: llama-b6100-bin-ubuntu-x64.zip
// is llama / b6100-bin-ubuntu-x64. Null for anything that is not .zip/.tar.gz.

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
