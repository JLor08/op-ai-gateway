// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"context"
	"errors"
	"io"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/transfer"
	"os"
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
// A binary whose op-package.json names an install script is checked against
// this agent's script settings before anything moves, then runs its script
// at the final path (installScripted).
func (in *Installer) runJob(ctx context.Context, st *jobState) (transfer.JobReport, error) {
	if st.wsl != nil {
		return in.runWSLJob(ctx, st)
	}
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
	files, err := in.buildTree(ctx, st, tree)
	if err != nil {
		return transfer.JobReport{}, err
	}
	desc, err := in.stagedDescriptor(st, tree)
	if err != nil {
		return transfer.JobReport{}, err
	}
	if desc != nil && desc.InstallScript != "" {
		if err := in.checkScriptAllowed(*desc); err != nil {
			return transfer.JobReport{}, err
		}
	}
	if in.reservations != nil && st.resKey != "" {
		in.reservations.Update(st.resKey, 0) // everything is written; the rename needs no space
	}
	j.setPhase(transfer.PhaseInstalling)
	var abs, digest string
	if desc != nil && desc.InstallScript != "" {
		abs, digest, err = in.installScripted(ctx, st, tree, files, *desc)
	} else {
		abs, err = in.install(ctx, st, tree, files, desc)
	}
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
		Result:     &transfer.JobResult{Path: abs, Files: specs, SnapshotDigest: digest},
	}, nil
}

// stagedDescriptor reads a binary's op-package.json from the extracted tree
// (the target trusts its own copy: Extract verified it against the listing's
// SHA-256) and checks it against the archive listing. nil without one.
func (in *Installer) stagedDescriptor(st *jobState, tree string) (*pkgfmt.Descriptor, error) {
	if st.kind != pkgfmt.KindBinary || !listsDescriptor(st.entries) {
		return nil, nil
	}
	f, err := st.job.root.Open(path.Join(tree, pkgfmt.DescriptorName))
	if err != nil {
		return nil, &Error{Code: CodeIOFailed, Err: errors.New("the package descriptor could not be opened")}
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, maxDescriptorRead))
	if err != nil {
		return nil, &Error{Code: CodeIOFailed, Err: errors.New("the package descriptor could not be read")}
	}
	d, err := pkgfmt.ParseDescriptor(raw)
	if err != nil {
		return nil, err
	}
	if err := d.CheckAgainst(st.entries); err != nil {
		return nil, err
	}
	return &d, nil
}

// maxDescriptorRead reads one byte past the descriptor limit, so
// ParseDescriptor sees an oversized file as such.
const maxDescriptorRead = 64<<10 + 1

// listsDescriptor reports whether the archive listing has op-package.json at
// its root (a file).
func listsDescriptor(entries []pkgfmt.Entry) bool {
	for _, e := range entries {
		if e.Path == pkgfmt.DescriptorName && !e.Dir {
			return true
		}
	}
	return false
}

// checkScriptAllowed refuses a scripted package this agent must not run:
// scripts off, another platform, or the agent running as uid 0. It runs after
// extraction and before Begin, so a refusal leaves nothing but staging.
func (in *Installer) checkScriptAllowed(d pkgfmt.Descriptor) error {
	switch {
	case !in.opts.AllowScripts:
		return &Error{Code: CodeScriptsNotAllowed}
	case in.opts.Platform == "" || d.Platform != in.opts.Platform:
		return &Error{Code: CodePlatformMismatch}
	case in.opts.IsRoot():
		return &Error{Code: CodeScriptRootRefused}
	case in.opts.Ledger == nil:
		return &Error{Code: CodeLedgerUnavailable, Err: errors.New("a scripted install needs the install ledger")}
	}
	return nil
}

// buildTree fills tree with the verified staged package -- a binary's
// archive extracted (phase extracting), a model's files assembled -- and
// returns the files the install records.
func (in *Installer) buildTree(ctx context.Context, st *jobState, tree string) ([]RecordFile, error) {
	j := st.job
	var files []RecordFile
	if st.kind == pkgfmt.KindBinary {
		j.setPhase(transfer.PhaseExtracting)
		if err := in.extract(ctx, st, tree); err != nil {
			return nil, err
		}
		return recordFiles(st.entries, in.goos), nil
	}
	if err := j.assembleTree(tree); err != nil {
		return nil, err
	}
	for _, f := range j.spec.Package.Files {
		files = append(files, RecordFile{RelPath: f.RelPath, Size: f.Size, SHA256: f.SHA256})
	}
	return files, nil
}

// recordFiles turns a binary's archive listing into the files its install
// record lists. A file is executable when the archive says so (a Unix mode
// with the owner execute bit) and, on a Windows host, also when its name ends
// in ".exe" (pkgfmt.HasExeSuffix): Windows runs a file by its name, not by a
// mode bit, and a ZIP made on Windows (7-Zip, Compress-Archive, tar.exe -a)
// carries no Unix mode at all. The listing itself, the host-independent
// archive verdict that the gateway stores and Extract requires bit for bit,
// is left as it is. A DLL needs no flag: it is verified as a listed file of
// the package.
func recordFiles(entries []pkgfmt.Entry, goos string) []RecordFile {
	var files []RecordFile
	for _, e := range entries {
		if e.Dir {
			continue
		}
		exec := e.Executable || (goos == "windows" && pkgfmt.HasExeSuffix(e.Path))
		files = append(files, RecordFile{RelPath: e.Path, Size: e.Size, SHA256: e.SHA256, Executable: exec})
	}
	return files
}

// setPhase records the job's lifecycle phase.
func (j *copyJob) setPhase(phase string) {
	j.mu.Lock()
	j.progress.Phase = phase
	j.progress.RateBps = 0
	j.mu.Unlock()
	if j.in != nil && j.in.onPhase != nil {
		j.in.onPhase(j.spec.JobID, phase)
	}
}

// pastPull reports whether the job's pull is over (verifying or a later
// phase): it dials the source no more.
func (j *copyJob) pastPull() bool {
	switch j.Report().Phase {
	case transfer.PhaseVerifying, transfer.PhaseExtracting, transfer.PhaseInstalling, transfer.PhaseScripting:
		return true
	}
	return false
}

// startScriptLog gives the job its script log (reported from now on).
func (j *copyJob) startScriptLog() *TailBuffer {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.log = &TailBuffer{}
	return j.log
}

// scriptLog is the job's script log tail, "" for a job without a script.
func (j *copyJob) scriptLog() string {
	j.mu.Lock()
	log := j.log
	j.mu.Unlock()
	if log == nil {
		return ""
	}
	return log.String()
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
		if err := j.restoreMovedFiles(tree); err != nil {
			return err
		}
	}
	if err := j.root.RemoveAll(tree); err != nil {
		return &Error{Code: CodeIOFailed, Err: errors.New("staging tree could not be removed")}
	}
	return nil
}

// restoreMovedFiles moves a model's files that an interrupted run already
// moved into tree back to their index names, unless the staged name exists
// again.
func (j *copyJob) restoreMovedFiles(tree string) error {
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
	return AssembleStaged(j.root, tree, j.stagedFiles())
}

// AssembleStaged builds a model's rel_path tree at tree inside root by
// renaming each staged file (StagedFile.Staged, inside root) to
// tree/RelPath, mode 0644 (the native installer's and the WSL helper's
// assemble). The caller validated every path.
func AssembleStaged(root *os.Root, tree string, files []StagedFile) error {
	if err := root.MkdirAll(tree, 0o755); err != nil {
		return &Error{Code: CodeIOFailed, Err: errors.New("staging tree could not be created")}
	}
	for _, sf := range files {
		dst := path.Join(tree, sf.RelPath)
		if err := root.MkdirAll(path.Dir(dst), 0o755); err != nil {
			return &Error{Code: CodeIOFailed, Err: errors.New("staging tree could not be created")}
		}
		if err := root.Rename(sf.Staged, dst); err != nil {
			return &Error{Code: CodeIOFailed, Err: errors.New("a staged file could not be moved into the tree")}
		}
		// Staged data is written 0600; installed files follow the extracted
		// binaries' 0644 so a runtime under another account can read them.
		if err := root.Chmod(dst, 0o644); err != nil {
			return &Error{Code: CodeIOFailed, Err: errors.New("an installed file mode could not be set")}
		}
	}
	return nil
}

// extract unpacks a binary's staged archive into tree through an os.Root
// anchored there, requiring exactly the document's listing.
func (in *Installer) extract(ctx context.Context, st *jobState, tree string) error {
	j := st.job
	archive := filepath.Join(st.dir, filepath.FromSlash(j.stagedRel(0)))
	return ExtractInto(ctx, j.root, tree, archive, j.spec.Package.ArchiveFormat, st.entries, pkgfmt.DefaultLimits)
}

// ExtractInto resets tree inside root (removed, then created 0755) and
// extracts the archive at archivePath into it through an os.Root anchored
// there, requiring exactly want (pkgfmt.Extract): the native installer's and
// the WSL helper's extract. pkgfmt's refusals come back as
// *pkgfmt.ArchiveError, a failed reset as copy.io_failed.
func ExtractInto(ctx context.Context, root *os.Root, tree, archivePath, format string, want []pkgfmt.Entry, lim pkgfmt.Limits) error {
	if err := root.RemoveAll(tree); err != nil {
		return &Error{Code: CodeIOFailed, Err: errors.New("staging tree could not be reset")}
	}
	if err := root.MkdirAll(tree, 0o755); err != nil {
		return &Error{Code: CodeIOFailed, Err: errors.New("staging tree could not be created")}
	}
	dst, err := root.OpenRoot(tree)
	if err != nil {
		return &Error{Code: CodeIOFailed, Err: errors.New("staging tree could not be opened")}
	}
	defer func() { _ = dst.Close() }()
	return pkgfmt.Extract(ctx, archivePath, format, dst, want, lim)
}

// SealAndSnapshot is step 3 of installScripted for the tree at abs (the
// native installer's and the WSL helper's seal-snapshot): Seal, then
// TakeSnapshot (sealing changes ctime, so a snapshot taken before it would
// leave every cached hash stale), then every entry point must be an
// executable regular file of the snapshot. Each file hashed is stored in
// cache (nil: none). Failures carry their code: install.snapshot_too_large,
// install.script_failed for a special file or a replaced package directory,
// install.entrypoint_missing, copy.io_failed otherwise (also for an abs that
// is not a clean absolute path).
func SealAndSnapshot(abs string, entrypoints []string, cache *StatCache) ([]SnapshotEntry, error) {
	if !filepath.IsAbs(abs) || filepath.Clean(abs) != abs {
		return nil, errBadPackagePath
	}
	if err := Seal(abs); err != nil {
		return nil, &Error{Code: CodeIOFailed, Err: errors.New("the installed package could not be sealed")}
	}
	entries, err := takeSnapshot(context.Background(), abs, cache.at(abs))
	switch {
	case errors.Is(err, ErrSnapshotTooLarge):
		return nil, &Error{Code: CodeSnapshotTooLarge}
	case errors.Is(err, ErrInstalledUnexpectedFile):
		// A special file, or the package directory replaced by something
		// else: the script left a tree that cannot be installed.
		return nil, &Error{Code: CodeScriptFailed, Err: errors.New("the script left an unsupported file in the package")}
	case err != nil:
		return nil, &Error{Code: CodeIOFailed, Err: errors.New("the installed package could not be snapshotted")}
	}
	for _, ep := range entrypoints {
		if _, ok := snapshotEntryPoint(entries, ep); !ok {
			return nil, &Error{Code: CodeEntrypointMissing}
		}
	}
	return entries, nil
}

// install renames the tree of a package without an install script onto the
// final path. Under installMu it re-checks the final path is absent (an
// existing one is never overwritten), records the install as pending in the
// ledger (Begin, with the descriptor when the package has one), creates the
// parent inside the root, renames (moveLocked), and commits the record
// (Commit). A failed Begin
// or Commit fails install.record_failed; a failed rename aborts the pending
// record; a cancel or failed Commit after the rename rolls the tree back into
// staging (removing a parent it created). It returns the absolute final path.
//
// Crash safety: a crash between the rename and Commit leaves a pending record
// whose tree is at the final path; the next OpenLedger verifies and commits
// it, and admit then reports the job done (committedResult) instead of
// install.target_exists. The ledger is called under installMu only (never
// under mu); Begin and Commit validate and write the ledger file but hash
// nothing. A scripted package goes through installScripted instead.
func (in *Installer) install(ctx context.Context, st *jobState, tree string, files []RecordFile, desc *pkgfmt.Descriptor) (string, error) {
	in.installMu.Lock()
	defer in.installMu.Unlock()
	m, abs, err := in.moveLocked(ctx, st, tree, files, desc, "")
	if err != nil {
		return "", err
	}
	// A cancel that arrived during the rename is honoured: the job is then
	// reported gone, so nothing may stay at the final path.
	if err := ctx.Err(); err != nil {
		m.rollback()
		return "", err
	}
	if err := m.commit(); err != nil {
		m.rollback()
		return "", &Error{Code: CodeRecordFailed, Err: errors.New("the installation could not be recorded")}
	}
	return abs, nil
}

// moveLocked is the rename both install paths share, called under installMu:
// it re-checks the final path is absent (an existing one is never
// overwritten), records the install as pending (Begin, with the descriptor
// and pending phase), creates the parent inside the root and renames tree
// onto the final path. A failed rename aborts the pending record. It returns
// the move (for rollback or commit) and the absolute final path.
func (in *Installer) moveLocked(ctx context.Context, st *jobState, tree string, files []RecordFile, desc *pkgfmt.Descriptor, phase string) (*finalMove, string, error) {
	root := st.job.root
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if exists, err := pathExists(root, st.finalRel); err != nil {
		return nil, "", &Error{Code: CodeIOFailed, Err: errors.New("final path could not be checked")}
	} else if exists {
		return nil, "", &Error{Code: CodeTargetExists}
	}
	abs := filepath.Join(st.dir, filepath.FromSlash(st.finalRel))
	m := &finalMove{root: root, led: in.opts.Ledger, jobID: st.id, tree: tree, finalRel: st.finalRel, parent: path.Dir(st.finalRel)}
	if err := in.beginRecord(st, abs, files, desc, phase); err != nil {
		return nil, "", err
	}
	var err error
	m.parentExisted, err = pathExists(root, m.parent)
	if err != nil {
		m.abort()
		return nil, "", &Error{Code: CodeIOFailed, Err: errors.New("final parent could not be checked")}
	}
	if err := root.MkdirAll(m.parent, 0o755); err != nil {
		m.abort()
		return nil, "", &Error{Code: CodeIOFailed, Err: errors.New("final parent could not be created")}
	}
	// On Unix rename(2) would replace an empty directory created since the
	// check above; on Windows renaming onto an existing directory fails.
	// Under installMu no other worker (and no delete) can create it.
	if err := root.Rename(tree, st.finalRel); err != nil {
		m.abort()
		m.dropParent()
		if exists, _ := pathExists(root, st.finalRel); exists {
			return nil, "", &Error{Code: CodeTargetExists}
		}
		return nil, "", &Error{Code: CodeIOFailed, Err: errors.New("the package could not be moved to its final path")}
	}
	if in.afterRename != nil {
		in.afterRename()
	}
	return m, abs, nil
}

// installScripted installs a binary whose descriptor names an install script
// (checkScriptAllowed passed). The script must run at the final path (a venv
// bakes absolute paths into what it creates), so the order is:
//
//  1. Begin with Phase PhaseScripting and the descriptor, then rename the
//     tree onto the final path (moveLocked, under installMu);
//  2. report phase scripting and run the script there (RunScript), without
//     installMu: it may run for hours;
//  3. Seal the tree, then take its snapshot (sealing changes ctime, so a
//     snapshot taken before it would leave every cached hash stale) and
//     require every entry point to be an executable regular file of it;
//  4. SetSnapshot, then Commit (under installMu).
//
// Any failure, a timeout or a cancel from step 2 on removes the tree at the
// final path and aborts the pending record (discardScripted). A crash in
// steps 2 to 4 leaves the pending scripting record: the next OpenLedger
// removes the tree and the job reports install.script_interrupted. It
// returns the absolute final path and the snapshot digest.
func (in *Installer) installScripted(ctx context.Context, st *jobState, tree string, files []RecordFile, desc pkgfmt.Descriptor) (abs, digest string, err error) {
	in.installMu.Lock()
	m, abs, err := in.moveLocked(ctx, st, tree, files, &desc, PhaseScripting)
	in.installMu.Unlock()
	if err != nil {
		return "", "", err
	}
	log := st.job.startScriptLog()
	st.job.setPhase(transfer.PhaseScripting)
	digest, err = in.scriptAndSnapshot(ctx, st, abs, desc, log)
	if err != nil {
		in.discardScripted(m, abs)
		return "", "", err
	}
	return abs, digest, nil
}

// mirrorEnv is Options.MirrorEnv's current list for target ("native" or
// "wsl:<distro>"), nil without one.
func (in *Installer) mirrorEnv(target string) []string {
	if in.opts.MirrorEnv == nil {
		return nil
	}
	return in.opts.MirrorEnv(target)
}

// scriptAndSnapshot runs steps 2 to 4 of installScripted and returns the
// snapshot digest.
func (in *Installer) scriptAndSnapshot(ctx context.Context, st *jobState, abs string, desc pkgfmt.Descriptor, log *TailBuffer) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	pkg := st.job.spec.Package
	err := RunScript(ctx, ScriptRun{
		Dir:     abs,
		Script:  "./" + desc.InstallScript, // never read as an option of sh
		Env:     ScriptEnv(abs, pkg.Name, pkg.Version, desc.Platform, in.mirrorEnv("native")),
		Timeout: in.opts.ScriptTimeout,
		Log:     log,
	})
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	entries, err := SealAndSnapshot(abs, desc.Entrypoints, nil)
	if err != nil {
		return "", err
	}
	led := in.opts.Ledger
	if err := led.SetSnapshot(st.id, entries); err != nil {
		return "", &Error{Code: CodeRecordFailed, Err: errors.New("the installation could not be recorded")}
	}
	in.installMu.Lock()
	defer in.installMu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := led.Commit(st.id); err != nil {
		return "", &Error{Code: CodeRecordFailed, Err: errors.New("the installation could not be recorded")}
	}
	return SnapshotDigest(entries), nil
}

// discardScripted undoes a scripted install that did not commit: the tree at
// the final path is unsealed and removed, then the pending record aborted
// and a parent the install created removed. When the tree cannot be removed
// entirely, the pending scripting record stays, so the next OpenLedger
// removes what is left.
func (in *Installer) discardScripted(m *finalMove, abs string) {
	in.installMu.Lock()
	defer in.installMu.Unlock()
	_ = Unseal(abs) // best effort; a never-sealed tree needs nothing
	_ = m.root.RemoveAll(m.finalRel)
	if left, err := pathExists(m.root, m.finalRel); left || err != nil {
		return
	}
	m.abort()
	m.dropParent()
}

// beginRecord records the install at abs as pending in the ledger (Begin),
// with the package's descriptor (nil: none) and pending phase ("" or
// PhaseScripting); without a ledger it does nothing.
func (in *Installer) beginRecord(st *jobState, abs string, files []RecordFile, desc *pkgfmt.Descriptor, phase string) error {
	led := in.opts.Ledger
	if led == nil {
		return nil
	}
	j := st.job
	digests := make([]pkgfmt.FileDigest, len(j.spec.Package.Files))
	for i, f := range j.spec.Package.Files {
		digests[i] = pkgfmt.FileDigest{RelPath: f.RelPath, SHA256: f.SHA256}
	}
	pkg := j.spec.Package
	rec := Record{
		JobID: st.id, PackageID: pkg.ID, Kind: pkg.Kind, Category: pkg.Category,
		Name: pkg.Name, Version: pkg.Version, Digest: pkgfmt.PackageDigest(digests),
		Path: abs, Files: files, InstalledAt: in.opts.Now(),
		Descriptor: desc, Phase: phase,
	}
	if st.wsl != nil {
		rec.Target = wslTargetName(st.wsl)
	}
	if err := led.Begin(rec); err != nil {
		return &Error{Code: CodeRecordFailed, Err: errors.New("the installation could not be recorded")}
	}
	return nil
}

// finalMove is install's rename of a job's tree onto its final path: what
// abort, dropParent, rollback and commit act on.
type finalMove struct {
	root          *os.Root
	led           PackageLedger // nil: no ledger
	jobID         string
	tree          string
	finalRel      string
	parent        string
	parentExisted bool
}

// abort drops the pending ledger record.
func (m *finalMove) abort() {
	if m.led != nil {
		_ = m.led.Abort(m.jobID)
	}
}

// dropParent removes the final path's parent when install created it (only
// if still empty).
func (m *finalMove) dropParent() {
	if !m.parentExisted {
		_ = m.root.Remove(m.parent) // only if still empty
	}
}

// rollback moves the tree back into staging and aborts the pending
// record. If the rename back fails (Windows: a file of the tree is held
// open) the tree is removed instead; whatever of it the removal could not
// delete keeps its pending record, so the next OpenLedger reconciles it:
// a complete, verified tree is committed (visible and deletable),
// anything else is dropped and left untouched.
func (m *finalMove) rollback() {
	if rerr := m.root.Rename(m.finalRel, m.tree); rerr != nil {
		_ = m.root.RemoveAll(m.finalRel)
		if left, cerr := pathExists(m.root, m.finalRel); left || cerr != nil {
			return // keep the pending record and the parent
		}
	}
	m.abort()
	m.dropParent()
}

// commit commits the pending ledger record; without a ledger it does
// nothing.
func (m *finalMove) commit() error {
	if m.led == nil {
		return nil
	}
	return m.led.Commit(m.jobID)
}
