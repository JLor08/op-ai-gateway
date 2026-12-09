// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"context"
	"errors"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/wslentry"
	"os"
	"path"
	"sort"
	"strings"
	"time"
)

// Starting, listing and re-verifying the entry points of committed WSL
// records (spec install packages 5.5, 5.6). The ledger keeps everything a
// start decides on, exactly as for a native package: which entry points a
// record declares (wslIndex), the deleting mark, the fresh result of the
// last successful check (fresh, same drop rules) and the helper's hash cache
// (wslStats). Only the check itself runs in the distro, through the install
// helper's verify (wslChecker, implemented by the Installer, which owns the
// WSL targets): snapshot mode for a scripted package, archive mode for a
// script-less one.
//
// The runtime's event loop asks CheckInstalledWSLWarm only: the mark and the
// fresh result, no call into the distro and no stat of the entry point (the
// file is inside the distro). Anything else is VerifyInstalledWSL, off the
// loop.

// errWSLCheckUnavailable is the failure of a WSL check that got no verdict
// from the helper (no answer, a helper error, no installer attached). It has
// no allowlisted class: the runtime reports "verification error".
var errWSLCheckUnavailable error = &verifyError{"the WSL install helper could not verify the package", verificationClassOther}

// WSLEntrypointKey is how a WSL entry point is named outside its distro:
// wsl://<distro><absolute Linux path> (the runtime allowlist's form). The
// binary inventory lists it, the runtime keys its verification and its
// in-use report by it, and the ledger indexes the entry point under it.
func WSLEntrypointKey(distro, linuxPath string) string {
	return wslentry.Scheme + distro + linuxPath
}

// wslChecker checks a committed WSL record's tree in its distro. Implemented
// by *Installer (it owns the targets and their reconcile); the ledger calls
// it without holding its lock.
type wslChecker interface {
	// wslRunning reports whether distro's helper answers right now
	// (WSLTarget.Status is ok). It never starts a stopped distro.
	wslRunning(ctx context.Context, distro string) bool
	// checkWSLRecord runs the helper's verify for rec (snapshot mode with
	// snap when rec has a SnapshotDigest, archive mode with its files
	// otherwise), handing cache in. boot: the check is a start's, which may
	// start the distro (spec 5.4); the distro's pending records are then
	// reconciled first (ReconcileWSLPending).
	checkWSLRecord(ctx context.Context, rec Record, snap []SnapshotEntry, cache []StatKey, boot bool) (wslVerifyAnswer, error)
}

// wslVerifyAnswer is the helper's verify answer (task 8 wire format).
type wslVerifyAnswer struct {
	Verified bool      `json:"verified"`
	Class    string    `json:"class"`
	Rehashed int       `json:"rehashed"`
	Stats    []StatKey `json:"stats"`
}

// setWSLChecker attaches the checker of the WSL records (install.New, when
// WSL targets are configured).
func (l *Ledger) setWSLChecker(c wslChecker) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.wslCheck = c
}

func (l *Ledger) wslChecker() wslChecker {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.wslCheck
}

// wslDistroOf is the distro of a WSL record's Target ("" for a native one).
func wslDistroOf(r Record) string {
	d, ok := strings.CutPrefix(r.Target, wslTargetPrefix)
	if !ok {
		return ""
	}
	return d
}

// indexWSLLocked adds the startable entry points of the committed record r
// (records[i]) to wslIndex: only a binary record whose descriptor declares
// entry points has any (a WSL record never falls back to "every executable
// file": every one comes from a descriptor-aware install). Caller holds mu.
func (l *Ledger) indexWSLLocked(i int, r Record) {
	distro := wslDistroOf(r)
	if distro == "" || r.Kind != pkgfmt.KindBinary || r.Descriptor == nil || len(r.Descriptor.Entrypoints) == 0 {
		return
	}
	for _, f := range l.entrypointFilesLocked(r) {
		l.wslIndex[WSLEntrypointKey(distro, path.Join(r.Path, f.RelPath))] = lookupEntry{rec: i, file: f}
	}
}

// indexedJobLocked returns the job whose entry point the fresh-result key k
// names (the native index or the WSL one). Caller holds mu.
func (l *Ledger) indexedJobLocked(k string) (string, bool) {
	if e, ok := l.index[k]; ok {
		return l.records[e.rec].JobID, true
	}
	if e, ok := l.wslIndex[k]; ok {
		return l.records[e.rec].JobID, true
	}
	return "", false
}

// committedWSLLocked reports whether jobID is a committed WSL record. Caller
// holds mu.
func (l *Ledger) committedWSLLocked(jobID string) bool {
	for _, r := range l.records {
		if r.JobID == jobID {
			return r.Target != ""
		}
	}
	return false
}

// LookupWSL finds the committed WSL record of distro whose declared entry
// point is exactly linuxPath (compared byte for byte: a clean absolute Linux
// path, the distro exactly as the record's target names it). A record a
// delete has marked is not found.
func (l *Ledger) LookupWSL(distro, linuxPath string) (Record, RecordFile, bool) {
	if !wslentry.ValidDistro(distro) || !linuxCanonicalAbs(linuxPath) {
		return Record{}, RecordFile{}, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.wslIndex[WSLEntrypointKey(distro, linuxPath)]
	if !ok {
		return Record{}, RecordFile{}, false
	}
	r := l.records[e.rec]
	if _, marked := l.deleting[r.JobID]; marked {
		return Record{}, RecordFile{}, false
	}
	return cloneRecord(r), e.file, true
}

// WSLEntrypoints lists, sorted, the startable entry points of the committed
// WSL records as wsl://<distro><path> (WSLEntrypointKey), marked records
// included (the inventory lists them unallowed). Listing says nothing about
// whether one may run.
func (l *Ledger) WSLEntrypoints() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, 0, len(l.wslIndex))
	for k := range l.wslIndex {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// wslEntrypointKeys are rec's indexed entry-point keys, as a fresh-result
// "seen" set (a WSL entry point is never stat'ed on this side, so the
// FileInfo is nil).
func (l *Ledger) wslEntrypointKeys(rec Record) map[string]os.FileInfo {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := map[string]os.FileInfo{}
	for k, e := range l.wslIndex {
		if l.records[e.rec].JobID == rec.JobID {
			out[k] = nil
		}
	}
	return out
}

// CheckInstalledWSLWarm is the only WSL check the runtime makes on its event
// loop, right before a start: no call into the distro and no stat (the
// entry point is a file inside the distro). installed=false when LookupWSL
// refuses (not a declared entry point of a committed WSL record of distro,
// or marked deleting). Otherwise verifiedAt is when the last successful
// off-loop check of the record ended (VerifyInstalledWSL, or a Reverify
// while the distro ran), and err is ErrVerificationCold when there is no
// such result (never checked, or dropped by a failed check, a delete mark or
// the record leaving the ledger). How old a result may be is the caller's
// rule (the runtime's 30 s, spec 5.5).
func (l *Ledger) CheckInstalledWSLWarm(distro, linuxPath string) (installed bool, verifiedAt time.Time, err error) {
	rec, _, ok := l.LookupWSL(distro, linuxPath)
	if !ok {
		return false, time.Time{}, nil
	}
	l.mu.Lock()
	fr, have := l.fresh[WSLEntrypointKey(distro, linuxPath)]
	l.mu.Unlock()
	if !have || fr.jobID != rec.JobID {
		return true, time.Time{}, ErrVerificationCold
	}
	return true, fr.end, nil
}

// VerifyInstalledWSL is the off-loop check of a WSL entry point before a
// start: installed=false when LookupWSL refuses the path. Otherwise the
// distro's pending records are reconciled and the record's tree is verified
// by the install helper (wslChecker.checkWSLRecord with boot: a start may
// start the distro), handing in and keeping the helper's hash cache, bounded
// only by the helper call's own timeout (wslVerifyTimeout). A success stores
// a fresh result for the record's entry points; a failure drops them and is
// a typed, path-free error with a failure class. A failure of a path that
// LookupWSL no longer finds (a delete marked or removed it meanwhile) is not
// installed.
func (l *Ledger) VerifyInstalledWSL(distro, linuxPath string) (installed bool, err error) {
	return l.verifyInstalledWSL(context.Background(), distro, linuxPath, true)
}

// VerifyInstalledWSLRunning is VerifyInstalledWSL for a caller that has
// seen the distro running and must not wait long (the binary inventory):
// bounded by ctx as well, and without the reconcile (that belongs to the
// calls that may start the distro, and it waits for the distro's lock). A
// ctx that ends first stores nothing and returns installed with its error.
func (l *Ledger) VerifyInstalledWSLRunning(ctx context.Context, distro, linuxPath string) (installed bool, err error) {
	return l.verifyInstalledWSL(ctx, distro, linuxPath, false)
}

func (l *Ledger) verifyInstalledWSL(ctx context.Context, distro, linuxPath string, boot bool) (installed bool, err error) {
	rec, _, ok := l.LookupWSL(distro, linuxPath)
	if !ok {
		return false, nil
	}
	err = l.verifyWSLRecord(ctx, rec, boot)
	if err == nil {
		return true, nil
	}
	if _, _, ok := l.LookupWSL(distro, linuxPath); !ok {
		return false, nil
	}
	return true, err
}

// WSLLastCheckFailed reports whether the last helper verdict on the record
// whose declared entry point is linuxPath in distro was a failure (a check
// that answered "not verified", from a start, the inventory or a Reverify),
// with no verified check begun after it. A check without a verdict changes
// nothing. It is held in memory only: an agent restart forgets it.
func (l *Ledger) WSLLastCheckFailed(distro, linuxPath string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.wslIndex[WSLEntrypointKey(distro, linuxPath)]
	if !ok {
		return false
	}
	_, failed := l.wslFailed[l.records[e.rec].JobID]
	return failed
}

// noteWSLVerdict records the helper's verdict on jobID's committed WSL
// record from a check that began at began: a failure is kept (the latest
// failing check's begin), a success clears it only when it began after the
// failing check did.
func (l *Ledger) noteWSLVerdict(jobID string, began time.Time, verified bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.committedWSLLocked(jobID) {
		return
	}
	failedAt, failed := l.wslFailed[jobID]
	switch {
	case !verified && (!failed || began.After(failedAt)):
		l.wslFailed[jobID] = began
	case verified && failed && began.After(failedAt):
		delete(l.wslFailed, jobID)
	}
}

// verifyWSLRecord checks rec in its distro and stores the outcome: the
// helper's hash cache (whatever it returned), the verdict (noteWSLVerdict),
// a fresh result for every entry point (verified) or none (any other
// outcome), and, for a snapshot record, the verification state (on success
// with the record's own digest, which the verified tree reproduces; on a
// failure with no digest at all, since the helper recomputes none and the
// reported digest is only ever one recomputed from the disk). A check
// without a verdict (errWSLCheckUnavailable) drops the fresh results and
// stores no state. A ctx that ended stores nothing and returns its error.
func (l *Ledger) verifyWSLRecord(ctx context.Context, rec Record, boot bool) error {
	c := l.wslChecker()
	if c == nil {
		l.dropFresh(rec.JobID)
		return errWSLCheckUnavailable
	}
	var snap []SnapshotEntry
	if rec.SnapshotDigest != "" {
		s, ok := l.Snapshot(rec.JobID)
		if !ok {
			return ErrInstalledFileMissing // removed since the lookup
		}
		snap = s
	}
	gen := l.freshGenOf(rec.JobID)
	at := time.Now()
	ans, err := c.checkWSLRecord(ctx, rec, snap, l.wslStatsOf(rec.JobID), boot)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		l.dropFresh(rec.JobID)
		return errors.Join(errWSLCheckUnavailable, err)
	}
	l.setWSLStats(rec.JobID, ans.Stats)
	l.noteWSLVerdict(rec.JobID, at, ans.Verified)
	if ans.Verified {
		l.storeFresh(rec.JobID, gen, l.wslEntrypointKeys(rec), at, time.Now())
		if rec.SnapshotDigest != "" {
			l.storeVerification(rec, at, nil, rec.SnapshotDigest, true)
		}
		return nil
	}
	verr := wslClassError(ans.Class)
	l.dropFresh(rec.JobID)
	if rec.SnapshotDigest != "" {
		l.storeVerification(rec, at, verr, "", true)
	}
	return verr
}

// wslClassError is the typed failure of a helper verdict's class.
func wslClassError(class string) error {
	switch class {
	case "file missing":
		return ErrInstalledFileMissing
	case "file changed":
		return ErrInstalledFileChanged
	case "unexpected file":
		return ErrInstalledUnexpectedFile
	case "link changed":
		return ErrInstalledLinkChanged
	}
	return &verifyError{"an installed WSL package failed verification", verificationClassOther}
}

// reverifyWSL is Reverify for the committed WSL snapshot records: each is
// verified through its distro's helper, but only while that distro runs
// (wslRunning, asked once per distro and pass; it never starts one), and a
// record a delete has marked is skipped. Script-less WSL records, like
// native ones, have no verification state and are left to the starts.
func (l *Ledger) reverifyWSL(ctx context.Context) {
	c := l.wslChecker()
	if c == nil {
		return
	}
	running := map[string]bool{}
	for _, rec := range l.Records() {
		distro := wslDistroOf(rec)
		if distro == "" || rec.SnapshotDigest == "" {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		up, asked := running[distro]
		if !asked {
			up = c.wslRunning(ctx, distro)
			running[distro] = up
		}
		if !up || l.isDeleting(rec.JobID) {
			continue
		}
		_ = l.verifyWSLRecord(ctx, rec, false)
	}
}

// SetWSLStats stores the install helper's hash cache for jobID's committed
// WSL record (the stats a seal-snapshot or a verify answered), for the next
// check to hand back. Ignored for any other job.
func (l *Ledger) SetWSLStats(jobID string, stats []StatKey) {
	l.setWSLStats(jobID, stats)
}

func (l *Ledger) setWSLStats(jobID string, stats []StatKey) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.committedWSLLocked(jobID) {
		return
	}
	l.wslStats[jobID] = append([]StatKey(nil), stats...)
}

func (l *Ledger) wslStatsOf(jobID string) []StatKey {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]StatKey(nil), l.wslStats[jobID]...)
}

// wslRunning is wslChecker.wslRunning: the target's Status is ok.
func (in *Installer) wslRunning(ctx context.Context, distro string) bool {
	_, t := in.wslTarget(distro)
	return t != nil && t.Status(ctx) == HelperOK
}

// checkWSLRecord is wslChecker.checkWSLRecord: the helper's verify of rec's
// package path, bounded by wslVerifyTimeout. With boot the distro's pending
// records are reconciled first (ReconcileWSLPending: a start is one of the
// calls that may start the distro, and a pending record waits for the first
// such call).
func (in *Installer) checkWSLRecord(ctx context.Context, rec Record, snap []SnapshotEntry, cache []StatKey, boot bool) (wslVerifyAnswer, error) {
	distro := wslDistroOf(rec)
	_, t := in.wslTarget(distro)
	if t == nil {
		return wslVerifyAnswer{}, &Error{Code: CodeWSLTargetUnknown, Err: errors.New("no install_wsl_roots entry for the record's distro")}
	}
	if boot {
		if err := in.ReconcileWSLPending(ctx, distro); err != nil {
			return wslVerifyAnswer{}, err
		}
	}
	rel, ok := wslPackageRel(t, rec)
	if !ok {
		return wslVerifyAnswer{}, &Error{Code: CodeInvalidJob, Err: errors.New("the record is not at a path this agent computes")}
	}
	hdr := wslRecordHeader(rec, snap)
	hdr.Cache = cache
	var ans wslVerifyAnswer
	vctx, cancel := context.WithTimeout(ctx, wslVerifyTimeout)
	defer cancel()
	if err := t.Call(vctx, "verify", []string{"--rel", rel}, hdr, nil, &ans); err != nil {
		return wslVerifyAnswer{}, err
	}
	return ans, nil
}

// wslRecordHeader is the verify/remove header of a committed WSL record:
// snapshot mode with its snapshot when it has one, archive mode with its
// files otherwise (never tree mode: that is for installs that never
// committed).
func wslRecordHeader(rec Record, snap []SnapshotEntry) wslPackageHeader {
	if rec.SnapshotDigest != "" {
		return wslPackageHeader{Mode: "snapshot", Entries: snap}
	}
	return wslPackageHeader{Mode: "archive", Entries: wslArchiveFiles(rec.Files)}
}
