// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"errors"
	"op-ai-server-agent/internal/pkgfmt"
	"path"
)

// Storage roots a package can live in.
const (
	rootBinaries = "binaries"
	rootModels   = "models"
)

const (
	stagingDirName = ".staging"
	catalogDirName = ".catalog"
)

// ValidID reports whether id is a gateway-minted package or job id:
// ^[a-z0-9][a-z0-9_-]{0,63}$ (e.g. spk_<32 hex>, sjb_<32 hex>). It is the one
// validator for manifest file names, staging directory names and job ids;
// anything that creates staging must refuse every other id, or that directory
// could never be swept.
func ValidID(id string) bool { return validID(id) }

func validID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case i > 0 && (c == '_' || c == '-'):
		default:
			return false
		}
	}
	return true
}

var errUnsafePackage = errors.New("storage: unsafe package coordinates")

// packageDir computes where a package lives from validated segments only; it
// never accepts a path from a document. A binary is
// <binaries>/<name>/<version><ext>, so its directory is "<name>" (the archive
// file name is archiveFileName); a model is <models>/<category>/<name>, so its
// directory is "<category>/<name>" and its files are the manifest rel_paths
// below it. The returned rel is slash-separated and relative to the root.
func packageDir(kind, category, name, version string) (root, rel string, err error) {
	if !pkgfmt.ValidSegment(name) {
		return "", "", errUnsafePackage
	}
	switch kind {
	case pkgfmt.KindBinary:
		if !pkgfmt.ValidSegment(version) {
			return "", "", errUnsafePackage
		}
		return rootBinaries, name, nil
	case pkgfmt.KindModel:
		if !pkgfmt.ValidCategory(category) {
			return "", "", errUnsafePackage
		}
		return rootModels, path.Join(category, name), nil
	}
	return "", "", errUnsafePackage
}

// archiveFileName is the file name of a binary archive inside its package
// directory: <version>.zip or <version>.tar.gz.
func archiveFileName(version, format string) (string, error) {
	ext := pkgfmt.ArchiveExt(format)
	if ext == "" || !pkgfmt.ValidSegment(version) {
		return "", errUnsafePackage
	}
	return version + ext, nil
}
