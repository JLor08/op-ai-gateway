// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package diskspace answers "how much room is left on the volume holding this
// directory" and keeps concurrent jobs from overcommitting it.
package diskspace

import (
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v4/disk"
)

// ErrInsufficientSpace is returned by Reserve when the volume cannot hold the
// request plus its safety margin on top of other jobs' reservations.
var ErrInsufficientSpace = errors.New("diskspace: insufficient free space")

const (
	partitionTTL     = 5 * time.Minute
	partitionTimeout = 5 * time.Second
)

// Free reports the free bytes on the volume holding path.
func Free(path string) (uint64, error) {
	u, err := disk.Usage(path)
	if err != nil {
		return 0, err
	}
	return u.Free, nil
}

// SafetyMargin is the headroom kept on top of a job's size: max(1 GiB, 2 %).
func SafetyMargin(size int64) int64 { return max(1<<30, size/50) }

// LongestMountPoint returns the longest entry of mounts that contains path
// (the mount point itself or an ancestor, on a path boundary), or "" if none
// does. Among equal lengths the first wins. Windows drive letters compare
// case-insensitively.
func LongestMountPoint(path string, mounts []string) string {
	best, found := "", false
	for _, m := range mounts {
		if m == "" || !mountContains(m, path) {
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
func mountContains(mount, path string) bool {
	m, p := filepath.Clean(mount), filepath.Clean(path)
	if filepath.VolumeName(m) != "" {
		m, p = strings.ToLower(m), strings.ToLower(p)
	}
	if m == p {
		return true
	}
	if !strings.HasSuffix(m, string(filepath.Separator)) {
		m += string(filepath.Separator)
	}
	return strings.HasPrefix(p, m)
}

var (
	partMu     sync.Mutex
	partMounts []string
	partLoaded time.Time
	partOK     bool
)

// partitionMounts returns the mount points, cached for partitionTTL. The
// gopsutil call takes no context and can hang on a dead network mount, so it
// runs off-thread with a timeout; on failure the stale cache is used.
func partitionMounts() []string {
	partMu.Lock()
	if partOK && time.Since(partLoaded) < partitionTTL {
		m := partMounts
		partMu.Unlock()
		return m
	}
	partMu.Unlock()

	type result struct {
		mounts []string
		err    error
	}
	ch := make(chan result, 1)
	go func() {
		parts, err := disk.Partitions(false)
		mounts := make([]string, 0, len(parts))
		for _, p := range parts {
			mounts = append(mounts, p.Mountpoint)
		}
		ch <- result{mounts, err}
	}()
	select {
	case r := <-ch:
		partMu.Lock()
		defer partMu.Unlock()
		if r.err != nil {
			return partMounts
		}
		partMounts, partLoaded, partOK = r.mounts, time.Now(), true
		return partMounts
	case <-time.After(partitionTimeout):
		partMu.Lock()
		defer partMu.Unlock()
		return partMounts
	}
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
	vol := r.volumeOf(dir)
	free, err := r.free(dir)
	if err != nil {
		return err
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
