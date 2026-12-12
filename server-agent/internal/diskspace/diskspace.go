// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package diskspace answers "how much room is left on the volume holding this
// directory" and keeps concurrent jobs from overcommitting it.
package diskspace

import (
	"errors"
	"fmt"
	"math"
	pathpkg "path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v4/disk"
)

// ErrInsufficientSpace is returned by Reserve when the volume cannot hold the
// request plus its safety margin on top of other jobs' reservations.
var ErrInsufficientSpace = errors.New("diskspace: insufficient free space")

// ErrSpaceUnknown is returned by Reserve when the free-space or volume lookup
// does not answer in time (e.g. a hung network mount).
var ErrSpaceUnknown = errors.New("diskspace: free space could not be determined in time")

// lookupTimeout bounds Reserve's free and volumeOf calls.
var lookupTimeout = 5 * time.Second

func bounded[T any](fn func() (T, error)) (T, error) {
	type result struct {
		v   T
		err error
	}
	ch := make(chan result, 1)
	go func() {
		v, err := fn()
		ch <- result{v, err}
	}()
	select {
	case r := <-ch:
		return r.v, r.err
	case <-time.After(lookupTimeout):
		var zero T
		return zero, ErrSpaceUnknown
	}
}

const partitionTTL = 5 * time.Minute

// Free reports the free bytes on the volume holding path.
func Free(path string) (uint64, error) {
	u, err := disk.Usage(path)
	if err != nil {
		return 0, err
	}
	return u.Free, nil
}

// Usage reports the total and free bytes of the volume holding path (free
// as Free reports it).
func Usage(path string) (total, free uint64, err error) {
	u, err := disk.Usage(path)
	if err != nil {
		return 0, 0, err
	}
	return u.Total, u.Free, nil
}

// SafetyMargin is the headroom kept on top of a job's size: max(1 GiB, 2 %).
func SafetyMargin(size int64) int64 { return max(1<<30, size/50) }

// LongestMountPoint returns the longest entry of mounts that contains path
// (the mount point itself or an ancestor, on a path boundary), or "" if none
// does. Among equal lengths the first wins. Windows drive letters compare
// case-insensitively.
func LongestMountPoint(path string, mounts []string) string {
	return LongestMountPointFor(path, mounts, runtime.GOOS == "windows")
}

// LongestMountPointFor is LongestMountPoint with the path rules chosen by
// windows instead of the running OS, so Windows mount tables can be tested
// on every host.
func LongestMountPointFor(path string, mounts []string, windows bool) string {
	best, found := "", false
	for _, m := range mounts {
		if m == "" || !mountContains(m, path, windows) {
			continue
		}
		if !found || len(m) > len(best) {
			best, found = m, true
		}
	}
	return best
}

// mountContains reports whether path is the mount point or lies beneath it,
// on a path-boundary (so /srv does not contain /srv2).
func mountContains(mount, path string, windows bool) bool {
	if windows {
		return windowsMountContains(mount, path)
	}
	m, p := filepath.Clean(mount), filepath.Clean(path)
	if m == p {
		return true
	}
	if !strings.HasSuffix(m, "/") {
		m += "/"
	}
	return strings.HasPrefix(p, m)
}

// windowsMountContains compares case-insensitively and accepts either
// separator. gopsutil reports a drive as "C:" without a separator, which
// filepath.Clean turns into the drive-relative "C:." -- a prefix of no
// absolute path on the drive. Comparing in a slash form cleaned with the
// POSIX rules treats "C:", "C:\" and "C:/" alike as the drive root. Plain
// string handling keeps this testable on every OS.
func windowsMountContains(mount, path string) bool {
	m, p := windowsMountKey(mount), windowsMountKey(path)
	if m == p {
		return true
	}
	if !strings.HasSuffix(m, "/") {
		m += "/"
	}
	return strings.HasPrefix(p, m)
}

func windowsMountKey(s string) string {
	return pathpkg.Clean(strings.ToLower(strings.ReplaceAll(s, `\`, "/")))
}

// Partitions returns the mount table that directories are resolved against
// (with LongestMountPoint): every mount, not only the block-device ones.
// gopsutil's "physical only" table drops on Linux each "nodev" filesystem
// (overlay, tmpfs, NFS, CIFS, FUSE) and each bind mount. The longest mount
// point containing a directory is the filesystem holding it whatever its
// kind, so filtering only loses answers: a container's overlay root and its
// bind-mounted volumes went unresolved, and a directory on a tmpfs, network
// or bind mount was attributed to the block-device mount beneath it.
func Partitions() ([]disk.PartitionStat, error) {
	return disk.Partitions(true)
}

// Injectable for tests.
var (
	partitionsFn = func() ([]string, error) {
		parts, err := Partitions()
		mounts := make([]string, 0, len(parts))
		for _, p := range parts {
			mounts = append(mounts, p.Mountpoint)
		}
		return mounts, err
	}
	partitionTimeout = 5 * time.Second
	partMu           sync.Mutex
	partMounts       []string
	partLoaded       time.Time // last successful load
	partOK           bool
	partRetryAt      time.Time // no new attempt before this after a failure
	partInflight     bool      // a fetch is still outstanding
)

// partitionMounts returns the mount points, cached for partitionTTL. The
// gopsutil call takes no context and can hang on a dead network mount, so it
// runs off-thread with a timeout. Only one fetch is ever outstanding; other
// callers get the stale cache (possibly nil) at once, and a failed or timed
// out fetch is not retried before another partitionTTL has passed.
func partitionMounts() []string {
	partMu.Lock()
	now := time.Now()
	if (partOK && now.Sub(partLoaded) < partitionTTL) || partInflight || now.Before(partRetryAt) {
		m := partMounts
		partMu.Unlock()
		return m
	}
	partInflight = true
	partMu.Unlock()

	type result struct {
		mounts []string
		err    error
	}
	ch := make(chan result, 1)
	go func() {
		mounts, err := partitionsFn()
		partMu.Lock()
		partInflight = false
		if err != nil {
			partRetryAt = time.Now().Add(partitionTTL)
		} else {
			partMounts, partLoaded, partOK, partRetryAt = mounts, time.Now(), true, time.Time{}
		}
		partMu.Unlock()
		ch <- result{mounts, err}
	}()
	select {
	case <-ch:
	case <-time.After(partitionTimeout):
		partMu.Lock()
		if partInflight { // still hung: back off for a TTL
			partRetryAt = time.Now().Add(partitionTTL)
		}
		partMu.Unlock()
	}
	partMu.Lock()
	defer partMu.Unlock()
	return partMounts
}

// VolumeOf returns the mount point of the volume holding path, or path itself
// when it cannot be resolved (so unresolved paths still reserve separately).
func VolumeOf(path string) string {
	if m := LongestMountPoint(path, partitionMounts()); m != "" {
		return m
	}
	return path
}

type reservation struct {
	volume string
	bytes  int64
}

// Reservations tracks the bytes running jobs still intend to write, per
// volume, so concurrent jobs do not each see the same free space.
type Reservations struct {
	free     func(string) (uint64, error)
	volumeOf func(string) string

	mu   sync.Mutex
	jobs map[string]reservation
}

// NewReservations builds a tracker over the given free-space and volume
// lookups (injectable for tests).
func NewReservations(free func(string) (uint64, error), volumeOf func(string) string) *Reservations {
	return &Reservations{free: free, volumeOf: volumeOf, jobs: map[string]reservation{}}
}

// Reserve claims bytes on the volume of dir for jobID. It fails with
// ErrInsufficientSpace when free space minus the other jobs' reservations on
// that volume is below bytes plus SafetyMargin(bytes). A repeated Reserve for
// the same job replaces its earlier claim.
func (r *Reservations) Reserve(jobID, dir string, bytes int64) error {
	if bytes < 0 {
		return fmt.Errorf("diskspace: negative reservation %d", bytes)
	}
	vol, err := bounded(func() (string, error) { return r.volumeOf(dir), nil })
	if err != nil {
		return err
	}
	free, err := bounded(func() (uint64, error) { return r.free(dir) })
	if err != nil {
		return err
	}
	return r.ReserveFree(jobID, vol, free, bytes)
}

// ReserveFree is Reserve with the volume and its free space already known
// (looked up by the caller, e.g. through a call it bounds and observes
// itself): the same check against the other jobs' reservations on vol, and
// the same claim.
func (r *Reservations) ReserveFree(jobID, vol string, free uint64, bytes int64) error {
	if bytes < 0 {
		return fmt.Errorf("diskspace: negative reservation %d", bytes)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var others int64
	for id, res := range r.jobs {
		if id != jobID && res.volume == vol {
			others += res.bytes
		}
	}
	need := bytes + SafetyMargin(bytes)
	avail := int64(min(free, math.MaxInt64)) - others
	if avail < need {
		return fmt.Errorf("%w: %d bytes free after other jobs, need %d", ErrInsufficientSpace, avail, need)
	}
	r.jobs[jobID] = reservation{volume: vol, bytes: bytes}
	return nil
}

// Update lowers (or raises) the bytes a job still has to write. Unknown jobs
// are ignored.
func (r *Reservations) Update(jobID string, remaining int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if res, ok := r.jobs[jobID]; ok {
		res.bytes = max(remaining, 0)
		r.jobs[jobID] = res
	}
}

// Release drops a job's reservation.
func (r *Reservations) Release(jobID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.jobs, jobID)
}
