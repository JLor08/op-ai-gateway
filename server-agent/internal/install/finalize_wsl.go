// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"op-ai-server-agent/internal/diskspace"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/transfer"
	"op-ai-server-agent/internal/wslentry"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A copy job whose Target is "wsl:<distro>" installs into that distro's
// install_wsl_roots entry through the install helper (WSLTarget.Call). The
// pull, its verification against the gateway manifest, its resume and its
// space reservation stay native (plan ruling 4: the kind's native install
// dir stages it); the verified bytes are then streamed into the distro, and
// the record lands in this agent's own ledger with Target "wsl:<distro>" and
// a Linux path. The order mirrors the native one step for step:
//
//   - before the pull: version (when the distro was stopped at admission:
//     this boots it, spec 5.4), the reconcile of the distro's pending
//     records (ReconcileWSLPending), statfs and the WSL space reservation;
//   - after the verified pull: the descriptor (read from the verified
//     archive) and the script checks, then extract (a binary) or model-put
//     per file and assemble (a model) into <root>/.staging/<job>/tree;
//   - Begin, then rename onto the final path; a scripted package then runs
//     run-script, seal-snapshot, SetSnapshot and Commit, a plain one
//     commits at once.
//
// Every failure from the rename on removes what reached the final path
// through the helper (remove mode "tree" for a scripted install, the archive
// file list for a plain one) and aborts the pending record; a removal that
// fails keeps the record pending for the next reconcile.

// CodeWSLTargetUnknown: a copy job names a WSL target this agent has no
// install_wsl_roots entry for.
const CodeWSLTargetUnknown = "install.wsl_target_unknown"

// Helper-only error codes: the install helper answers them
// (internal/installhelper uses these constants), and a WSL job reports them
// with their fixed messages (MessageFor).
const (
	CodeHelperBadPath     = "helper.bad_path"
	CodeHelperBadArgs     = "helper.bad_args"
	CodeHelperRootRefused = "helper.root_refused"
	CodeHelperProtocol    = "helper.protocol"
	CodeHelperRootMissing = "helper.root_missing"
	CodeHelperCancelled   = "helper.cancelled"
)

const (
	// wslBootTimeout bounds the version call of a job whose distro was
	// stopped at admission: it starts the WSL VM.
	wslBootTimeout = time.Minute
	// wslStepTimeout bounds the short helper steps of a job (rename,
	// assemble).
	wslStepTimeout = 2 * time.Minute
	// wslCleanupTimeout bounds each removal after a failure or a cancel
	// (the job's own context may be over by then).
	wslCleanupTimeout = 2 * time.Minute
)

// copyTarget resolves a copy job's target: "" or "native" is this host
// (key "", t nil); "wsl:<distro>" is the configured WSL target of that
// distro (its Options.WSLTargets key; the distro name compares
// case-insensitively, as wsl.exe does). An unknown distro is
// install.wsl_target_unknown, any other value copy.invalid_job.
func (in *Installer) copyTarget(target string) (key string, t *WSLTarget, err error) {
	switch {
	case target == "" || target == "native":
		return "", nil, nil
	case !strings.HasPrefix(target, wslTargetPrefix) || target == wslTargetPrefix:
		return "", nil, &Error{Code: CodeInvalidJob, Err: errors.New("unknown copy target")}
	}
	distro := strings.TrimPrefix(target, wslTargetPrefix)
	if t := in.opts.WSLTargets[distro]; t != nil {
		return distro, t, nil
	}
	for _, k := range in.wslDistros() {
		if strings.EqualFold(k, distro) {
			return k, in.opts.WSLTargets[k], nil
		}
	}
	return "", nil, &Error{Code: CodeWSLTargetUnknown, Err: errors.New("no install_wsl_roots entry for the distro")}
}

// wslTarget returns the WSL target configured under key distro (exact, then
// case-insensitive) and its key.
func (in *Installer) wslTarget(distro string) (string, *WSLTarget) {
	key, t, err := in.copyTarget(wslTargetPrefix + distro)
	if err != nil || t == nil {
		return "", nil
	}
	return key, t
}

// wslTargetName is a WSL record's Target.
func wslTargetName(t *WSLTarget) string { return wslTargetPrefix + t.Distro }

// admitWSL is admit for a job into the WSL target t (key: its
// Options.WSLTargets key). It runs under applyMu and so calls nothing into
// the distro: only the target's cached state is checked (helper ok, or
// stopped while its last running check was ok; the job's own goroutine then
// starts the distro), the record's place is computed, and the native
// staging reservation is taken for the pulled bytes alone (the extraction
// happens in the distro). The space in the distro is reserved by the job
// (prepareWSL).
func (in *Installer) admitWSL(st *jobState, j *copyJob, spec transfer.CopyJob, key string, t *WSLTarget) *jobState {
	finish := func(r transfer.JobReport) *jobState { return in.finishAdmit(st, r) }
	fail := func(err error) *jobState { return finish(failedReport(st.id, err)) }
	row := t.Target()
	switch {
	case row.Helper == string(HelperOK):
	case row.Helper == string(HelperStopped) && row.LastStatus == string(HelperOK):
		st.wslBoot = true
	default:
		return fail(&Error{Code: CodeWSLHelperUnavailable, Err: errors.New("the WSL target's helper is not ok")})
	}
	if in.opts.Ledger == nil {
		return fail(&Error{Code: CodeLedgerUnavailable, Err: errors.New("a WSL install needs the install ledger")})
	}
	root, rel, err := in.finalPath(t, spec.Package.Kind, spec.Package.Category, spec.Package.Name, spec.Package.Version)
	if err != nil {
		return fail(err)
	}
	abs := path.Join(root, rel)
	if spec.Package.Kind == pkgfmt.KindBinary {
		entries, unpacked, err := parseEntries(spec)
		if err != nil {
			return fail(err)
		}
		st.entries, st.unpacked = entries, unpacked
	}
	if in.opts.Ledger.ReconciledAtOpen()[spec.JobID] == ReconcileInterrupted {
		return fail(&Error{Code: CodeScriptInterrupted})
	}
	if r, ok := in.committedResult(spec, abs, wslTargetName(t)); ok {
		return finish(r)
	}
	dir := in.opts.installDirOf(spec.Package.Kind)
	if err := in.reserveCopy(st, j, spec, dir, 0); err != nil {
		return fail(err)
	}
	st.job, st.dir, st.finalRel = j, dir, rel
	st.wsl, st.wslKey, st.wslAbs, st.wslPlatform = t, key, abs, row.Platform
	return st
}

// installDirOf is the native install dir of kind ("" for an unknown kind):
// the staging dir of every job of that kind, native or WSL.
func (o Options) installDirOf(kind string) string {
	switch kind {
	case pkgfmt.KindBinary:
		return o.BinariesDir
	case pkgfmt.KindModel:
		return o.ModelsDir
	}
	return ""
}

// wslLock is the lock of the WSL target key: it serialises the reconcile of
// the distro's pending records and every job's Begin..rename..Commit (and
// rollback) there, so a reconcile never acts on a record a job is settling.
func (in *Installer) wslLock(key string) *sync.Mutex { return in.wslLocks[key] }

// setWSLLive marks a job's pending WSL record as held by this installer
// (true from before its Begin until it committed, aborted or was given up
// to the reconcile): ReconcileWSLPending leaves held records alone.
func (in *Installer) setWSLLive(jobID string, live bool) {
	in.wslMu.Lock()
	defer in.wslMu.Unlock()
	if live {
		in.wslLive[jobID] = struct{}{}
	} else {
		delete(in.wslLive, jobID)
	}
}

func (in *Installer) wslIsLive(jobID string) bool {
	in.wslMu.Lock()
	defer in.wslMu.Unlock()
	_, ok := in.wslLive[jobID]
	return ok
}

// wslFree is the free-space lookup of the WSL reservations: dir is
// "wsl:<key>"; the helper's statfs of the target's root. It is called only
// by a job's own goroutine (prepareWSL), never under applyMu.
func (in *Installer) wslFree(dir string) (uint64, error) {
	t := in.opts.WSLTargets[strings.TrimPrefix(dir, wslTargetPrefix)]
	if t == nil {
		return 0, errors.New("unknown WSL target")
	}
	ctx, cancel := context.WithTimeout(context.Background(), wslStatusCallTimeout)
	defer cancel()
	var space helperStatfs
	if err := t.Call(ctx, "statfs", nil, nil, nil, &space); err != nil {
		return 0, err
	}
	return space.Free, nil
}

// prepareWSL is what a WSL job does before its pull: version when the
// distro was stopped at admission (it boots the distro; the exact protocol
// is required, install.wsl_helper_unavailable otherwise), the reconcile of
// the distro's pending records, then the space reservation in the distro
// (statfs, padded like the native one: install.space_unknown,
// install.no_space). A job whose own record the reconcile settled ends
// here: install.script_interrupted, or done with the committed record. It
// returns the target platform the script checks use.
func (in *Installer) prepareWSL(ctx context.Context, st *jobState) (platform string, done *transfer.JobReport, err error) {
	t := st.wsl
	platform = st.wslPlatform
	if st.wslBoot {
		var ver helperVersion
		bctx, cancel := context.WithTimeout(ctx, wslBootTimeout)
		err := t.call(bctx, "version", false, nil, nil, &ver)
		cancel()
		if cerr := ctx.Err(); cerr != nil {
			return "", nil, cerr
		}
		if err != nil || ver.Protocol != HelperProtocol {
			return "", nil, &Error{Code: CodeWSLHelperUnavailable, Err: errors.New("the WSL install helper did not answer the exact protocol")}
		}
		platform = ver.Platform
	}
	if err := in.ReconcileWSLPending(ctx, st.wslKey); err != nil {
		return "", nil, err
	}
	spec := st.job.spec
	if in.opts.Ledger.ReconciledAtOpen()[st.id] == ReconcileInterrupted {
		return "", nil, &Error{Code: CodeScriptInterrupted}
	}
	if r, ok := in.committedResult(spec, st.wslAbs, wslTargetName(t)); ok {
		return "", &r, nil
	}
	var total int64
	for _, f := range spec.Package.Files {
		total += f.Size
	}
	// A binary's archive is written into the distro's staging, then
	// extracted there; a model's files are put and assembled.
	need := total + st.unpacked
	key := "wsl:" + st.id + ":" + strconv.FormatUint(st.seq, 10)
	if err := in.wslRes.Reserve(key, wslTargetPrefix+st.wslKey, need); err != nil {
		return "", nil, spaceError(err)
	}
	in.wslRes.Update(key, padded(need))
	st.wslResKey = key
	return platform, nil, nil
}

// runWSLJob is runJob for a job into a WSL target (st.wsl).
func (in *Installer) runWSLJob(ctx context.Context, st *jobState) (transfer.JobReport, error) {
	j := st.job
	platform, done, err := in.prepareWSL(ctx, st)
	if err != nil {
		return transfer.JobReport{}, err
	}
	if done != nil {
		return *done, nil
	}
	defer in.removeWSLStaging(st)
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
	if in.reservations != nil && st.resKey != "" {
		in.reservations.Update(st.resKey, 0) // pulled: native staging grows no more
	}
	files, desc, err := in.buildWSLTree(ctx, st, platform)
	if err != nil {
		return transfer.JobReport{}, err
	}
	in.wslRes.Update(st.wslResKey, 0) // the tree is written; the rename needs no space
	j.setPhase(transfer.PhaseInstalling)
	var digest string
	if desc != nil && desc.InstallScript != "" {
		digest, err = in.installWSLScripted(ctx, st, files, *desc)
	} else {
		err = in.installWSL(ctx, st, files, desc)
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
		Result:     &transfer.JobResult{Path: st.wslAbs, Files: specs, SnapshotDigest: digest},
	}, nil
}

// buildWSLTree fills <root>/.staging/<job>/tree in the distro from the
// verified native staging and returns the files the install records and the
// descriptor. A binary's descriptor is read from the verified archive and
// checked (with the script rules, checkWSLScriptAllowed) before anything is
// written into the distro; its record files are the archive listing's,
// executable as the archive says (a Linux target: no .exe rule).
func (in *Installer) buildWSLTree(ctx context.Context, st *jobState, platform string) ([]RecordFile, *pkgfmt.Descriptor, error) {
	j := st.job
	if st.kind != pkgfmt.KindBinary {
		if err := in.putWSLModel(ctx, st); err != nil {
			return nil, nil, err
		}
		files := make([]RecordFile, 0, len(j.spec.Package.Files))
		for _, f := range j.spec.Package.Files {
			files = append(files, RecordFile{RelPath: f.RelPath, Size: f.Size, SHA256: f.SHA256})
		}
		return files, nil, nil
	}
	desc, err := in.wslDescriptor(st)
	if err != nil {
		return nil, nil, err
	}
	if desc != nil && desc.InstallScript != "" {
		if err := in.checkWSLScriptAllowed(st.wsl, *desc, platform); err != nil {
			return nil, nil, err
		}
	}
	j.setPhase(transfer.PhaseExtracting)
	f, err := j.root.Open(j.stagedRel(0))
	if err != nil {
		return nil, nil, &Error{Code: CodeIOFailed, Err: errors.New("the staged archive could not be opened")}
	}
	defer func() { _ = f.Close() }()
	hdr := wslExtractHeader{Format: j.spec.Package.ArchiveFormat, Entries: st.entries}
	if err := st.wsl.Call(ctx, "extract", []string{"--job", st.id}, hdr, f, nil); err != nil {
		return nil, nil, err
	}
	return recordFiles(st.entries, "linux"), desc, nil
}

// wslExtractHeader is the helper's extract header.
type wslExtractHeader struct {
	Format  string         `json:"format"`
	Entries []pkgfmt.Entry `json:"entries"`
}

// wslAssembleHeader is the helper's assemble header.
type wslAssembleHeader struct {
	Files []wslAssembleFile `json:"files"`
}

type wslAssembleFile struct {
	Index   int    `json:"index"`
	RelPath string `json:"rel_path"`
}

// putWSLModel streams every verified staged model file into the distro's
// staging (model-put: the helper hashes it again while writing), then
// assembles the rel_path tree there.
func (in *Installer) putWSLModel(ctx context.Context, st *jobState) error {
	j := st.job
	asm := wslAssembleHeader{Files: make([]wslAssembleFile, len(j.spec.Package.Files))}
	for i, spec := range j.spec.Package.Files {
		if err := in.putWSLFile(ctx, st, i, spec); err != nil {
			return err
		}
		asm.Files[i] = wslAssembleFile{Index: i, RelPath: spec.RelPath}
	}
	actx, cancel := context.WithTimeout(ctx, wslStepTimeout)
	defer cancel()
	return st.wsl.Call(actx, "assemble", []string{"--job", st.id}, asm, nil, nil)
}

func (in *Installer) putWSLFile(ctx context.Context, st *jobState, i int, spec transfer.FileSpec) error {
	f, err := st.job.root.Open(st.job.stagedRel(i))
	if err != nil {
		return &Error{Code: CodeIOFailed, Err: errors.New("a staged file could not be opened")}
	}
	defer func() { _ = f.Close() }()
	args := []string{"--job", st.id, "--index", strconv.Itoa(i), "--size", strconv.FormatInt(spec.Size, 10), "--sha256", spec.SHA256}
	return st.wsl.Call(ctx, "model-put", args, struct{}{}, f, nil)
}

// wslDescriptor is stagedDescriptor for a WSL job: the target reads its own
// copy from the verified archive (pull checked its SHA-256 against the
// gateway manifest), which the helper then extracts against the same
// listing. The descriptor file must be the listing's (same SHA-256), and the
// descriptor is checked against the listing. nil without one.
func (in *Installer) wslDescriptor(st *jobState) (*pkgfmt.Descriptor, error) {
	if !listsDescriptor(st.entries) {
		return nil, nil
	}
	j := st.job
	f, err := j.root.Open(j.stagedRel(0))
	if err != nil {
		return nil, &Error{Code: CodeIOFailed, Err: errors.New("the staged archive could not be opened")}
	}
	defer func() { _ = f.Close() }()
	l, err := pkgfmt.InspectFile(f, j.spec.Package.ArchiveFormat, pkgfmt.DefaultLimits)
	if err != nil {
		return nil, err
	}
	if l.Descriptor == nil || entrySHA(l.Entries, pkgfmt.DescriptorName) != entrySHA(st.entries, pkgfmt.DescriptorName) {
		return nil, &pkgfmt.ArchiveError{Code: pkgfmt.CodeListingMismatch, Entry: pkgfmt.DescriptorName}
	}
	d := *l.Descriptor
	if err := d.CheckAgainst(st.entries); err != nil {
		return nil, err
	}
	return &d, nil
}

// entrySHA is the SHA-256 of the file entry p of entries ("" if none).
func entrySHA(entries []pkgfmt.Entry, p string) string {
	for _, e := range entries {
		if e.Path == p && !e.Dir {
			return e.SHA256
		}
	}
	return ""
}

// checkWSLScriptAllowed is checkScriptAllowed for a WSL target: scripts need
// install_allow_scripts (Options.WSLAllowScripts), the descriptor's platform
// must be the target's (the helper's version answer, else the cached row),
// and the script runs as runtime_wsl_user, which must not be root
// (wslentry.UserRefused; the agent's own uid does not matter there).
func (in *Installer) checkWSLScriptAllowed(t *WSLTarget, d pkgfmt.Descriptor, platform string) error {
	switch {
	case !in.opts.WSLAllowScripts:
		return &Error{Code: CodeScriptsNotAllowed}
	case platform == "" || d.Platform != platform:
		return &Error{Code: CodePlatformMismatch}
	case wslentry.UserRefused(t.User):
		return &Error{Code: CodeScriptRootRefused}
	}
	return nil
}

// wslPackageHeader is the helper's verify and remove header.
type wslPackageHeader struct {
	Mode    string `json:"mode"`
	Entries any    `json:"entries,omitempty"`
}

// wslArchiveFile is one file of a script-less package on the wire.
type wslArchiveFile struct {
	RelPath    string `json:"rel_path"`
	Size       int64  `json:"size"`
	SHA256     string `json:"sha256"`
	Executable bool   `json:"executable,omitempty"`
}

func wslArchiveFiles(files []RecordFile) []wslArchiveFile {
	out := make([]wslArchiveFile, len(files))
	for i, f := range files {
		out[i] = wslArchiveFile(f)
	}
	return out
}

// wslTreeHeader is remove mode "tree": the whole tree of a scripted install
// that never committed.
var wslTreeHeader = wslPackageHeader{Mode: "tree"}

// wslRename renames the job's staged tree onto its final path through the
// helper. definite reports that the helper answered (an answer means the
// command ran to its end: a failure answer never renamed); without one
// (wsl.exe failed, a cancel) the tree may or may not be at the final path.
func (in *Installer) wslRename(ctx context.Context, st *jobState) (definite bool, err error) {
	rctx, cancel := context.WithTimeout(ctx, wslStepTimeout)
	defer cancel()
	err = st.wsl.Call(rctx, "rename", []string{"--job", st.id, "--rel", st.finalRel}, nil, nil, nil)
	var he *HelperError
	return err == nil || errors.As(err, &he), err
}

// installWSL installs a package without an install script into the distro:
// under the target's lock it records the install as pending (Begin, with
// the WSL target), renames the tree onto the final path and commits. A
// failed rename that the helper answered aborts the record; one without an
// answer, a cancel after the rename and a failed Commit roll the tree back
// (rollbackWSL).
func (in *Installer) installWSL(ctx context.Context, st *jobState, files []RecordFile, desc *pkgfmt.Descriptor) error {
	lk := in.wslLock(st.wslKey)
	lk.Lock()
	defer lk.Unlock()
	in.setWSLLive(st.id, true)
	defer in.setWSLLive(st.id, false)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := in.beginRecord(st, st.wslAbs, files, desc, ""); err != nil {
		return err
	}
	led := in.opts.Ledger
	if definite, err := in.wslRename(ctx, st); err != nil {
		if definite {
			_ = led.Abort(st.id)
		} else {
			in.rollbackWSL(st, files)
		}
		return err
	}
	if err := ctx.Err(); err != nil {
		in.rollbackWSL(st, files)
		return err
	}
	if err := led.Commit(st.id); err != nil {
		in.rollbackWSL(st, files)
		return &Error{Code: CodeRecordFailed, Err: errors.New("the installation could not be recorded")}
	}
	return nil
}

// rollbackWSL undoes a plain WSL install that did not commit: the files it
// lists are removed from the final path (archive mode, which keeps anything
// else and is a no-op when nothing is there), then the pending record is
// aborted. A removal that fails keeps the record pending: the next reconcile
// commits a tree that verifies and drops any other. Called under the
// target's lock.
func (in *Installer) rollbackWSL(st *jobState, files []RecordFile) {
	ctx, cancel := context.WithTimeout(context.Background(), wslCleanupTimeout)
	defer cancel()
	hdr := wslPackageHeader{Mode: "archive", Entries: wslArchiveFiles(files)}
	if err := st.wsl.Call(ctx, "remove", []string{"--rel", st.finalRel}, hdr, nil, nil); err != nil {
		slog.Warn("install: a WSL install could not be rolled back; its pending record is kept", "job", st.id, "error_code", reportCode(err))
		return
	}
	_ = in.opts.Ledger.Abort(st.id)
}

// installWSLScripted is installScripted in the distro:
//
//  1. under the target's lock: Begin with PhaseScripting, then rename;
//  2. phase scripting, run-script at the final path (stdin held open for
//     the whole run: a cancel closes it, which the helper reads as cancel
//     and kills the script's process group; the helper enforces
//     install_script_timeout itself). The log is reported once the helper
//     answers;
//  3. seal-snapshot with the entry points; the snapshot digest is computed
//     again here from the entries the helper returned and must equal the
//     helper's (install.wsl_helper_unavailable otherwise), and every entry
//     point must be an executable file of it;
//  4. SetSnapshot, then Commit under the target's lock.
//
// Any failure from the rename on removes the tree (remove mode "tree") and
// aborts the record (discardWSL). It returns the snapshot digest.
func (in *Installer) installWSLScripted(ctx context.Context, st *jobState, files []RecordFile, desc pkgfmt.Descriptor) (string, error) {
	if err := in.beginRenameScripted(ctx, st, files, desc); err != nil {
		return "", err
	}
	st.job.setPhase(transfer.PhaseScripting)
	digest, err := in.wslScriptAndSnapshot(ctx, st, desc)
	if err != nil {
		in.discardWSL(st)
		return "", err
	}
	in.setWSLLive(st.id, false)
	return digest, nil
}

// beginRenameScripted is step 1 of installWSLScripted. On a failure it
// settles what it did: a rename the helper answered with a failure never
// happened (the record is aborted); one without an answer may have, so the
// tree is removed (discardWSLLocked).
func (in *Installer) beginRenameScripted(ctx context.Context, st *jobState, files []RecordFile, desc pkgfmt.Descriptor) error {
	lk := in.wslLock(st.wslKey)
	lk.Lock()
	defer lk.Unlock()
	in.setWSLLive(st.id, true)
	if err := ctx.Err(); err != nil {
		in.setWSLLive(st.id, false)
		return err
	}
	if err := in.beginRecord(st, st.wslAbs, files, &desc, PhaseScripting); err != nil {
		in.setWSLLive(st.id, false)
		return err
	}
	definite, err := in.wslRename(ctx, st)
	switch {
	case err == nil:
		return nil
	case definite:
		_ = in.opts.Ledger.Abort(st.id)
		in.setWSLLive(st.id, false)
	default:
		in.discardWSLLocked(st)
	}
	return err
}

// wslRunScriptAnswer is run-script's answer (also on failure).
type wslRunScriptAnswer struct {
	Exit *int    `json:"exit"`
	Log  *string `json:"log"`
}

// wslSnapshotAnswer is seal-snapshot's answer.
type wslSnapshotAnswer struct {
	Entries []SnapshotEntry `json:"entries"`
	Digest  string          `json:"digest"`
}

// wslScriptAndSnapshot runs steps 2 to 4 of installWSLScripted.
func (in *Installer) wslScriptAndSnapshot(ctx context.Context, st *jobState, desc pkgfmt.Descriptor) (string, error) {
	pkg := st.job.spec.Package
	args := []string{
		"--rel", st.finalRel, "--script", desc.InstallScript, "--timeout", in.opts.ScriptTimeout.String(),
		"--env", "OP_PACKAGE_NAME=" + pkg.Name, "--env", "OP_PACKAGE_VERSION=" + pkg.Version, "--env", "OP_PLATFORM=" + desc.Platform,
	}
	var run wslRunScriptAnswer
	err := st.wsl.Call(ctx, "run-script", args, nil, nil, &run)
	if run.Log != nil {
		_, _ = st.job.startScriptLog().Write([]byte(*run.Log))
	}
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	snapArgs := []string{"--rel", st.finalRel}
	for _, ep := range desc.Entrypoints {
		snapArgs = append(snapArgs, "--entrypoint", ep)
	}
	var snap wslSnapshotAnswer
	if err := st.wsl.Call(ctx, "seal-snapshot", snapArgs, nil, nil, &snap); err != nil {
		return "", err
	}
	digest := SnapshotDigest(snap.Entries)
	if len(snap.Entries) == 0 || digest != snap.Digest {
		return "", &Error{Code: CodeWSLHelperUnavailable, Err: errors.New("the helper's snapshot digest does not match its entries")}
	}
	for _, ep := range desc.Entrypoints {
		if _, ok := snapshotEntryPoint(snap.Entries, ep); !ok {
			return "", &Error{Code: CodeEntrypointMissing}
		}
	}
	led := in.opts.Ledger
	if err := led.SetSnapshot(st.id, snap.Entries); err != nil {
		return "", &Error{Code: CodeRecordFailed, Err: errors.New("the installation could not be recorded")}
	}
	lk := in.wslLock(st.wslKey)
	lk.Lock()
	defer lk.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := led.Commit(st.id); err != nil {
		return "", &Error{Code: CodeRecordFailed, Err: errors.New("the installation could not be recorded")}
	}
	return digest, nil
}

// discardWSL undoes a scripted WSL install that did not commit: under the
// target's lock the helper removes the tree at the final path (mode "tree")
// and the pending record is aborted. When the removal fails the record stays
// pending and is given up to the reconcile, which retries it at the next
// call into the distro.
func (in *Installer) discardWSL(st *jobState) {
	lk := in.wslLock(st.wslKey)
	lk.Lock()
	defer lk.Unlock()
	in.discardWSLLocked(st)
}

// discardWSLLocked is discardWSL under the target's lock.
func (in *Installer) discardWSLLocked(st *jobState) {
	defer in.setWSLLive(st.id, false)
	ctx, cancel := context.WithTimeout(context.Background(), wslCleanupTimeout)
	defer cancel()
	if err := st.wsl.Call(ctx, "remove", []string{"--rel", st.finalRel}, wslTreeHeader, nil, nil); err != nil {
		slog.Warn("install: a failed scripted WSL install could not be removed; its pending record is kept", "job", st.id, "error_code", reportCode(err))
		return
	}
	_ = in.opts.Ledger.Abort(st.id)
}

// removeWSLStaging removes the job's staging in the distro
// (<root>/.staging/<job>), best effort: it holds only what the job built
// there and is rebuilt by any later run.
func (in *Installer) removeWSLStaging(st *jobState) {
	ctx, cancel := context.WithTimeout(context.Background(), wslCleanupTimeout)
	defer cancel()
	if err := st.wsl.Call(ctx, "remove", []string{"--staging", "--job", st.id}, nil, nil, nil); err != nil {
		slog.Warn("install: the staging of a WSL job could not be removed", "job", st.id, "error_code", reportCode(err))
	}
}

// reportCode is the code a job would report for err (logged: never a path).
func reportCode(err error) string { return failedReport("", err).ErrorCode }

// ReconcileWSLPending settles the pending WSL records of distro that no job
// of this installer holds (records left by an earlier run of the agent, or
// a failed removal): the WSL counterpart of OpenLedger's reconcile, run at
// the first call into the distro that may boot it -- a copy job admitted
// for it (prepareWSL), and for Task 11 a delete there or a start there.
// One reconcile runs at a time per distro (the target's lock), and none
// while a job there is between Begin and its outcome.
//
//   - a scripting record (the script was interrupted): its tree is removed
//     through the helper (remove mode "tree") and the record dropped
//     (ReconcileInterrupted; a listed job of that id reports
//     install.script_interrupted). A removal that fails keeps the record
//     pending (still ReconcileInterrupted), so the next call retries;
//   - any other record: the helper verifies its tree against its archive
//     file list; a verified tree commits it (ReconcileCommitted: a listed
//     job reports done), any other is dropped with the disk untouched
//     (ReconcileDropped). A verify without an answer leaves it pending;
//   - a record whose path is not <root>/binaries/<name>/<version> or
//     <root>/models/<category>/<name> of the configured root, or overlaps
//     another record of the distro (WSLPending.Overlaps), is never settled
//     through the disk: a scripting one stays pending as interrupted, any
//     other stays pending.
//
// It returns ctx's error when ctx ended, nil otherwise (an unknown distro
// or no ledger: nothing to do).
func (in *Installer) ReconcileWSLPending(ctx context.Context, distro string) error {
	key, t := in.wslTarget(distro)
	led := in.opts.Ledger
	if t == nil || led == nil {
		return nil
	}
	lk := in.wslLock(key)
	lk.Lock()
	defer lk.Unlock()
	for _, p := range led.PendingWSL(wslTargetName(t)) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if in.wslIsLive(p.Record.JobID) {
			continue
		}
		in.reconcileWSLRecord(ctx, t, p)
	}
	return ctx.Err()
}

// reconcileWSLRecord settles one pending WSL record (ReconcileWSLPending).
func (in *Installer) reconcileWSLRecord(ctx context.Context, t *WSLTarget, p WSLPending) {
	led := in.opts.Ledger
	rec := p.Record
	rel, ok := wslPackageRel(t, rec)
	scripting := rec.Phase == PhaseScripting
	if !ok || p.Overlaps {
		slog.Warn("install: a pending WSL install was not settled: its path is not one this agent computes, or it overlaps another record; kept pending", "job", rec.JobID)
		if scripting {
			_ = led.SettleWSL(rec.JobID, ReconcileInterrupted, true)
		}
		return
	}
	if scripting {
		err := t.Call(ctx, "remove", []string{"--rel", rel}, wslTreeHeader, nil, nil)
		if err != nil {
			slog.Warn("install: the tree of an interrupted scripted WSL install could not be removed; kept pending", "job", rec.JobID, "error_code", reportCode(err))
		}
		_ = led.SettleWSL(rec.JobID, ReconcileInterrupted, err != nil)
		return
	}
	var ans struct {
		Verified bool `json:"verified"`
	}
	hdr := wslPackageHeader{Mode: "archive", Entries: wslArchiveFiles(rec.Files)}
	if err := t.Call(ctx, "verify", []string{"--rel", rel}, hdr, nil, &ans); err != nil {
		slog.Warn("install: a pending WSL install could not be verified; kept pending", "job", rec.JobID, "error_code", reportCode(err))
		return
	}
	outcome := ReconcileDropped
	if ans.Verified {
		outcome = ReconcileCommitted
	}
	if err := led.SettleWSL(rec.JobID, outcome, false); err != nil {
		slog.Warn("install: a pending WSL install could not be settled", "job", rec.JobID, "error", err)
	}
}

// wslPackageRel is rec's package path inside t's root, when rec lies at
// <root>/binaries/<name>/<version> or <root>/models/<category>/<name> for
// its kind (install.ParseWSLPackageRel).
func wslPackageRel(t *WSLTarget, rec Record) (string, bool) {
	rel, ok := strings.CutPrefix(rec.Path, t.Root+"/")
	if !ok {
		return "", false
	}
	kind, ok := ParseWSLPackageRel(rel)
	return rel, ok && kind == rec.Kind
}

// spaceError maps a reservation failure to its code.
func spaceError(err error) error {
	code := CodeSpaceUnknown
	if errors.Is(err, diskspace.ErrInsufficientSpace) {
		code = CodeNoSpace
	}
	return &Error{Code: code, Err: fmt.Errorf("reserving space: %w", err)}
}
