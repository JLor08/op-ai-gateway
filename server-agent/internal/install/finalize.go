// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"context"
	"errors"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/transfer"
	"path"
	"path/filepath"
)

// treeName is the per-job directory the final tree is assembled in before it
// is renamed onto the final path.
const treeName = "tree"

// runJob takes an admitted job from its staged bytes to the installed
// package: pull (resumable), verify, extract (binary) or assemble (model)
// .staging/<job>/tree, then rename the tree onto the final path. Nothing
// appears outside .staging before every file matched the gateway manifest.
func (in *Installer) runJob(ctx context.Context, st *jobState) (transfer.JobReport, error) {
	j := st.job
	tree := path.Join(stagingDir, st.id, treeName)
	if err := j.recoverTree(tree); err != nil {
		return transfer.JobReport{}, err
	}
	if err := j.pull(ctx); err != nil {
		return transfer.JobReport{}, err
	}
	j.setPhase(transfer.PhaseVerifying)
	if err := j.checkStaged(); err != nil {
		return transfer.JobReport{}, err
	}
	if err := ctx.Err(); err != nil {
		return transfer.JobReport{}, err
	}
	var files []RecordFile
	if st.kind == pkgfmt.KindBinary {
		j.setPhase(transfer.PhaseExtracting)
		if err := in.extract(ctx, st, tree); err != nil {
			return transfer.JobReport{}, err
		}
		for _, e := range st.entries {
			if !e.Dir {
				files = append(files, RecordFile{RelPath: e.Path, Size: e.Size, SHA256: e.SHA256, Executable: e.Executable})
			}
		}
	} else {
		if err := j.assembleTree(tree); err != nil {
			return transfer.JobReport{}, err
		}
		for _, f := range j.spec.Package.Files {
			files = append(files, RecordFile{RelPath: f.RelPath, Size: f.Size, SHA256: f.SHA256})
		}
	}
	if in.reservations != nil && st.resKey != "" {
		in.reservations.Update(st.resKey, 0) // everything is written; the rename needs no space
	}
	j.setPhase(transfer.PhaseInstalling)
	abs, err := in.install(ctx, st, tree, files)
	if err != nil {
		return transfer.JobReport{}, err
	}
	specs := make([]transfer.FileSpec, len(files))
	for i, f := range files {
		specs[i] = transfer.FileSpec{RelPath: f.RelPath, Size: f.Size, SHA256: f.SHA256}
	}
	p := j.Report()
	return transfer.JobReport{
		JobID:      st.id,
		Phase:      transfer.PhaseDone,
		BytesDone:  p.BytesTotal,
		BytesTotal: p.BytesTotal,
		Result:     &transfer.JobResult{Path: abs, Files: specs},
	}, nil
}

// setPhase records the job's lifecycle phase.
func (j *copyJob) setPhase(phase string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.progress.Phase = phase
	j.progress.RateBps = 0
}

// recoverTree undoes a tree left by an interrupted earlier run: a model's
// files that were already moved into it go back to their index names (so
// their checkpoints still apply), then the tree is removed. A binary's tree
// is simply removed; it is extracted again.
func (j *copyJob) recoverTree(tree string) error {
	exists, err := pathExists(j.root, tree)
	if err != nil {
		return &Error{Code: CodeIOFailed, Err: errors.New("staging tree could not be checked")}
	}
	if !exists {
		return nil
	}
	if j.spec.Package.Kind == pkgfmt.KindModel {
		for _, sf := range j.stagedFiles() {
			moved := path.Join(tree, sf.RelPath)
			if ok, _ := pathExists(j.root, moved); !ok {
				continue
			}
			if ok, _ := pathExists(j.root, sf.Staged); ok {
				continue
			}
			if err := j.root.MkdirAll(path.Dir(sf.Staged), 0o700); err != nil {
				return &Error{Code: CodeIOFailed, Err: errors.New("staging could not be recovered")}
			}
			if err := j.root.Rename(moved, sf.Staged); err != nil {
				return &Error{Code: CodeIOFailed, Err: errors.New("staging could not be recovered")}
			}
		}
	}
	if err := j.root.RemoveAll(tree); err != nil {
		return &Error{Code: CodeIOFailed, Err: errors.New("staging tree could not be removed")}
	}
	return nil
}

// checkStaged confirms every staged data file is a regular file of its
// manifest size. pull already verified each file's SHA-256 against the
// gateway manifest as it completed; this guards the step between pull and
// the tree.
func (j *copyJob) checkStaged() error {
	for i, sf := range j.stagedFiles() {
		fi, err := j.root.Lstat(sf.Staged)
		if err != nil || !fi.Mode().IsRegular() {
			return &Error{Code: CodeIOFailed, Err: errors.New("a staged file is missing")}
		}
		if fi.Size() != j.spec.Package.Files[i].Size {
			return &Error{Code: CodeSizeMismatch, Err: errors.New("a staged file has the wrong size")}
		}
	}
	return nil
}

// assembleTree builds a model's rel_path tree by renaming each index-named
// staged file into tree (inside the root). Checkpoint files stay behind in
// files/ and are removed with the staging directory.
func (j *copyJob) assembleTree(tree string) error {
	if err := j.root.MkdirAll(tree, 0o755); err != nil {
		return &Error{Code: CodeIOFailed, Err: errors.New("staging tree could not be created")}
	}
	for _, sf := range j.stagedFiles() {
		dst := path.Join(tree, sf.RelPath)
		if err := j.root.MkdirAll(path.Dir(dst), 0o755); err != nil {
			return &Error{Code: CodeIOFailed, Err: errors.New("staging tree could not be created")}
		}
		if err := j.root.Rename(sf.Staged, dst); err != nil {
			return &Error{Code: CodeIOFailed, Err: errors.New("a staged file could not be moved into the tree")}
		}
		// Staged data is written 0600; installed files follow the extracted
		// binaries' 0644 so a runtime under another account can read them.
		if err := j.root.Chmod(dst, 0o644); err != nil {
			return &Error{Code: CodeIOFailed, Err: errors.New("an installed file mode could not be set")}
		}
	}
	return nil
}

// extract unpacks a binary's staged archive into tree through an os.Root
// anchored there, requiring exactly the document's listing.
func (in *Installer) extract(ctx context.Context, st *jobState, tree string) error {
	j := st.job
	if err := j.root.RemoveAll(tree); err != nil {
		return &Error{Code: CodeIOFailed, Err: errors.New("staging tree could not be reset")}
	}
	if err := j.root.MkdirAll(tree, 0o755); err != nil {
		return &Error{Code: CodeIOFailed, Err: errors.New("staging tree could not be created")}
	}
	dst, err := j.root.OpenRoot(tree)
	if err != nil {
		return &Error{Code: CodeIOFailed, Err: errors.New("staging tree could not be opened")}
	}
	defer func() { _ = dst.Close() }()
	archive := filepath.Join(st.dir, filepath.FromSlash(j.stagedRel(0)))
	return pkgfmt.Extract(ctx, archive, j.spec.Package.ArchiveFormat, dst, st.entries, pkgfmt.DefaultLimits)
}

// install renames tree onto the final path. Under installMu it re-checks the
// final path is absent (an existing one is never overwritten), creates the
// parent inside the root, renames, and hands the Record to OnInstalled; an
// OnInstalled error renames the tree back into staging (removing a parent it
// created) and fails install.record_failed. It returns the absolute final
// path.
func (in *Installer) install(ctx context.Context, st *jobState, tree string, files []RecordFile) (string, error) {
	j := st.job
	root := j.root
	in.installMu.Lock()
	defer in.installMu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if exists, err := pathExists(root, st.finalRel); err != nil {
		return "", &Error{Code: CodeIOFailed, Err: errors.New("final path could not be checked")}
	} else if exists {
		return "", &Error{Code: CodeTargetExists}
	}
	parent := path.Dir(st.finalRel)
	parentExisted, err := pathExists(root, parent)
	if err != nil {
		return "", &Error{Code: CodeIOFailed, Err: errors.New("final parent could not be checked")}
	}
	dropParent := func() {
		if !parentExisted {
			_ = root.Remove(parent) // only if still empty
		}
	}
	if err := root.MkdirAll(parent, 0o755); err != nil {
		return "", &Error{Code: CodeIOFailed, Err: errors.New("final parent could not be created")}
	}
	// On Unix rename(2) would replace an empty directory created since the
	// check above; on Windows renaming onto an existing directory fails.
	// Under installMu no other worker can create it.
	if err := root.Rename(tree, st.finalRel); err != nil {
		dropParent()
		if exists, _ := pathExists(root, st.finalRel); exists {
			return "", &Error{Code: CodeTargetExists}
		}
		return "", &Error{Code: CodeIOFailed, Err: errors.New("the package could not be moved to its final path")}
	}
	rollback := func() {
		if rerr := root.Rename(st.finalRel, tree); rerr != nil {
			_ = root.RemoveAll(st.finalRel)
		}
		dropParent()
	}
	if in.afterRename != nil {
		in.afterRename()
	}
	// A cancel that arrived during the rename is honoured: the job is then
	// reported gone, so nothing may stay at the final path.
	if err := ctx.Err(); err != nil {
		rollback()
		return "", err
	}
	abs := filepath.Join(st.dir, filepath.FromSlash(st.finalRel))
	if cb := in.opts.OnInstalled; cb != nil {
		digests := make([]pkgfmt.FileDigest, len(j.spec.Package.Files))
		for i, f := range j.spec.Package.Files {
			digests[i] = pkgfmt.FileDigest{RelPath: f.RelPath, SHA256: f.SHA256}
		}
		pkg := j.spec.Package
		rec := Record{
			JobID: st.id, PackageID: pkg.ID, Kind: pkg.Kind, Category: pkg.Category,
			Name: pkg.Name, Version: pkg.Version, Digest: pkgfmt.PackageDigest(digests),
			Path: abs, Files: files, InstalledAt: in.opts.Now(),
		}
		if err := cb(rec); err != nil {
			rollback()
			return "", &Error{Code: CodeRecordFailed, Err: errors.New("the installation could not be recorded")}
		}
	}
	return abs, nil
}
