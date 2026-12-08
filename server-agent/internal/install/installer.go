// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package install is the target side of a storage copy: the AI server's agent
// pulls a copy job's files from the storage agent into a staging directory
// inside its own install dir, resumably and verified against the gateway
// manifest's SHA-256. Nothing becomes visible outside <install dir>/.staging
// in this file's scope; reserve, extract, rename, cancel and restart build on
// the pull.
package install

import (
	"crypto/tls"
	"errors"
	"fmt"
	"op-ai-server-agent/internal/diskspace"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
)

// stagingDir is the per-install-dir directory every job stages below.
const stagingDir = ".staging"

const (
	defaultRetryBudget   = 5 * time.Minute
	defaultMaxConcurrent = 2
)

// Record describes one finished installation.
type Record struct {
	PackageID string
	Kind      string
	Category  string
	Name      string
	Version   string
	// Path is the final directory, relative to the install dir.
	Path string
}

// Options configures an Installer. Empty BinariesDir or ModelsDir disables
// that kind: jobs of it fail with copy.unsupported.
type Options struct {
	BinariesDir   string
	ModelsDir     string
	MaxConcurrent int
	// TLSConfig returns the client config that verifies the storage listener
	// for the given certificate name. It is injected (a func) so this package
	// does not import the trust store.
	TLSConfig func(serverName string) *tls.Config
	// Free and VolumeOf feed the space reservation of the lifecycle.
	Free        func(string) (uint64, error)
	VolumeOf    func(string) string
	OnInstalled func(Record) error
	RetryBudget time.Duration
	Now         func() time.Time
}

// Installer owns one os.Root per configured install dir.
type Installer struct {
	opts  Options
	roots map[string]*os.Root // package kind -> install dir

	// sleep waits for d or the context; tests replace it.
	sleep func(c ctxDone, d time.Duration) error
	// watchdog is the read no-progress limit of a response body.
	watchdog time.Duration

	// reservations pads and holds the bytes of running jobs (set when both
	// Free and VolumeOf are configured; used by the lifecycle).
	reservations *diskspace.Reservations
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
	in := &Installer{opts: opts, roots: map[string]*os.Root{}, sleep: ctxSleep, watchdog: readWatchdog}
	if opts.Free != nil && opts.VolumeOf != nil {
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
	}
	return in, nil
}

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
	return r, nil
}

// Close releases the install dir roots.
func (in *Installer) Close() {
	for _, r := range in.roots {
		_ = r.Close()
	}
}

// Progress is a snapshot of a job's pull.
type Progress struct {
	// Phase is "transferring" once pulling, "queued" before.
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

	mu       sync.Mutex
	progress Progress
	lastTick time.Time
	tickDone int64
}

// newCopyJob validates spec and binds it to the install dir of its kind.
func (in *Installer) newCopyJob(spec transfer.CopyJob) (*copyJob, error) {
	if !pkgfmt.ValidSegment(spec.JobID) {
		return nil, &Error{Code: CodeInvalidJob, Err: errors.New("invalid job id")}
	}
	root := in.roots[spec.Package.Kind]
	if root == nil {
		return nil, &Error{Code: CodeUnsupported, Err: fmt.Errorf("no install dir for kind %q", spec.Package.Kind)}
	}
	files := spec.Package.Files
	if len(files) == 0 {
		return nil, &Error{Code: CodeInvalidJob, Err: errors.New("empty manifest")}
	}
	if p := spec.Source.Port; p < 1 || p > 65535 {
		return nil, &Error{Code: CodeInvalidJob, Err: errors.New("invalid source port")}
	}
	var total int64
	seen := map[string]bool{}
	for _, f := range files {
		if f.Size < 0 || !validSHA256(f.SHA256) {
			return nil, &Error{Code: CodeInvalidJob, Err: errors.New("manifest file without size or a lowercase hex sha256")}
		}
		key := strings.ToLower(f.RelPath)
		if seen[key] {
			return nil, &Error{Code: CodeInvalidJob, Err: fmt.Errorf("duplicate rel_path %q", f.RelPath)}
		}
		seen[key] = true
		if spec.Package.Kind == pkgfmt.KindModel && !pkgfmt.ValidRelPath(f.RelPath) {
			return nil, &Error{Code: CodeInvalidJob, Err: fmt.Errorf("invalid rel_path %q", f.RelPath)}
		}
		total += f.Size
	}
	if spec.Package.Kind == pkgfmt.KindBinary {
		if len(files) != 1 || pkgfmt.ArchiveExt(spec.Package.ArchiveFormat) == "" {
			return nil, &Error{Code: CodeInvalidJob, Err: errors.New("binary package needs one archive file of a known format")}
		}
	}
	return &copyJob{in: in, spec: spec, root: root, progress: Progress{Phase: "queued", BytesTotal: total}}, nil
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

func validSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
