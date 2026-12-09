// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"op-ai-server-agent/internal/pkgfmt"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// This file is the surface internal/installhelper (the WSL install helper,
// the Linux build of this agent run inside a distro) uses: the very checks
// and removals the native agent applies, over paths the helper computed and
// validated. No check is implemented twice.

// HelperProtocol is the install helper's protocol version (`install-helper
// version` answers it). The Windows agent requires an exact match before it
// uses a helper (WSLTarget.Status).
const HelperProtocol = 1

// HelperHeaderMax bounds a framed helper header and the large answers (verify,
// seal-snapshot) alike: the largest of either is a snapshot of up to
// MaxSnapshotEntries entries with one StatKey per file.
const HelperHeaderMax = 128 << 20

// errBadPackagePath refuses a package path that is not a clean local (or,
// for SealAndSnapshot, absolute) path. Every caller computes its paths from
// validated segments; this is defence in depth.
var errBadPackagePath error = &Error{Code: CodeIOFailed, Err: errors.New("the package path is not valid")}

// localSlashRel reports whether rel is a clean, local, slash-separated path
// without a backslash: nothing built from it can leave the directory it is
// joined to.
func localSlashRel(rel string) bool {
	return rel != "" && rel != "." && !strings.ContainsRune(rel, '\\') && path.Clean(rel) == rel && filepath.IsLocal(filepath.FromSlash(rel))
}

// LinuxCanonicalAbs reports whether p is an absolute, already clean Linux
// path without a backslash or NUL (the shape of a configured WSL root).
func LinuxCanonicalAbs(p string) bool { return linuxCanonicalAbs(p) }

// ParseWSLPackageRel reports the kind of the package path rel inside a WSL
// root, the only two shapes the installer computes there (the ledger's
// validatePlace): binaries/<name>/<version> or models/<category>/<name>.
func ParseWSLPackageRel(rel string) (kind string, ok bool) {
	sub, rest, found := strings.Cut(rel, "/")
	if !found {
		return "", false
	}
	switch sub {
	case "binaries":
		kind = pkgfmt.KindBinary
	case "models":
		kind = pkgfmt.KindModel
	default:
		return "", false
	}
	if !validInstallShape(kind, strings.Split(rest, "/")) {
		return "", false
	}
	return kind, true
}

// ValidRecordFiles reports whether files are the well-formed file list of a
// record of kind (the ledger's own check, with this platform's folding).
func ValidRecordFiles(kind string, files []RecordFile) bool {
	return validRecordFiles(kind, files, foldPaths)
}

// CheckPackageDirs requires installDir to be a directory (followed: it is
// operator-trusted) and every component of rel (slash-separated) a real
// directory (never followed): ErrInstalledFileMissing for a missing
// component, ErrInstalledUnexpectedFile for a link or a non-directory, and
// for a rel that is not a clean local path. It is
// the ledger's package path check (checkPackageDirs).
func CheckPackageDirs(installDir, rel string) error {
	if !localSlashRel(rel) {
		return ErrInstalledUnexpectedFile
	}
	return checkPackageDirsIn(installDir, filepath.FromSlash(rel))
}

// VerifyArchivePackage checks the package at rel (slash-separated) inside
// installDir exactly as the ledger checks a committed record without a
// snapshot (checkTree, then checkFile for every file): installDir a
// directory (followed), every component of rel a real directory, no file
// that files does not list, no symlink or special file, and every listed
// file a regular file of its size and SHA-256. Hashes come from cache while
// a file is unchanged (nil: every file is hashed); a hashed file is stored
// in it. The failure classes are the ledger's.
func VerifyArchivePackage(installDir, rel string, files []RecordFile, cache *StatCache) error {
	if !localSlashRel(rel) {
		return ErrInstalledUnexpectedFile
	}
	if err := checkPackageDirsIn(installDir, filepath.FromSlash(rel)); err != nil {
		return err
	}
	pkg := filepath.Join(filepath.Clean(installDir), filepath.FromSlash(rel))
	if err := checkListedTree(pkg, files); err != nil {
		return err
	}
	fc := cacheOrNone(cache.at(pkg))
	for _, f := range files {
		if _, _, _, err := checkListedFile(filepath.Join(pkg, filepath.FromSlash(f.RelPath)), f, checkCached, fc, hashOpenFile); err != nil {
			return err
		}
	}
	return nil
}

// VerifySnapshotPackage checks the package at rel (slash-separated) inside
// installDir exactly as the ledger checks a committed snapshot record
// (verifySnapshotRecord): installDir a directory (followed), every component
// of rel a real directory, and the tree exactly entries (VerifySnapshot),
// hashes from cache while a file is unchanged. A cancelled ctx stops the
// walk and returns its error.
func VerifySnapshotPackage(ctx context.Context, installDir, rel string, entries []SnapshotEntry, cache *StatCache) error {
	if !localSlashRel(rel) {
		return ErrInstalledUnexpectedFile
	}
	if err := checkPackageDirsIn(installDir, filepath.FromSlash(rel)); err != nil {
		return err
	}
	pkg := filepath.Join(filepath.Clean(installDir), filepath.FromSlash(rel))
	return verifySnapshot(ctx, pkg, entries, cache.at(pkg), true)
}

// RemoveInterruptedPackage removes the tree of a scripted install that never
// committed (no snapshot exists to follow) at rel (slash-separated) inside
// root, whatever the script left in it: the native reconcile of a pending
// scripting record (Ledger.removeInterrupted) and the WSL helper's
// `remove` mode "tree". The steps:
//
//  1. every component of rel's parent must be a real directory (Lstat
//     through root, never followed): a link or a non-directory is
//     ErrInstalledUnexpectedFile and nothing is touched; a missing one means
//     nothing can be at rel (found false);
//  2. rel itself is Lstat'ed: absent is found false; a link or any other
//     non-directory is removed as such, never followed;
//  3. a directory is unsealed (owner rwx back on itself, then on every
//     directory below it, links never followed) and removed with everything
//     below it through root (RemoveAll does not follow links).
//
// It is idempotent. A rel that is not a clean local path, a component that
// cannot be checked and a removal that fails are copy.io_failed. An unseal
// that met an error is passed to logf (nil: not logged) and the removal goes
// on; RemoveAll then reports whatever it could not remove.
func RemoveInterruptedPackage(root *os.Root, rel string, logf func(string, ...any)) (found bool, err error) {
	if !localSlashRel(rel) {
		return false, errBadPackagePath
	}
	if present, err := interruptedParentsReal(root, rel); err != nil || !present {
		return false, err
	}
	fi, err := root.Lstat(rel)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, &Error{Code: CodeIOFailed, Err: errors.New("the package path could not be checked")}
	case !fi.IsDir():
		if err := root.Remove(rel); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return true, &Error{Code: CodeIOFailed, Err: errors.New("the package could not be removed")}
		}
		return true, nil
	}
	// The package directory first (a script may have left it without any
	// permission), then everything below it; best effort, RemoveAll reports
	// what stayed.
	uerr := unsealInterruptedPackage(root, rel, fi)
	if uerr != nil && logf != nil {
		logf("the package could not be fully unsealed: %v", stripPathErr(uerr))
	}
	if err := root.RemoveAll(rel); err != nil {
		return true, &Error{Code: CodeIOFailed, Err: errors.New("the package could not be removed")}
	}
	return true, nil
}

// interruptedParentsReal is step 1 of RemoveInterruptedPackage: it reports
// whether every component of rel's parent is a real directory (Lstat through
// root, never followed). A missing component is false with a nil error
// (nothing can be at rel); a link or a non-directory is
// ErrInstalledUnexpectedFile; a component that cannot be checked is
// copy.io_failed.
func interruptedParentsReal(root *os.Root, rel string) (bool, error) {
	parent := path.Dir(rel)
	if parent == "." {
		return true, nil
	}
	cur := ""
	for _, part := range strings.Split(parent, "/") {
		cur = path.Join(cur, part)
		fi, err := root.Lstat(cur)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return false, nil
		case err != nil:
			return false, &Error{Code: CodeIOFailed, Err: errors.New("the package path could not be checked")}
		case !fi.IsDir():
			return false, ErrInstalledUnexpectedFile
		}
	}
	return true, nil
}

// unsealInterruptedPackage is step 3's unseal of RemoveInterruptedPackage:
// owner rwx back on the package directory rel (whose checked Lstat is fi),
// then on every directory below it when the opened directory is still fi.
// Best effort: it returns every error it met, joined.
func unsealInterruptedPackage(root *os.Root, rel string, fi fs.FileInfo) error {
	uerr := root.Chmod(rel, fi.Mode().Perm()|0o700)
	pkg, err := root.OpenRoot(rel)
	if err != nil {
		return errors.Join(uerr, err)
	}
	if opened, serr := pkg.Stat("."); serr == nil && os.SameFile(opened, fi) {
		uerr = errors.Join(uerr, unsealRootErr(pkg))
	}
	_ = pkg.Close()
	return uerr
}

// stripPathErr is err without the paths os errors carry (a log line may
// leave the host): each *fs.PathError becomes its operation and cause.
func stripPathErr(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return fmt.Errorf("%s: %w", pe.Op, pe.Err)
	}
	return err
}
