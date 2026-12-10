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
// A probe before Begin refuses a final path that exists already
// (install.target_exists, no record). Every failure after the rename removes
// what reached the final path through the helper (remove mode "tree" for a
// scripted install, the archive file list for a plain one) and aborts the
// pending record; a rename without an answer is settled by a probe (the
// job's distro staging is the evidence; neither path there drops the
// record), and a removal that fails or a probe that can not tell (both
// paths, no answer) keeps the record pending, with that staging, for the
// next reconcile.
//
// A helper call cancelled by the job (an extract, a seal-snapshot, a
// verify) ends wsl.exe, but the helper in the distro may run on for a
// moment; a removal racing it either succeeds after it or fails, and a
// failed one keeps the pending record, which the reconcile settles later.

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
	// wslStepTimeout bounds the short helper steps of a job (probe, rename,
	// assemble, the staging listing).
	wslStepTimeout = 2 * time.Minute
	// wslCleanupTimeout bounds each removal after a failure or a cancel
	// (on its own context: the job's may be over by then) and each removal
	// of the reconcile. At shutdown Close waits for every job's worker, so
	// for at most this long per cleanup call in flight.
	wslCleanupTimeout = 2 * time.Minute
	// wslVerifyTimeout bounds a reconcile's verify, which hashes the whole
	// package again in the distro; a verify cut off keeps the record
	// pending for the next reconcile.
	wslVerifyTimeout = 30 * time.Minute
	// defaultWSLScriptGrace is how long after install_script_timeout this
	// side gives up on a run-script the helper did not end
	// (Installer.wslScriptGrace).
	defaultWSLScriptGrace = time.Minute
	// wslCancelTimeout bounds the helper's cancel of a script (SIGTERM,
	// SIGKILL after install.ScriptKillGrace, then the wait for the group to
	// be gone) plus the wsl.exe start.
	wslCancelTimeout = 30 * time.Second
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

// noWSLFreeLookup is the free-space lookup of the WSL reservations, which
// is never used: every WSL job looks the free space up itself (statfs with
// its own context, prepareWSL) and claims it with ReserveFree, so no
// wsl.exe runs that no job observes.
func noWSLFreeLookup(string) (uint64, error) {
	return 0, errors.New("WSL space is reserved with the job's own statfs")
}

// prepareWSL is what a WSL job does before its pull: version when the
// distro was stopped at admission (it boots the distro; the exact protocol
// is required, install.wsl_helper_unavailable otherwise), the reconcile of
// the distro's pending records, then the space reservation in the distro
// (statfs with the job's context, padded like the native one:
// install.space_unknown, install.no_space). A job whose own record the
// reconcile settled ends here: install.script_interrupted, or done with the
// committed record; one whose own record is still pending after it (the
// reconcile could not decide it) fails with install.record_failed, so its
// staging in the distro, the evidence the next reconcile decides it by, is
// not rebuilt. It returns the target platform the script checks use.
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
	if in.wslRecordPending(st) {
		return "", nil, &Error{Code: CodeRecordFailed, Err: errors.New("an earlier install of this job in the distro is not settled yet")}
	}
	var total int64
	for _, f := range spec.Package.Files {
		total += f.Size
	}
	// A binary's archive is written into the distro's staging, then
	// extracted there; a model's files are put and assembled.
	need := total + st.unpacked
	var space helperStatfs
	sctx, cancel := context.WithTimeout(ctx, wslStatusCallTimeout)
	err = t.Call(sctx, "statfs", nil, nil, nil, &space)
	cancel()
	if cerr := ctx.Err(); cerr != nil {
		return "", nil, cerr
	}
	if err != nil {
		return "", nil, &Error{Code: CodeSpaceUnknown, Err: fmt.Errorf("the distro's free space: %w", err)}
	}
	key := "wsl:" + st.id + ":" + strconv.FormatUint(st.seq, 10)
	if err := in.wslRes.ReserveFree(key, wslTargetPrefix+st.wslKey, space.Free, need); err != nil {
		return "", nil, spaceError(err)
	}
	in.wslRes.Update(key, padded(need))
	st.wslResKey = key
	return platform, nil, nil
}

// wslRecordPending reports whether st's job has a pending record in its
// WSL target.
func (in *Installer) wslRecordPending(st *jobState) bool {
	for _, p := range in.opts.Ledger.PendingWSL(wslTargetName(st.wsl)) {
		if p.Record.JobID == st.id {
			return true
		}
	}
	return false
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
	// Cache is the helper's hash cache handed into a verify (never sent
	// with a remove, which refuses it).
	Cache []StatKey `json:"cache,omitempty"`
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

// wslProbeAnswer is probe's answer.
type wslProbeAnswer struct {
	FinalExists       bool `json:"final_exists"`
	StagingTreeExists bool `json:"staging_tree_exists"`
}

// wslProbe asks the helper, without changing anything, whether rel (the
// final path inside t's root) exists and whether job's staged tree
// (<root>/.staging/<job>/tree) does.
func wslProbe(ctx context.Context, t *WSLTarget, jobID, rel string) (wslProbeAnswer, error) {
	pctx, cancel := context.WithTimeout(ctx, wslStepTimeout)
	defer cancel()
	var a wslProbeAnswer
	err := t.Call(pctx, "probe", []string{"--rel", rel, "--job", jobID}, nil, nil, &a)
	return a, err
}

// renameOutcome is what a probe tells about a rename of a job's staged tree
// onto its final path.
type renameOutcome int

const (
	// renameUnknown: both paths exist, or the probe has no answer. The
	// record stays pending and the next reconcile asks again.
	renameUnknown renameOutcome = iota
	// renameNotDone: the staged tree is there and nothing is at the final
	// path; the rename never happened.
	renameNotDone
	// renameDone: the tree is at the final path and no staged tree is left.
	renameDone
	// renameNothing: neither path exists. Nothing is on disk to remove, so
	// the record is dropped without any disk action (kept pending, it would
	// block the job id and the install path for good).
	renameNothing
)

// wslRenameOutcome probes where the tree of the record jobID (final path
// rel) is. The job's distro staging is the evidence: it is kept while the
// job's record is pending (removeWSLStaging, sweepWSLStaging).
func wslRenameOutcome(ctx context.Context, t *WSLTarget, jobID, rel string) renameOutcome {
	a, err := wslProbe(ctx, t, jobID, rel)
	switch {
	case err != nil:
		slog.Warn("install: the place of a WSL install's tree could not be probed", "job", jobID, "error_code", reportCode(err))
		return renameUnknown
	case a.StagingTreeExists && !a.FinalExists:
		return renameNotDone
	case a.FinalExists && !a.StagingTreeExists:
		return renameDone
	case !a.FinalExists && !a.StagingTreeExists:
		return renameNothing
	}
	return renameUnknown
}

// beginRenameWSL is the locked step of a WSL install: the caller holds the
// target's lock and has marked the job live. A probe first: a final path
// that exists already is install.target_exists, and no record is begun.
// Then Begin (phase: PhaseScripting for a scripted install, "" otherwise)
// and the rename onto the final path. A failed rename is settled here: one
// the helper answered never renamed (the record is aborted); without an
// answer (wsl.exe failed, a cancel) a probe decides -- the rename never
// happened or neither path exists (aborted, nothing on disk touched), it
// happened (undoWSLLocked), or it can not be told (the record stays pending
// for the reconcile).
//
// The settling probe can race a rename that is still running: killing
// wsl.exe does not stop the helper in the distro, so a cancelled rename may
// complete after the probe saw "not done" and the record was aborted. The
// tree then sits at the final path unrecorded: nothing is deleted (no
// record, no removal), but the portal cannot delete it and a later copy of
// the same package fails install.target_exists until an operator removes
// it. A rename is one rename(2) call, so the window is the helper's start.
func (in *Installer) beginRenameWSL(ctx context.Context, st *jobState, files []RecordFile, desc *pkgfmt.Descriptor, phase string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	a, err := wslProbe(ctx, st.wsl, st.id, st.finalRel)
	if err != nil {
		return err
	}
	if a.FinalExists {
		return &Error{Code: CodeTargetExists}
	}
	if err := in.beginRecord(st, st.wslAbs, files, desc, phase); err != nil {
		return err
	}
	rctx, cancel := context.WithTimeout(ctx, wslStepTimeout)
	err = st.wsl.Call(rctx, "rename", []string{"--job", st.id, "--rel", st.finalRel}, nil, nil, nil)
	cancel()
	if err == nil {
		if in.afterRename != nil {
			in.afterRename()
		}
		return nil
	}
	var he *HelperError
	if errors.As(err, &he) {
		_ = in.opts.Ledger.Abort(st.id)
		return err
	}
	switch wslRenameOutcome(context.Background(), st.wsl, st.id, st.finalRel) {
	case renameNotDone, renameNothing:
		_ = in.opts.Ledger.Abort(st.id)
	case renameDone:
		in.undoWSLLocked(st, files, phase == PhaseScripting)
	default:
		slog.Warn("install: a WSL rename without an answer could not be settled; its pending record is kept", "job", st.id)
	}
	return err
}

// installWSL installs a package without an install script into the distro:
// under the target's lock it probes the final path, records the install as
// pending (Begin, with the WSL target), renames the tree onto the final path
// and commits (beginRenameWSL settles a failed rename). A cancel after the
// rename and a failed Commit undo the install (undoWSLLocked).
func (in *Installer) installWSL(ctx context.Context, st *jobState, files []RecordFile, desc *pkgfmt.Descriptor) error {
	lk := in.wslLock(st.wslKey)
	lk.Lock()
	defer lk.Unlock()
	in.setWSLLive(st.id, true)
	defer in.setWSLLive(st.id, false)
	if err := in.beginRenameWSL(ctx, st, files, desc, ""); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		in.undoWSLLocked(st, files, false)
		return err
	}
	if err := in.opts.Ledger.Commit(st.id); err != nil {
		in.undoWSLLocked(st, files, false)
		return &Error{Code: CodeRecordFailed, Err: errors.New("the installation could not be recorded")}
	}
	return nil
}

// undoWSLLocked undoes a WSL install whose rename happened but that did not
// commit, under the target's lock: the helper removes the whole tree of a
// scripted install (remove mode "tree") or the listed files of a plain one
// (archive mode, which keeps anything else), then the pending record is
// aborted. A removal that fails keeps the record pending; the next
// reconcile settles it (ReconcileWSLPending), and the job's distro staging
// stays until then (removeWSLStaging). The call runs on its own context,
// bounded by wslCleanupTimeout: the job's may be over, and at shutdown Close
// waits for the job's worker, so for at most that long per call.
func (in *Installer) undoWSLLocked(st *jobState, files []RecordFile, scripted bool) {
	ctx, cancel := context.WithTimeout(context.Background(), wslCleanupTimeout)
	defer cancel()
	hdr := wslTreeHeader
	if !scripted {
		hdr = wslPackageHeader{Mode: "archive", Entries: wslArchiveFiles(files)}
	}
	if err := st.wsl.Call(ctx, "remove", []string{"--rel", st.finalRel}, hdr, nil, nil); err != nil {
		slog.Warn("install: a WSL install that did not commit could not be removed; its pending record is kept", "job", st.id, "error_code", reportCode(err))
		return
	}
	_ = in.opts.Ledger.Abort(st.id)
}

// installWSLScripted is installScripted in the distro:
//
//  1. under the target's lock: the probe, Begin with PhaseScripting, then
//     rename (beginRenameWSL);
//  2. phase scripting, run-script at the final path with --job (stdin held
//     open for the whole run: a cancel closes it, which the helper reads as
//     cancel and kills the script's process group; the helper enforces
//     install_script_timeout itself, and this side gives up
//     wslScriptGrace later: install.script_timeout). A run-script without
//     an answer (a cancel, the outer bound, wsl.exe lost) is followed by
//     the helper's cancel command (stopWSLScript), which stops the group
//     whether or not the stdin EOF reached the helper. The log is reported
//     once the helper answers;
//  3. seal-snapshot with the entry points; the snapshot digest is computed
//     again here from the entries the helper returned and must equal the
//     helper's (install.wsl_helper_unavailable otherwise), and every entry
//     point must be an executable file of it;
//  4. SetSnapshot, then Commit under the target's lock.
//
// Any failure after the rename removes the tree (remove mode "tree") and
// aborts the record (discardWSL), except when the script may still run (its
// cancel failed): then nothing is removed and the record stays pending, and
// the reconcile cancels and removes it later. It returns the snapshot
// digest.
func (in *Installer) installWSLScripted(ctx context.Context, st *jobState, files []RecordFile, desc pkgfmt.Descriptor) (string, error) {
	if err := in.beginRenameScripted(ctx, st, files, desc); err != nil {
		return "", err
	}
	st.job.setPhase(transfer.PhaseScripting)
	digest, err := in.wslScriptAndSnapshot(ctx, st, desc)
	if err != nil {
		var running *wslScriptMayRun
		if errors.As(err, &running) {
			in.setWSLLive(st.id, false)
			return "", running.err
		}
		in.discardWSL(st, files)
		return "", err
	}
	in.setWSLLive(st.id, false)
	return digest, nil
}

// wslScriptMayRun is wslScriptAndSnapshot's failure when run-script ended
// without an answer and the helper's cancel failed too: the script may
// still write to the tree, so it must not be removed now.
type wslScriptMayRun struct{ err error }

func (e *wslScriptMayRun) Error() string { return e.err.Error() }
func (e *wslScriptMayRun) Unwrap() error { return e.err }

// stopWSLScript runs the helper's cancel command for job (on its own
// context, bounded by wslCancelTimeout: the job's is over), after the
// run-script call returned, so its stdin is closed already. The helper
// stops the script's process group and answers once it is gone; it answers
// {} as well when nothing runs. A failure is logged and returned.
func stopWSLScript(t *WSLTarget, jobID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), wslCancelTimeout)
	defer cancel()
	err := t.Call(ctx, "cancel", []string{"--job", jobID}, nil, nil, nil)
	if err != nil {
		slog.Warn("install: the install script of a WSL job could not be stopped through the helper", "job", jobID, "error_code", reportCode(err))
	}
	return err
}

// beginRenameScripted is step 1 of installWSLScripted. The job stays live
// (its record held) after a successful rename, through the script.
func (in *Installer) beginRenameScripted(ctx context.Context, st *jobState, files []RecordFile, desc pkgfmt.Descriptor) error {
	lk := in.wslLock(st.wslKey)
	lk.Lock()
	defer lk.Unlock()
	in.setWSLLive(st.id, true)
	err := in.beginRenameWSL(ctx, st, files, &desc, PhaseScripting)
	if err != nil {
		in.setWSLLive(st.id, false)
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
	// Stats are the hashes the snapshot just computed: stored as the
	// record's helper cache, so the first start's verify is warm.
	Stats []StatKey `json:"stats"`
}

// wslScriptAndSnapshot runs steps 2 to 4 of installWSLScripted. A cancelled
// seal-snapshot (like a cancelled extract or verify elsewhere) may leave
// the helper running in the distro for a moment after wsl.exe ended; a
// remove racing it that fails keeps the record pending, and the reconcile
// removes the tree later.
func (in *Installer) wslScriptAndSnapshot(ctx context.Context, st *jobState, desc pkgfmt.Descriptor) (string, error) {
	if err := in.wslRunScript(ctx, st, desc); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	snap, digest, err := wslSealSnapshot(ctx, st, desc)
	if err != nil {
		return "", err
	}
	if err := in.wslRecordSnapshot(ctx, st, snap); err != nil {
		return "", err
	}
	return digest, nil
}

// wslRunScript is step 2 of installWSLScripted: it runs the install script
// through the helper and keeps its log. A failure without a helper answer
// (timeout, cancel, a lost wsl.exe) first stops the script through the
// cancel command; when that fails too, the error is wslScriptMayRun.
func (in *Installer) wslRunScript(ctx context.Context, st *jobState, desc pkgfmt.Descriptor) error {
	pkg := st.job.spec.Package
	args := []string{
		"--rel", st.finalRel, "--job", st.id, "--script", desc.InstallScript, "--timeout", in.opts.ScriptTimeout.String(),
		"--env", "OP_PACKAGE_NAME=" + pkg.Name, "--env", "OP_PACKAGE_VERSION=" + pkg.Version, "--env", "OP_PLATFORM=" + desc.Platform,
	}
	// The mirror entries travel as --env too; the helper accepts exactly
	// clientcfg.EnvNames with any value and fills the empty hooks itself.
	// MirrorEnv gives entries only for a distro whose helper lists
	// mirror_env (an older helper would refuse the unknown --env names).
	for _, kv := range mirrorEntries(in.mirrorEnv("wsl:" + st.wsl.Distro)) {
		args = append(args, "--env", kv)
	}
	var run wslRunScriptAnswer
	sctx, cancel := context.WithTimeout(ctx, in.opts.ScriptTimeout+in.wslScriptGrace)
	err := st.wsl.Call(sctx, "run-script", args, nil, nil, &run)
	timedOut := sctx.Err() != nil && ctx.Err() == nil
	cancel()
	if run.Log != nil {
		_, _ = st.job.startScriptLog().Write([]byte(*run.Log))
	}
	// Call has returned, so the runner closed stdin. Without a helper answer
	// the script may still run (the EOF may not have reached the helper, or
	// wsl.exe was lost): stop it through the cancel command before anything
	// removes the tree.
	var he *HelperError
	if err != nil && (timedOut || ctx.Err() != nil || !errors.As(err, &he)) {
		cause := err
		if timedOut {
			cause = &Error{Code: CodeScriptTimeout, Err: errors.New("the helper did not end the script within install_script_timeout")}
		}
		if stopWSLScript(st.wsl, st.id) != nil {
			return &wslScriptMayRun{err: cause}
		}
		return cause
	}
	return err
}

// wslSealSnapshot is step 3 of installWSLScripted: the helper seals the tree
// and snapshots it. The answer's digest must match its entries, and every
// declared entry point must be an executable regular file of it. It returns
// the answer and its digest.
func wslSealSnapshot(ctx context.Context, st *jobState, desc pkgfmt.Descriptor) (wslSnapshotAnswer, string, error) {
	snapArgs := []string{"--rel", st.finalRel}
	for _, ep := range desc.Entrypoints {
		snapArgs = append(snapArgs, "--entrypoint", ep)
	}
	var snap wslSnapshotAnswer
	if err := st.wsl.Call(ctx, "seal-snapshot", snapArgs, nil, nil, &snap); err != nil {
		return wslSnapshotAnswer{}, "", err
	}
	digest := SnapshotDigest(snap.Entries)
	if len(snap.Entries) == 0 || digest != snap.Digest {
		return wslSnapshotAnswer{}, "", &Error{Code: CodeWSLHelperUnavailable, Err: errors.New("the helper's snapshot digest does not match its entries")}
	}
	for _, ep := range desc.Entrypoints {
		if _, ok := snapshotEntryPoint(snap.Entries, ep); !ok {
			return wslSnapshotAnswer{}, "", &Error{Code: CodeEntrypointMissing}
		}
	}
	return snap, digest, nil
}

// wslRecordSnapshot is step 4 of installWSLScripted: it records the snapshot
// on the pending record, then commits it and stores the helper's stats under
// the target's lock (taken here, held until it returns, as before).
func (in *Installer) wslRecordSnapshot(ctx context.Context, st *jobState, snap wslSnapshotAnswer) error {
	led := in.opts.Ledger
	if err := led.SetSnapshot(st.id, snap.Entries); err != nil {
		return &Error{Code: CodeRecordFailed, Err: errors.New("the installation could not be recorded")}
	}
	lk := in.wslLock(st.wslKey)
	lk.Lock()
	defer lk.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := led.Commit(st.id); err != nil {
		return &Error{Code: CodeRecordFailed, Err: errors.New("the installation could not be recorded")}
	}
	led.SetWSLStats(st.id, snap.Stats)
	return nil
}

// discardWSL undoes a scripted WSL install after its rename (undoWSLLocked
// under the target's lock), then gives the record up: kept pending when the
// removal failed, the reconcile retries it at the next call into the
// distro.
func (in *Installer) discardWSL(st *jobState, files []RecordFile) {
	lk := in.wslLock(st.wslKey)
	lk.Lock()
	defer lk.Unlock()
	defer in.setWSLLive(st.id, false)
	in.undoWSLLocked(st, files, true)
}

// removeWSLStaging removes the job's staging in the distro
// (<root>/.staging/<job>), best effort, once the job's outcome is decided:
// while the job still has a pending record there (an undo that failed, a
// rename nobody could settle), the staging is the evidence the reconcile
// decides it by and is kept (sweepWSLStaging removes it later). Its own
// context is bounded by wslCleanupTimeout (see undoWSLLocked).
func (in *Installer) removeWSLStaging(st *jobState) {
	if in.wslRecordPending(st) {
		slog.Info("install: the staging of a WSL job is kept while its pending record is unsettled", "job", st.id)
		return
	}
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
// an undo that failed): the WSL counterpart of OpenLedger's reconcile, run
// at the first call into the distro that may boot it -- a copy job admitted
// for it (prepareWSL), and for Task 11 a delete there or a start there.
// One reconcile runs at a time per distro (the target's lock), and none
// while a job there is between Begin and its outcome.
//
// For each record a probe first tells where its tree is (wslRenameOutcome,
// with the job's distro staging as the evidence):
//
//   - the rename never happened (the staged tree is there, nothing at the
//     final path), or neither path exists (nothing on disk to remove): the
//     record is dropped without any disk action (ReconcileDropped);
//   - the rename happened (the tree at the final path, no staged tree): a
//     scripting record (the script was interrupted) has its script stopped
//     through the helper's cancel command (it may still run in the distro;
//     a failed cancel keeps the record pending), then its tree removed
//     through the helper (remove mode "tree") and is dropped
//     (ReconcileInterrupted; a listed job of that id reports
//     install.script_interrupted); a removal that fails keeps it pending
//     (still ReconcileInterrupted), so the next call retries. Any other
//     record's tree is verified against its archive file list: a verified
//     tree commits it (ReconcileCommitted: a listed job reports done), any
//     other is dropped with the disk untouched (ReconcileDropped); a verify
//     without an answer leaves it pending;
//   - both paths, or no answer: kept pending.
//
// A record whose path is not <root>/binaries/<name>/<version> or
// <root>/models/<category>/<name> of the configured root, or overlaps
// another record of the distro (WSLPending.Overlaps), never reaches the
// helper: a scripting one stays pending as interrupted, any other stays
// pending.
//
// Then the distro staging of jobs this installer no longer has is swept
// (sweepWSLStaging). Every helper call is bounded (probe and the listing by
// wslStepTimeout, a removal by wslCleanupTimeout, a verify, which hashes
// the package again, by wslVerifyTimeout) and ends with ctx.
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
	return in.reconcileWSLPendingLocked(ctx, t)
}

// reconcileWSLPendingLocked is ReconcileWSLPending for a caller holding the
// target's lock (a WSL delete).
func (in *Installer) reconcileWSLPendingLocked(ctx context.Context, t *WSLTarget) error {
	led := in.opts.Ledger
	if led == nil {
		return nil
	}
	for _, p := range led.PendingWSL(wslTargetName(t)) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if in.wslIsLive(p.Record.JobID) {
			continue
		}
		in.reconcileWSLRecord(ctx, t, p)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	in.sweepWSLStaging(ctx, t)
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
	switch wslRenameOutcome(ctx, t, rec.JobID, rel) {
	case renameNotDone, renameNothing:
		if err := led.SettleWSL(rec.JobID, ReconcileDropped, false); err != nil {
			slog.Warn("install: a pending WSL install could not be settled", "job", rec.JobID, "error", err)
		}
		return
	case renameUnknown:
		slog.Warn("install: a pending WSL install could not be told apart (rename done or not); kept pending", "job", rec.JobID)
		return
	}
	if scripting {
		// The script of an earlier run of this agent may still run in the
		// distro (killing wsl.exe does not stop it): stop it first, and keep
		// the record pending while that fails.
		if err := stopWSLScript(t, rec.JobID); err != nil {
			_ = led.SettleWSL(rec.JobID, ReconcileInterrupted, true)
			return
		}
		rctx, cancel := context.WithTimeout(ctx, wslCleanupTimeout)
		err := t.Call(rctx, "remove", []string{"--rel", rel}, wslTreeHeader, nil, nil)
		cancel()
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
	vctx, cancel := context.WithTimeout(ctx, wslVerifyTimeout)
	err := t.Call(vctx, "verify", []string{"--rel", rel}, hdr, nil, &ans)
	cancel()
	if err != nil {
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

// sweepWSLStaging removes the distro staging (<root>/.staging/<job>) of
// jobs this installer no longer has: not in the last document, not being
// removed, not live, and without a pending record in the distro (its
// staging is the evidence the reconcile decides it by). The helper lists
// the staging dirs with staging-list, a command of its own rather than a
// probe extension: it reads one directory and names no job, so probe keeps
// its single-job answer. Called under the target's lock, after the
// records: a job of the distro builds its staging only after its own
// prepare's reconcile (under the same lock), so every job that may be
// building one is in the snapshot of in.jobs and in.removing taken here.
// Failures are logged; the next reconcile sweeps again.
func (in *Installer) sweepWSLStaging(ctx context.Context, t *WSLTarget) {
	var list struct {
		Jobs []string `json:"jobs"`
	}
	lctx, cancel := context.WithTimeout(ctx, wslStepTimeout)
	err := t.Call(lctx, "staging-list", nil, nil, nil, &list)
	cancel()
	if err != nil {
		slog.Warn("install: the WSL staging could not be listed", "error_code", reportCode(err))
		return
	}
	keep := map[string]bool{}
	for _, p := range in.opts.Ledger.PendingWSL(wslTargetName(t)) {
		keep[p.Record.JobID] = true
	}
	in.mu.Lock()
	for id := range in.jobs {
		keep[id] = true
	}
	for id := range in.removing {
		keep[id] = true
	}
	in.mu.Unlock()
	for _, id := range list.Jobs {
		if keep[id] || in.wslIsLive(id) {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		rctx, cancel := context.WithTimeout(ctx, wslCleanupTimeout)
		err := t.Call(rctx, "remove", []string{"--staging", "--job", id}, nil, nil, nil)
		cancel()
		if err != nil {
			slog.Warn("install: a stale WSL staging could not be removed", "job", id, "error_code", reportCode(err))
		}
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
