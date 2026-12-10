// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package install is the target side of a storage copy: the AI server's agent
// pulls a copy job's files from the storage agent into a staging directory
// inside its own install dir (<install dir>/.staging/<job>), resumably and
// verified against the gateway manifest's SHA-256, extracts a binary's
// archive there, and only then renames the assembled tree onto the final
// path computed from its own config and validated segments. An existing final
// path is never overwritten; a failed or cancelled job leaves nothing outside
// .staging. Every install is recorded two-phase in the agent's install ledger
// (Begin before the rename, Commit after it); the ledger's committed records
// are the installed-package inventory, and a delete entry of the document
// removes exactly the files (and then empty directories) a record lists. The
// Installer is a transfer.Consumer.
package install

import (
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"op-ai-server-agent/internal/diskspace"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// stagingDir is the per-install-dir directory every job stages below.
const stagingDir = ".staging"

// StagingDir is stagingDir for the install helper, whose WSL root has the
// same layout.
const StagingDir = stagingDir

const (
	defaultRetryBudget   = 5 * time.Minute
	defaultMaxConcurrent = 2
)

// Record describes one installation: what the ledger receives (Begin) before
// the package is renamed onto its final path.
type Record struct {
	JobID     string
	PackageID string
	Kind      string
	Category  string
	Name      string
	Version   string
	// Digest is pkgfmt.PackageDigest over the gateway manifest's files (the
	// archive file for a binary).
	Digest string
	// Path is the absolute final directory.
	Path string
	// Files are the installed files: the archive's file entries for a
	// binary, the manifest files for a model.
	Files       []RecordFile
	InstalledAt time.Time
	// Target is where the package is installed: "" natively, "wsl:<distro>"
	// inside a WSL distro (Path is then a Linux path in that distro).
	Target string `json:",omitempty"`
	// Descriptor is the package's op-package.json, when it has one. Its entry
	// points, when set, are the only files of the package that may start.
	Descriptor *pkgfmt.Descriptor `json:",omitempty"`
	// Phase is set on pending records only: "" or PhaseScripting (the tree
	// is at its final path and the install script runs or ran there).
	Phase string `json:",omitempty"`
	// SnapshotDigest is SnapshotDigest over the installed tree's snapshot,
	// set on a scripted install (Ledger.SetSnapshot) before its Commit. The
	// snapshot itself is kept in a file beside the ledger; a committed record
	// with a digest is verified against it instead of against Files.
	SnapshotDigest string `json:",omitempty"`
}

// PhaseScripting is the pending phase of a scripted install: the tree was
// renamed onto its final path and the install script runs there. A crash in
// it cannot be completed; OpenLedger removes the tree.
const PhaseScripting = "scripting"

// RecordFile is one installed file of a Record.
type RecordFile struct {
	RelPath    string
	Size       int64
	SHA256     string
	Executable bool
}

// Options configures an Installer. Empty BinariesDir or ModelsDir disables
// that kind: jobs of it fail with copy.kind_not_configured.
//
// Both install dirs must be writable only by the agent's account (and
// administrators). The verification of an installed binary before every
// start (the ledger, with its hash cache) checks what is on disk at that
// moment; a local account that can write into the dir could swap a verified
// file before it is executed or loaded. New warns at startup when a dir is
// group- or world-writable on Unix; on Windows the agent reads no ACLs and
// the operator must set them.
type Options struct {
	BinariesDir   string
	ModelsDir     string
	MaxConcurrent int
	// TLSConfig returns the client config that verifies the storage listener
	// for the given certificate name. It is injected (a func) so this package
	// does not import the trust store.
	TLSConfig func(serverName string) *tls.Config
	// Free and VolumeOf feed the space reservation of the lifecycle. Without
	// both (and without Reservations) no space is reserved.
	Free     func(string) (uint64, error)
	VolumeOf func(string) string
	// Reservations, when set, is shared with other writers on this host (the
	// storage server) so neither overcommits a volume the other writes to;
	// Free and VolumeOf are then not used.
	Reservations *diskspace.Reservations
	// Ledger records every installation two-phase: Begin before
	// the rename onto the final path, Commit after it, Abort when the rename
	// is rolled back. A Begin or Commit error rolls the package back into
	// staging and fails the job install.record_failed. It is also what a
	// delete entry removes through (only the files a committed record lists)
	// and the source of the installed-package inventory. nil = installs still
	// work, unrecorded (logged once by New), nothing is deletable and no
	// inventory is reported. Assign only a proven-non-nil value (never a
	// typed-nil interface). *Ledger implements it.
	Ledger PackageLedger
	// BinariesInUse lists the binaries of every runtime instance that is not
	// stopped or failed (runtime.Manager.BinariesInUse). A delete refuses
	// while any file of the package is one of them. nil = nothing runs here.
	BinariesInUse func() []string
	// AllowInstalledBinaries is the operator's runtime_allow_installed_binaries
	// opt-in. The installer does not act on it; Caps reports it (effective
	// only with a binaries dir) for the telemetry sample.
	AllowInstalledBinaries bool
	// AllowScripts is the effective install_allow_scripts opt-in: a binary
	// package whose descriptor names an install script is installed only
	// while it is on (install.scripts_not_allowed otherwise, before anything
	// moves). The caller turns it off where scripts never run
	// (NativeScriptsSupported).
	AllowScripts bool
	// ScriptTimeout bounds one script's run (install_script_timeout);
	// <= 0 means DefaultScriptTimeout.
	ScriptTimeout time.Duration
	// Platform is this host's package platform (pkgfmt.HostPlatform; see
	// NativePlatform), "" when unknown. A scripted package must name exactly
	// it (install.platform_mismatch otherwise).
	Platform string
	// IsRoot reports whether the agent runs as uid 0; a script is then
	// refused (install.script_root_refused). nil = the real check.
	IsRoot func() bool
	// MirrorEnv returns the mirror environment (clientcfg.Env of the local
	// forwarder) for the next install script of one target: "native", or
	// "wsl:<distro>" for a WSL target (the target names of the install
	// block). For a distro whose helper does not accept mirror entries it
	// returns none. Only clientcfg.EnvNames entries are passed on
	// (ScriptEnv). It must not block. nil, or an empty list, means no
	// mirror: the scripts get the empty mirror hooks.
	MirrorEnv func(target string) []string
	// WSLTargets are the configured WSL install roots by distro
	// (install_wsl_roots; Windows only). Caps reports each as a copy target
	// with its last helper check (RefreshWSLTargets); a copy job whose
	// Target is "wsl:<distro>" installs there through the helper
	// (finalize_wsl.go), staging in the native install dir of its kind.
	// nil = none.
	WSLTargets map[string]*WSLTarget
	// WSLAllowScripts is install_allow_scripts for the WSL targets: their
	// scripts run as runtime_wsl_user inside the distro, never natively, so
	// AllowScripts (off on Windows) does not apply to them.
	WSLAllowScripts bool
	RetryBudget     time.Duration
	Now             func() time.Time
}

// PackageLedger is the install ledger as the installer uses it. Its lock is a
// leaf: the installer calls it under installMu (never under mu, so a ledger
// that writes its file does not hold up Report), and it calls nothing back.
type PackageLedger interface {
	// Begin persists r as pending before the rename onto the final path.
	Begin(r Record) error
	// SetSnapshot records the snapshot of jobID's pending (scripting) record
	// before its Commit.
	SetSnapshot(jobID string, entries []SnapshotEntry) error
	// ReconciledAtOpen returns what opening the ledger did with each pending
	// record it found, by job id, and what SettleWSL recorded since.
	ReconciledAtOpen() map[string]ReconcileOutcome
	// PendingWSL returns the pending records of a WSL target
	// ("wsl:<distro>") with whether each overlaps another record there.
	PendingWSL(target string) []WSLPending
	// SettleWSL records the reconcile outcome of jobID's pending WSL record:
	// committed, or dropped unless keep.
	SettleWSL(jobID string, outcome ReconcileOutcome, keep bool) error
	// Commit turns jobID's pending record into a committed one.
	Commit(jobID string) error
	// Abort drops jobID's pending record (absent is not an error).
	Abort(jobID string) error
	// Committed returns jobID's committed record.
	Committed(jobID string) (Record, bool)
	// Remove drops jobID's records (absent is not an error) and its
	// deleting mark.
	Remove(jobID string) error
	// MarkDeleting makes jobID's committed record answer "not installed"
	// (no start, no probe) until ClearDeleting or Remove.
	MarkDeleting(jobID string)
	// ClearDeleting removes jobID's deleting mark.
	ClearDeleting(jobID string)
	// Records returns the committed records, native and WSL, sorted by
	// InstalledAt.
	Records() []Record
	// SetWSLStats stores the install helper's hash cache of jobID's
	// committed WSL record (a seal-snapshot's stats), so the first verify of
	// a start there is warm.
	SetWSLStats(jobID string, stats []StatKey)
	// Snapshot returns the snapshot of jobID's committed or pending record
	// (a delete of a snapshot record follows it).
	Snapshot(jobID string) ([]SnapshotEntry, bool)
	// Verifications returns the last verification result of each committed
	// snapshot record, by job id; VerificationGen changes with every stored
	// result.
	Verifications() map[string]PackageVerification
	VerificationGen() uint64
	// Subscribe returns a channel signalled when the committed set, a
	// deleting mark or a snapshot record's verification state changes.
	Subscribe() <-chan struct{}
}

var _ PackageLedger = (*Ledger)(nil)

// Installer owns one os.Root per configured install dir.
type Installer struct {
	opts  Options
	roots map[string]*os.Root // package kind -> install dir

	// sleep waits for d or the context; tests replace it.
	sleep func(c ctxDone, d time.Duration) error
	// watchdog is the read no-progress limit of a response body.
	watchdog time.Duration

	// reservations pads and holds the bytes of admitted jobs (nil = no
	// reservation: neither Options.Reservations nor Free and VolumeOf set).
	reservations *diskspace.Reservations

	// goos is the host OS the install record's executable flags are derived
	// for (recordFiles); runtime.GOOS, tests replace it.
	goos string

	// afterRename is a test hook run right after the rename onto the final
	// path (natively and through the WSL helper; nil in production).
	afterRename func()
	// wslScriptGrace is how long after install_script_timeout a WSL job
	// gives up on a run-script the helper did not end
	// (defaultWSLScriptGrace; tests shorten it).
	wslScriptGrace time.Duration
	// onPhase is a test hook run with every phase a job's lifecycle sets
	// (nil in production).
	onPhase func(jobID, phase string)
	// beforePackageOpen is a test hook run by a delete between checking the
	// package path's components and opening the package root (nil in
	// production).
	beforePackageOpen func()

	// installMu serialises the final-path re-check and rename of every
	// worker, so two jobs for one final path can not both pass the check,
	// and every delete's mark, in-use query and removal against them.
	installMu sync.Mutex

	// applyMu serialises Apply and Close.
	applyMu sync.Mutex

	// wg counts workers and removal cleanups; Close waits for it.
	wg sync.WaitGroup

	// inv is the installed-package inventory delta (inventory.go); its own
	// lock is a leaf.
	inv installedInventory

	// wslRes reserves the space of WSL jobs per distro ("wsl:<key>"), with
	// the free space each job looked up itself through the helper's statfs
	// (ReserveFree; nil without WSL targets).
	wslRes *diskspace.Reservations
	// wslLocks holds one lock per Options.WSLTargets key (fixed after New):
	// it serialises the reconcile of that distro's pending records (and its
	// staging sweep) and every job's probe..Begin..rename..Commit there.
	// Taken without mu or installMu held; under it the ledger, wslMu and the
	// helper are called, and the staging sweep takes mu briefly.
	wslLocks map[string]*sync.Mutex
	// wslMu (a leaf) guards wslLive: the jobs whose pending WSL record this
	// installer holds (ReconcileWSLPending skips them).
	wslMu   sync.Mutex
	wslLive map[string]struct{}

	// Lock order: applyMu, then mu, then a copyJob's mu. installMu,
	// Reservations' lock, inv.mu and the ledger's lock are leaves: installMu
	// is never taken while holding mu, and under installMu only the ledger,
	// the os.Root and (by a delete) Options.BinariesInUse are called --
	// the runtime's event loop answering it takes only the ledger's lock.
	// A WSL target's lock (wslLocks) comes before mu: it is never taken
	// while holding mu.
	//
	// mu guards everything below.
	mu       sync.Mutex
	jobs     map[string]*jobState     // copy jobs of the last document
	deletes  map[string]*deleteState  // delete jobs of the last document
	removing map[string]chan struct{} // job id -> closed when its removal cleanup ended
	running  int                      // workers started and not yet ended
	applied  bool                     // the first document has been applied
	closed   bool                     // Close was called
	seq      uint64                   // makes reservation keys unique per admission
}

// New opens the configured install dirs and creates their .staging dirs.
func New(opts Options) (*Installer, error) {
	if opts.RetryBudget <= 0 {
		opts.RetryBudget = defaultRetryBudget
	}
	if opts.MaxConcurrent <= 0 {
		opts.MaxConcurrent = defaultMaxConcurrent
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.ScriptTimeout <= 0 {
		opts.ScriptTimeout = DefaultScriptTimeout
	}
	if opts.IsRoot == nil {
		opts.IsRoot = defaultIsRoot
	}
	in := &Installer{
		opts: opts, roots: map[string]*os.Root{}, sleep: ctxSleep, watchdog: readWatchdog, goos: runtime.GOOS,
		jobs: map[string]*jobState{}, deletes: map[string]*deleteState{}, removing: map[string]chan struct{}{},
	}
	in.wslLocks, in.wslLive = map[string]*sync.Mutex{}, map[string]struct{}{}
	for d, t := range opts.WSLTargets {
		if t != nil {
			in.wslLocks[d] = &sync.Mutex{}
		}
	}
	if len(in.wslLocks) > 0 {
		in.wslRes = diskspace.NewReservations(noWSLFreeLookup, func(dir string) string { return dir })
		in.wslScriptGrace = defaultWSLScriptGrace
	}
	if opts.Ledger == nil {
		slog.Warn("install: no install ledger; installed packages are not recorded, listed or deletable")
	} else {
		in.inv.init(opts.Ledger)
	}
	if opts.Reservations != nil {
		in.reservations = opts.Reservations
	} else if opts.Free != nil && opts.VolumeOf != nil {
		in.reservations = diskspace.NewReservations(opts.Free, opts.VolumeOf)
	}
	for kind, dir := range map[string]string{pkgfmt.KindBinary: opts.BinariesDir, pkgfmt.KindModel: opts.ModelsDir} {
		if dir == "" {
			continue
		}
		r, err := openInstallRoot(dir)
		if err != nil {
			in.Close()
			return nil, fmt.Errorf("install: open %s dir: %w", kind, err)
		}
		in.roots[kind] = r
		if writableByOthers(dir) {
			// The setting, never the path: log lines may leave the host.
			warnf("install: the install directory is writable by other accounts; "+
				"a local writer could replace verified package files, so restrict it to the agent's account",
				"setting", installDirSetting[kind])
		}
	}
	// The ledger checks its WSL records through the targets this installer
	// owns (a start's verify, the re-verification while a distro runs).
	if c, ok := opts.Ledger.(interface{ setWSLChecker(wslChecker) }); ok && len(in.wslLocks) > 0 {
		c.setWSLChecker(in)
	}
	return in, nil
}

// installDirSetting names each kind's install dir as the operator configures
// it.
var installDirSetting = map[string]string{
	pkgfmt.KindBinary: "install_binaries_dir",
	pkgfmt.KindModel:  "install_models_dir",
}

// warnf logs a startup warning (tests replace it).
var warnf = slog.Warn

func openInstallRoot(dir string) (*os.Root, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	if err := r.MkdirAll(stagingDir, 0o700); err != nil {
		_ = r.Close()
		return nil, err
	}
	// os.Root follows a symlink inside the root: a .staging planted as a link
	// to another directory of the install dir would stage (and sweep) there.
	fi, err := r.Lstat(stagingDir)
	if err != nil {
		_ = r.Close()
		return nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		_ = r.Close()
		return nil, fmt.Errorf("%s is not a real directory", stagingDir)
	}
	return r, nil
}

// Close stops every worker (their staging stays, so a new Installer on the
// same dirs resumes), waits for workers and removal cleanups, and releases
// the install dir roots. Apply after Close does nothing.
func (in *Installer) Close() {
	in.applyMu.Lock()
	defer in.applyMu.Unlock()
	in.mu.Lock()
	if in.closed {
		in.mu.Unlock()
		return
	}
	in.closed = true
	for _, st := range in.jobs {
		if st.cancel != nil {
			st.cancel()
		}
	}
	for _, d := range in.deletes {
		d.cancel()
	}
	in.mu.Unlock()
	in.wg.Wait()
	for _, r := range in.roots {
		_ = r.Close()
	}
}

// Progress is a snapshot of a job's pull.
type Progress struct {
	// Phase is a transfer.Phase* value: "queued" before the pull,
	// "transferring" while pulling, then the lifecycle's later phases.
	Phase      string
	BytesDone  int64
	BytesTotal int64
	// RateBps is the EWMA transfer rate in bytes per second.
	RateBps float64
	// File is the rel_path being pulled.
	File string
}

// copyJob is one copy of a document's CopyJob on this target.
type copyJob struct {
	in   *Installer
	spec transfer.CopyJob
	root *os.Root

	// afterFile, when set, is called by pull after each verified file with
	// the manifest bytes staged so far (the lifecycle lowers the job's space
	// reservation with it).
	afterFile func(staged int64)

	mu       sync.Mutex
	progress Progress
	lastTick time.Time
	tickDone int64
	// log is the script log of a scripted install, set when its script
	// starts (nil before and for every other job).
	log *TailBuffer
	// src is the source endpoint the next request dials. It starts as the
	// admitted spec's and is replaced (setSource) when a later document
	// derives another path for the job: the gateway computes the source
	// again on every document (TLS once the listener has its leaf, a new
	// mesh or LAN address, another port). spec.Source is never read after
	// admission.
	src transfer.SourceEndpoint
}

// newCopyJob validates spec and binds it to the install dir of its kind.
func (in *Installer) newCopyJob(spec transfer.CopyJob) (*copyJob, error) {
	if !pkgfmt.ValidSegment(spec.JobID) {
		return nil, &Error{Code: CodeInvalidJob, Err: errors.New("invalid job id")}
	}
	if k := spec.Package.Kind; k != pkgfmt.KindBinary && k != pkgfmt.KindModel {
		return nil, &Error{Code: CodeInvalidJob, Err: errors.New("unknown package kind")}
	}
	root := in.roots[spec.Package.Kind]
	if root == nil {
		return nil, &Error{Code: CodeKindNotConfigured, Err: fmt.Errorf("no install dir for kind %q", spec.Package.Kind)}
	}
	files := spec.Package.Files
	if len(files) == 0 {
		return nil, &Error{Code: CodeInvalidJob, Err: errors.New("empty manifest")}
	}
	if p := spec.Source.Port; p < 1 || p > 65535 {
		return nil, &Error{Code: CodeInvalidJob, Err: errors.New("invalid source port")}
	}
	total, err := validateManifestFiles(spec.Package.Kind, files)
	if err != nil {
		return nil, err
	}
	if spec.Package.Kind == pkgfmt.KindBinary {
		if len(files) != 1 || pkgfmt.ArchiveExt(spec.Package.ArchiveFormat) == "" {
			return nil, &Error{Code: CodeInvalidJob, Err: errors.New("binary package needs one archive file of a known format")}
		}
	}
	return &copyJob{in: in, spec: spec, root: root, src: spec.Source, progress: Progress{Phase: "queued", BytesTotal: total}}, nil
}

// validateManifestFiles checks every manifest file (size, lowercase hex
// SHA-256, a unique rel_path compared case-insensitively, and for a model a
// valid rel_path), then that no rel_path is an ancestor of another. It
// returns the manifest's total size.
func validateManifestFiles(kind string, files []transfer.FileSpec) (int64, error) {
	var total int64
	seen := map[string]bool{}
	for _, f := range files {
		if f.Size < 0 || !pkgfmt.ValidSHA256(f.SHA256) {
			return 0, &Error{Code: CodeInvalidJob, Err: errors.New("manifest file without size or a lowercase hex sha256")}
		}
		key := strings.ToLower(f.RelPath)
		if seen[key] {
			return 0, &Error{Code: CodeInvalidJob, Err: fmt.Errorf("duplicate rel_path %q", f.RelPath)}
		}
		seen[key] = true
		if kind == pkgfmt.KindModel && !pkgfmt.ValidRelPath(f.RelPath) {
			return 0, &Error{Code: CodeInvalidJob, Err: fmt.Errorf("invalid rel_path %q", f.RelPath)}
		}
		total += f.Size
	}
	if err := checkNoAncestorPaths(seen); err != nil {
		return 0, err
	}
	return total, nil
}

// checkNoAncestorPaths refuses a manifest where one file's rel_path (keys of
// seen, lowercased) is an ancestor of another's ("a" and "a/b"): it can
// never be laid out, so it is refused before anything is pulled.
func checkNoAncestorPaths(seen map[string]bool) error {
	for key := range seen {
		for d := path.Dir(key); d != "." && d != "/"; d = path.Dir(d) {
			if seen[d] {
				return &Error{Code: CodeInvalidJob, Err: errors.New("a rel_path is the parent directory of another")}
			}
		}
	}
	return nil
}

// source returns the endpoint the next request dials.
func (j *copyJob) source() transfer.SourceEndpoint {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.src
}

// setSource replaces the endpoint the next request dials. A running pull
// picks it up at its next attempt, after the same checks the admitted
// endpoint passed (endpointFor).
func (j *copyJob) setSource(src transfer.SourceEndpoint) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.src = src
}

// Runnable reports whether the job can be pulled. A copy whose secret is empty
// (the sealed cache could not be opened after a restart) never dials: it stays
// queued until a document carrying the secret replaces it. pull returns
// CodeSecretMissing for such a job.
func (j *copyJob) Runnable() bool { return j.spec.Secret != "" }

// Report returns the current progress snapshot.
func (j *copyJob) Report() Progress {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.progress
}

// stagedRel is the staged data path of manifest file i inside the root.
func (j *copyJob) stagedRel(i int) string {
	if j.spec.Package.Kind == pkgfmt.KindBinary {
		return path.Join(stagingDir, j.spec.JobID, "archive"+pkgfmt.ArchiveExt(j.spec.Package.ArchiveFormat))
	}
	// Models are staged by manifest index, never by rel_path, so a rel_path
	// can not collide with another file's checkpoint (<name>.state).
	return path.Join(stagingDir, j.spec.JobID, "files", strconv.Itoa(i))
}

// StagedFile maps a staged data file to the manifest rel_path it becomes.
type StagedFile struct {
	// Staged is the path inside the install dir root.
	Staged  string
	RelPath string
}

// stagedFiles lists every manifest file's staged path (index order) for the
// finalize step, which builds the rel_path tree from it.
func (j *copyJob) stagedFiles() []StagedFile {
	out := make([]StagedFile, len(j.spec.Package.Files))
	for i, f := range j.spec.Package.Files {
		out[i] = StagedFile{Staged: j.stagedRel(i), RelPath: f.RelPath}
	}
	return out
}
