// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"op-ai-server-agent/internal/diskspace"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/sample"
	"op-ai-server-agent/internal/transfer"
	"op-ai-server-agent/internal/wslentry"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Lifecycle error codes (the pull's codes live in fetch.go).
const (
	CodeTargetExists = "install.target_exists"
	CodeNoSpace      = "install.no_space"
	// CodeSpaceUnknown: the free space of the install dir could not be
	// determined (statfs failed or did not answer in time).
	CodeSpaceUnknown = "install.space_unknown"
	CodeRecordFailed = "install.record_failed"
)

// jobState is one copy job of the current document on this installer. Its
// fields are guarded by Installer.mu unless noted.
type jobState struct {
	// Immutable after admission (read without the lock by the worker and
	// the removal cleanup).
	id       string
	seq      uint64
	job      *copyJob // nil when admission failed (terminal is set)
	kind     string
	entries  []pkgfmt.Entry // binary: the document's archive listing
	unpacked int64          // binary: bytes the extraction writes
	dir      string         // absolute install dir of the kind (staging; natively also the final place)
	finalRel string         // final directory inside dir, or inside the WSL root (binaries/... or models/...)
	resKey   string         // space reservation key; "" = none held

	// A job into a WSL target (finalize_wsl.go): wsl is the target (nil
	// natively), wslKey its Options.WSLTargets key, wslAbs the final Linux
	// path, wslBoot whether the distro was stopped at admission (the job's
	// first helper call is then version), wslPlatform the target's platform
	// at admission.
	wsl         *WSLTarget
	wslKey      string
	wslAbs      string
	wslBoot     bool
	wslPlatform string
	// wslResKey is the WSL space reservation key, set by the worker
	// (prepareWSL) and read after it ended (release); "" = none held.
	wslResKey string

	cancel   context.CancelFunc // set when the worker starts
	done     chan struct{}      // closed when the worker ended; nil = never started
	blocked  bool               // waits for the removal cleanup of an earlier job with this id
	terminal *transfer.JobReport
}

// Caps describes the copy-target role for the telemetry sample.
func (in *Installer) Caps() *sample.InstallCaps {
	return &sample.InstallCaps{
		BinariesDir:            in.roots[pkgfmt.KindBinary] != nil,
		ModelsDir:              in.roots[pkgfmt.KindModel] != nil,
		MaxConcurrentTransfers: in.opts.MaxConcurrent,
		AllowInstalledBinaries: in.opts.AllowInstalledBinaries && in.roots[pkgfmt.KindBinary] != nil,
		Platform:               in.opts.Platform,
		AllowScripts:           in.opts.AllowScripts && in.roots[pkgfmt.KindBinary] != nil && !in.opts.IsRoot(),
		Targets:                in.targets(),
	}
}

// targets lists the copy targets: native first, then every WSL target in
// distro order, each as its last Status check left it (no call is made).
func (in *Installer) targets() []sample.InstallTarget {
	rows := []sample.InstallTarget{{Target: "native", Platform: in.opts.Platform}}
	for _, d := range in.wslDistros() {
		t := in.opts.WSLTargets[d]
		row := t.Target()
		// The script checks of a WSL job (checkWSLScriptAllowed): the
		// opt-in, and a user that is not root. Geteuid plays no part.
		row.AllowScripts = in.opts.WSLAllowScripts && !wslentry.UserRefused(t.User)
		rows = append(rows, row)
	}
	return rows
}

// wslDistros returns the keys of Options.WSLTargets, sorted.
func (in *Installer) wslDistros() []string {
	distros := make([]string, 0, len(in.opts.WSLTargets))
	for d, t := range in.opts.WSLTargets {
		if t != nil {
			distros = append(distros, d)
		}
	}
	sort.Strings(distros)
	return distros
}

// RefreshWSLTargets checks every WSL target's helper (WSLTarget.Status), one
// after the other; the install block then reports the results. It never
// starts a stopped distro. The agent calls it at start and every
// WSLStatusInterval, off the telemetry loop: a check is up to three wsl.exe
// calls per target.
func (in *Installer) RefreshWSLTargets(ctx context.Context) {
	for _, d := range in.wslDistros() {
		if ctx.Err() != nil {
			return
		}
		in.opts.WSLTargets[d].Status(ctx)
	}
}

var _ transfer.Consumer = (*Installer)(nil)

// Apply adopts a transfer document's target section: its copies (below) and
// its installed-package deletes (applyDeletesLocked). A job that left the
// document is cancelled, its worker awaited, its staging removed and its
// reservation released (in the background). A new job is admitted:
// validated, its final path checked absent and its space reserved; at most
// MaxConcurrent admitted jobs run at once, the others report queued. The
// first Apply after New removes every .staging entry of both install dirs
// whose job is not in the document; jobs still in it resume from their staged
// bytes.
func (in *Installer) Apply(doc transfer.Document) {
	in.applyMu.Lock()
	defer in.applyMu.Unlock()

	var copies []transfer.CopyJob
	var deletes []transfer.InstalledDelete
	if doc.Target != nil {
		copies, deletes = doc.Target.Copies, doc.Target.Deletes
	}
	want, order := dedupeCopies(copies)

	in.mu.Lock()
	if in.closed {
		in.mu.Unlock()
		return
	}
	first := !in.applied
	in.applied = true
	for id, st := range in.jobs {
		if _, ok := want[id]; !ok {
			delete(in.jobs, id)
			in.removeLocked(st)
		}
	}
	in.applyDeletesLocked(deletes, want)
	var fresh []transfer.CopyJob
	for _, id := range order {
		if st, ok := in.jobs[id]; ok {
			refreshLocked(st, want[id])
			continue
		}
		fresh = append(fresh, want[id])
	}
	in.mu.Unlock()

	if first {
		in.sweepOrphans(want)
	}
	admitted := in.admitAll(fresh)

	in.mu.Lock()
	defer in.mu.Unlock()
	in.publishAdmittedLocked(admitted)
	in.scheduleLocked()
}

// dedupeCopies indexes the document's copies by job id (the first entry of
// an id wins) and returns the ids in document order.
func dedupeCopies(copies []transfer.CopyJob) (map[string]transfer.CopyJob, []string) {
	want := make(map[string]transfer.CopyJob, len(copies))
	order := make([]string, 0, len(copies))
	for _, c := range copies {
		if _, dup := want[c.JobID]; dup {
			continue
		}
		want[c.JobID] = c
		order = append(order, c.JobID)
	}
	return want, order
}

// admitAll admits the new jobs in order, each with the next sequence number.
// Admission does I/O (stat, free-space lookup) and runs without mu.
func (in *Installer) admitAll(fresh []transfer.CopyJob) []*jobState {
	admitted := make([]*jobState, 0, len(fresh))
	for _, spec := range fresh {
		in.mu.Lock()
		in.seq++
		seq := in.seq
		in.mu.Unlock()
		admitted = append(admitted, in.admit(spec, seq))
	}
	return admitted
}

// publishAdmittedLocked adds the admitted jobs to in.jobs (blocked while a
// removal of an earlier job with the same id is pending); after Close they
// are released instead. Called with in.mu held.
func (in *Installer) publishAdmittedLocked(admitted []*jobState) {
	for _, st := range admitted {
		if in.closed {
			in.release(st)
			continue
		}
		if _, busy := in.removing[st.id]; busy {
			st.blocked = true
		}
		in.jobs[st.id] = st
	}
}

// refreshLocked adopts the fields of a job's entry that may change while the
// job is queued or running:
//
//   - its source endpoint, which the gateway derives again on every document
//     (TLS once the storage listener has its first leaf, a new mesh or LAN
//     address, another listen port). The pull reads it per request attempt,
//     so a running job continues from the new endpoint at its next attempt,
//     resuming its staged bytes with a range request; the plaintext,
//     server-name and port checks run again on the new value (endpointFor);
//   - the secret of a job that could not run without one (its sealed cache
//     entry was unreadable after a restart), only while no worker runs.
//
// A job past its pull (verifying and later) dials nothing any more, so it
// ignores the source, even an invalid one: the gateway keeps such a job in the
// document when it cannot derive a path to the source any more. Everything
// else stays as admitted, and a finished job keeps its outcome.
func refreshLocked(st *jobState, spec transfer.CopyJob) {
	j := st.job
	if j == nil || st.terminal != nil {
		return
	}
	if !j.pastPull() {
		j.setSource(spec.Source)
	}
	if st.done != nil || j.Runnable() || spec.Secret == "" {
		return
	}
	j.spec.Secret = spec.Secret
}

// admit validates spec, checks that its final path is absent and reserves its
// space. A refused job is returned terminal (failed), with its staging
// removed.
func (in *Installer) admit(spec transfer.CopyJob, seq uint64) *jobState {
	st := &jobState{id: spec.JobID, seq: seq, kind: spec.Package.Kind}
	finish := func(r transfer.JobReport) *jobState { return in.finishAdmit(st, r) }
	fail := func(err error) *jobState { return finish(failedReport(st.id, err)) }
	j, err := in.newCopyJob(spec)
	if err != nil {
		return fail(err)
	}
	if !validID(spec.Package.ID) {
		return fail(&Error{Code: CodeInvalidJob, Err: errors.New("invalid package id")})
	}
	key, wt, err := in.copyTarget(spec.Target)
	if err != nil {
		return fail(err)
	}
	if wt != nil {
		return in.admitWSL(st, j, spec, key, wt)
	}
	dir, rel, err := in.finalPath(nil, spec.Package.Kind, spec.Package.Category, spec.Package.Name, spec.Package.Version)
	if err != nil {
		return fail(err)
	}
	if spec.Package.Kind == pkgfmt.KindBinary {
		entries, unpacked, err := parseEntries(spec)
		if err != nil {
			return fail(err)
		}
		st.entries, st.unpacked = entries, unpacked
	}
	if in.opts.Ledger != nil && in.opts.Ledger.ReconciledAtOpen()[spec.JobID] == ReconcileInterrupted {
		// The agent stopped while this job's install script ran; its tree
		// was removed at start. A crash mid-script is a failure, never a
		// retry.
		return fail(&Error{Code: CodeScriptInterrupted})
	}
	exists, err := pathExists(j.root, rel)
	if err != nil {
		return fail(&Error{Code: CodeIOFailed, Err: errors.New("final path could not be checked")})
	}
	if exists {
		if r, ok := in.committedResult(spec, filepath.Join(dir, filepath.FromSlash(rel)), ""); ok {
			return finish(r)
		}
		return fail(&Error{Code: CodeTargetExists})
	}
	if err := in.reserveCopy(st, j, spec, dir, st.unpacked); err != nil {
		return fail(err)
	}
	st.job, st.dir, st.finalRel = j, dir, rel
	return st
}

// finishAdmit makes st terminal with report r and removes its staging --
// unless a pending removal cleanup of an earlier job with this id owns that
// staging (its worker may still be finalising); never race it.
func (in *Installer) finishAdmit(st *jobState, r transfer.JobReport) *jobState {
	in.mu.Lock()
	_, pending := in.removing[st.id]
	in.mu.Unlock()
	if !pending {
		in.removeStaging(st.id)
	}
	st.terminal = &r
	return st
}

// reserveCopy reserves the space job j still needs on dir (the bytes not yet
// staged plus unpacked: a native binary's unpacked size, 0 for a WSL job,
// which extracts in the distro) and keeps the reservation current as files
// complete. Without reservations it does nothing.
func (in *Installer) reserveCopy(st *jobState, j *copyJob, spec transfer.CopyJob, dir string, unpacked int64) error {
	if in.reservations == nil {
		return nil
	}
	key := "copy:" + st.id + ":" + strconv.FormatUint(st.seq, 10)
	var total int64
	for _, f := range spec.Package.Files {
		total += f.Size
	}
	need := max(total-j.stagedBytes(), 0) + unpacked
	// The check adds one SafetyMargin (matching the gateway's pre-check);
	// the job then holds its padded need, so later checks count it.
	if err := in.reservations.Reserve(key, dir, need); err != nil {
		return spaceError(err)
	}
	in.reservations.Update(key, padded(need))
	st.resKey = key
	j.afterFile = func(staged int64) { in.reservations.Update(key, padded(total-staged+unpacked)) }
	return nil
}

// committedResult is the done report of a job whose package the ledger
// already holds as this very job's committed install at its final path: an
// install that OpenLedger found pending after a crash between the rename and
// Commit and committed after verifying the tree (Ledger.ReconciledAtOpen),
// or one that finished before a restart whose done report never reached the
// gateway. Either way the tree at the final path is this job's
// verified result, so the job reports done with it instead of
// install.target_exists. The record must name exactly the final path the
// spec computes to (final, on target: "" natively, "wsl:<distro>"); anything
// else stays install.target_exists. A scripted
// install's result carries its snapshot digest, as its first done report did
// (the descriptor travels in no target result, so none is added here).
func (in *Installer) committedResult(spec transfer.CopyJob, final, target string) (transfer.JobReport, bool) {
	if in.opts.Ledger == nil {
		return transfer.JobReport{}, false
	}
	rec, ok := in.opts.Ledger.Committed(spec.JobID)
	if !ok || rec.Path != final || rec.Target != target || rec.Kind != spec.Package.Kind {
		return transfer.JobReport{}, false
	}
	var total int64
	for _, f := range spec.Package.Files {
		total += f.Size
	}
	files := make([]transfer.FileSpec, len(rec.Files))
	for i, f := range rec.Files {
		files[i] = transfer.FileSpec{RelPath: f.RelPath, Size: f.Size, SHA256: f.SHA256}
	}
	return transfer.JobReport{
		JobID: spec.JobID, Phase: transfer.PhaseDone, BytesDone: total, BytesTotal: total,
		Result: &transfer.JobResult{Path: rec.Path, Files: files, SnapshotDigest: rec.SnapshotDigest},
	}, true
}

// padded is n plus diskspace.SafetyMargin(n) (0 stays 0). A job holds its
// padded bytes after its single-margin admission check, so a later job's
// Reserve (which adds its own margin) sees the first job's margin as taken
// (global constraint: reserve SafetyMargin-padded bytes per job).
func padded(n int64) int64 {
	if n <= 0 {
		return 0
	}
	return n + diskspace.SafetyMargin(n)
}

// finalPath computes a package's final directory from validated segments and
// the local config. Natively (t nil) a binary goes to
// <binaries dir>/<name>/<version>, a model to <models dir>/<category>/<name>;
// in the WSL target t to <root>/binaries/<name>/<version> or
// <root>/models/<category>/<name>. dirRoot is the absolute install dir (the
// WSL root) and rel the slash-separated directory inside it. Either way the
// kind needs its native install dir (it stages every job of the kind).
func (in *Installer) finalPath(t *WSLTarget, kind, category, name, version string) (dirRoot, rel string, err error) {
	switch kind {
	case pkgfmt.KindBinary:
		if !pkgfmt.ValidSegment(name) || !pkgfmt.ValidSegment(version) {
			return "", "", &Error{Code: CodeInvalidJob, Err: errors.New("invalid binary name or version")}
		}
		dirRoot, rel = in.opts.BinariesDir, path.Join(name, version)
	case pkgfmt.KindModel:
		if !pkgfmt.ValidCategory(category) || !pkgfmt.ValidSegment(name) {
			return "", "", &Error{Code: CodeInvalidJob, Err: errors.New("invalid model category or name")}
		}
		dirRoot, rel = in.opts.ModelsDir, path.Join(category, name)
	default:
		return "", "", &Error{Code: CodeInvalidJob, Err: errors.New("unknown package kind")}
	}
	if dirRoot == "" || in.roots[kind] == nil {
		return "", "", &Error{Code: CodeKindNotConfigured, Err: fmt.Errorf("no install dir for kind %q", kind)}
	}
	if t != nil {
		sub := "binaries"
		if kind == pkgfmt.KindModel {
			sub = "models"
		}
		return t.Root, path.Join(sub, rel), nil
	}
	return dirRoot, rel, nil
}

// parseEntries decodes a binary job's archive listing and returns the bytes
// its extraction writes (the larger of the document's unpacked_bytes and the
// listing's file sizes).
func parseEntries(spec transfer.CopyJob) ([]pkgfmt.Entry, int64, error) {
	var entries []pkgfmt.Entry
	if len(spec.Entries) == 0 || json.Unmarshal(spec.Entries, &entries) != nil || len(entries) == 0 {
		return nil, 0, &Error{Code: CodeInvalidJob, Err: errors.New("binary job without a readable archive listing")}
	}
	if spec.UnpackedBytes < 0 {
		return nil, 0, &Error{Code: CodeInvalidJob, Err: errors.New("negative unpacked size")}
	}
	var sum int64
	seen := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		if e.Size < 0 {
			return nil, 0, &Error{Code: CodeInvalidJob, Err: errors.New("archive listing with a negative size")}
		}
		key := strings.ToLower(e.Path)
		if _, dup := seen[key]; dup {
			return nil, 0, &Error{Code: CodeInvalidJob, Err: errors.New("archive listing with a duplicate path")}
		}
		seen[key] = struct{}{}
		if !e.Dir {
			sum += e.Size
		}
	}
	return entries, max(sum, spec.UnpackedBytes), nil
}

// validID is the gateway's package id alphabet (the storage catalog's rule):
// 1 to 64 of [a-z0-9_-], not starting with '_' or '-'.
func validID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		switch c := id[i]; {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case i > 0 && (c == '_' || c == '-'):
		default:
			return false
		}
	}
	return true
}

// pathExists reports whether rel exists in root (without following a final
// symlink).
func pathExists(root *os.Root, rel string) (bool, error) {
	_, err := root.Lstat(rel)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return false, err
}

// stagedBytes estimates the manifest bytes already staged (resumed after a
// restart) from the staged data files' sizes, each capped at its manifest
// size.
func (j *copyJob) stagedBytes() int64 {
	var n int64
	for i, f := range j.spec.Package.Files {
		if fi, err := j.root.Lstat(j.stagedRel(i)); err == nil && fi.Mode().IsRegular() {
			n += min(fi.Size(), f.Size)
		}
	}
	return n
}

// scheduleLocked starts workers for admitted, runnable jobs in admission
// order while fewer than MaxConcurrent run.
func (in *Installer) scheduleLocked() {
	if in.closed {
		return
	}
	for in.running < in.opts.MaxConcurrent {
		var next *jobState
		for _, st := range in.jobs {
			if st.job == nil || st.done != nil || st.terminal != nil || st.blocked || !st.job.Runnable() {
				continue
			}
			if next == nil || st.seq < next.seq {
				next = st
			}
		}
		if next == nil {
			return
		}
		ctx, cancel := context.WithCancel(context.Background())
		next.cancel, next.done = cancel, make(chan struct{})
		in.running++
		in.wg.Add(1)
		go in.work(ctx, next)
	}
}

// work runs one job to its outcome. A finished job (done or failed) has its
// staging removed and its reservation released here; a cancelled one leaves
// both to the removal cleanup (job left the document) or keeps them for the
// next start (Close).
func (in *Installer) work(ctx context.Context, st *jobState) {
	defer in.wg.Done()
	rep, err := in.runJob(ctx, st)
	cancelled := err != nil && ctx.Err() != nil
	if !cancelled {
		if err != nil {
			rep = failedReport(st.id, err)
		}
		rep.ScriptLog = st.job.scriptLog() // a scripted job's outcome carries its log
		in.removeStaging(st.id)
		in.release(st)
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	in.running--
	if !cancelled && in.jobs[st.id] == st {
		st.terminal = &rep
	}
	st.cancel()
	close(st.done)
	in.scheduleLocked()
}

// removeLocked ends a job that left the document: its worker is cancelled
// and, in the background, awaited before its staging is removed and its
// reservation released. A job admitted again under the same id stays blocked
// until then.
func (in *Installer) removeLocked(st *jobState) {
	if st.cancel != nil {
		st.cancel()
	}
	prev := in.removing[st.id]
	mine := make(chan struct{})
	in.removing[st.id] = mine
	workerDone := st.done
	in.wg.Add(1)
	go func() {
		defer in.wg.Done()
		if prev != nil {
			<-prev
		}
		if workerDone != nil {
			<-workerDone
		}
		in.removeStaging(st.id)
		in.release(st)
		in.mu.Lock()
		defer in.mu.Unlock()
		if in.removing[st.id] == mine {
			delete(in.removing, st.id)
			if cur := in.jobs[st.id]; cur != nil {
				cur.blocked = false
			}
		}
		close(mine)
		in.scheduleLocked()
	}()
}

// release drops a job's space reservations, native and WSL (idempotent).
func (in *Installer) release(st *jobState) {
	if in.reservations != nil && st.resKey != "" {
		in.reservations.Release(st.resKey)
	}
	if in.wslRes != nil && st.wslResKey != "" {
		in.wslRes.Release(st.wslResKey)
	}
}

// removeStaging deletes .staging/<id> in every install dir. An id that is not
// a valid segment never named a staging directory and is left alone.
func (in *Installer) removeStaging(id string) {
	if !pkgfmt.ValidSegment(id) {
		return
	}
	for _, r := range in.roots {
		_ = r.RemoveAll(path.Join(stagingDir, id))
	}
}

// sweepOrphans removes every .staging entry of both install dirs whose job is
// not in want, and nothing else.
func (in *Installer) sweepOrphans(want map[string]transfer.CopyJob) {
	for _, r := range in.roots {
		d, err := r.Open(stagingDir)
		if err != nil {
			continue
		}
		names, _ := d.Readdirnames(-1)
		_ = d.Close()
		for _, n := range names {
			if _, keep := want[n]; keep {
				continue
			}
			_ = r.RemoveAll(path.Join(stagingDir, n))
		}
	}
}

// Report returns one entry per job of the current document: live progress
// while it is queued or running, its outcome once finished (repeated until
// the job leaves the document). A delete reports queued until it finished.
func (in *Installer) Report() transfer.Report {
	in.mu.Lock()
	defer in.mu.Unlock()
	jobs := make([]transfer.JobReport, 0, len(in.jobs))
	for _, st := range in.jobs {
		if st.terminal != nil {
			r := *st.terminal
			jobs = append(jobs, r)
			continue
		}
		p := st.job.Report()
		jobs = append(jobs, transfer.JobReport{
			JobID:       st.id,
			Phase:       p.Phase,
			BytesDone:   p.BytesDone,
			BytesTotal:  p.BytesTotal,
			RateBPS:     int64(p.RateBps),
			CurrentFile: p.File,
			ScriptLog:   st.job.scriptLog(),
		})
	}
	for _, d := range in.deletes {
		if d.terminal != nil {
			jobs = append(jobs, *d.terminal)
			continue
		}
		jobs = append(jobs, transfer.JobReport{JobID: d.id, Phase: transfer.PhaseQueued})
	}
	sort.Slice(jobs, func(i, k int) bool { return jobs[i].JobID < jobs[k].JobID })
	return transfer.Report{Jobs: jobs}
}

// failedReport is a job's failed outcome. The message is a fixed English
// diagnostic per code: an underlying error may carry a URL or a path, which
// never travels in a report.
func failedReport(id string, err error) transfer.JobReport {
	code := CodeIOFailed
	var e *Error
	var ae *pkgfmt.ArchiveError
	switch {
	case errors.As(err, &e):
		code = e.Code
	case errors.As(err, &ae):
		code = ae.Code
	}
	return transfer.JobReport{JobID: id, Phase: transfer.PhaseFailed, ErrorCode: code, ErrorMessage: MessageFor(code)}
}

var codeMessages = map[string]string{
	CodeRefused:              "the storage server refused the copy",
	CodeGrantExpired:         "the copy grant expired",
	CodeSourceChanged:        "the package changed on the storage server",
	CodeSourceUnreach:        "the storage server was not reachable",
	CodePlaintextRefused:     "plaintext copy source is neither mesh nor loopback",
	CodeTLSFailed:            "the storage server certificate could not be verified",
	CodeSizeMismatch:         "a file size did not match the manifest",
	CodeHashMismatch:         "a file did not match the manifest checksum",
	CodeSecretMissing:        "the copy secret is not available",
	CodeBadResponse:          "the storage server sent an unexpected response",
	CodeIOFailed:             "a local file operation failed",
	CodeInvalidJob:           "the copy job is invalid",
	CodeKindNotConfigured:    "no install directory is configured for this package kind",
	CodeTargetExists:         "the install path already exists",
	CodeNoSpace:              "not enough free space in the install directory",
	CodeSpaceUnknown:         "the free space of the install directory could not be determined",
	CodeRecordFailed:         "the installation could not be recorded",
	CodePackageInUse:         "a runtime instance runs a binary of the installed package",
	CodeLedgerUnavailable:    "the install ledger is not available",
	CodePackageChanged:       "the installed package holds entries it did not install; they were kept",
	CodeScriptsNotAllowed:    "install scripts are not allowed on this server",
	CodePlatformMismatch:     "the package is built for another platform",
	CodeScriptFailed:         "the install script failed",
	CodeScriptTimeout:        "the install script timed out",
	CodeScriptInterrupted:    "the install script was interrupted by an agent restart",
	CodeEntrypointMissing:    "an entry point is not an executable file of the installed package",
	CodeSnapshotTooLarge:     "the installed package has too many entries",
	CodeScriptRootRefused:    "install scripts never run while the agent runs as root",
	CodeWSLHelperUnavailable: "the WSL install helper is not available",
	CodeWSLTargetUnknown:     "the WSL install target is not configured on this server",
	CodeHelperBadPath:        "a path argument of the install helper is not valid",
	CodeHelperBadArgs:        "the install helper arguments are not valid",
	CodeHelperRootRefused:    "the install helper never runs as root",
	CodeHelperProtocol:       "the install helper input is malformed",
	CodeHelperRootMissing:    "the install root is not a directory",
	CodeHelperCancelled:      "the install helper command was cancelled",
}

// MessageFor is the fixed English message of a copy, install or archive
// error code (never a path).
func MessageFor(code string) string {
	if m, ok := codeMessages[code]; ok {
		return m
	}
	if strings.HasPrefix(code, "archive.") {
		return "the archive was refused"
	}
	return "the copy failed"
}
